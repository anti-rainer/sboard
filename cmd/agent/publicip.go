package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
)

// 公网 IP 的获取与跟踪。
//
// 两条路径：
//   - 网卡路径：API 拿到的公网地址恰好挂在某张本机网卡上（多数 VPS、家宽 PPPoE）。
//     启动时比对一次把它绑到那张网卡，之后每 10 秒只读该网卡的本地地址，不联网；
//     地址变了就是公网 IP 变了。
//   - API 路径：公网地址不在任何网卡上（AWS 的 1:1 NAT 公网 IPv4、容器 NAT 机、
//     CGNAT 家宽），只能每 5 分钟问一次外部 API。
//
// 日志只在异常时打：正常取到 IP 不打印，避免每次复查都刷屏。

const (
	// 每次 API 查询最多尝试 3 次（单次 3 秒超时，失败后退避 1s、2s）。
	publicIPAttempts = 3
	// API 路径的复查间隔（没有绑定到网卡、或绑定失效回退的地址族用它）。
	publicIPRefreshInterval = 5 * time.Minute
	// 网卡路径的检查间隔：只读本地网卡地址，不产生外网流量。
	nicIPCheckInterval = 10 * time.Second
)

const (
	family4 = 4
	family6 = 6
)

// ipBinding 记录公网地址绑定到了哪张网卡；iface 为空表示该地址族走 API 路径。
type ipBinding struct {
	iface string
	addr  string // 绑定时该网卡上的地址，也就是当时的公网 IP
}

// 最近一次成功获取的公网 IP。与已上报值比对，只有变化时才在心跳里带一次。
var (
	publicIPMu      sync.RWMutex
	publicIPv4Cache string
	publicIPv6Cache string
	// 已经上报给面板的值：相同就不再重复带，避免每 2 秒心跳都塞一遍 IP。
	publicIPv4Sent string
	publicIPv6Sent string

	publicIPv4Binding ipBinding
	publicIPv6Binding ipBinding

	// 上一轮是否失败：失败只在翻转时记一条日志，避免没有该地址族出口的机器
	// 每 5 分钟刷一行。
	publicIPv4Failed bool
	publicIPv6Failed bool
)

// noteFamilyFailure 记录某地址族取不到公网 IP；只在由好变坏时打日志。
func noteFamilyFailure(family int, msg string) {
	publicIPMu.Lock()
	first := true
	if family == family4 {
		first = !publicIPv4Failed
		publicIPv4Failed = true
	} else {
		first = !publicIPv6Failed
		publicIPv6Failed = true
	}
	publicIPMu.Unlock()
	if first {
		log.Print(msg)
	}
}

// noteFamilySuccess 取到公网 IP，清掉失败标记。
func noteFamilySuccess(family int) {
	publicIPMu.Lock()
	defer publicIPMu.Unlock()
	if family == family4 {
		publicIPv4Failed = false
	} else {
		publicIPv6Failed = false
	}
}

// storePublicIP 只覆盖成功获取的那一栏，空值不覆盖，避免偶发失败冲掉好值。
func storePublicIP(v4, v6 string) {
	publicIPMu.Lock()
	defer publicIPMu.Unlock()
	if v4 != "" {
		publicIPv4Cache = v4
	}
	if v6 != "" {
		publicIPv6Cache = v6
	}
}

// storeFamilyIP 只写指定地址族的那一栏。
func storeFamilyIP(family int, addr string) {
	if family == family4 {
		storePublicIP(addr, "")
	} else {
		storePublicIP("", addr)
	}
}

// cachedPublicIP 返回最近一次成功获取的公网 IPv4/IPv6（注册时兜底用）。
func cachedPublicIP() (v4, v6 string) {
	publicIPMu.RLock()
	defer publicIPMu.RUnlock()
	return publicIPv4Cache, publicIPv6Cache
}

// publicIPPending 返回还没上报过的新值；没变化就返回空。
func publicIPPending() (v4, v6 string) {
	publicIPMu.RLock()
	defer publicIPMu.RUnlock()
	if publicIPv4Cache != "" && publicIPv4Cache != publicIPv4Sent {
		v4 = publicIPv4Cache
	}
	if publicIPv6Cache != "" && publicIPv6Cache != publicIPv6Sent {
		v6 = publicIPv6Cache
	}
	return
}

