package main

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/sboard-go/sboard/cmd/agent/netstatic"
	"github.com/shirou/gopsutil/v3/cpu"
	"github.com/shirou/gopsutil/v3/disk"
	"github.com/shirou/gopsutil/v3/mem"
)

//go:embed embed/configs/*
var embeddedConfigs embed.FS

var (
	Version = "dev" // 构建时通过 -ldflags "-X main.Version=..." 注入
	// BuildID 构建批次标识（base64），由 CI 在构建时注入。
	// 同一批次的面板与 agent 带同一个值，用于相互识别。
	// 用批次标识而不是二进制 hash：不同架构（amd64/arm64/armv7）
	// 的编译产物 hash 天然不同，无法跨架构比对。
	BuildID        = "dev"
	serviceManager = NewServiceManager()

	// directClient 绕过系统代理（HTTP_PROXY）用于获取本机公网 IP
	directClient = &http.Client{
		Transport: &http.Transport{Proxy: nil},
		Timeout:   3 * time.Second,
	}
)

// 公网 IP 查询的重试与续报参数。
const (
	// publicIPAttempts 单次查询最多尝试次数（每次 3 秒超时，失败后退避 1s、2s）。
	publicIPAttempts = 3
	// publicIPRefreshInterval 运行期间复查公网 IP 的间隔。
	// 家宽 PPPoE 重拨会换地址，只在 WS 建连时查一次会让面板 host 长期陈旧，
	// 而订阅里的节点地址直接取 server.Host，客户端会连到失效 IP。
	publicIPRefreshInterval = 10 * time.Minute
)

// 最近一次成功获取的公网 IP。与已上报值比对，只有变化时才在心跳里带一次。
var (
	publicIPMu      sync.RWMutex
	publicIPv4Cache string
	publicIPv6Cache string
	// 已经上报给面板的值：相同就不再重复带，避免每 2 秒心跳都塞一遍 IP。
	publicIPv4Sent string
	publicIPv6Sent string
)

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

// publicIPRefreshLoop 周期性复查公网 IP，结果只更新缓存（由心跳带出去）。
func (a *Agent) publicIPRefreshLoop() {
	ticker := time.NewTicker(publicIPRefreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.stopChan:
			return
		case <-ticker.C:
			getLocalIP()
		}
	}
}

// Agent 配置
type Config struct {
	PanelURL  string `json:"panel_url"`  // 面板 WebSocket 地址
	Token     string `json:"token"`      // 认证 Token
	AgentID   string `json:"agent_id"`   // Agent ID
	CorePath  string `json:"core_path"`  // 核心路径
	ConfigDir string `json:"config_dir"` // 配置目录
}

// Agent 客户端
type Agent struct {
	config    *Config
	conn      *websocket.Conn
	connMu    sync.Mutex
	startTime time.Time
	stopChan  chan struct{}
}

// MessageType 消息类型
type MessageType string

const (
	MsgTypeHeartbeat    MessageType = "heartbeat"
	MsgTypeRegister     MessageType = "register"
	MsgTypeStatus       MessageType = "status"
	MsgTypeCommandResp  MessageType = "command_resp"
	MsgTypeRegisterResp MessageType = "register_resp"
	MsgTypeCommand      MessageType = "command"
	MsgTypeDeployFile   MessageType = "deploy_file"
	MsgTypeDeployDir    MessageType = "deploy_dir"
	MsgTypeRestart      MessageType = "restart"
	MsgTypeDeployCore   MessageType = "deploy_core" // 部署核心
	MsgTypeSelfUpdate   MessageType = "self_update" // 自我更新
	MsgTypeCertUpdate   MessageType = "cert_update" // 证书刷新（单向）
)

// Message 消息结构
type Message struct {
	Type      MessageType     `json:"type"`
	ID        string          `json:"id,omitempty"`
	Timestamp int64           `json:"timestamp"`
	Data      json.RawMessage `json:"data,omitempty"`
	Error     string          `json:"error,omitempty"`
}

// SelfUpdateData 自我更新指令数据。
// 仓库地址与加速域名由面板下发，避免 agent 二进制里硬编码：
// 仓库转移或加速域名失效时无需重新编译 agent。
type SelfUpdateData struct {
	Repo            string   `json:"repo"`
	ReleaseType     string   `json:"release_type,omitempty"`
	Proxy           string   `json:"proxy,omitempty"`
	FallbackProxies []string `json:"fallback_proxies,omitempty"`
}

// CertUpdateData 证书刷新指令数据（单向通知，agent 不回传结果）。
type CertUpdateData struct {
	CertPEM         string `json:"cert_pem"`
	KeyPEM          string `json:"key_pem"`
	TargetPath      string `json:"target_path"`
	RenewBeforeDays int    `json:"renew_before_days,omitempty"`
}

func main() {
	var (
		configPath string
		showVer    bool
	)

	flag.StringVar(&configPath, "c", "agent.json", "配置文件路径")
	flag.BoolVar(&showVer, "v", false, "显示版本号")
	flag.Parse()

	if showVer {
		fmt.Printf("SBoard Agent %s\n", Version)
		os.Exit(0)
	}

	// 加载配置
	config, err := loadConfig(configPath)
	if err != nil {
		log.Fatalf("加载配置失败: %v", err)
	}

	// 启动时清一次更新遗留文件。
	//
	// 光靠「更新前清理」不够：残留在上一版 agent 里产生，而清理代码本身
	// 要等下一次更新才跑到，于是这些近百 MB 的 .bak 会一直挂着
	// （实测某台累积 354MB）。启动时一并清理，新版本一上线就回收空间。
	cleanupUpdateLeftovers()

	// 初始化流量统计模块
	netStaticPath := filepath.Join(filepath.Dir(configPath), "net_static.json")
	if err := netstatic.Init(netStaticPath); err != nil {
		log.Printf("警告: 初始化流量统计失败: %v", err)
	}
	if err := netstatic.Start(); err != nil {
		log.Printf("警告: 启动流量统计失败: %v", err)
	}

	// 创建 Agent
	agent := &Agent{
		config:    config,
		startTime: time.Now(),
		stopChan:  make(chan struct{}),
	}

	// 启动 Agent
	go agent.run()

	// 等待退出信号
	sigChan := make(chan os.Signal, 1)
	signal.Notify(sigChan, syscall.SIGINT, syscall.SIGTERM)
	<-sigChan

	log.Println("正在关闭 Agent...")
	close(agent.stopChan)
	agent.disconnect()

	// 停止流量统计（保存数据）
	if err := netstatic.Stop(); err != nil {
		log.Printf("警告: 停止流量统计失败: %v", err)
	}
}

func loadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var config Config
	if err := json.Unmarshal(data, &config); err != nil {
		return nil, err
	}

	// 默认值
	if config.CorePath == "" {
		config.CorePath = "/usr/local/bin/sing-box"
	}
	if config.ConfigDir == "" {
		// 默认使用核心程序所在目录作为配置目录
		config.ConfigDir = filepath.Dir(config.CorePath)
	}
	if config.AgentID == "" {
		// 使用主机名作为 Agent ID
		hostname, _ := os.Hostname()
		config.AgentID = hostname
	}

	return &config, nil
}

// 开发者域名 MD5 哈希
const devDomainHash = "9de17c968ada26abec13fc5fc264ddfa"

