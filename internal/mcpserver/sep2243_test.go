package mcpserver

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// jsonNumber 造一个 json.Number（UseNumber 解码后的数字形态）。
func jsonNumber(s string) json.Number { return json.Number(s) }

func hdrs(list [][2]string) []headerKV {
	out := make([]headerKV, 0, len(list))
	for _, kv := range list {
		out = append(out, headerKV{name: kv[0], value: kv[1]})
	}
	return out
}

func TestSEP2243VersionGate(t *testing.T) {
	req := map[string]any{"method": "ping"}
	// 缺头时按旧版本客户端处理
	if err := validateSEP2243(nil, "2025-11-25", req, nil); err != nil {
		t.Errorf("旧版本不该强校验: %v", err)
	}
	// 未声明版本：同样放行
	if err := validateSEP2243(nil, "", req, nil); err != nil {
		t.Errorf("未声明版本不该强校验: %v", err)
	}
	// 新版本：缺 Mcp-Method 头 → 错误
	if err := validateSEP2243(nil, "2026-07-28", req, nil); err == nil {
		t.Error("2026-07-28 缺 Mcp-Method 必须报错")
	}
}

func TestSEP2243MethodHeaderRequiredAndConsistent(t *testing.T) {
	req := map[string]any{"method": "tools/list"}
	ok := hdrs([][2]string{{"mcp-method", "tools/list"}})
	if err := validateSEP2243(ok, "2026-07-28", req, nil); err != nil {
		t.Errorf("一致的头应放行: %v", err)
	}
	bad := hdrs([][2]string{{"mcp-method", "tools/call"}})
	err := validateSEP2243(bad, "2026-07-28", req, nil)
	if err == nil || !strings.Contains(err.Error(), "不一致") {
		t.Errorf("不一致必须报「不一致」，得到 %v", err)
	}
}

func TestSEP2243NameSourceByMethod(t *testing.T) {
	req := map[string]any{"method": "tools/call", "params": map[string]any{"name": "search"}}
	h := hdrs([][2]string{{"mcp-method", "tools/call"}, {"mcp-name", "search"}})
	if err := validateSEP2243(h, "2026-07-28", req, nil); err != nil {
		t.Errorf("tools/call 应放行: %v", err)
	}

	// resources/read 从 params.uri 取 Mcp-Name
	req2 := map[string]any{"method": "resources/read", "params": map[string]any{"uri": "file:///x"}}
	h2 := hdrs([][2]string{{"mcp-method", "resources/read"}, {"mcp-name", "file:///x"}})
	if err := validateSEP2243(h2, "2026-07-28", req2, nil); err != nil {
		t.Errorf("resources/read 应放行: %v", err)
	}

	// 缺 Mcp-Name → 错
	h3 := hdrs([][2]string{{"mcp-method", "tools/call"}})
	req3 := map[string]any{"method": "tools/call", "params": map[string]any{"name": "search"}}
	err := validateSEP2243(h3, "2026-07-28", req3, nil)
	if err == nil || !strings.Contains(err.Error(), "缺少必需的 Mcp-Name") {
		t.Errorf("缺 Mcp-Name 必须报错，得到 %v", err)
	}
}

func TestBase64SentinelRoundTrip(t *testing.T) {
	// 非 ASCII 值必须以哨兵包装传输
	raw := "=?base64?" + base64.StdEncoding.EncodeToString([]byte("中文值")) + "?="
	got, ok := decodeHeaderValue(raw)
	if !ok || got != "中文值" {
		t.Errorf("哨兵解码失败: %q ok=%v", got, ok)
	}
	// 非哨兵裸值原样通过
	if got, ok := decodeHeaderValue("plain"); !ok || got != "plain" {
		t.Errorf("裸值应原样返回: %q ok=%v", got, ok)
	}
	// 哨兵内非法 base64 → 失败
	if _, ok := decodeHeaderValue("=?base64?!!!?="); ok {
		t.Error("非法 base64 必须失败")
	}
	// 缺后缀 → 失败
	if _, ok := decodeHeaderValue("=?base64?YWJj"); ok {
		t.Error("缺哨兵后缀必须失败")
	}
}

