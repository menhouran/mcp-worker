package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// 测试替身

type stubDoer struct {
	fn func(*http.Request) (*http.Response, error)
}

func (d stubDoer) Do(r *http.Request) (*http.Response, error) { return d.fn(r) }

func jsonResp(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func envMap(m map[string]string) EnvGetter {
	return func(name string) string { return m[name] }
}

// newTestHandler 建一个带固定环境与 stub 上游的 handler。
// 所有 POST 都需要 owner 凭据，这里默认注入；
// 测 401 的用例用 doJSON 显式传 Authorization 覆盖。
func newTestHandler(env map[string]string, doer Doer) http.Handler {
	merged := map[string]string{"MY_OWN_KEY": ownerKey}
	for k, v := range env {
		merged[k] = v
	}
	return Handler(NewState(), envMap(merged), doer)
}

// doJSON 发一次请求并解析响应体（UseNumber）。
func doJSON(t *testing.T, h http.Handler, method, path, body string, headers map[string]string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	authSet := false
	for k := range headers {
		if strings.EqualFold(k, "Authorization") {
			authSet = true
		}
	}
	if !authSet && method == http.MethodPost {
		req.Header.Set("Authorization", "Bearer "+ownerKey)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Body.Len() == 0 {
		return rec, nil
	}
	v, err := unmarshalAny(rec.Body.String())
	if err != nil {
		t.Fatalf("响应不是合法 JSON: %q (%v)", rec.Body.String(), err)
	}
	m, _ := v.(map[string]any)
	return rec, m
}

func rpcErrorOf(t *testing.T, m map[string]any) (int64, string) {
	t.Helper()
	e, ok := m["error"].(map[string]any)
	if !ok {
		t.Fatalf("响应缺 error: %v", m)
	}
	code, _ := numberField(e, "code")
	msg, _ := e["message"].(string)
	return code, msg
}

// 路由

// 收缩后只有 /mcp 一个端点：其余路径一律 404（含原 /、/health、/sse）。
func TestOnlyMCPEndpoint(t *testing.T) {
	h := newTestHandler(nil, nil)
	for _, p := range []string{"/", "/health", "/sse", "/dashboard", "/v1/chat/completions"} {
		rec, m := doJSON(t, h, http.MethodGet, p, "", nil)
		if rec.Code != 404 || m["error"] != "未找到" {
			t.Errorf("%s = %d %v，期望 404", p, rec.Code, m)
		}
	}
}

func TestCORSPreflight(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/mcp", nil))
	if rec.Code != 204 {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rec.Header().Get("access-control-allow-methods"); got != "POST, GET, DELETE, OPTIONS" {
		t.Errorf("allow-methods = %q", got)
	}
	if got := rec.Header().Get("access-control-allow-headers"); !strings.Contains(got, "Mcp-Method") {
		t.Errorf("allow-headers = %q", got)
	}
	if got := rec.Header().Get("access-control-max-age"); got != "86400" {
		t.Errorf("max-age = %q", got)
	}
}

func TestNotFound(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, m := doJSON(t, h, http.MethodGet, "/nope", "", nil)
	if rec.Code != 404 || m["error"] != "未找到" {
		t.Errorf("404 响应不符: %d %v", rec.Code, m)
	}
}

func TestMCPMethodVerbs(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/mcp", nil))
	if rec.Code != 405 {
		t.Errorf("GET /mcp = %d，期望 405", rec.Code)
	}
	if got := rec.Header().Get("access-control-allow-origin"); got != "*" {
		t.Errorf("空响应应带 CORS 头: %q", got)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/mcp", nil))
	// 2026-07-28 移除协议级 session：DELETE 会话终止不再存在，规范要求 405
	if rec.Code != 405 {
		t.Errorf("DELETE /mcp = %d，期望 405", rec.Code)
	}
}

// JSON-RPC 编排

func TestInitializeIsLegacyShape(t *testing.T) {
	h := newTestHandler(nil, nil)
	// 客户端声明支持的版本 → 协商回该版本；且 initialize 不 stamp resultType
	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, nil)
	result, ok := m["result"].(map[string]any)
	if !ok {
		t.Fatalf("缺 result: %v", m)
	}
	if result["protocolVersion"] != "2025-11-25" {
		t.Errorf("版本协商 = %v", result["protocolVersion"])
	}
	if _, exists := result["resultType"]; exists {
		t.Error("initialize 不得 stamp resultType（旧版 SDK 会反序列化失败）")
	}
	info, _ := result["serverInfo"].(map[string]any)
	if info["name"] != serverName || info["version"] != Version {
		t.Errorf("serverInfo 不符: %v", info)
	}
	// 能力声明只含真正实现的能力：宣告了不实现的方法（如 logging/setLevel）
	// 会让客户端按有该能力协商后撞 -32601，属规范违规
	caps, _ := result["capabilities"].(map[string]any)
	if _, ok := caps["tools"]; !ok {
		t.Error("capabilities 缺 tools")
	}
	for _, k := range []string{"resources", "logging"} {
		if _, ok := caps[k]; ok {
			t.Errorf("capabilities 不应宣告未实现的 %s", k)
		}
	}
}

func TestInitializeNegotiatesUnknownVersionToDefault(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`, nil)
	result, _ := m["result"].(map[string]any)
	if result["protocolVersion"] != mcpDefaultVersion {
		t.Errorf("未知版本应回退默认，得到 %v", result["protocolVersion"])
	}
}

func TestPingModernStampsResultType(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":2,"method":"ping"}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "ping"})
	result, _ := m["result"].(map[string]any)
	if result["resultType"] != "complete" {
		t.Errorf("现代协议 ping 必须 stamp resultType: %v", result)
	}
}

func TestPingLegacyHasNoResultType(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":2,"method":"ping"}`, nil)
	result, _ := m["result"].(map[string]any)
	if _, exists := result["resultType"]; exists {
		t.Error("legacy ping 不得 stamp resultType")
	}
}

func TestNotificationsReturn202(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	req.Header.Set("Authorization", "Bearer "+ownerKey)
	h.ServeHTTP(rec, req)
	if rec.Code != 202 {
		t.Errorf("notifications = %d，期望 202", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Errorf("通知响应应为空体: %q", rec.Body.String())
	}
}

// 工具列表只对 owner 返回，匿名一律 401。
func TestToolsListOwnerOnly(t *testing.T) {
	h := newTestHandler(nil, nil)

	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	result, _ := m["result"].(map[string]any)
	tools, _ := result["tools"].([]any)
	want := []string{"exa_web_search", "keenable_web_search", "web_fetch", "web_search"}
	if len(tools) != len(want) {
		t.Fatalf("owner 应见 %d 个工具，得到 %d", len(want), len(tools))
	}
	for i, tv := range tools {
		tm, _ := tv.(map[string]any)
		if got, _ := tm["name"].(string); got != want[i] {
			t.Errorf("tools[%d] = %q，期望 %q", i, got, want[i])
		}
	}

	// 匿名 / 错误 token / 非 Bearer 方案：一律 HTTP 401，且不返回工具列表
	for _, auth := range []string{"", "Bearer wrong", "Basic eHl6"} {
		rec, body := doJSON(t, h, http.MethodPost, "/mcp",
			`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
			map[string]string{"Authorization": auth})
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("auth=%q 应为 401，得到 %d", auth, rec.Code)
		}
		if _, hasResult := body["result"]; hasResult {
			t.Errorf("auth=%q 不得拿到 result", auth)
		}
		if rec.Header().Get("WWW-Authenticate") == "" {
			t.Errorf("auth=%q 401 必须带 WWW-Authenticate", auth)
		}
	}
}

func TestToolsListModernCacheMetadata(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/list"})
	result, _ := m["result"].(map[string]any)
	if n, _ := numberField(result, "ttlMs"); n != toolListTTLMS {
		t.Errorf("ttlMs = %v", result["ttlMs"])
	}
	if result["cacheScope"] != "public" {
		t.Errorf("cacheScope = %v", result["cacheScope"])
	}
	if result["resultType"] != "complete" {
		t.Errorf("resultType = %v", result["resultType"])
	}
}

// initialize 握手已移除，服务端在每个 result 的 _meta 里自报身份
// （io.modelcontextprotocol/serverInfo，规范级别 SHOULD）。legacy 路径不带
// _meta——旧 SDK 的 result schema 更窄，写进去有反序列化失败风险。
func TestModernResultCarriesServerInfoInMeta(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/list"})
	result, _ := m["result"].(map[string]any)
	meta, _ := result["_meta"].(map[string]any)
	info, _ := meta[metaServerInfoKey].(map[string]any)
	if info["name"] != serverName || info["version"] != Version {
		t.Errorf("_meta.serverInfo 不符: %v", info)
	}
}

func TestLegacyResultHasNoMeta(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, nil)
	result, _ := m["result"].(map[string]any)
	if _, exists := result["_meta"]; exists {
		t.Error("legacy 结果不得带 _meta（旧 SDK 严格反序列化风险）")
	}
}

// 匿名调任何工具（含曾经的 owner-only 工具）都必须在鉴权层被挡下
func TestAnonymousToolsCallRejected(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"exa_web_search","arguments":{"query":"x"}}}`,
		map[string]string{"Authorization": ""})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("匿名 tools/call = %d，期望 401", rec.Code)
	}
	code, _ := rpcErrorOf(t, m)
	if code != -32001 {
		t.Errorf("错误码 = %d，期望 -32001", code)
	}
}

func TestToolsCallUnknownTool(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"no_such_tool","arguments":{}}}`, nil)
	code, msg := rpcErrorOf(t, m)
	if code != errToolDenied || !strings.Contains(msg, "不可用") {
		t.Errorf("未注册工具必须被白名单拒绝，得到 %d %q", code, msg)
	}
}

func TestToolsCallMissingName(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{}}`, nil)
	code, msg := rpcErrorOf(t, m)
	if code != -32602 || msg != "工具名称为必填项" {
		t.Errorf("缺工具名 = %d %q", code, msg)
	}
}