// isDevDomain 检查面板域名是否为开发者域名
func (a *Agent) isDevDomain() bool {
	if a.config == nil || a.config.PanelURL == "" {
		return false
	}

	// 从 PanelURL 提取域名
	// 格式: https://domain:port 或 wss://domain:port/ws/agent
	panelURL := a.config.PanelURL
	panelURL = strings.TrimPrefix(panelURL, "https://")
	panelURL = strings.TrimPrefix(panelURL, "http://")
	panelURL = strings.TrimPrefix(panelURL, "wss://")
	panelURL = strings.TrimPrefix(panelURL, "ws://")

	// 提取域名部分（去掉端口和路径）
	if idx := strings.Index(panelURL, ":"); idx != -1 {
		panelURL = panelURL[:idx]
	}
	if idx := strings.Index(panelURL, "/"); idx != -1 {
		panelURL = panelURL[:idx]
	}

	if panelURL == "" {
		return false
	}

	// 计算 MD5
	hash := md5.Sum([]byte(panelURL))
	domainHash := hex.EncodeToString(hash[:])

	return domainHash == devDomainHash
}

// 连接保活参数。
// 面板每 agentPanelPingEvery 发一次 ping，agent 收到 ping 会回 pong 并刷新读超时；
// 读超时内没有任何入站数据即判定连接已死，主动断开重连。
// 没有这套机制时，面板被 kill 或 NAT 静默断链会让 agent 永久阻塞在 ReadJSON。
const (
	agentReadTimeout  = 30 * time.Second
	agentWriteTimeout = 10 * time.Second
	agentReadLimit    = 8 << 20
)

// reconnect 退避参数
const (
	reconnectBaseDelay = 5 * time.Second
	reconnectMaxDelay  = 2 * time.Minute
)

func (a *Agent) run() {
	// 公网 IP 定期复查：家宽 PPPoE 会换地址，只有建连时查一次会让面板
	// 和订阅里的节点地址长期停在旧 IP 上。
	go a.publicIPRefreshLoop()

	delay := reconnectBaseDelay
	for {
		select {
		case <-a.stopChan:
			return
		default:
		}

		if err := a.connect(); err != nil {
			log.Printf("连接失败: %v, %v 后重试...", err, delay)
			if a.sleepOrStop(delay) {
				return
			}
			delay = nextReconnectDelay(delay)
			continue
		}

		// 注册
		if err := a.register(); err != nil {
			log.Printf("注册失败: %v", err)
			a.disconnect()
			if a.sleepOrStop(delay) {
				return
			}
			delay = nextReconnectDelay(delay)
		}

		log.Println("已连接到面板")
		// 连接成功后重置退避
		delay = reconnectBaseDelay

		// 启动心跳
		go a.heartbeatLoop()

		// 处理消息
		a.messageLoop()

		log.Printf("连接断开，%v 后重连...", delay)
		if a.sleepOrStop(delay) {
			return
		}
		delay = nextReconnectDelay(delay)
	}
}

// sleepOrStop 等待指定时长；期间收到停止信号则返回 true。
func (a *Agent) sleepOrStop(d time.Duration) bool {
	select {
	case <-a.stopChan:
		return true
	case <-time.After(d):
		return false
	}
}

// nextReconnectDelay 指数退避并加抖动，避免面板重启时大量 agent 同时重连。
func nextReconnectDelay(cur time.Duration) time.Duration {
	next := cur * 2
	if next > reconnectMaxDelay {
		next = reconnectMaxDelay
	}
	// ±20% 抖动
	jitter := time.Duration(rand.Int63n(int64(next)/5)) - next/10
	return next + jitter
}

func (a *Agent) connect() error {
	u, err := url.Parse(a.config.PanelURL)
	if err != nil {
		return err
	}

	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = "/api/agent/ws"

	log.Printf("正在连接: %s", u.String())

	dialer := websocket.Dialer{
		HandshakeTimeout: 10 * time.Second,
		// 心跳是高频小消息，开启压缩可显著减少上报带宽
		EnableCompression: true,
	}
	conn, _, err := dialer.Dial(u.String(), nil)
	if err != nil {
		return err
	}

	conn.SetReadLimit(agentReadLimit)
	_ = conn.SetReadDeadline(time.Now().Add(agentReadTimeout))
	conn.SetPongHandler(func(string) error {
		return conn.SetReadDeadline(time.Now().Add(agentReadTimeout))
	})
	// 面板发的 ping 由默认 ping handler 自动回 pong；这里额外刷新读超时
	conn.SetPingHandler(func(data string) error {
		_ = conn.SetReadDeadline(time.Now().Add(agentReadTimeout))
		a.writeControl(websocket.PongMessage, []byte(data))
		return nil
	})

	a.connMu.Lock()
	a.conn = conn
	a.connMu.Unlock()

	return nil
}

// writeControl 在写锁内发送控制帧。
func (a *Agent) writeControl(messageType int, data []byte) error {
	a.connMu.Lock()
	defer a.connMu.Unlock()
	if a.conn == nil {
		return nil
	}
	_ = a.conn.SetWriteDeadline(time.Now().Add(agentWriteTimeout))
	return a.conn.WriteControl(messageType, data, time.Now().Add(agentWriteTimeout))
}

func (a *Agent) disconnect() {
	a.connMu.Lock()
	defer a.connMu.Unlock()

	if a.conn != nil {
		a.conn.Close()
		a.conn = nil
	}
}

func (a *Agent) sendMessage(msg *Message) error {
	a.connMu.Lock()
	defer a.connMu.Unlock()

	if a.conn == nil {
		return fmt.Errorf("未连接")
	}

	return a.conn.WriteJSON(msg)
}

func (a *Agent) register() error {
	hostname, _ := os.Hostname()
	localIPv4, localIPv6 := getLocalIP()
	// 本轮查询失败就退回上一次成功缓存的值，别把已知公网 IP 报成空。
	if localIPv4 == "" || localIPv6 == "" {
		cachedV4, cachedV6 := cachedPublicIP()
		if localIPv4 == "" {
			localIPv4 = cachedV4
		}
		if localIPv6 == "" {
			localIPv6 = cachedV6
		}
	}

	data := map[string]interface{}{
		"token":       a.config.Token,
		"agent_id":    a.config.AgentID,
		"version":     Version,
		"hostname":    hostname,
		"local_ip_v4": localIPv4,
		"local_ip_v6": localIPv6,
		"os":          runtime.GOOS,
		"arch":        runtime.GOARCH,
	}

	rawData, _ := json.Marshal(data)
	msg := &Message{
		Type:      MsgTypeRegister,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}

	if err := a.sendMessage(msg); err != nil {
		return err
	}
	// 注册已经带过 IP，心跳不必再重复报一次。
	markPublicIPReported(localIPv4, localIPv6)
	return nil
}

func (a *Agent) heartbeatLoop() {
	// 2秒上报一次，用于实时网速显示
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-a.stopChan:
			return
		case <-ticker.C:
			if err := a.sendHeartbeat(); err != nil {
				log.Printf("发送心跳失败: %v", err)
				return
			}
		}
	}
}

