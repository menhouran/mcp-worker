package mcpserver

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// dsCapture 记录命中的上游请求体与次数。
type dsCapture struct {
	body map[string]any
	hits int
}

// dsStubHandler 造一个把上游固定成 status+resp 的 handler（含 EXA_API_KEY 与 KN_API_KEY）。
func dsStubHandler(status int, resp string, cap *dsCapture) http.Handler {
	doer := stubDoer{fn: func(r *http.Request) (*http.Response, error) {
		cap.hits++
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &cap.body)
		return jsonResp(status, resp), nil
	}}
	// 密钥按 {PREFIX}_1..20 收集（collectKeys），裸 EXA_API_KEY 不算数。
	return newTestHandler(map[string]string{"EXA_API_KEY_1": "k1", "KN_API_KEY_1": "kn1"}, doer)
}

func dsFirstResult(t *testing.T, m map[string]any) map[string]any {
	t.Helper()
	arr, ok := m["results"].([]any)
	if !ok || len(arr) == 0 {
		t.Fatalf("响应缺 results: %v", m)
	}
	first, _ := arr[0].(map[string]any)
	return first
}

// 基础路径：Exa 的 highlights 要投影成 title/url/snippet/summary，且日期为 null。
func TestDeepSeekSearchMapsExaResults(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[{"title":"T1","url":"https://example.com/a","highlights":["hello\nworld","second part"]}]}`, cap)
	rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/search", `{"query":"hello"}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%v", rec.Code, m)
	}
	r := dsFirstResult(t, m)
	if r["title"] != "T1" || r["url"] != "https://example.com/a" {
		t.Errorf("title/url 不对: %v", r)
	}
	if r["snippet"] != "hello world" {
		t.Errorf("snippet=%v，期望压平空白", r["snippet"])
	}
	if r["summary"] != "hello world second part" {
		t.Errorf("summary=%v", r["summary"])
	}
	if r["date"] != nil {
		t.Errorf("无 publishedDate 时 date 应为 null，实际 %v", r["date"])
	}
	if r["site_name"] != "example.com" {
		t.Errorf("site_name=%v", r["site_name"])
	}
	if n, ok := numberField(cap.body, "numResults"); !ok || n != 10 {
		t.Errorf("默认 count 应映射为 numResults=10，实际 %v", cap.body["numResults"])
	}
	if cap.body["query"] != "hello" {
		t.Errorf("query=%v", cap.body["query"])
	}
}

// site:/after:/before: 翻成 Exa 的 includeDomains/startPublishedDate，正文只剩净词。
func TestDeepSeekSearchTranslatesFilters(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[]}`, cap)
	body := `{"query":"site:example.com CPU limits -site:bad.com after:2025-01-01","count":3}`
	rec, _ := doJSON(t, h, http.MethodPost, "/v1/tools/search", body, nil)
	if rec.Code != 200 {
		t.Fatalf("status=%d", rec.Code)
	}
	if cap.body["query"] != "CPU limits" {
		t.Errorf("净查询=%v", cap.body["query"])
	}
	inc, _ := cap.body["includeDomains"].([]any)
	if len(inc) != 1 || inc[0] != "example.com" {
		t.Errorf("includeDomains=%v", cap.body["includeDomains"])
	}
	exc, _ := cap.body["excludeDomains"].([]any)
	if len(exc) != 1 || exc[0] != "bad.com" {
		t.Errorf("excludeDomains=%v", cap.body["excludeDomains"])
	}
	if cap.body["startPublishedDate"] != "2025-01-01T00:00:00.000Z" {
		t.Errorf("startPublishedDate=%v", cap.body["startPublishedDate"])
	}
	if n, ok := numberField(cap.body, "numResults"); !ok || n != 3 {
		t.Errorf("numResults=%v", cap.body["numResults"])
	}
}

// 缺凭据必须 401，且用 DeepSeek 的 error 信封而不是 JSON-RPC。
func TestDeepSeekSearchRequiresAuth(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[]}`, cap)
	rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/search", `{"query":"x"}`, map[string]string{"Authorization": "Bearer wrong"})
	if rec.Code != 401 {
		t.Fatalf("status=%d", rec.Code)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj["type"] != "invalid_request_error" {
		t.Errorf("error 体不是 DeepSeek 形状: %v", m)
	}
	if cap.hits != 0 {
		t.Errorf("未授权不应打上游，实际 %d 次", cap.hits)
	}
}