func TestMcpMethodHeaderMismatch(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":6,"method":"tools/list"}`,
		map[string]string{"Mcp-Method": "tools/call"})
	code, msg := rpcErrorOf(t, m)
	// 规范：Header 与 body 不一致 → MUST 400 + -32020 HeaderMismatch
	if code != -32020 || !strings.Contains(msg, "不一致") {
		t.Errorf("方法不一致 = %d %q", code, msg)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("方法不一致应为 HTTP 400，得到 %d", rec.Code)
	}
}

func TestSEP2243ModernRequiresMcpMethod(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":7,"method":"tools/list"}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28"})
	code, msg := rpcErrorOf(t, m)
	if code != -32020 || !strings.Contains(msg, "Mcp-Method") {
		t.Errorf("现代请求缺 Mcp-Method = %d %q", code, msg)
	}
}

func TestUnknownMethod(t *testing.T) {
	h := newTestHandler(nil, nil)
	_, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":8,"method":"tools/nope"}`, nil)
	code, msg := rpcErrorOf(t, m)
	if code != -32601 || !strings.Contains(msg, "未找到方法") {
		t.Errorf("未知方法 = %d %q", code, msg)
	}
}

// 2026-07-28 规范状态码（v7.40.0 门控行为）

// modern 请求未知方法 → HTTP 404 + -32601（规范 MUST）
func TestUnknownMethodModernIsHTTP404(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":9,"method":"tools/nope"}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/nope"})
	code, msg := rpcErrorOf(t, m)
	if code != -32601 || !strings.Contains(msg, "未找到方法") {
		t.Errorf("未知方法 = %d %q", code, msg)
	}
	if rec.Code != http.StatusNotFound {
		t.Errorf("modern 未知方法应为 HTTP 404，得到 %d", rec.Code)
	}
}