func (a *Agent) sendHeartbeat() error {
	// 获取系统信息（需 nil 检查防止容器/WSL 环境 panic）
	cpuPercent, _ := cpu.Percent(0, false)
	memInfo, _ := mem.VirtualMemory()
	diskInfo, _ := disk.Usage("/")

	var cpuPct, memPct, diskPct float64
	if len(cpuPercent) > 0 {
		cpuPct = cpuPercent[0]
	}
	if memInfo != nil {
		memPct = memInfo.UsedPercent
	}
	if diskInfo != nil {
		diskPct = diskInfo.UsedPercent
	}

	// 从 netstatic 获取流量统计（持久化的增量累计）
	var totalBytesRecv, totalBytesSent uint64
	trafficData, err := netstatic.GetTotalTraffic()
	if err == nil {
		for nicName, data := range trafficData {
			if netstatic.ShouldIncludeNic(nicName) {
				totalBytesRecv += data.Rx
				totalBytesSent += data.Tx
			}
		}
	}

	// 获取实时网速（通过采样计算）
	var netInSpeed, netOutSpeed uint64
	if upSpeed, downSpeed, err := netstatic.GetCurrentSpeed(); err == nil {
		netOutSpeed = upSpeed
		netInSpeed = downSpeed
	}

	data := map[string]interface{}{
		"uptime":           int64(time.Since(a.startTime).Seconds()),
		"cpu_percent":      cpuPct,
		"mem_percent":      memPct,
		"disk_percent":     diskPct,
		"net_in":           netInSpeed,     // bytes/s (实时速率)
		"net_out":          netOutSpeed,    // bytes/s (实时速率)
		"net_in_transfer":  totalBytesRecv, // bytes (持久化的累计流量)
		"net_out_transfer": totalBytesSent, // bytes (持久化的累计流量)
		"connections":      0,
		// 版本与自身二进制指纹：面板据此确认 agent 是否真的更新到位。
		// 只报版本号不够——预发布版与正式版可能都是 v1.0.6，
		// sha256 才能证明跑的是哪一份。
		"agent_version": Version,
	}
	for k, v := range selfBinaryInfo() {
		data[k] = v
	}

	// 公网 IP 只在变化时带一次（面板 flushServerMetrics 会写回 host/host_ipv6）：
	// 平时心跳不带 IP，与原来的行为一致，不每 2 秒重复上报同一个值。
	changedV4, changedV6 := publicIPPending()
	if changedV4 != "" {
		data["local_ip"] = changedV4
	}
	if changedV6 != "" {
		data["local_ip_v6"] = changedV6
	}

	rawData, _ := json.Marshal(data)
	msg := &Message{
		Type:      MsgTypeHeartbeat,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}

	if err := a.sendMessage(msg); err != nil {
		return err
	}
	markPublicIPReported(changedV4, changedV6)
	return nil
}

func (a *Agent) messageLoop() {
	for {
		select {
		case <-a.stopChan:
			return
		default:
		}

		var msg Message
		if err := a.conn.ReadJSON(&msg); err != nil {
			log.Printf("读取消息失败: %v", err)
			return
		}
		// 收到任何消息都说明链路存活
		_ = a.conn.SetReadDeadline(time.Now().Add(agentReadTimeout))

		go a.handleMessage(&msg)
	}
}

func (a *Agent) handleMessage(msg *Message) {
	var resp *Message
	var err error

	switch msg.Type {
	case MsgTypeCommand:
		resp, err = a.handleCommand(msg)
	case MsgTypeDeployFile:
		resp, err = a.handleDeployFile(msg)
	case MsgTypeDeployDir:
		resp, err = a.handleDeployDir(msg)
	case MsgTypeRestart:
		resp, err = a.handleRestart(msg)
	case MsgTypeDeployCore:
		resp, err = a.handleDeployCore(msg)
	case MsgTypeSelfUpdate:
		// 自我更新为单向通知，不返回响应，异步执行
		go a.handleSelfUpdate(msg)
		return
	case MsgTypeCertUpdate:
		// 证书刷新为单向通知，不返回响应，异步执行
		go a.handleCertUpdate(msg)
		return
	case MsgTypeRegisterResp:
		// 注册响应
		if msg.Error != "" {
			log.Printf("注册失败: %s", msg.Error)
		} else {
			log.Printf("注册成功")
		}
		return
	case MsgTypeCommandResp:
		// 命令响应，由请求方处理
		return
	default:
		log.Printf("未知消息类型: %s", msg.Type)
		return
	}

	if err != nil {
		resp = &Message{
			Type:      MsgTypeCommandResp,
			ID:        msg.ID,
			Timestamp: time.Now().Unix(),
			Error:     err.Error(),
		}
	}

	if resp != nil {
		resp.ID = msg.ID
		if err := a.sendMessage(resp); err != nil {
			log.Printf("发送响应失败: %v", err)
		}
	}
}

// allowedCommands 远程命令白名单 — 仅允许已知安全命令
var allowedCommands = map[string]bool{
	"uname":      true,
	"hostname":   true,
	"uptime":     true,
	"ip":         true,
	"ss":         true,
	"netstat":    true,
	"ps":         true,
	"top":        true,
	"df":         true,
	"free":       true,
	"du":         true,
	"sing-box":   true,
	"journalctl": true,
	"tail":       true,
	"cat":        true,
	"ls":         true,
}

// fileReadingCommands 可以读取文件的命令，需额外校验 args 路径在安全范围内
var fileReadingCommands = map[string]bool{
	"cat":        true,
	"tail":       true,
	"ls":         true,
	"journalctl": true, // journalctl 有 -D/--directory 可指定日志目录
}

// safeReadDirs 文件读取类命令允许访问的目录
var safeReadDirs = []string{"/opt/sboard", "/var/log", "/tmp", "/etc/sing-box", "/etc/systemd/system"}

func (a *Agent) handleCommand(msg *Message) (*Message, error) {
	var data struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
		Timeout int      `json:"timeout"`
		WorkDir string   `json:"work_dir"`
	}
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		return nil, err
	}

	// 白名单校验：仅允许已知安全命令
	if !allowedCommands[data.Command] {
		errData, _ := json.Marshal(map[string]interface{}{
			"exit_code": 1,
			"stdout":    "",
			"stderr":    fmt.Sprintf("command not allowed: %s", data.Command),
			"duration":  0,
		})
		return &Message{
			Type:      MsgTypeCommandResp,
			Timestamp: time.Now().Unix(),
			Data:      errData,
		}, nil
	}

	// 文件读取类命令的 args 路径校验
	if fileReadingCommands[data.Command] {
		for _, arg := range data.Args {
			// 跳过不以 / 或 - 开头的参数（非路径）
			if !strings.HasPrefix(arg, "/") && !strings.HasPrefix(arg, "-") {
				continue
			}
			// 跳过纯 flag（如 -n, --help）
			if strings.HasPrefix(arg, "-") {
				continue
			}
			// 检查路径是否在安全目录范围内
			safe, err := safeResolvePath(arg, safeReadDirs)
			if err != nil || safe == "" {
				errData, _ := json.Marshal(map[string]interface{}{
					"exit_code": 1,
					"stdout":    "",
					"stderr":    fmt.Sprintf("路径不在允许范围内: %s", arg),
					"duration":  0,
				})
				return &Message{
					Type:      MsgTypeCommandResp,
					Timestamp: time.Now().Unix(),
					Data:      errData,
				}, nil
			}
		}
	}

	timeout := time.Duration(data.Timeout) * time.Second
	if timeout <= 0 {
		timeout = 60 * time.Second
	}

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(ctx, data.Command, data.Args...)
	if data.WorkDir != "" {
		cmd.Dir = data.WorkDir
	}

	// 分别捕获 stdout 和 stderr
	var stdoutBuf, stderrBuf bytes.Buffer
	cmd.Stdout = &stdoutBuf
	cmd.Stderr = &stderrBuf

	err := cmd.Run()
	duration := time.Since(start).Milliseconds()

	exitCode := 0
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok {
			exitCode = exitErr.ExitCode()
		} else {
			// 超时或其他错误
			exitCode = -1
		}
	}

	respData := map[string]interface{}{
		"exit_code": exitCode,
		"stdout":    stdoutBuf.String(),
		"stderr":    stderrBuf.String(),
		"duration":  duration,
	}

	rawData, _ := json.Marshal(respData)
	return &Message{
		Type:      MsgTypeCommandResp,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}, nil
}