// query 为空要 400 invalid_query，且不打上游。
func TestDeepSeekSearchRejectsEmptyQuery(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[]}`, cap)
	rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/search", `{"query":"   "}`, nil)
	if rec.Code != 400 {
		t.Fatalf("status=%d", rec.Code)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj["code"] != "invalid_query" {
		t.Errorf("code=%v", errObj["code"])
	}
	if cap.hits != 0 {
		t.Errorf("参数错误不应打上游")
	}
}

// Exa 429 要原样翻成 429 rate_limit_exceeded，让客户端退避。
func TestDeepSeekSearchMapsRateLimit(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(429, `{"error":"slow down"}`, cap)
	rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/search", `{"query":"x"}`, nil)
	if rec.Code != 429 {
		t.Fatalf("status=%d body=%v", rec.Code, m)
	}
	errObj, _ := m["error"].(map[string]any)
	if errObj["code"] != "rate_limit_exceeded" {
		t.Errorf("code=%v", errObj["code"])
	}
}

// fetch 正常路径：Keenable 的 content + title 要落成 {title, content}。
func TestDeepSeekFetchReturnsTitleAndContent(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[{"url":"https://example.com/a","title":"Page","content":"# Hello"}],"errors":[]}`, cap)
	rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/fetch", `{"url":"https://example.com/a"}`, nil)
	if rec.Code != 200 {
		t.Fatalf("status=%d body=%v", rec.Code, m)
	}
	if m["title"] != "Page" || m["content"] != "# Hello" {
		t.Errorf("响应不对: %v", m)
	}
	if cap.body["urls"] == nil {
		t.Errorf("应传 urls（Keenable 官方字段）：%v", cap.body)
	}
}

// 内网/回环地址必须在打上游之前就被 SSRF 预检拦掉。
func TestDeepSeekFetchRejectsPrivateURL(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[]}`, cap)
	rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/fetch", `{"url":"http://127.0.0.1:8080/x"}`, nil)
	if rec.Code != 400 {
		t.Fatalf("status=%d body=%v", rec.Code, m)
	}
	if cap.hits != 0 {
		t.Errorf("内网地址不应打上游")
	}
}

// 页面取不到内容时回 404（DeepSeek 的 fetch 语义），而不是 502。
func TestDeepSeekFetchContentUnavailable(t *testing.T) {
	for _, kee := range []string{
		`{"results":[],"errors":[{"error":"page_not_found"}]}`,
		`{"results":[{"url":"https://example.com/x","content":"   "}],"errors":[]}`,
	} {
		cap := &dsCapture{}
		h := dsStubHandler(200, kee, cap)
		rec, m := doJSON(t, h, http.MethodPost, "/v1/tools/fetch", `{"url":"https://example.com/x"}`, nil)
		if rec.Code != 404 {
			t.Fatalf("kee=%s status=%d body=%v", kee, rec.Code, m)
		}
		errObj, _ := m["error"].(map[string]any)
		if errObj["code"] != "content_unavailable" {
			t.Errorf("code=%v", errObj["code"])
		}
	}
}

// 非 POST 一律 405（两条新路由都一样）。
func TestDeepSeekEndpointsRejectGet(t *testing.T) {
	cap := &dsCapture{}
	h := dsStubHandler(200, `{"results":[]}`, cap)
	for _, p := range []string{"/v1/tools/search", "/v1/tools/fetch"} {
		rec, _ := doJSON(t, h, http.MethodGet, p, "", nil)
		if rec.Code != 405 {
			t.Errorf("%s GET = %d，期望 405", p, rec.Code)
		}
	}
}