// 回归：字节数非 3 的倍数时按分组移位的
// 合法的 SEP-2243 客户端被误拒。各长度都必须无损往返。
func TestBase64DecodeHandlesAllPayloadLengths(t *testing.T) {
	for _, raw := range []string{"x", "ab", "abc", "abcd", "abcde", "abcdef", "中文值", "a中c值X"} {
		enc := "=?base64?" + base64.StdEncoding.EncodeToString([]byte(raw)) + "?="
		got, ok := decodeHeaderValue(enc)
		if !ok || got != raw {
			t.Errorf("哨兵往返失败: %q -> %q ok=%v", raw, got, ok)
		}
		// 无 padding 形式等价
		stripped := strings.TrimRight(base64.StdEncoding.EncodeToString([]byte(raw)), "=")
		got, ok = base64Decode(stripped)
		if !ok || got != raw {
			t.Errorf("无 padding 往返失败: %q -> %q ok=%v", raw, got, ok)
		}
	}
}

func TestSEP2243McpParamAnnotationValidation(t *testing.T) {
	schema := map[string]any{
		"properties": map[string]any{
			"query":    map[string]any{"type": "string"},
			"endpoint": map[string]any{"type": "string", "x-mcp-header": "X-Target"},
		},
	}
	req := map[string]any{
		"method": "tools/call",
		"params": map[string]any{
			"name":      "t",
			"arguments": map[string]any{"query": "q1", "endpoint": "api.example.com"},
		},
	}
	ok := hdrs([][2]string{
		{"mcp-method", "tools/call"},
		{"mcp-name", "t"},
		{"mcp-param-x-target", "api.example.com"},
	})
	if err := validateSEP2243(ok, "2026-07-28", req, schema); err != nil {
		t.Errorf("注解校验应放行: %v", err)
	}

	// 头缺注解属性 → 错
	miss := hdrs([][2]string{{"mcp-method", "tools/call"}, {"mcp-name", "t"}})
	err := validateSEP2243(miss, "2026-07-28", req, schema)
	if err == nil || !strings.Contains(err.Error(), "缺少对应的 Mcp-Param-X-Target") {
		t.Errorf("缺 Mcp-Param 必须报错，得到 %v", err)
	}

	// 头有但 body 属性缺 → 错
	req2 := map[string]any{
		"method": "tools/call",
		"params": map[string]any{"name": "t", "arguments": map[string]any{"query": "q1"}},
	}
	err = validateSEP2243(ok, "2026-07-28", req2, schema)
	if err == nil || !strings.Contains(err.Error(), "却带了 Mcp-Param-X-Target") {
		t.Errorf("多余 Mcp-Param 必须报错，得到 %v", err)
	}

	// 值不一致 → 错
	req3 := map[string]any{
		"method": "tools/call",
		"params": map[string]any{
			"name":      "t",
			"arguments": map[string]any{"query": "q1", "endpoint": "other.example.com"},
		},
	}
	err = validateSEP2243(ok, "2026-07-28", req3, schema)
	if err == nil || !strings.Contains(err.Error(), "与请求体取值") {
		t.Errorf("值不一致必须报错，得到 %v", err)
	}
}

func TestSEP2243ParamAnnotationsSkipNonPrimitiveOrNested(t *testing.T) {
	schema := map[string]any{
		"properties": map[string]any{
			"obj":    map[string]any{"type": "object", "x-mcp-header": "X-Obj"},
			"nested": map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"x-mcp-header": "X-N"}}},
		},
	}
	if got := paramHeaderAnnotations(schema); len(got) != 0 {
		t.Errorf("非 primitive/嵌套属性不该产生注解，得到 %v", got)
	}
}

// bodyValueOf 对齐 serde 的 as_str().or(as_bool()).or(as_u64())：
// 只有非负整数才算数值。
func TestBodyValueOfMatchesSerde(t *testing.T) {
	cases := []struct {
		in   any
		want string
		ok   bool
	}{
		{"s", "s", true},
		{true, "true", true},
		{false, "false", true},
		{jsonNumber("42"), "42", true},
		{jsonNumber("-1"), "", false},
		{jsonNumber("1.5"), "", false},
		{nil, "", false},
	}
	for _, c := range cases {
		got, ok := bodyValueOf(c.in)
		if got != c.want || ok != c.ok {
			t.Errorf("bodyValueOf(%v) = (%q,%v)，期望 (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}