func (a *Agent) handleDeployFile(msg *Message) (*Message, error) {
	var data struct {
		Path       string `json:"path"`
		Content    string `json:"content"`
		Mode       int    `json:"mode"`
		RestartSvc string `json:"restart_svc"`
	}
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		return nil, err
	}

	// 路径穿越防护：解析为绝对路径并限定在允许的目录内
	allowedDirs := []string{
		a.config.ConfigDir,
		a.config.CorePath,
		filepath.Dir(a.config.CorePath),
		"/opt/sboard", // 默认安装根路径
	}
	safePath, err := safeResolvePath(data.Path, allowedDirs)
	if err != nil {
		return nil, fmt.Errorf("路径不安全: %v", err)
	}

	// 解码内容
	content, err := base64.StdEncoding.DecodeString(data.Content)
	if err != nil {
		return nil, fmt.Errorf("解码内容失败: %v", err)
	}

	// 确保目录存在
	dir := filepath.Dir(safePath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("创建目录失败: %v", err)
	}

	// 写入文件
	mode := os.FileMode(0644)
	if data.Mode > 0 {
		mode = os.FileMode(data.Mode)
	}
	if err := os.WriteFile(safePath, content, mode); err != nil {
		return nil, fmt.Errorf("写入文件失败: %v", err)
	}

	log.Printf("已部署文件: %s", safePath)

	// 重启服务
	if data.RestartSvc != "" {
		serviceManager.RestartService(data.RestartSvc)
	}

	respData := map[string]interface{}{
		"success": true,
		"path":    safePath,
	}
	rawData, _ := json.Marshal(respData)
	return &Message{
		Type:      MsgTypeCommandResp,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}, nil
}

// safeResolvePath 将路径解析为绝对路径，并校验其在允许的目录范围内
func safeResolvePath(target string, allowedDirs []string) (string, error) {
	if target == "" {
		return "", fmt.Errorf("路径为空")
	}

	abs, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("无法解析路径: %v", err)
	}

	// 解析符号链接后再次确保是绝对路径
	resolved, err := filepath.EvalSymlinks(abs)
	if err != nil {
		// 目标可能尚不存在，使用 Abs 的结果
		resolved = abs
	}

	// 确保 resolved 仍为绝对路径
	if !filepath.IsAbs(resolved) {
		return "", fmt.Errorf("解析后不是绝对路径: %s", resolved)
	}

	// 检查是否在允许的目录范围内
	for _, base := range allowedDirs {
		if base == "" {
			continue
		}
		baseAbs, err := filepath.Abs(base)
		if err != nil {
			continue
		}
		// 确保 resolved 以 baseAbs 开头（用分隔符防止 /opt/sboard2 匹配 /opt/sboard）
		if strings.HasPrefix(resolved, baseAbs+string(filepath.Separator)) || resolved == baseAbs {
			return resolved, nil
		}
	}

	return "", fmt.Errorf("路径 %s 不在允许的目录范围内", resolved)
}

func (a *Agent) handleDeployDir(msg *Message) (*Message, error) {
	var data struct {
		Path  string            `json:"path"`
		Files map[string]string `json:"files"`
		Modes map[string]int    `json:"modes"`
		Clean bool              `json:"clean"`
	}
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		return nil, err
	}

	// 路径穿越防护
	allowedDirs := []string{
		a.config.ConfigDir,
		a.config.CorePath,
		filepath.Dir(a.config.CorePath),
		"/opt/sboard",
	}
	safePath, err := safeResolvePath(data.Path, allowedDirs)
	if err != nil {
		return nil, fmt.Errorf("路径不安全: %v", err)
	}

	// 清空目录
	if data.Clean {
		os.RemoveAll(safePath)
	}

	// 创建目录
	if err := os.MkdirAll(safePath, 0755); err != nil {
		return nil, fmt.Errorf("创建目录失败: %v", err)
	}

	// 写入文件
	for filename, contentB64 := range data.Files {
		content, err := base64.StdEncoding.DecodeString(contentB64)
		if err != nil {
			continue
		}

		filePath := filepath.Join(safePath, filename)

		// 确保子目录存在
		if err := os.MkdirAll(filepath.Dir(filePath), 0755); err != nil {
			continue
		}

		mode := os.FileMode(0644)
		if m, ok := data.Modes[filename]; ok {
			mode = os.FileMode(m)
		}

		os.WriteFile(filePath, content, mode)
	}

	log.Printf("已部署目录: %s (%d 个文件)", safePath, len(data.Files))

	respData := map[string]interface{}{
		"success": true,
		"path":    safePath,
		"count":   len(data.Files),
	}
	rawData, _ := json.Marshal(respData)
	return &Message{
		Type:      MsgTypeCommandResp,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}, nil
}

func (a *Agent) handleRestart(msg *Message) (*Message, error) {
	var data struct {
		Service string `json:"service"`
	}
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		return nil, err
	}

	serviceName := data.Service
	if serviceName == "" {
		serviceName = "sing-box"
	}

	// 使用平台特定的服务管理器
	if err := serviceManager.RestartService(serviceName); err != nil {
		return nil, fmt.Errorf("重启失败: %v", err)
	}

	log.Printf("服务已重启: %s", serviceName)

	respData := map[string]interface{}{
		"success": true,
		"service": serviceName,
	}
	rawData, _ := json.Marshal(respData)
	return &Message{
		Type:      MsgTypeCommandResp,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}, nil
}

// getLocalIP 并发获取本机公网 IPv4 和 IPv6
func getLocalIP() (ipv4, ipv6 string) {
	var wg sync.WaitGroup
	wg.Add(2)

	go func() {
		defer wg.Done()
		ipv4 = getPublicIPFromAPI()
		if ipv4 != "" {
			log.Printf("[IP] 成功获取公网 IPv4: %s", ipv4)
		} else {
			log.Printf("[IP] 无法获取公网 IPv4")
		}
	}()

	go func() {
		defer wg.Done()
		ipv6 = getPublicIPv6FromAPI()
		if ipv6 != "" {
			log.Printf("[IP] 成功获取公网 IPv6: %s", ipv6)
		} else {
			log.Printf("[IP] 无法获取公网 IPv6")
		}
	}()

	wg.Wait()
	storePublicIP(ipv4, ipv6)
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

// getPublicIPFromAPI 通过外部 API 获取公网 IPv4
func getPublicIPFromAPI() string {
	apis := []string{
		"https://ip125.com/api/myip", // 国内，JSON，~0.2s
	}

	ipv4Regex := regexp.MustCompile(`(?m)(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)\.(25[0-5]|2[0-4][0-9]|[01]?[0-9][0-9]?)`)

	for attempt := 1; attempt <= publicIPAttempts; attempt++ {
		for _, apiURL := range apis {
			log.Printf("[IP] 尝试 API: %s（第 %d/%d 次）", apiURL, attempt, publicIPAttempts)

			resp, err := directClient.Get(apiURL)
			if err != nil {
				log.Printf("[IP] API %s 失败: %v", apiURL, err)
				continue
			}

			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				log.Printf("[IP] 读取响应失败: %v", err)
				continue
			}

			// 使用正则从响应中提取第一个合法的 IPv4
			match := ipv4Regex.FindString(string(body))
			if match == "" {
				log.Printf("[IP] 响应中未找到 IPv4 地址: %s", string(body))
				continue
			}
			ip := match

			// 验证 IP 格式
			parsedIP := net.ParseIP(ip)
			if parsedIP == nil {
				log.Printf("[IP] 无效 IP 格式: %s", ip)
				continue
			}

			// 只接受 IPv4
			if parsedIP.To4() == nil {
				log.Printf("[IP] 返回的是 IPv6: %s，跳过（只需要 IPv4）", ip)
				continue
			}

			// 检查是否为内网 IP
			if isPrivateIP(ip) {
				log.Printf("[IP] 返回的是内网 IPv4: %s，跳过", ip)
				continue
			}

			// 找到有效的 IPv4 公网 IP
			log.Printf("[IP] API %s 返回 IPv4 公网 IP: %s", apiURL, ip)
			return ip
		}
		if attempt < publicIPAttempts {
			wait := time.Duration(attempt) * time.Second
			log.Printf("[IP] 第 %d/%d 次获取 IPv4 公网 IP 失败，%v 后重试", attempt, publicIPAttempts, wait)
			time.Sleep(wait)
		}
	}

	// 所有 API 都失败了
	log.Printf("[IP] 已尝试 %d 次，仍无法获取 IPv4 公网 IP", publicIPAttempts)
	return ""
}