// legacy 请求未知方法 → 保持 HTTP 200（老 SDK 把非 200 当传输层失败）
func TestUnknownMethodLegacyKeepsHTTP200(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, _ := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":9,"method":"tools/nope"}`, nil)
	if rec.Code != http.StatusOK {
		t.Errorf("legacy 未知方法应保持 200，得到 %d", rec.Code)
	}
}

// 不支持的协议版本 → HTTP 400 + -32022 + supportedVersions
func TestUnsupportedProtocolVersionRejected(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":10,"method":"tools/list"}`,
		map[string]string{"MCP-Protocol-Version": "2099-01-01", "Mcp-Method": "tools/list"})
	code, _ := rpcErrorOf(t, m)
	if code != -32022 {
		t.Errorf("不支持的版本应 -32022，得到 %d", code)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("不支持的版本应为 HTTP 400，得到 %d", rec.Code)
	}
	// data.supportedVersions 必须列出支持的版本
	e, _ := m["error"].(map[string]any)
	data, _ := e["data"].(map[string]any)
	supported, _ := data["supportedVersions"].([]any)
	if len(supported) == 0 {
		t.Error("error.data.supportedVersions 不应为空")
	}
}

// 头与 body _meta.protocolVersion 不一致 → HTTP 400 + -32020
func TestMetaProtocolVersionMismatchRejected(t *testing.T) {
	h := newTestHandler(nil, nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":11,"method":"tools/list","params":{"_meta":{"io.modelcontextprotocol/protocolVersion":"2025-03-26"}}}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/list"})
	code, msg := rpcErrorOf(t, m)
	if code != -32020 || !strings.Contains(msg, "不一致") {
		t.Errorf("_meta 版本不一致 = %d %q", code, msg)
	}
	if rec.Code != http.StatusBadRequest {
		t.Errorf("_meta 版本不一致应为 HTTP 400，得到 %d", rec.Code)
	}
}

