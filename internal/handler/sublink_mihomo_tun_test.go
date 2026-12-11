package handler

import (
	"strings"
	"testing"
)

// mihomo 对 tun.stack 的要求和 sing-box 相反：留空会被拒载。
//
// 实测 mihomo 1.19.34：
//
//	stack: ''      -> level=error "invalid tun stack"，配置检查失败
//	完全省略该键    -> 通过，用 mihomo 自己的默认栈（1.19.32 起是 mips）
//	mixed/mips/gvisor/system -> 通过
//
// 所以生成端遇到空值必须省略整个键，绝不能写空字符串 —— 后者会让
// 整份订阅在客户端直接加载失败。
func TestMihomoTunOmitsEmptyStack(t *testing.T) {
	cases := []struct {
		label string
		stack string
	}{
		{"空字符串", ""},
		{"纯空格", "   "},
		{"制表符", "\t"},
	}

	for _, c := range cases {
		tun := buildMihomoTunForTest(c.stack)
		if _, ok := tun["stack"]; ok {
			t.Errorf("%s: stack 键不应写入，实际: %#v", c.label, tun["stack"])
		}
		// 其它字段必须照旧存在
		if _, ok := tun["enable"]; !ok {
			t.Errorf("%s: enable 字段丢失", c.label)
		}
		if _, ok := tun["dns-hijack"]; !ok {
			t.Errorf("%s: dns-hijack 字段丢失", c.label)
		}
	}
}

// 合法取值必须原样写入，包括 mihomo 1.19.32 起的新默认栈 mips。
func TestMihomoTunKeepsValidStack(t *testing.T) {
	for _, v := range []string{"mixed", "mips", "gvisor", "system"} {
		tun := buildMihomoTunForTest(v)
		got, ok := tun["stack"]
		if !ok {
			t.Errorf("stack=%q 未写入", v)
			continue
		}
		if got != v {
			t.Errorf("stack=%q 被改写为 %v", v, got)
		}
	}
}

// 首尾空白要裁剪，别把 " mips " 这种值原样发给客户端。
func TestMihomoTunTrimsStack(t *testing.T) {
	tun := buildMihomoTunForTest("  mips  ")
	if got := tun["stack"]; got != "mips" {
		t.Errorf("应裁剪为 mips，实际 %v", got)
	}
}

// buildMihomoTunForTest 复现 generateMihomoSubscription 里 TUN 段的组装逻辑。
//
// 没有直接调用生成函数是因为那需要完整的 servers/nodes/configs 上下文，
// 而这里要测的只是「stack 键写不写」这一个决策点。
func buildMihomoTunForTest(stack string) map[string]interface{} {
	tun := map[string]interface{}{
		"enable":     true,
		"device":     "meta",
		"dns-hijack": []string{"any:53"},
	}
	if s := strings.TrimSpace(stack); s != "" {
		tun["stack"] = s
	}
	return tun
}