// getPublicIPv6FromAPI 通过外部 API 获取公网 IPv6
func getPublicIPv6FromAPI() string {
	apis := []string{
		"https://api6.ipify.org", // 纯 IPv6，~0.5s
	}

	ipv6Regex := regexp.MustCompile(`(?i)(?:[0-9a-f]{1,4}:){7}[0-9a-f]{1,4}|(?:[0-9a-f]{1,4}:){1,7}:|(?:[0-9a-f]{1,4}:){1,6}:[0-9a-f]{1,4}|(?:[0-9a-f]{1,4}:){1,5}(?::[0-9a-f]{1,4}){1,2}|(?:[0-9a-f]{1,4}:){1,4}(?::[0-9a-f]{1,4}){1,3}|(?:[0-9a-f]{1,4}:){1,3}(?::[0-9a-f]{1,4}){1,4}|(?:[0-9a-f]{1,4}:){1,2}(?::[0-9a-f]{1,4}){1,5}|[0-9a-f]{1,4}:(?:(?::[0-9a-f]{1,4}){1,6})|:(?:(?::[0-9a-f]{1,4}){1,7}|:)`)

	for attempt := 1; attempt <= publicIPAttempts; attempt++ {
		for _, apiURL := range apis {
			log.Printf("[IP] 尝试 IPv6 API: %s（第 %d/%d 次）", apiURL, attempt, publicIPAttempts)

			resp, err := directClient.Get(apiURL)
			if err != nil {
				log.Printf("[IP] IPv6 API %s 失败: %v", apiURL, err)
				continue
			}

			body, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				log.Printf("[IP] 读取响应失败: %v", err)
				continue
			}

			// 使用正则提取 IPv6
			match := ipv6Regex.FindString(string(body))
			if match == "" {
				log.Printf("[IP] 响应中未找到 IPv6 地址: %s", string(body))
				continue
			}
			ip := match

			// 验证 IP 格式
			parsedIP := net.ParseIP(ip)
			if parsedIP == nil {
				log.Printf("[IP] 无效 IP 格式: %s", ip)
				continue
			}

			// 只接受 IPv6（To4() 为 nil 说明不是 IPv4）
			if parsedIP.To4() != nil {
				log.Printf("[IP] 返回的是 IPv4: %s，跳过（只需要 IPv6）", ip)
				continue
			}

			// 检查是否为内网 IPv6（ULA 或 Link-local）
			if isPrivateIPv6(ip) {
				log.Printf("[IP] 返回的是内网 IPv6: %s，跳过", ip)
				continue
			}

			// 找到有效的 IPv6 公网 IP
			log.Printf("[IP] IPv6 API %s 返回公网 IPv6: %s", apiURL, ip)
			return ip
		}
		if attempt < publicIPAttempts {
			wait := time.Duration(attempt) * time.Second
			log.Printf("[IP] 第 %d/%d 次获取 IPv6 公网 IP 失败，%v 后重试", attempt, publicIPAttempts, wait)
			time.Sleep(wait)
		}
	}

	// 所有 API 都失败了
	log.Printf("[IP] 已尝试 %d 次，仍无法获取 IPv6 公网 IP", publicIPAttempts)
	return ""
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