// Origin 校验（规范 MUST，防 DNS rebinding）

func TestOriginValidation(t *testing.T) {
	h := newTestHandler(nil, nil)

	// 合法 http(s) Origin → 放行（公开 API 不拒绝跨源，只防畸形源）
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)))
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Origin", "https://claude.ai")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code == http.StatusForbidden {
		t.Error("合法 Origin 不应被拒")
	}

	// opaque origin "null" → 403
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Origin", "null")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("Origin: null 应 403，得到 %d", rec.Code)
	}

	// 畸形 Origin → 403
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Origin", "javascript:alert(1)")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("畸形 Origin 应 403，得到 %d", rec.Code)
	}

	// 非 scheme → 403
	req = httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	req.Header.Set("Origin", "://missing-scheme")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Errorf("缺 scheme 的 Origin 应 403，得到 %d", rec.Code)
	}
}

// 可缓存列表响应（SEP-2549 + HTTP 层）

func TestToolsListCacheHeaders(t *testing.T) {
	env := map[string]string{"MY_OWN_KEY": ownerKey}
	h := newTestHandler(env, nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		map[string]string{"MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/list"})
	if rec.Code != http.StatusOK {
		t.Fatalf("tools/list = %d", rec.Code)
	}
	if cc := rec.Header().Get("Cache-Control"); cc == "" {
		t.Error("tools/list 应带 Cache-Control（SEP-2549 的传输层对位）")
	}
	if etag := rec.Header().Get("ETag"); etag == "" {
		t.Error("tools/list 应带 ETag")
	}
	result, _ := m["result"].(map[string]any)
	if n, _ := numberField(result, "ttlMs"); n != toolListTTLMS {
		t.Errorf("ttlMs = %v", result["ttlMs"])
	}
	if result["cacheScope"] != "public" {
		t.Errorf("cacheScope = %v", result["cacheScope"])
	}
	// 单层鉴权后内容恒定：同一列表的 ETag 必须稳定（客户端可据此命中缓存）
	rec2, _ := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`,
		map[string]string{"Authorization": "Bearer " + ownerKey, "MCP-Protocol-Version": "2026-07-28", "Mcp-Method": "tools/list"})
	if rec2.Header().Get("ETag") == "" || rec2.Header().Get("ETag") != rec.Header().Get("ETag") {
		t.Error("相同工具列表的 ETag 必须稳定")
	}
}

func TestParseError(t *testing.T) {
	h := newTestHandler(nil, nil)
	for _, body := range []string{`{`, `null`, `[]`, `{"method":"ping"}`} {
		_, m := doJSON(t, h, http.MethodPost, "/mcp", body, nil)
		code, _ := rpcErrorOf(t, m)
		if code != -32700 {
			t.Errorf("%s 应判解析错误，得到 %d", body, code)
		}
	}
}

// 工具调用端到端（stub 上游）

func TestToolsCallExaSuccessEnvelope(t *testing.T) {
	var gotAuth, gotBody string
	doer := stubDoer{fn: func(r *http.Request) (*http.Response, error) {
		gotAuth = r.Header.Get("x-api-key")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		return jsonResp(200, `{"results":[{"name":"x","url":"https://e.com"}]}`), nil
	}}
	h := newTestHandler(map[string]string{"EXA_API_KEY_1": "k1"}, doer)

	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"exa_web_search","arguments":{"query":"hello"}}}`, nil)

	result, _ := m["result"].(map[string]any)
	content, _ := result["content"].([]any)
	if len(content) != 1 {
		t.Fatalf("content 长度 = %d", len(content))
	}
	item, _ := content[0].(map[string]any)
	if item["type"] != "text" {
		t.Errorf("content type = %v", item["type"])
	}
	text, _ := item["text"].(string)
	inner, err := unmarshalAny(text)
	if err != nil {
		t.Fatalf("content.text 不是 JSON: %q", text)
	}
	env, _ := inner.(map[string]any)
	if env["tool"] != "exa_web_search" {
		t.Errorf("信封 tool = %v", env["tool"])
	}
	if _, ok := env["elapsed_ms"]; !ok {
		t.Error("信封缺 elapsed_ms")
	}
	data, _ := env["data"].(map[string]any)
	if _, ok := data["results"]; !ok {
		t.Errorf("data 未原样透传: %v", data)
	}
	if _, exists := result["isError"]; exists {
		t.Error("成功路径不得带 isError")
	}
	// 上游请求：x-api-key + 固定参数
	if gotAuth != "k1" {
		t.Errorf("x-api-key = %q", gotAuth)
	}
	// 默认值显式发送，与 schema 的 default 一致
	if !strings.Contains(gotBody, `"numResults":10`) || !strings.Contains(gotBody, `"type":"auto"`) {
		t.Errorf("默认 numResults=10 / type=auto: %s", gotBody)
	}
}

