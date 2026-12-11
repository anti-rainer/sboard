package database

import (
	"encoding/json"
	"testing"
)

// 默认模板不能把 TUN 栈钉死。
//
// mihomo 与 sing-box 的默认栈都在演进（mihomo 1.19.32 起为 mips，
// sing-box 1.15 起换成自研栈），模板写死具体值会让所有用户停在旧栈上。
// 两边都保持「不写该键」，由客户端自己决定用哪个栈。
func TestDefaultTemplatesDoNotPinTunStack(t *testing.T) {
	cases := []struct {
		name string
		raw  string
	}{
		{"mihomo", defaultMihomoConfig},
		{"singbox", defaultSingBoxConfig},
	}

	for _, c := range cases {
		var tpls []map[string]interface{}
		if err := json.Unmarshal([]byte(c.raw), &tpls); err != nil {
			t.Fatalf("%s 默认模板不是合法 JSON: %v", c.name, err)
		}
		if len(tpls) == 0 {
			t.Fatalf("%s 默认模板为空", c.name)
		}

		cfg, _ := tpls[0]["config"].(map[string]interface{})
		if cfg == nil {
			t.Fatalf("%s 缺少 config", c.name)
		}

		// 两边的容器名不同：mihomo 用 tun，sing-box 用 inbound
		containerKey := "tun"
		if c.name == "singbox" {
			containerKey = "inbound"
		}
		box, ok := cfg[containerKey].(map[string]interface{})
		if !ok {
			t.Fatalf("%s 缺少 config.%s", c.name, containerKey)
		}

		if v, exists := box["stack"]; exists {
			t.Errorf("%s 默认模板不应写死 stack，实际为 %v —— mihomo 留空会用自身默认栈"+
				"（1.19.32 起 mips），sing-box 留空会用内置新栈", c.name, v)
		}
	}
}

// mihomo 默认模板的关键 TUN 字段不能因为删 stack 而丢。
func TestDefaultMihomoTunKeepsFields(t *testing.T) {
	var tpls []map[string]interface{}
	if err := json.Unmarshal([]byte(defaultMihomoConfig), &tpls); err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	tun, _ := tpls[0]["config"].(map[string]interface{})["tun"].(map[string]interface{})
	if tun == nil {
		t.Fatal("缺少 tun 段")
	}

	for _, k := range []string{"enable", "device", "dnsHijack", "autoRoute",
		"autoRedirect", "autoDetectInterface", "strictRoute"} {
		if _, ok := tun[k]; !ok {
			t.Errorf("tun 缺少字段 %s", k)
		}
	}
	if tun["enable"] != true {
		t.Errorf("tun.enable 应为 true，实际 %v", tun["enable"])
	}
}