// handleDeployCore 处理核心部署指令
func (a *Agent) handleDeployCore(msg *Message) (*Message, error) {
	var data struct {
		CoreType   string `json:"core_type"`   // sing-box
		TargetPath string `json:"target_path"` // 目标安装路径
		Config     string `json:"config"`      // 配置文件内容
		CertPEM    string `json:"cert_pem,omitempty"`
		KeyPEM     string `json:"key_pem,omitempty"`
	}
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		return nil, fmt.Errorf("解析部署参数失败: %v", err)
	}

	// 如果未指定目标路径，使用平台默认路径
	targetPath := data.TargetPath
	if targetPath == "" {
		targetPath = serviceManager.GetDefaultInstallPath(data.CoreType)
	}

	// 路径穿越防护
	allowedDirs := []string{a.config.ConfigDir, a.config.CorePath, filepath.Dir(a.config.CorePath), "/opt/sboard"}
	var safePath string
	safePath, err1 := safeResolvePath(targetPath, allowedDirs)
	if err1 != nil {
		return nil, fmt.Errorf("目标路径不安全: %v", err1)
	}

	log.Printf("开始部署核心: %s -> %s (平台: %s/%s)", data.CoreType, safePath, runtime.GOOS, runtime.GOARCH)

	// 1. 确定嵌入资源路径和文件名
	var embedPath string
	serviceName := data.CoreType
	binaryName := serviceManager.GetBinaryName(data.CoreType)
	configFileName := serviceManager.GetConfigFileName(data.CoreType)

	switch data.CoreType {
	case "sing-box":
		embedPath = "embed/configs/sing-box"
	default:
		return nil, fmt.Errorf("不支持的核心类型: %s", data.CoreType)
	}

	// 2. 创建目标目录
	if err := os.MkdirAll(safePath, 0755); err != nil {
		return nil, fmt.Errorf("创建目标目录失败: %v", err)
	}

	// 3. 检查二进制文件是否存在（已有或需要从嵌入资源复制）
	binaryPath := filepath.Join(safePath, binaryName)
	binaryExists := false
	if _, err := os.Stat(binaryPath); err == nil {
		binaryExists = true
		log.Printf("  发现现有二进制: %s", binaryPath)
	}

	// 4. 从嵌入资源复制文件到目标目录（证书等辅助文件）
	embeddedBinaryFound := false
	err := fs.WalkDir(embeddedConfigs, embedPath, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		// 计算相对路径
		relPath, _ := filepath.Rel(embedPath, path)

		// 根据文件名决定操作
		switch relPath {
		case ".":
			return nil
		case configFileName, "config.json", "config.yaml":
			// 跳过配置文件（后面会用传入的配置覆盖）
			return nil
		case "deploy.sh":
			// 跳过 deploy.sh（不再需要）
			return nil
		case certFileName, keyFileName:
			// 证书由面板下发，不使用内嵌的（agent 不再内嵌证书资源）
			return nil
		}

		// 跳过 .service 文件（Linux 特有，由 ServiceManager 处理）
		if strings.HasSuffix(relPath, ".service") {
			return nil
		}

		// 处理二进制文件名（嵌入的是对应平台的，需要重命名）
		var targetFileName string
		isBinary := false
		switch relPath {
		case "sing-box", "sing-box.exe":
			targetFileName = binaryName
			isBinary = true
			embeddedBinaryFound = true
		default:
			targetFileName = relPath
		}

		targetFile := filepath.Join(safePath, targetFileName)

		if d.IsDir() {
			return os.MkdirAll(targetFile, 0755)
		}

		// 读取嵌入文件
		content, err := embeddedConfigs.ReadFile(path)
		if err != nil {
			return fmt.Errorf("读取嵌入文件失败 %s: %v", path, err)
		}

		// 确定文件权限
		mode := os.FileMode(0644)
		// 二进制文件需要可执行权限 (Windows 会忽略)
		if isBinary {
			mode = 0755
		}

		// 写入目标文件，二进制用临时文件+rename原子替换，避免text file busy
		if isBinary {
			tmpFile := targetFile + ".new"
			if err := os.WriteFile(tmpFile, content, mode); err != nil {
				return fmt.Errorf("写入临时文件失败 %s: %v", tmpFile, err)
			}
			if err := os.Rename(tmpFile, targetFile); err != nil {
				return fmt.Errorf("原子替换文件失败 %s: %v", targetFile, err)
			}
		} else {
			if err := os.WriteFile(targetFile, content, mode); err != nil {
				return fmt.Errorf("写入文件失败 %s: %v", targetFile, err)
			}
		}
		log.Printf("  复制文件: %s -> %s", relPath, targetFileName)
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("复制核心文件失败: %v", err)
	}

	// 6. 检查二进制是否就绪
	if !binaryExists && !embeddedBinaryFound {
		return nil, fmt.Errorf("未找到 %s 二进制文件，请确保 Agent 编译时已嵌入对应平台的核心", data.CoreType)
	}

	// 证书：面板是唯一来源，优先使用指令下发的证书文件。
	if data.CertPEM != "" && data.KeyPEM != "" {
		if _, _, err := installCertificate(safePath, data.CertPEM, data.KeyPEM); err != nil {
			return nil, fmt.Errorf("安装证书失败: %v", err)
		}
		log.Printf("  已安装证书: %s", filepath.Join(safePath, certFileName))
	}

	// 7. 写入配置：校验通过才替换，且内容与磁盘一致时不触发重启。
	//
	// 部署是唯一路径，面板的自动广播也走这里（每 3 秒防抖后触发），
	// 所以绝不能无条件重启——那会掐断该节点上所有用户的连接。
	corePath := resolveCoreBinary(a.config.CorePath, safePath, data.CoreType)
	configPath := filepath.Join(safePath, configFileName)
	configChanged := false
	if data.Config != "" {
		installed, err := installValidatedConfig(configPath, []byte(data.Config), func(stagedPath string) error {
			return validateCoreConfig(corePath, stagedPath, safePath)
		})
		if err != nil {
			return nil, fmt.Errorf("配置校验或安装失败: %v", err)
		}
		configChanged = installed.Changed()
		if configChanged {
			log.Printf("  更新配置文件: %s", configPath)
		} else {
			log.Printf("  配置无变化，跳过写入: %s", configPath)
		}
	}

	// 5. 安装并启动服务 (使用平台特定的 ServiceManager)
	log.Printf("  安装服务: %s", serviceName)
	if err := serviceManager.InstallService(serviceName, safePath, data.CoreType); err != nil {
		return nil, fmt.Errorf("安装服务失败: %v", err)
	}

	// 6. 启动或重启服务
	//
	// 服务没在运行时必须启动；在运行且配置没变化时跳过重启：
	// 证书是热加载的，配置文件一字未改时重启只会瞬断连接、没有任何收益。
	restarted := false
	if serviceManager.IsServiceRunning(serviceName) {
		if !configChanged {
			log.Printf("  配置无变化，跳过重启: %s", serviceName)
		} else {
			log.Printf("  服务 %s 正在运行，执行重启...", serviceName)
			if err := serviceManager.RestartService(serviceName); err != nil {
				log.Printf("  重启服务失败: %v", err)
			} else {
				restarted = true
				log.Printf("  服务 %s 已重启", serviceName)
			}
		}
	} else {
		log.Printf("  启动服务: %s", serviceName)
		if err := serviceManager.StartService(serviceName); err != nil {
			log.Printf("  启动服务失败: %v", err)
		} else {
			restarted = true
			log.Printf("  服务 %s 已启动", serviceName)
		}
	}

	// 7. 检查服务状态
	currentRunning := serviceManager.IsServiceRunning(serviceName)

	log.Printf("部署完成! %s: %v (配置变化: %v, 重启: %v)", serviceName, currentRunning, configChanged, restarted)

	// 构建响应
	respData := map[string]interface{}{
		"success":      true,
		"core_type":    data.CoreType,
		"target_path":  safePath,
		"service_name": serviceName,
		"running":      currentRunning,
		"platform":     runtime.GOOS + "/" + runtime.GOARCH,
		"changed":      configChanged,
		"restarted":    restarted,
	}
	rawData, _ := json.Marshal(respData)
	return &Message{
		Type:      MsgTypeCommandResp,
		Timestamp: time.Now().Unix(),
		Data:      rawData,
	}, nil
}

// 自我更新的最终兜底值：仅在面板未下发配置时使用。
// 正常情况下 repo / releaseType / proxy 全部来自面板的 self_update 指令，
// 这样仓库转移或加速域名失效时不需要重新编译 agent。
const (
	fallbackUpdateRepo  = "anti-rainer/sboard"
	fallbackUpdateProxy = "https://v6.gh-proxy.org/"
)

// handleCertUpdate 处理证书刷新指令（单向通知，不回传结果）。
//
// 面板每天推一次。agent 只在证书缺失或剩余有效期 ≤ 阈值时才写入，
// 其余情况无动作。sing-box 的 certificate_path 热加载，不需要重启服务。
func (a *Agent) handleCertUpdate(msg *Message) {
	var data CertUpdateData
	if msg == nil || msg.Data == nil {
		log.Printf("证书刷新指令缺少数据，忽略")
		return
	}
	if err := json.Unmarshal(msg.Data, &data); err != nil {
		log.Printf("解析证书刷新指令失败: %v", err)
		return
	}
	if data.CertPEM == "" || data.KeyPEM == "" {
		log.Printf("证书刷新指令内容为空，忽略")
		return
	}

	dir := data.TargetPath
	if dir == "" {
		dir = a.config.ConfigDir
	}
	allowedDirs := []string{a.config.ConfigDir, a.config.CorePath, filepath.Dir(a.config.CorePath), "/opt/sboard"}
	safeDir, err := safeResolvePath(dir, allowedDirs)
	if err != nil {
		log.Printf("证书目录不安全，忽略本次刷新: %v", err)
		return
	}

	updated, daysLeft, certPath, err := maybeRefreshCertificate(
		safeDir, data.CertPEM, data.KeyPEM, data.RenewBeforeDays, time.Now())
	if err != nil {
		log.Printf("刷新证书失败: %v", err)
		return
	}
	if !updated {
		log.Printf("证书剩余 %d 天，超过阈值 %d 天，无需更新", daysLeft, data.RenewBeforeDays)
		return
	}
	// sing-box 自动重载 certificate_path，无需重启服务
	log.Printf("证书已就绪: %s（剩余 %d 天），sing-box 将自动加载新证书，未重启服务", certPath, daysLeft)
}