func TestToolsCallExaUpstreamErrorExtractsDetail(t *testing.T) {
	doer := stubDoer{fn: func(r *http.Request) (*http.Response, error) {
		return jsonResp(400, `{"code":10010,"msg":"任务提交队列已满，请稍后重试"}`), nil
	}}
	h := newTestHandler(map[string]string{"EXA_API_KEY_1": "k1"}, doer)

	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":10,"method":"tools/call","params":{"name":"exa_web_search","arguments":{"query":"x"}}}`, nil)

	result, _ := m["result"].(map[string]any)
	if result["isError"] != true {
		t.Errorf("失败路径必须 isError=true: %v", result)
	}
	content, _ := result["content"].([]any)
	item, _ := content[0].(map[string]any)
	text, _ := item["text"].(string)
	inner, _ := unmarshalAny(text)
	env, _ := inner.(map[string]any)
	msg, _ := env["error"].(string)
	if !strings.Contains(msg, "上游返回 HTTP 400") || !strings.Contains(msg, "10010") || !strings.Contains(msg, "队列已满") {
		t.Errorf("错误文案不符: %q", msg)
	}
}

func TestToolsCallSSRFBlocked(t *testing.T) {
	h := newTestHandler(map[string]string{"KN_API_KEY_1": "k"}, stubDoer{fn: func(r *http.Request) (*http.Response, error) {
		t.Fatal("内网 URL 不该打到上游")
		return nil, nil
	}})
	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":11,"method":"tools/call","params":{"name":"web_fetch","arguments":{"urls":["http://169.254.169.254/latest/meta-data"]}}}`, nil)
	result, _ := m["result"].(map[string]any)
	if result["isError"] != true {
		t.Errorf("SSRF 必须失败: %v", result)
	}
	content, _ := result["content"].([]any)
	item, _ := content[0].(map[string]any)
	inner, _ := unmarshalAny(item["text"].(string))
	env, _ := inner.(map[string]any)
	if msg, _ := env["error"].(string); !strings.Contains(msg, "公网") {
		t.Errorf("错误文案不符: %q", msg)
	}
}