// markPublicIPReported 记录已随消息带出去的值。
func markPublicIPReported(v4, v6 string) {
	publicIPMu.Lock()
	defer publicIPMu.Unlock()
	if v4 != "" {
		publicIPv4Sent = v4
	}
	if v6 != "" {
		publicIPv6Sent = v6
	}
}

func bindingOf(family int) ipBinding {
	publicIPMu.RLock()
	defer publicIPMu.RUnlock()
	if family == family4 {
		return publicIPv4Binding
	}
	return publicIPv6Binding
}

func setBinding(family int, b ipBinding) {
	publicIPMu.Lock()
	defer publicIPMu.Unlock()
	if family == family4 {
		publicIPv4Binding = b
	} else {
		publicIPv6Binding = b
	}
}

func containsAddr(addrs []string, want string) bool {
	for _, a := range addrs {
		if a == want {
			return true
		}
	}
	return false
}

// ifaceFamilyAddrs 返回网卡上该地址族可作为公网出口的地址。
// 排除 loopback / link-local / 未指定地址，以及内网（含 CGNAT）与 ULA 地址。
func ifaceFamilyAddrs(name string, family int) []string {
	ifi, err := net.InterfaceByName(name)
	if err != nil {
		return nil
	}
	addrs, err := ifi.Addrs()
	if err != nil {
		return nil
	}
	var out []string
	for _, a := range addrs {
		var ip net.IP
		switch v := a.(type) {
		case *net.IPNet:
			ip = v.IP
		case *net.IPAddr:
			ip = v.IP
		}
		if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() {
			continue
		}
		if family == family4 {
			v4 := ip.To4()
			if v4 == nil || isPrivateIP(v4.String()) {
				continue
			}
			out = append(out, v4.String())
			continue
		}
		if ip.To4() != nil || isPrivateIPv6(ip.String()) {
			continue
		}
		out = append(out, ip.String())
	}
	return out
}

// findIfaceForAddr 找出挂着这个公网地址的网卡；找不到返回空。
func findIfaceForAddr(addr string, family int) string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, ifi := range ifaces {
		if ifi.Flags&net.FlagLoopback != 0 || ifi.Flags&net.FlagUp == 0 {
			continue
		}
		if containsAddr(ifaceFamilyAddrs(ifi.Name, family), addr) {
			return ifi.Name
		}
	}
	return ""
}

// bindPublicIP 尝试把公网地址对应到本机网卡；成功则该地址族之后改走网卡路径。
func bindPublicIP(v4, v6 string) {
	if v4 != "" {
		if name := findIfaceForAddr(v4, family4); name != "" {
			setBinding(family4, ipBinding{iface: name, addr: v4})
		}
	}
	if v6 != "" {
		if name := findIfaceForAddr(v6, family6); name != "" {
			setBinding(family6, ipBinding{iface: name, addr: v6})
		}
	}
}

// boundAddr 读已绑定网卡当前的地址；没绑定或网卡上没有可用地址时返回空。
func boundAddr(family int) string {
	b := bindingOf(family)
	if b.iface == "" {
		return ""
	}
	addrs := ifaceFamilyAddrs(b.iface, family)
	if len(addrs) == 0 {
		return ""
	}
	if containsAddr(addrs, b.addr) {
		return b.addr
	}
	return addrs[0]
}

// getLocalIP 返回当前公网 IPv4/IPv6（注册上报用）：
// 已绑定网卡的地址族直接读本地网卡，未绑定的才问 API。
func getLocalIP() (ipv4, ipv6 string) {
	fetch := func(family int) string {
		if v := boundAddr(family); v != "" {
			return v
		}
		if family == family4 {
			return getPublicIPFromAPI()
		}
		return getPublicIPv6FromAPI()
	}

	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); ipv4 = fetch(family4) }()
	go func() { defer wg.Done(); ipv6 = fetch(family6) }()
	wg.Wait()

	storePublicIP(ipv4, ipv6)
	bindPublicIP(ipv4, ipv6)
	return
}