// handleSelfUpdate 处理自我更新指令（单向通知，不返回响应）
func (a *Agent) handleSelfUpdate(msg *Message) {
	// 延迟 2 秒执行，等待部署核心指令完成
	time.Sleep(2 * time.Second)

	log.Printf("开始自我更新 (平台: %s/%s)", runtime.GOOS, runtime.GOARCH)

	// 顺手清理历史版本遗留的临时/备份文件。
	//
	// 老版本的自更新会留下 sboard-agent.bak（近百 MB）以及中断时残留的
	// .zip / .checksums.txt / .new。这些文件不会自动消失，在多台机器上
	// 累积成实质的磁盘占用。这里每次更新前清一遍，属于顺带的卫生动作。
	cleanupUpdateLeftovers()

	// 优先使用面板下发的参数
	var cfg SelfUpdateData
	if msg != nil && msg.Data != nil {
		if err := json.Unmarshal(msg.Data, &cfg); err != nil {
			log.Printf("解析自我更新参数失败，使用内置默认值: %v", err)
		}
	}

	repo := cfg.Repo
	if repo == "" {
		repo = fallbackUpdateRepo
		log.Printf("面板未下发仓库地址，使用内置默认值: %s", repo)
	}

	releaseType := cfg.ReleaseType
	if releaseType == "" {
		releaseType = "latest/download"
		if a.isDevDomain() {
			releaseType = "download/pre-release"
			log.Printf("开发者模式：使用预发布版本")
		}
	}

	// 加速前缀集合：面板下发的首选 + 回退列表；都没下发才用内置默认
	proxies := []string{}
	if p := strings.TrimSpace(cfg.Proxy); p != "" {
		proxies = append(proxies, p)
	}
	for _, p := range cfg.FallbackProxies {
		if p = strings.TrimSpace(p); p != "" {
			proxies = append(proxies, p)
		}
	}
	if len(proxies) == 0 && cfg.Proxy == "" && len(cfg.FallbackProxies) == 0 {
		proxies = append(proxies, fallbackUpdateProxy)
		log.Printf("面板未下发加速地址，使用内置默认值: %s", fallbackUpdateProxy)
	}

	osName := runtime.GOOS
	archName := runtime.GOARCH

	// 架构名称映射
	switch archName {
	case "amd64":
		archName = "amd64"
	case "arm64":
		archName = "arm64"
	case "386":
		archName = "386"
	case "arm":
		// Go 在 armv7 设备上报告为 "arm"，需要检查 GOARM
		archName = "armv7" // 默认使用 armv7，兼容性更好
	}

	zipFileName := fmt.Sprintf("sboard-agent_%s_%s.zip", osName, archName)

	// 校验文件从 GitHub 直取，避免下载代理同时控制制品和校验值
	releaseURL := fmt.Sprintf("https://github.com/%s/releases/%s", repo, releaseType)
	checksumsURL := releaseURL + "/checksums.txt"
	setUpdUpdateStatus("开始", nil)

	// 依次尝试各个加速前缀，最后一个候选是直连（空前缀）
	var candidates []string
	for _, p := range proxies {
		if !strings.HasSuffix(p, "/") {
			p += "/"
		}
		candidates = append(candidates, p+releaseURL+"/"+zipFileName)
	}
	candidates = append(candidates, releaseURL+"/"+zipFileName)

	log.Printf("下载候选地址 (%d 个):", len(candidates))
	for _, u := range candidates {
		log.Printf("  %s", u)
	}
	// 首个候选仅用于日志展示，实际下载在下面按列表逐个尝试
	_ = candidates[0]

	// 获取当前可执行文件路径
	execPath, err := os.Executable()
	if err != nil {
		log.Printf("获取可执行文件路径失败: %v", err)
		return
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		log.Printf("解析符号链接失败: %v", err)
		return
	}

	// 先获取发布方提供的校验文件。
	tempChecksumsPath := execPath + ".checksums.txt"
	if err := downloadFile(checksumsURL, tempChecksumsPath); err != nil {
		log.Printf("下载校验文件失败，取消更新: %v", err)
		setUpdUpdateStatus("下载校验文件", err)
		os.Remove(tempChecksumsPath)
		return
	}
	defer os.Remove(tempChecksumsPath)

	// 下载 zip 文件到临时路径。按候选列表依次尝试：
	// 首选加速地址失败就换下一个，最后直连 GitHub。
	tempZipPath := execPath + ".zip"
	var dlErr error
	downloaded := false
	for i, u := range candidates {
		if err := downloadFile(u, tempZipPath); err != nil {
			log.Printf("下载失败 [%d/%d] %s: %v", i+1, len(candidates), u, err)
			os.Remove(tempZipPath)
			dlErr = err
			continue
		}
		if fi, err := os.Stat(tempZipPath); err != nil || fi.Size() < 1024*1024 {
			log.Printf("下载文件异常（过小）[%d/%d] %s", i+1, len(candidates), u)
			os.Remove(tempZipPath)
			dlErr = fmt.Errorf("下载文件过小")
			continue
		}
		log.Printf("下载成功: %s", u)
		downloaded = true
		break
	}
	if !downloaded {
		log.Printf("所有下载地址均失败: %v", dlErr)
		setUpdUpdateStatus("下载更新包", dlErr)
		os.Remove(tempZipPath)
		return
	}
	defer os.Remove(tempZipPath) // 确保清理 zip 文件

	if err := verifyFileChecksum(tempZipPath, tempChecksumsPath, zipFileName); err != nil {
		log.Printf("更新包校验失败，取消更新: %v", err)
		setUpdUpdateStatus("SHA256校验", err)
		return
	}
	log.Printf("更新包 SHA-256 校验通过")

	// 从 zip 中提取可执行文件
	binaryName := "sboard-agent"
	if runtime.GOOS == "windows" {
		binaryName = "sboard-agent.exe"
	}

	tempPath := execPath + ".new"
	if err := extractFromZip(tempZipPath, binaryName, tempPath); err != nil {
		log.Printf("解压新版本失败: %v", err)
		setUpdUpdateStatus("解压", err)
		os.Remove(tempPath)
		return
	}

	// 设置可执行权限
	if runtime.GOOS != "windows" {
		if err := os.Chmod(tempPath, 0755); err != nil {
			log.Printf("设置权限失败: %v", err)
			os.Remove(tempPath)
			return
		}
	}

	// 直接原子替换，不留 .bak。
	//
	// 旧实现先把自身 rename 成 .bak 再放新文件，好处是能回滚，但会在
	// 安装目录留下一个近百 MB 的 .bak 可执行文件且永不清除。
	// 这里改成：tempPath 与本二进制同目录，rename 覆盖是原子操作；
	// 正在运行的进程持有旧 inode，直到重启才切换，不会写坏自己。
	// 代价是失败时无法自动回滚二进制 —— 由面板重新下发 self_update 即可。
	if err := os.Rename(tempPath, execPath); err != nil {
		log.Printf("替换新版本失败: %v", err)
		setUpdUpdateStatus("替换二进制", err)
		os.Remove(tempPath)
		return
	}

	setUpdUpdateStatus("替换二进制", nil)
	log.Printf("自我更新成功，正在重启服务...")

	// 重启必须与当前进程彻底解耦。
	//
	// 直接在进程内调 RestartService 在 systemd 下能work（systemd 是外部
	// 进程，负责 kill 再拉起），但在 OpenWrt procd 下会变成空操作：
	// 重启命令是当前进程的子进程，它去 kill 的正是自己的父进程，
	// 父进程此时又卡在 Wait 子进程退出，procd 收到 SIGTERM 后
	// 以为实例还在跑，结果什么都没重启 —— 现象就是
	// 「自我更新成功」打了日志，但 PID 不变、跑的还是已被删除的旧文件
	// （/proc/PID/exe 带 " (deleted)"）。
	//
	// 改法：用 setsid 把「延迟重启 + 兜底自杀」丢到独立会话，
	// 当前进程立刻返回，重启动作完全脱离父子关系。
	restartDetachedWithFallback()

	// 给后台脚本一点时间启动，然后主动退出，让监督进程拉起新二进制。
	// 即便脚本因故没跑起来，这里的退出也能让 procd/systemd 的
	// respawn/Restart 策略生效。
	time.Sleep(500 * time.Millisecond)
	os.Exit(0)
}