func TestToolsCallExaKeyRetrySwitchesKey(t *testing.T) {
	calls := 0
	doer := stubDoer{fn: func(r *http.Request) (*http.Response, error) {
		calls++
		if calls == 1 {
			return jsonResp(429, `{"error":"rate limited"}`), nil
		}
		return jsonResp(200, `{"results":[]}`), nil
	}}
	h := newTestHandler(map[string]string{"EXA_API_KEY_1": "k1", "EXA_API_KEY_2": "k2"}, doer)
	_, m := doJSON(t, h, http.MethodPost, "/mcp",
		`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":"exa_web_search","arguments":{"query":"x"}}}`, nil)
	result, _ := m["result"].(map[string]any)
	if _, isErr := result["isError"]; isErr {
		t.Errorf("换 key 后应成功: %v", result)
	}
	if calls != 2 {
		t.Errorf("应重试一次，实际调用 %d 次", calls)
	}
}

// 并发与体积守卫

func TestConcurrencyGuardReturns429(t *testing.T) {
	st := NewState()
	st.inflight.Store(maxConcurrent)
	h := Handler(st, envMap(nil), nil)
	rec, m := doJSON(t, h, http.MethodPost, "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, nil)
	if rec.Code != 429 {
		t.Fatalf("超并发 = %d，期望 429", rec.Code)
	}
	code, msg := rpcErrorOf(t, m)
	if code != -32000 || !strings.Contains(msg, "并发") {
		t.Errorf("429 体不符: %d %q", code, msg)
	}
	// 拒绝后计数必须归还
	if got := st.inflight.Load(); got != maxConcurrent {
		t.Errorf("inflight 未归还: %d", got)
	}
}

func TestDeclaredContentLengthTooLargeReturns413(t *testing.T) {
	h := newTestHandler(nil, nil)
	req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{}`))
	req.Header.Set("Content-Length", "20000000")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 413 {
		t.Fatalf("status = %d，期望 413", rec.Code)
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("413 体不是 JSON: %q", rec.Body.String())
	}
	code, msg := rpcErrorOf(t, m)
	if code != -32600 || msg != "请求体过大" {
		t.Errorf("413 体不符: %d %q", code, msg)
	}
}

// 认证

func TestAuthorizedBearerVariants(t *testing.T) {
	env := map[string]string{"MY_OWN_KEY": ownerKey}
	cases := []struct {
		auth string
		want bool
	}{
		{"Bearer " + ownerKey, true},
		{"bearer " + ownerKey, true},
		{"BEARER " + ownerKey, true},
		{"Bearer wrong", false},
		{"", false},
		{"Basic xyz", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		if c.auth != "" {
			r.Header.Set("Authorization", c.auth)
		}
		if got := authorized(r, envMap(env)); got != c.want {
			t.Errorf("auth %q → %v，期望 %v", c.auth, got, c.want)
		}
	}
	// 未配置 MY_OWN_KEY 时，任何 token 都不能放行（空串不是通行证）
	r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	r.Header.Set("Authorization", "Bearer ")
	if authorized(r, envMap(nil)) {
		t.Error("空配置 key 不得放行")
	}
}