// isPrivateIP 判断是否为内网 IP
func isPrivateIP(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}

	// 检查私有地址段
	privateBlocks := []string{
		"10.0.0.0/8",
		"172.16.0.0/12",
		"192.168.0.0/16",
		"100.64.0.0/10",  // CGNAT
		"169.254.0.0/16", // Link-local
	}

	for _, block := range privateBlocks {
		_, cidr, _ := net.ParseCIDR(block)
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

// isPrivateIPv6 判断是否为内网 IPv6（ULA fc00::/7 或 Link-local fe80::/10）
func isPrivateIPv6(ipStr string) bool {
	ip := net.ParseIP(ipStr)
	if ip == nil {
		return false
	}

	// 如果是 IPv4 映射地址，直接返回 true（不属于公网 IPv6）
	if ip.To4() != nil {
		return true
	}

	privateBlocks := []string{
		"fc00::/7",  // Unique Local Address (ULA)
		"fe80::/10", // Link-local
		"::1/128",   // Loopback
	}

	for _, block := range privateBlocks {
		_, cidr, _ := net.ParseCIDR(block)
		if cidr.Contains(ip) {
			return true
		}
	}
	return false
}

var ipv4ExtractRegex = regexp.MustCompile(`(?m)(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)`)

var ipv6ExtractRegex = regexp.MustCompile(`(?i)(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}|(?:[0-9a-f]{1,4}:){1,7}:|(?:[0-9a-f]{1,4}:){1,6}:[0-9a-f]{1,4}|(?:[0-9a-f]{1,4}:){1,5}(?::[0-9a-f]{1,4}){1,2}|(?:[0-9a-f]{1,4}:){1,4}(?::[0-9a-f]{1,4}){1,3}|(?:[0-9a-f]{1,4}:){1,3}(?::[0-9a-f]{1,4}){1,4}|(?:[0-9a-f]{1,4}:){1,2}(?::[0-9a-f]{1,4}){1,5}|[0-9a-f]{1,4}:(?:(?::[0-9a-f]{1,4}){1,6})|:(?:(?::[0-9a-f]{1,4}){1,7}|:)`)

// queryPublicIP 打一次外部 API，返回该地址族的公网 IP；失败返回空。
func queryPublicIP(apiURL string, family int) string {
	resp, err := directClient.Get(apiURL)
	if err != nil {
		return ""
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return ""
	}
	text := strings.TrimSpace(string(body))

	if family == family4 {
		// ip125 返回 JSON，先整体试一次，失败再从响应里提取第一个 IPv4
		candidate := text
		if net.ParseIP(candidate) == nil {
			candidate = ipv4ExtractRegex.FindString(text)
		}
		parsed := net.ParseIP(candidate)
		if parsed == nil || parsed.To4() == nil || isPrivateIP(candidate) {
			return ""
		}
		return parsed.To4().String()
	}

	// IPv6：api6.ipify.org 直接返回地址本身，先整体解析。
	// 不能直接拿正则去抠：对 2401:b60:e011:97::2 这类压缩写法，
	// 正则匹配合法但会截断成 2401:b60:e011:97::（另一个地址）。
	candidate := text
	if parsed := net.ParseIP(candidate); parsed == nil || parsed.To4() != nil {
		candidate = ipv6ExtractRegex.FindString(text)
	}
	parsed := net.ParseIP(candidate)
	if parsed == nil || parsed.To4() != nil || isPrivateIPv6(candidate) {
		return ""
	}
	return parsed.String()
}

// getPublicIPFromAPI 通过外部 API 获取公网 IPv4。
func getPublicIPFromAPI() string {
	const apiURL = "https://ip125.com/api/myip"
	for attempt := 1; attempt <= publicIPAttempts; attempt++ {
		if ip := queryPublicIP(apiURL, family4); ip != "" {
			noteFamilySuccess(family4)
			return ip
		}
		if attempt < publicIPAttempts {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
	noteFamilyFailure(family4, fmt.Sprintf("[IP] 获取公网 IPv4 失败（已重试 %d 次）", publicIPAttempts))
	return ""
}

// getPublicIPv6FromAPI 通过外部 API 获取公网 IPv6。
func getPublicIPv6FromAPI() string {
	const apiURL = "https://api6.ipify.org"
	for attempt := 1; attempt <= publicIPAttempts; attempt++ {
		if ip := queryPublicIP(apiURL, family6); ip != "" {
			noteFamilySuccess(family6)
			return ip
		}
		if attempt < publicIPAttempts {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}
	noteFamilyFailure(family6, fmt.Sprintf("[IP] 获取公网 IPv6 失败（已重试 %d 次）", publicIPAttempts))
	return ""
}

// publicIPRefreshLoop 公网 IP 跟踪循环：
//   - 每 10 秒检查已绑定网卡的本地地址（不联网）
//   - 每 5 分钟对没绑定到网卡的地址族问一次 API
func (a *Agent) publicIPRefreshLoop() {
	nicTicker := time.NewTicker(nicIPCheckInterval)
	defer nicTicker.Stop()
	apiTicker := time.NewTicker(publicIPRefreshInterval)
	defer apiTicker.Stop()

	for {
		select {
		case <-a.stopChan:
			return
		case <-nicTicker.C:
			checkBoundInterfaces()
		case <-apiTicker.C:
			refreshUnboundViaAPI()
		}
	}
}

// checkBoundInterfaces 读已绑定网卡的本地地址：
// 地址变了就更新缓存（下一次心跳带出去）并用 API 复核一次；
// 网卡上没有可用地址了就解除绑定、回退 API 路径。
func checkBoundInterfaces() {
	for _, family := range []int{family4, family6} {
		b := bindingOf(family)
		if b.iface == "" {
			continue
		}

		addrs := ifaceFamilyAddrs(b.iface, family)
		if containsAddr(addrs, b.addr) {
			continue
		}

		if len(addrs) == 0 {
			log.Printf("[IP] 网卡 %s 上 IPv%d 地址消失（原 %s），回退 API 查询", b.iface, family, b.addr)
			setBinding(family, ipBinding{})
			refreshFamilyViaAPI(family)
			continue
		}

		changed := addrs[0]
		log.Printf("[IP] 网卡 %s 的 IPv%d 地址 %s → %s", b.iface, family, b.addr, changed)
		setBinding(family, ipBinding{iface: b.iface, addr: changed})
		storeFamilyIP(family, changed)
		verifyFamilyWithAPI(family, b.iface, changed)
	}
}

// verifyFamilyWithAPI 网卡地址变化后用 API 复核一次：
// 出口地址与网卡地址不一致说明绑定不可靠，写日志并退回 API 路径。
func verifyFamilyWithAPI(family int, iface, nicAddr string) {
	apiAddr := queryFamilyViaAPI(family)
	if apiAddr == "" || apiAddr == nicAddr {
		return
	}
	log.Printf("[IP] 网卡 %s 的 IPv%d 地址 %s 与出口 %s 不一致，改用 API 结果", iface, family, nicAddr, apiAddr)
	setBinding(family, ipBinding{})
	storeFamilyIP(family, apiAddr)
}

// queryFamilyViaAPI 只查指定地址族，不做重试退避以外的额外处理。
func queryFamilyViaAPI(family int) string {
	if family == family4 {
		return getPublicIPFromAPI()
	}
	return getPublicIPv6FromAPI()
}

// refreshFamilyViaAPI 回退路径：向 API 查一个地址族，并尝试重新绑定网卡。
func refreshFamilyViaAPI(family int) {
	addr := queryFamilyViaAPI(family)
	if addr == "" {
		return
	}
	storeFamilyIP(family, addr)
	if name := findIfaceForAddr(addr, family); name != "" {
		setBinding(family, ipBinding{iface: name, addr: addr})
	}
}

// refreshUnboundViaAPI 只查没绑定到网卡的地址族；已绑定的靠本地网卡检查，不打外网。
func refreshUnboundViaAPI() {
	v4Bound := bindingOf(family4).iface != ""
	v6Bound := bindingOf(family6).iface != ""
	if v4Bound && v6Bound {
		return
	}

	var v4, v6 string
	var wg sync.WaitGroup
	if !v4Bound {
		wg.Add(1)
		go func() { defer wg.Done(); v4 = getPublicIPFromAPI() }()
	}
	if !v6Bound {
		wg.Add(1)
		go func() { defer wg.Done(); v6 = getPublicIPv6FromAPI() }()
	}
	wg.Wait()

	storePublicIP(v4, v6)
	bindPublicIP(v4, v6)
}
