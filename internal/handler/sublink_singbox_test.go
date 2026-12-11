package handler

import (
	"encoding/json"
	"strings"
	"testing"
)

// TUN 入站的 stack 字段：留空必须完全不写入。
//
// 背景：sing-box 1.15.0 起用自研 TCP/IP 栈取代 gvisor/mixed/system，stack
// 已弃用、1.17.0 移除，1.15 上写 mixed/gvisor 会打 WARN 弃用警告。
// 实测 1.15.0-alpha.18：省略 stack 与写 "" 都不告警，但只有「省略」会让
// 1.15 走新栈；写 "" 是多余的噪声键，没有任何好处。
//
// 也不能反过来「一律删掉」：显式选了 gvisor/system 的用户要保留其选择，
// 否则老客户端行为会被悄悄改变。所以是「有值才写」。
func TestTunInboundOmitsEmptyStack(t *testing.T) {
	tpl := &SingBoxInboundConfig{
		TunEnable:     true,
		InterfaceName: "sing",
		Stack:         "",
		MTU:           9000,
		AddressIPv4:   "172.18.0.1/30",
		AutoRoute:     true,
	}

	raw, err := json.Marshal(buildSingBoxTunInbound(tpl))
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	body := string(raw)

	if strings.Contains(body, "stack") {
		t.Errorf("stack 为空时不应写入该字段，实际: %s", body)
	}
	// 其它字段必须照常存在，别把整段都漏掉
	for _, want := range []string{`"type":"tun"`, `"tag":"tun-in"`, `"mtu":9000`, `"interface_name":"sing"`} {
		if !strings.Contains(body, want) {
			t.Errorf("缺少字段 %s，实际: %s", want, body)
		}
	}
}

// 纯空白也视同空：表单里手滑敲个空格不该产出非法值。
func TestTunInboundOmitsWhitespaceStack(t *testing.T) {
	for _, v := range []string{" ", "  ", "\t", "\n", " \t "} {
		tpl := &SingBoxInboundConfig{Stack: v, MTU: 9000}
		raw, err := json.Marshal(buildSingBoxTunInbound(tpl))
		if err != nil {
			t.Fatalf("序列化失败: %v", err)
		}
		if strings.Contains(string(raw), "stack") {
			t.Errorf("stack=%q 应视为空，实际: %s", v, raw)
		}
	}
}

// 显式选值必须原样写入，供老客户端使用。
func TestTunInboundKeepsExplicitStack(t *testing.T) {
	for _, v := range []string{"gvisor", "system", "mixed"} {
		tpl := &SingBoxInboundConfig{Stack: v, MTU: 9000}
		raw, err := json.Marshal(buildSingBoxTunInbound(tpl))
		if err != nil {
			t.Fatalf("序列化失败: %v", err)
		}
		want := `"stack":"` + v + `"`
		if !strings.Contains(string(raw), want) {
			t.Errorf("stack=%q 未写入，实际: %s", v, raw)
		}
	}
}

// 首尾空白要去掉再写，避免 " gvisor" 这种带空格的值被 sing-box 判为未知栈。
func TestTunInboundTrimsStack(t *testing.T) {
	tpl := &SingBoxInboundConfig{Stack: "  gvisor  ", MTU: 9000}
	raw, err := json.Marshal(buildSingBoxTunInbound(tpl))
	if err != nil {
		t.Fatalf("序列化失败: %v", err)
	}
	if !strings.Contains(string(raw), `"stack":"gvisor"`) {
		t.Errorf("应写入去空格后的 gvisor，实际: %s", raw)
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
	raw2, _ := json.Marshal(buildSingBoxTunInbound(&SingBoxInboundConfig{AddressIPv4: "172.18.0.1/30", MTU: 9000}))
	if !strings.Contains(string(raw2), `"address":["172.18.0.1/30"]`) {
		t.Errorf("单个地址组装不对: %s", raw2)
	}
}
