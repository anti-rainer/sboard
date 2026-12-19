package handler

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/sboard-go/sboard/internal/database"
)

// 服务端 sing-box 配置的 route.rules[0] 必须是 UDP 去映射开关。
//
// 这条例规是 non-final 的 route-options：让 UDP 回包的源地址用解析后的真实
// IP，而不是被 sing-box 反向映射回原始域名。默认（1.14 起
// udp_disable_domain_unmapping=false）会映射回域名，对要求回包源地址为 IP
// 的客户端（典型如 ePDG 的 IKE 握手）会匹配不上、表现为超时。
//
// 这条同时锁两件事：
//  1. 规则在最前面，且形态正确（action=route-options ÷ network=udp）
//  2. 是 non-final，不写 outbound —— 后面的分流规则必须还在
func TestServerSingBoxConfigStartsWithUDDomainUnmappingRule(t *testing.T) {
	jsonStr, err := generateServerSingBoxConfig(nil, nil, nil)
	if err != nil {
		t.Fatalf("生成配置失败: %v", err)
	}

	var cfg struct {
		Route struct {
			Rules []map[string]interface{} `json:"rules"`
			Final string                   `json:"final"`
		} `json:"route"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &cfg); err != nil {
		t.Fatalf("配置不是合法 JSON: %v", err)
	}
	if len(cfg.Route.Rules) == 0 {
		t.Fatal("route.rules 为空，缺少 UDP 去映射规则")
	}

	first := cfg.Route.Rules[0]
	if first["action"] != "route-options" {
		t.Errorf("route.rules[0].action 应为 route-options，实际 %v", first["action"])
	}
	if first["udp_disable_domain_unmapping"] != true {
		t.Errorf("route.rules[0].udp_disable_domain_unmapping 应为 true，实际 %v",
			first["udp_disable_domain_unmapping"])
	}
	if _, has := first["outbound"]; has {
		t.Errorf("route-options 是 non-final，不应写 outbound，实际 %v", first["outbound"])
	}
	// network 应限定 udp
	nets, ok := first["network"].([]interface{})
	if !ok || len(nets) != 1 || nets[0] != "udp" {
		t.Errorf("route.rules[0].network 应为 [\"udp\"]，实际 %v", first["network"])
	}

	// route 仍是 final=direct，且该规则排在最前不影响后面
	if cfg.Route.Final != "direct" {
		t.Errorf("route.final 应为 direct，实际 %v", cfg.Route.Final)
	}
}

// 节点/用户/落地出站都配上时，去映射规则仍在第一位，后面才是分流规则。
func TestServerSingBoxConfigKeepsRoutingRulesAfterUnmapping(t *testing.T) {
	if err := database.Init(filepath.Join(t.TempDir(), "cfg-unmapping-test.db")); err != nil {
		t.Fatalf("初始化数据库失败: %v", err)
	}
	node := database.InboundNode{
		ID: 1, Tag: "test-ss", Protocol: "shadowsocks", Listen: "::", Port: 8388,
		Enabled: true, SsMethod: "2022-blake3-aes-128-gcm", SsPassword: "YWJjZGVmZ2hpamtsbW5vcA==",
	}
	user := database.ProxyUser{ID: 1, Name: "u", UUID: "11111111-2222-3333-4444-555555555555",
		Enabled: 1, UUID1: "22222222-2222-3333-4444-555555555555"}
	// 关系与落槽位出站都配上，才会产出「入站+用户→落地出站」那条分流规则
	if err := database.GetDB().Create(&node).Error; err != nil {
		t.Fatalf("建节点失败: %v", err)
	}
	if err := database.GetDB().Create(&user).Error; err != nil {
		t.Fatalf("建用户失败: %v", err)
	}
	rel := database.NodeUserRelation{NodeID: node.ID, UserID: user.ID, UUID: user.UUID}
	if err := database.GetDB().Create(&rel).Error; err != nil {
		t.Fatalf("建关系失败: %v", err)
	}
	ob := database.ServerOutbound{Slot: 1, Enabled: true, Remark: "落地1", Protocol: "shadowsocks",
		Host: "1.2.3.4", Port: 8388, Method: "2022-blake3-aes-128-gcm",
		Password: "YWJjZGVmZ2hpamtsbW5vcA=="}

	jsonStr, err := generateServerSingBoxConfig([]database.InboundNode{node},
		[]database.ProxyUser{user}, []database.ServerOutbound{ob})
	if err != nil {
		t.Fatalf("生成配置失败: %v", err)
	}
	var cfg struct {
		Route struct {
			Rules []map[string]interface{} `json:"rules"`
		} `json:"route"`
	}
	if err := json.Unmarshal([]byte(jsonStr), &cfg); err != nil {
		t.Fatalf("配置不是合法 JSON: %v", err)
	}
	if len(cfg.Route.Rules) < 2 {
		t.Fatalf("应保留原有分流规则，实际只有 %d 条: %v", len(cfg.Route.Rules), cfg.Route.Rules)
	}
	if cfg.Route.Rules[0]["action"] != "route-options" {
		t.Error("去映射规则不在第一位")
	}
	// 后面应仍有带 outbound 的分流规则
	found := false
	for _, r := range cfg.Route.Rules[1:] {
		if r["outbound"] != nil {
			found = true
		}
		if r["action"] == "route-options" {
			t.Error("第一条之后不应再出现 route-options 规则")
		}
	}
	if !found {
		t.Errorf("后续分流规则丢失: %v", cfg.Route.Rules)
	}
}