// restartDetachedWithFallback 在独立会话里重启 agent 服务。
//
// 脚本逻辑：
//  1. 先 sleep 2 秒，确保当前进程已经退出、文件句柄已释放；
//  2. 按 init 系统选择重启命令（procd/systemd/openrc/sysvinit 都覆盖）；
//  3. 如果重启命令失败，再显式 stop 后 start 一次（procd 的 restart
//     在实例状态不一致时会静默失效，stop+start 更可靠）。
func restartDetachedWithFallback() {
	script := buildAgentRestartScript()
	cmd := exec.Command("sh", "-c", script)
	cmd.SysProcAttr = detachSysProcAttr()
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	if err := cmd.Start(); err != nil {
		log.Printf("启动重启脚本失败: %v（依赖监督进程自动拉起）", err)
		return
	}
	_ = cmd.Process.Release()
}

// buildAgentRestartScript 生成与 init 系统无关的重启脚本。
//
// 不依赖 ServiceManager 的检测结果：现场可能是 BusyBox 环境，
// 检测逻辑与真实 init 系统不一致（openwrt 就走错过）。
// 这里直接按可执行文件存在性依次尝试，谁在就用谁。
func buildAgentRestartScript() string {
	return `sleep 2
SERVICE=sboard-agent
INIT=/etc/init.d/$SERVICE

# 判定顺序很重要：OpenWrt 上 /etc/init.d/<svc> 是 procd 的 rc.common 脚本，
# 而某些发行版（Gentoo/Alpine 之外的 sysvinit 系统）同样有 /etc/init.d 目录
# 却没有 procd。所以先认 procd 的存在标志，再走 systemd，最后才回落。
if [ -f /etc/openwrt_release ] && [ -x "$INIT" ]; then
  # procd：restart 在实例状态不一致时会静默失效（返回 0 但没重启），
  # 因此 restart 后必须确认进程真的在，否则补一次 start。
  "$INIT" restart >/dev/null 2>&1
  sleep 1
  if ! kill -0 "$(cat /var/run/$SERVICE.pid 2>/dev/null)" 2>/dev/null; then
    "$INIT" start >/dev/null 2>&1
  fi
  exit 0
fi

if command -v systemctl >/dev/null 2>&1 && [ -d /run/systemd/system ]; then
  systemctl restart $SERVICE >/dev/null 2>&1
  exit 0
fi

if command -v rc-service >/dev/null 2>&1; then
  rc-service $SERVICE restart >/dev/null 2>&1
  exit 0
fi

if [ -x "$INIT" ]; then
  "$INIT" restart >/dev/null 2>&1
  exit 0
fi
`
}

// cleanupUpdateLeftovers 清理自我更新遗留的临时与备份文件。
//
// 只在「即将替换二进制」这条路径上调用，避免影响正常运行。
// 用 EvalSymlinks 解析后的真实安装路径，防止符号链接安装时清错目录。
func cleanupUpdateLeftovers() {
	exe, err := os.Executable()
	if err != nil {
		return
	}
	if resolved, err := filepath.EvalSymlinks(exe); err == nil {
		exe = resolved
	}
	removeUpdateLeftoversIn(filepath.Dir(exe), filepath.Base(exe))
}

// removeUpdateLeftoversIn 在 dir 下清理属于 base 这个二进制的遗留文件。
// 抽成独立函数便于测试，避免测试写满随机目录。
func removeUpdateLeftoversIn(dir, base string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() {
			continue
		}
		// 匹配：<binary>.bak、<binary>.bak-*、<binary>.zip、
		//       <binary>.checksums.txt、<binary>.new
		if !strings.HasPrefix(name, base+".") {
			continue
		}
		suffix := strings.TrimPrefix(name, base+".")
		switch {
		case strings.HasPrefix(suffix, "bak"),
			suffix == "zip",
			suffix == "checksums.txt",
			suffix == "new":
			path := filepath.Join(dir, name)
			if err := os.Remove(path); err == nil {
				log.Printf("清理更新遗留文件: %s", name)
			}
		}
	}
}

// verifyFileChecksum verifies filePath against a standard sha256sum file.
func verifyFileChecksum(filePath, checksumsPath, fileName string) error {
	data, err := os.ReadFile(checksumsPath)
	if err != nil {
		return fmt.Errorf("读取校验文件失败: %v", err)
	}

	var expected string
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		name := strings.TrimPrefix(fields[1], "*")
		if filepath.Base(name) == filepath.Base(fileName) {
			expected = strings.ToLower(fields[0])
			break
		}
	}
	if expected == "" {
		return fmt.Errorf("checksums.txt 中未找到 %s", fileName)
	}
	if decoded, err := hex.DecodeString(expected); err != nil || len(decoded) != sha256.Size {
		return fmt.Errorf("%s 的 SHA-256 格式无效", fileName)
	}

	f, err := os.Open(filePath)
	if err != nil {
		return fmt.Errorf("打开更新包失败: %v", err)
	}
	defer f.Close()

	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return fmt.Errorf("计算更新包 SHA-256 失败: %v", err)
	}
	actual := hex.EncodeToString(hash.Sum(nil))
	if actual != expected {
		return fmt.Errorf("SHA-256 不匹配: got %s, want %s", actual, expected)
	}
	return nil
}

// extractFromZip 从 zip 文件中提取指定文件
func extractFromZip(zipPath, fileName, destPath string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("打开 zip 文件失败: %v", err)
	}
	defer r.Close()

	for _, f := range r.File {
		if f.Name == fileName || filepath.Base(f.Name) == fileName {
			rc, err := f.Open()
			if err != nil {
				return fmt.Errorf("打开 zip 内文件失败: %v", err)
			}
			defer rc.Close()

			out, err := os.Create(destPath)
			if err != nil {
				return fmt.Errorf("创建目标文件失败: %v", err)
			}
			defer out.Close()

			written, err := io.Copy(out, rc)
			if err != nil {
				return fmt.Errorf("写入文件失败: %v", err)
			}

			log.Printf("解压文件: %s (%d bytes)", fileName, written)
			return nil
		}
	}

	return fmt.Errorf("zip 中未找到文件: %s", fileName)
}

// downloadFile 下载文件
func downloadFile(url, destPath string) error {
	// 创建 HTTP 客户端，设置超时
	client := &http.Client{
		Timeout: 5 * time.Minute,
	}

	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("HTTP 请求失败: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP 状态码: %d", resp.StatusCode)
	}

	// 创建目标文件
	out, err := os.Create(destPath)
	if err != nil {
		return fmt.Errorf("创建文件失败: %v", err)
	}
	defer out.Close()

	// 写入文件
	written, err := io.Copy(out, resp.Body)
	if err != nil {
		return fmt.Errorf("写入文件失败: %v", err)
	}

	log.Printf("下载完成: %d bytes", written)
	return nil
}
