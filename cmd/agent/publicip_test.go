package main

import (
	"testing"
	"time"
)

func resetPublicIPState() {
	publicIPMu.Lock()
	publicIPv4Cache, publicIPv6Cache = "", ""
	publicIPv4Sent, publicIPv6Sent = "", ""
	publicIPv4Binding, publicIPv6Binding = ipBinding{}, ipBinding{}
	publicIPMu.Unlock()
}

// 失败（空值）绝不能冲掉上一次成功的值，否则注册/心跳会把已知公网 IP 报成空。
func TestPublicIPCacheKeepsLastGoodValue(t *testing.T) {
	resetPublicIPState()

	storePublicIP("1.1.1.1", "")
	if v4, v6 := cachedPublicIP(); v4 != "1.1.1.1" || v6 != "" {
		t.Fatalf("写入 IPv4 后应只 IPv4 有值，实际 v4=%q v6=%q", v4, v6)
	}

	// IPv4 这次失败（空值）、IPv6 成功：IPv4 必须保留上一次的好值
	storePublicIP("", "2408:8221:702:ba0c::1")
	if v4, v6 := cachedPublicIP(); v4 != "1.1.1.1" || v6 != "2408:8221:702:ba0c::1" {
		t.Fatalf("空值不应覆盖 IPv4，实际 v4=%q v6=%q", v4, v6)
	}

	// 两栏都失败时缓存不变
	storePublicIP("", "")
	if v4, v6 := cachedPublicIP(); v4 != "1.1.1.1" || v6 != "2408:8221:702:ba0c::1" {
		t.Fatalf("空值不应覆盖任何一栏，实际 v4=%q v6=%q", v4, v6)
	}

	// PPPoE 重拨后两栏都变，都要覆盖
	storePublicIP("125.46.178.8", "2408:8221:702:ba0c::2")
	if v4, v6 := cachedPublicIP(); v4 != "125.46.178.8" || v6 != "2408:8221:702:ba0c::2" {
		t.Fatalf("新值应覆盖两栏，实际 v4=%q v6=%q", v4, v6)
	}
}

// 心跳只在 IP 变化后带一次，平时不带。
func TestPublicIPPendingOnlyOnChange(t *testing.T) {
	resetPublicIPState()

	if v4, v6 := publicIPPending(); v4 != "" || v6 != "" {
		t.Fatalf("还没查到 IP 时不该有待上报值，实际 v4=%q v6=%q", v4, v6)
	}

	storePublicIP("1.1.1.1", "2408::1")
	if v4, v6 := publicIPPending(); v4 != "1.1.1.1" || v6 != "2408::1" {
		t.Fatalf("首次获取后应待上报，实际 v4=%q v6=%q", v4, v6)
	}

	markPublicIPReported("1.1.1.1", "2408::1")
	if v4, v6 := publicIPPending(); v4 != "" || v6 != "" {
		t.Fatalf("上报过的值不应重复带，实际 v4=%q v6=%q", v4, v6)
	}

	// PPPoE 重拨只换了 IPv4：IPv6 没变就不带，避免多余写库
	storePublicIP("125.46.178.8", "2408::1")
	if v4, v6 := publicIPPending(); v4 != "125.46.178.8" || v6 != "" {
		t.Fatalf("只有变化的一栏待上报，实际 v4=%q v6=%q", v4, v6)
	}

	// 发送失败不 mark：下一轮心跳仍会带上
	storePublicIP("125.46.178.9", "2408::1")
	if v4, _ := publicIPPending(); v4 != "125.46.178.9" {
		t.Fatalf("未 mark 时应继续待上报，实际 v4=%q", v4)
	}
}

// 网卡地址枚举必须挡掉 loopback / link-local / 内网，否则会把 127.0.0.1
// 或 docker 网桥当成公网出口。
func TestIfaceAddrFilters(t *testing.T) {
	for _, family := range []int{family4, family6} {
		if got := ifaceFamilyAddrs("lo", family); len(got) != 0 {
			t.Fatalf("loopback 不该给出候选地址: %v", got)
		}
		if got := ifaceFamilyAddrs("nosuchiface0", family); len(got) != 0 {
			t.Fatalf("不存在的网卡不该给出候选地址: %v", got)
		}
	}
}

// 绑定到已消失的网卡时必须返回空，让调用方回退 API 而不是拿旧地址当现值。
func TestBoundAddrNeedsExistingIface(t *testing.T) {
	resetPublicIPState()

	setBinding(family4, ipBinding{iface: "nosuchiface0", addr: "1.2.3.4"})
	if got := boundAddr(family4); got != "" {
		t.Fatalf("网卡不存在时应返回空，实际 %q", got)
	}

	setBinding(family4, ipBinding{})
	if got := boundAddr(family4); got != "" {
		t.Fatalf("未绑定时应返回空，实际 %q", got)
	}
}

// 两个地址族都绑定到网卡后，API 复查必须直接返回、不打外网。
func TestRefreshUnboundSkipsWhenBound(t *testing.T) {
	resetPublicIPState()
	setBinding(family4, ipBinding{iface: "nosuchiface0", addr: "1.1.1.1"})
	setBinding(family6, ipBinding{iface: "nosuchiface0", addr: "2408::1"})

	start := time.Now()
	refreshUnboundViaAPI()
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("两个族都绑定时不该发 API 请求，耗时 %v", d)
	}
}

func TestContainsAddr(t *testing.T) {
	addrs := []string{"1.1.1.1", "2.2.2.2"}
	if !containsAddr(addrs, "2.2.2.2") || containsAddr(addrs, "3.3.3.3") {
		t.Fatal("containsAddr 判定错误")
	}
}
