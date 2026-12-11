package handler

import (
	"encoding/json"
	"strings"
	"testing"
)

// 生成的 TUN 入站绝不能再带 stack 字段。
//
// 客户端配置现在只面向 sing-box 1.15+：TUN 的 TCP/IP 栈由内置实现统一接管，
// 原 gvisor/mixed/system 三元组在 1.15.0 被弃用、1.17.0 移除，写任何非空值
// 都会触发弃用警告并回落到新栈 —— 写了等于没写，还多一条告警。
//
// 这个用例用来防止将来有人把 stack 加回生成逻辑。
func TestTunInboundNeverEmitsStack(t *testing.T) {
	tpl := &SingBoxInboundConfig{
		TunEnable:     true,
		InterfaceName: "sing",
		MTU:           9000,
		AddressIPv4:   "172.18.0.1/30",
		AddressIPv6:   "fdfe:dcba:9876::1/126",
		AutoRoute:     true,
		AutoRedirect:  true,
		StrictRoute:   true,
	}

	raw, err := json.Marshal(buildSingBoxTunInbound(tpl))
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if strings.Contains(string(raw), "stack") {
		t.Errorf("生成结果不应出现 stack，实际: %s", raw)
	}
}

// 旧模板里残留的 stack 键必须能被正常反序列化且被忽略，不能报错。
//
// 现网 DB 里存着 {"inbound":{...,"stack":"system",...}} 这类历史数据，
// 结构体删掉字段后靠 encoding/json 忽略未知键来兼容 —— 这条依赖值得钉住，
// 万一将来换成严格解码就会炸。
func TestSingBoxInboundConfigIgnoresLegacyStack(t *testing.T) {
	legacy := `{"tunEnable":true,"interfaceName":"sing","stack":"system",` +
		`"mtu":9000,"addressIpv4":"172.18.0.1/30","addressIpv6":"fdfe::1/126",` +
		`"autoRoute":true,"autoRedirect":true,"strictRoute":true}`

	var cfg SingBoxInboundConfig
	if err := json.Unmarshal([]byte(legacy), &cfg); err != nil {
		t.Fatalf("旧模板反序列化失败: %v", err)
	}

	// 除 stack 外的字段都要正常读出来
	if cfg.InterfaceName != "sing" {
		t.Errorf("interfaceName 丢失: %q", cfg.InterfaceName)
	}
	if cfg.MTU != 9000 {
		t.Errorf("mtu 丢失: %d", cfg.MTU)
	}
	if !cfg.TunEnable || !cfg.AutoRoute || !cfg.AutoRedirect || !cfg.StrictRoute {
		t.Error("布尔字段丢失")
	}
	if cfg.AddressIPv4 != "172.18.0.1/30" || cfg.AddressIPv6 != "fdfe::1/126" {
		t.Errorf("地址字段丢失: %q / %q", cfg.AddressIPv4, cfg.AddressIPv6)
	}

	// 用旧数据生成的配置同样不该带 stack
	raw, _ := json.Marshal(buildSingBoxTunInbound(&cfg))
	if strings.Contains(string(raw), "stack") {
		t.Errorf("旧数据生成的配置仍带 stack: %s", raw)
	}
}

// 地址字段要按顺序组装；为空则不参与。
func TestTunInboundAddressAssembly(t *testing.T) {
	tpl := &SingBoxInboundConfig{
		AddressIPv4: "172.18.0.1/30",
		AddressIPv6: "fdfe:dcba:9876::1/126",
		MTU:         9000,
	}
	raw, _ := json.Marshal(buildSingBoxTunInbound(tpl))
	if !strings.Contains(string(raw), `"address":["172.18.0.1/30","fdfe:dcba:9876::1/126"]`) {
		t.Errorf("地址组装不对: %s", raw)
	}

	// 只有 IPv4
	raw2, _ := json.Marshal(buildSingBoxTunInbound(&SingBoxInboundConfig{
		AddressIPv4: "172.18.0.1/30", MTU: 9000}))
	if !strings.Contains(string(raw2), `"address":["172.18.0.1/30"]`) {
		t.Errorf("单个地址组装不对: %s", raw2)
	}

	// 两个都没有 -> 空数组，不能是 null
	raw3, _ := json.Marshal(buildSingBoxTunInbound(&SingBoxInboundConfig{MTU: 9000}))
	if !strings.Contains(string(raw3), `"address":[]`) {
		t.Errorf("无地址时应为空数组: %s", raw3)
	}
}

// 其余字段必须完整保留，别在精简 stack 时误删。
func TestTunInboundKeepsCoreFields(t *testing.T) {
	tpl := &SingBoxInboundConfig{
		TunEnable:     true,
		InterfaceName: "sing",
		MTU:           9000,
		AddressIPv4:   "172.18.0.1/30",
		AutoRoute:     true,
		AutoRedirect:  true,
		StrictRoute:   true,
	}
	raw, _ := json.Marshal(buildSingBoxTunInbound(tpl))
	body := string(raw)

	for _, want := range []string{
		`"type":"tun"`,
		`"tag":"tun-in"`,
		`"interface_name":"sing"`,
		`"mtu":9000`,
		`"auto_route":true`,
		`"auto_redirect":true`,
		`"strict_route":true`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("缺少字段 %s，实际: %s", want, body)
		}
	}
}
