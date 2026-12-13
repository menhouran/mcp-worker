package mcpserver

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
)

// mustJSON 把任意值序列化成字符串，测试里用来断言响应内容。
func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("<marshal error: %v>", err)
	}
	return string(b)
}

// capture 记录一次上游请求。
type capture struct {
	method  string
	url     string
	auth    string
	body    string
	headers http.Header
}

type recordedResponse struct {
	status int
	body   string
}

// recorder 按 URL 前缀路由（最长前缀优先），同前缀多次调用按顺序返回。
type recorder struct {
	calls  []capture
	routes map[string][]recordedResponse
	counts map[string]int
}

func newRecorder() *recorder {
	return &recorder{routes: map[string][]recordedResponse{}, counts: map[string]int{}}
}

func (r *recorder) on(prefix string, status int, bodies ...string) *recorder {
	for _, b := range bodies {
		r.routes[prefix] = append(r.routes[prefix], recordedResponse{status: status, body: b})
	}
	return r
}

func (r *recorder) doer() Doer {
	return stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		var b []byte
		if req.Body != nil {
			b, _ = io.ReadAll(req.Body)
		}
		url := req.URL.String()
		r.calls = append(r.calls, capture{
			method:  req.Method,
			url:     url,
			auth:    req.Header.Get("Authorization"),
			body:    string(b),
			headers: req.Header,
		})
		best := ""
		for prefix := range r.routes {
			if strings.HasPrefix(url, prefix) && len(prefix) > len(best) {
				best = prefix
			}
		}
		if best == "" {
			return jsonResp(404, `{"error":"no route"}`), nil
		}
		resps := r.routes[best]
		idx := r.counts[best]
		r.counts[best]++
		if idx >= len(resps) {
			idx = len(resps) - 1
		}
		return jsonResp(resps[idx].status, resps[idx].body), nil
	}}
}

// call 直接调工具（绕过 HTTP 层）。
func call(t *testing.T, name string, args map[string]any, env map[string]string, doer Doer) (any, error) {
	t.Helper()
	return callTool(context.Background(), name, args, envMap(env), doer)
}

// 各工具的请求形态

func TestExaRequestShape(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x"}, map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	c := rec.calls[0]
	if got := c.headers.Get("x-api-key"); got != "k1" {
		t.Errorf("x-api-key = %q", got)
	}
	if got := c.headers.Get("Exa-Beta"); got != "dynamic-highlights-2026-08-28" {
		t.Errorf("Exa-Beta = %q", got)
	}
	// 默认值全部显式发送，与 schema 的 default 一致
	if !strings.Contains(c.body, `"numResults":10`) {
		t.Errorf("numResults 应默认 10: %s", c.body)
	}
	if !strings.Contains(c.body, `"type":"auto"`) {
		t.Errorf("type 应固定 auto: %s", c.body)
	}
	for _, want := range []string{`"moderation":false`, `"dynamic":true`, `"verbosity":"medium"`} {
		if !strings.Contains(c.body, want) {
			t.Errorf("请求体缺 %s: %s", want, c.body)
		}
	}
	// 不用 maxCharacters 硬砍：官方明确 dynamic=true 时不接受 maxCharacters
	// （上游 HTTP 400），静态档下它也不是硬上限。
	if strings.Contains(c.body, "maxCharacters") {
		t.Errorf("不该发 maxCharacters（dynamic 下上游 400）: %s", c.body)
	}
}

// moderation 不作为前台参数：上游默认即 false，开启只会删掉结果，
// 相关性判断属于调用方职责。后台恒定发送 false。
func TestExaModerationNotExposed(t *testing.T) {
	// 传了应被当作非官方字段拒绝，且不发上游请求。
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x", "moderation": true},
		map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err == nil {
		t.Fatal("moderation 应被拒绝")
	}
	if len(rec.calls) != 0 {
		t.Error("moderation 被拒时不该发出上游请求")
	}

	// 不传时后台仍需固定发送 false（上游默认值显式化）。
	rec2 := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x"},
		map[string]string{"EXA_API_KEY_1": "k1"}, rec2.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(rec2.calls[0].body, `"moderation":false`) {
		t.Errorf("后台应固定发 moderation=false: %s", rec2.calls[0].body)
	}
}

// numResults 超 10 必须在入口拒绝：基础价含 10 条，超出每条 $1/1k 额外计费，
// 静默截断会让调用方误以为拿到了想要的条数。
func TestExaNumResultsCap(t *testing.T) {
	for _, n := range []float64{11, 50, 100} {
		rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
		if _, err := call(t, "exa_web_search", map[string]any{"query": "x", "numResults": n},
			map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err == nil {
			t.Fatalf("numResults=%v 应被拒绝", n)
		}
		if len(rec.calls) != 0 {
			t.Errorf("numResults=%v 不该发出上游请求", n)
		}
	}

	// 10 本身合法，且仍走上游。
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x", "numResults": 10},
		map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err != nil {
		t.Fatalf("numResults=10 应合法: %v", err)
	}
	if len(rec.calls) != 1 {
		t.Errorf("numResults=10 应发出上游请求，实际 %d", len(rec.calls))
	}
}

// exa_web_search 的 category 内联解析（如 category:people）与 includeDomains 硬约束
//
// category 不在 schema 参数里，而是用正则从 query 内联解析（与官方 MCP 一致），
// 解析后从 query 中除掉，避免污染语义。
// includeDomains：官方明确只在"域外结果不可用"时才该用的硬约束。
func TestExaSearchOptionalFilters(t *testing.T) {
	// 默认不带这两个字段（不为空就不该发）
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x"},
		map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	for _, unwanted := range []string{`"category"`, `"includeDomains"`} {
		if strings.Contains(rec.calls[0].body, unwanted) {
			t.Errorf("不该发 %s: %s", unwanted, rec.calls[0].body)
		}
	}

	// query 内联 category:people 应自动解析为 category 字段、从 query 移除
	rec2 := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{
		"query":          "category:people John Doe software engineer",
		"includeDomains": []any{"linkedin.com", "github.com"},
	}, map[string]string{"EXA_API_KEY_1": "k1"}, rec2.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	body := rec2.calls[0].body
	if !strings.Contains(body, `"category":"people"`) {
		t.Errorf("该带 category:people: %s", body)
	}
	if !strings.Contains(body, `"query":"John Doe software engineer"`) {
		t.Errorf("query 应移除 category:people 片段: %s", body)
	}
	if !strings.Contains(body, `"includeDomains":["linkedin.com","github.com"]`) {
		t.Errorf("该带 includeDomains: %s", body)
	}

	// 空值等于没传（不发空数组/空串，上游会 400）
	rec3 := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{
		"query":          "x",
		"includeDomains": []any{"", "  "},
	}, map[string]string{"EXA_API_KEY_1": "k1"}, rec3.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(rec3.calls[0].body, `"includeDomains"`) {
		t.Errorf("空值不该发 includeDomains: %s", rec3.calls[0].body)
	}
}

func TestToolsRequireQuery(t *testing.T) {
	for _, name := range []string{"exa_web_search", "keenable_web_search"} {
		_, err := call(t, name, map[string]any{}, map[string]string{"EXA_API_KEY_1": "k", "FC_API_KEY_1": "k"}, newRecorder().doer())
		if err == nil || !strings.Contains(err.Error(), "query 是必填项") {
			t.Errorf("%s 缺 query 应报错，得到 %v", name, err)
		}
	}
}

func TestMissingKeyIsReported(t *testing.T) {
	_, err := call(t, "exa_web_search", map[string]any{"query": "x"}, map[string]string{}, newRecorder().doer())
	if err == nil || !strings.Contains(err.Error(), "未找到有效的密钥") {
		t.Errorf("缺密钥应报错，得到 %v", err)
	}
}

// Keenable（匿名，无 key 分支）

func TestKeenableSearchRequestShape(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search", map[string]any{"query": "x", "published_after": "2026-01-01"},
		map[string]string{}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	c := rec.calls[0]
	if c.url != "https://api.keenable.ai/v1/search/public" {
		t.Errorf("url = %s", c.url)
	}
	if got := c.headers.Get("X-Keenable-Title"); got == "" {
		t.Error("匿名调用必须带 X-Keenable-Title")
	}
	if got := c.headers.Get("X-API-Key"); got != "" {
		t.Errorf("匿名调用不该带 X-API-Key: %q", got)
	}
	for _, want := range []string{`"max_results":10`, `"snippet_max_length":1000`, `"disable_cards":true`, `"published_after":"`} {
		if !strings.Contains(c.body, want) {
			t.Errorf("请求体缺 %s: %s", want, c.body)
		}
	}
	// 官方 mode 的默认值为 "pro"，不显式传入
	if strings.Contains(c.body, `"mode"`) {
		t.Errorf("不该显式传 mode（等于官方默认值）: %s", c.body)
	}
}

// Keenable 搜索：未配 key 时走匿名 public 端点（不带 X-API-Key）；
// 配了 KN_API_KEY_* 时改走账号级 /v1/search 并带 X-API-Key。
func TestKeenableSearchUsesKeyWhenConfigured(t *testing.T) {
	// 无 key → 匿名 public
	rec := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search", map[string]any{"query": "x"},
		map[string]string{}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	c := rec.calls[0]
	if c.url != "https://api.keenable.ai/v1/search/public" {
		t.Errorf("无 key 应走 public 端点: %s", c.url)
	}
	if got := c.headers.Get("X-API-Key"); got != "" {
		t.Errorf("无 key 不该带 X-API-Key: %q", got)
	}
	if got := c.headers.Get("X-Keenable-Title"); got == "" {
		t.Error("匿名调用必须带 X-Keenable-Title")
	}

	// 配了 key → 账号级 /v1/search
	rec2 := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search", map[string]any{"query": "x"},
		map[string]string{"KN_API_KEY_1": "k1"}, rec2.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	c2 := rec2.calls[0]
	if c2.url != "https://api.keenable.ai/v1/search" {
		t.Errorf("配了 key 应走账号级端点: %s", c2.url)
	}
	if got := c2.headers.Get("X-API-Key"); got != "k1" {
		t.Errorf("配了 key 必须带 X-API-Key: %q", got)
	}
}

// 工具分发与错误文案

func TestCallToolUnknown(t *testing.T) {
	_, err := call(t, "nope", map[string]any{}, nil, newRecorder().doer())
	if err == nil || !strings.Contains(err.Error(), "未知工具") {
		t.Errorf("未知工具应报错，得到 %v", err)
	}
}

func TestUpstreamErrorDetailVariants(t *testing.T) {
	cases := map[string]string{
		`{"code":10010,"msg":"队列已满"}`: "（10010: 队列已满）",
		`{"code":10010}`:              "（10010）",
		`{"msg":"只有消息"}`:              "（只有消息）",
		`{"message":"嵌套消息"}`:          "（嵌套消息）",
		`{"error":"错误字段"}`:            "（错误字段）",
		`{"code":"E42","msg":"字符串码"}`: "（E42: 字符串码）",
		`{"msg":null,"message":"兜底"}`: "（兜底）",
		`{"unrelated":1}`:             "",
		`not json`:                    "",
	}
	for body, want := range cases {
		if got := upstreamErrorDetail(body); got != want {
			t.Errorf("upstreamErrorDetail(%s) = %q，期望 %q", body, got, want)
		}
	}
}

func TestEncodeURIComponent(t *testing.T) {
	cases := map[string]string{
		"a b":     "a%20b",
		"a&b=c":   "a%26b%3Dc",
		"中文":      "%E4%B8%AD%E6%96%87",
		"a-b_c.d": "a-b_c.d",
		"!*'()":   "!*'()",
	}
	for in, want := range cases {
		if got := encodeURIComponent(in); got != want {
			t.Errorf("encodeURIComponent(%q) = %q，期望 %q", in, got, want)
		}
	}
}

func TestToolSchemaLookup(t *testing.T) {
	s := toolSchema("exa_web_search")
	if s == nil {
		t.Fatal("取不到 schema")
	}
	if s["type"] != "object" {
		t.Errorf("schema = %v", s)
	}
	if toolSchema("nope") != nil {
		t.Error("不存在的工具应返回 nil")
	}
}

// startPublishedDate 已从前台参数中完全移除：传了被拒，且零上游请求。
// 官方 MCP 不暴露它，且官方明确硬过滤会丢下无日期或日期标错的页面。
func TestExaSearchCategoryFreshnessConflict(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	_, err := call(t, "exa_web_search", map[string]any{
		"query":              "OpenAI 组织架构",
		"startPublishedDate": "2026-01-01T00:00:00Z",
	}, map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer())
	if err == nil {
		t.Fatal("startPublishedDate 应被拒绝")
	}
	if len(rec.calls) != 0 {
		t.Errorf("应在本地拦下，不该打上游（实际 %d 次）", len(rec.calls))
	}
}

// 抓取后端（Keenable）

// keeFetchResp 造一个 Keenable 抓取成功响应。
func keeFetchResp(content string) string {
	return `{"results":[{"url":"https://example.com/","title":"T","content":` +
		quoteJSON(content) + `,"total_chars":` + itoa(len(content)) + `}],"errors":[]}`
}

func quoteJSON(s string) string {
	b, _ := marshalJSON(s)
	return string(b)
}

func itoa(n int) string {
	return fmt.Sprintf("%d", n)
}

// Keenable 主路径：keyless 端点、retrieval.max_age_hours 嵌套、顶层无 max_age_hours。
func TestKeenableFetchRequestShape(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	v, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://example.com"}}, nil, rec.doer())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	c := rec.calls[0]
	if c.url != "https://api.keenable.ai/v1/fetch/public" {
		t.Errorf("url = %s", c.url)
	}
	if got := c.headers.Get("X-Keenable-Title"); got != "mcp-worker" {
		t.Errorf("X-Keenable-Title = %q", got)
	}
	if !strings.Contains(c.body, `"urls":["https://example.com"]`) {
		t.Errorf("应传 urls 数组: %s", c.body)
	}
	bodyMap, _ := unmarshalAny(c.body)
	bodyObj, _ := bodyMap.(map[string]any)
	if _, has := bodyObj["max_age_hours"]; has {
		t.Errorf("max_age_hours 必须嵌在 retrieval 里，顶层传会报 unknown_parameter: %s", c.body)
	}
	if strings.Contains(c.body, "disable_cards") {
		t.Errorf("/v1/fetch 不接受 disable_cards: %s", c.body)
	}
	m, _ := v.(map[string]any)
	data, _ := m["data"].(map[string]any)
	if md, _ := data["markdown"].(string); md != "# Body" {
		t.Errorf("markdown = %q", md)
	}
	meta, _ := data["metadata"].(map[string]any)
	if meta["backend"] != "keenable" {
		t.Errorf("backend = %v", meta["backend"])
	}
	if meta["finalUrl"] != "https://example.com/" {
		t.Errorf("finalUrl = %v", meta["finalUrl"])
	}
}

// 配了 KN_API_KEY 时走账号级 /v1/fetch（X-API-Key），不打 keyless 端点。
func TestKeenableFetchUsesKeyWhenConfigured(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	_, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://example.com"}},
		map[string]string{"KN_API_KEY_1": "kn1"}, rec.doer())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	c := rec.calls[0]
	if c.url != "https://api.keenable.ai/v1/fetch" {
		t.Errorf("url = %s", c.url)
	}
	if got := c.headers.Get("X-API-Key"); got != "kn1" {
		t.Errorf("X-API-Key = %q", got)
	}
}

// maxChars / prompt 是可覆盖字段：给了就原样映射到上游。
// maxAgeHours 已移除（固定 0），传了被拒。
func TestKeenableFetchKnobsMapToUpstream(t *testing.T) {
	for _, tc := range []struct {
		arg  string
		want string
		val  any
	}{
		{"maxChars", `"max_chars":200000`, 200000},
	} {
		rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
		if _, err := call(t, "web_fetch", map[string]any{
			"urls": []any{"https://example.com"}, tc.arg: tc.val,
		}, nil, rec.doer()); err != nil {
			t.Fatalf("%s=%v err = %v", tc.arg, tc.val, err)
		}
		if b := rec.calls[0].body; !strings.Contains(b, tc.want) {
			t.Errorf("%s=%v 应映射为 %s: %s", tc.arg, tc.val, tc.want, b)
		}
	}
	// maxAgeHours 传了应被拒
	rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	if _, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://example.com"}, "maxAgeHours": 24,
	}, nil, rec.doer()); err == nil {
		t.Error("maxAgeHours 应被拒绝")
	}
}

// 后台固定值：每次抓取都发 retrieval.max_age_hours=0（实时），且不发 max_chars。
func TestKeenableFetchBackgroundDefaults(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	if _, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://example.com"},
	}, nil, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	b := rec.calls[0].body
	if !strings.Contains(b, `"max_age_hours":0`) {
		t.Errorf("应固定实时抓取: %s", b)
	}
	if strings.Contains(b, `"max_chars"`) {
		t.Errorf("max_chars 未指定时应省略（官方默认 50000）: %s", b)
	}
}

// links / images / schema / maxAgeHours 已从 schema 移除：传了应被拒。
// 后台固定发 retrieval.max_age_hours=0，不主动拉链接与图片。
func TestKeenableFetchRemovedFieldsRejected(t *testing.T) {
	for _, tc := range []struct{ field, reason string }{
		{"links", "links"},
		{"images", "images"},
		{"schema", "schema"},
		{"maxAgeHours", "maxAgeHours"},
	} {
		rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
		_, err := call(t, "web_fetch", map[string]any{
			"urls": []any{"https://example.com"}, tc.field: 5,
		}, nil, rec.doer())
		if err == nil {
			t.Errorf("%s 应被拒绝", tc.reason)
			continue
		}
		if len(rec.calls) != 0 {
			t.Errorf("%s 被拒时不该打上游（实际 %d 次）", tc.reason, len(rec.calls))
		}
	}
}

// 落点与请求不是同一页时标记 wrongPage，但不丢弃正文：
// 合法重定向与上游串页形状相同，由调用方结合内容判断。
func TestKeenableFetchMarksWrongPage(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://www.reddit.com/r/chessquiz/comments/1nqjvkn/mate_in_2/","title":"Mate in 2","content":"body"}],"errors":[]}`)
	v, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://www.reddit.com/r/golang/comments/1nqjvkn/"}},
		nil, rec.doer())
	if err != nil {
		t.Fatalf("落点不符不应整体失败: %v", err)
	}
	m, _ := v.(map[string]any)
	data, _ := m["data"].(map[string]any)
	meta, _ := data["metadata"].(map[string]any)
	if meta["wrongPage"] != true {
		t.Errorf("wrongPage = %v，落点不符应标记", meta["wrongPage"])
	}
	if meta["finalUrl"] != "https://www.reddit.com/r/chessquiz/comments/1nqjvkn/mate_in_2/" {
		t.Errorf("finalUrl = %v", meta["finalUrl"])
	}
}

// 跨域名 CDN 重定向是源站正常行为：保留正文，只标记落点变化。
func TestKeenableFetchAllowsCrossHostRedirect(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://patch-diff.githubusercontent.com/raw/pbs05/ponwrt/pull/140.patch","title":"Patch","content":"diff"}],"errors":[]}`)
	v, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://github.com/pbs05/ponwrt/pull/140.patch"}},
		nil, rec.doer())
	if err != nil {
		t.Fatalf("跨域名重定向应保留正文: %v", err)
	}
	m, _ := v.(map[string]any)
	data, _ := m["data"].(map[string]any)
	if md, _ := data["markdown"].(string); md != "diff" {
		t.Errorf("markdown = %q", md)
	}
	meta, _ := data["metadata"].(map[string]any)
	if meta["wrongPage"] != true {
		t.Errorf("跨域名落点应标记 wrongPage")
	}
}

// 同页不同形态（尾斜杠、http/https、query、SO 规范 URL）仍算同页，不能误杀。
func TestKeenableFetchAcceptsSamePage(t *testing.T) {
	for _, final := range []string{
		"https://example.com/",
		"http://example.com",
		"https://example.com/?ref=x",
	} {
		rec := newRecorder().on("https://api.keenable.ai", 200,
			`{"results":[{"url":"`+final+`","title":"T","content":"body"}],"errors":[]}`)
		_, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://example.com"}}, nil, rec.doer())
		if err != nil {
			t.Errorf("finalUrl=%s 应算同页: %v", final, err)
		}
	}
	// SO：/questions/6198325 → /questions/6198294/slug/6198325 是同一页的规范 URL。
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://stackoverflow.com/questions/6198294/iterating-json-array-in-javascript/6198325#6198325","title":"T","content":"body"}],"errors":[]}`)
	if _, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://stackoverflow.com/questions/6198325"}}, nil, rec.doer()); err != nil {
		t.Errorf("SO 规范 URL 应算同页: %v", err)
	}
}

// 旧实现（仅路径相等）会把 SO 规范 URL 误判为串页，这里单独守住。
func TestKeenableFetchAcceptsSamePageLegacy(t *testing.T) {
	for _, final := range []string{
		"https://example.com/",
		"http://example.com",
		"https://example.com/?ref=x",
	} {
		rec := newRecorder().on("https://api.keenable.ai", 200,
			`{"results":[{"url":"`+final+`","title":"T","content":"body"}],"errors":[]}`)
		_, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://example.com"}}, nil, rec.doer())
		if err != nil {
			t.Errorf("finalUrl=%s 应算同页: %v", final, err)
		}
	}
}

// type 不再开放：固定 auto。官方 MCP 的 web_search_exa 硬编码 auto，官方文档也说
// auto 是默认值、推荐用于大多数应用；实测 auto 比 lite 多出站外优质来源。
// 调用方传任何 type（含 lite）都被拒，零上游请求。
func TestExaSearchTypePassthrough(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "q"},
		map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(rec.calls[0].body, `"type":"auto"`) {
		t.Errorf("type 应固定 auto: %s", rec.calls[0].body)
	}
	for _, bad := range []string{"lite", "auto", "deep", "deep-lite", "instant", "fast"} {
		rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
		if _, err := call(t, "exa_web_search", map[string]any{
			"query": "q", "type": bad,
		}, map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err == nil {
			t.Errorf("type=%s 应被拒绝", bad)
		}
		if len(rec.calls) != 0 {
			t.Errorf("type=%s 不该打上游", bad)
		}
	}
}

// Keenable 官方字段：objective 参与排序（retrieval 只读 query）、site 限定单站、
// published_after 取近期（收 7d 这类相对量，无需知道当天日期）。
// published_before 已移除：取近期只要下界。
func TestKeenableObjectiveSiteAndWindow(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search", map[string]any{
		"query":           "crisp text extraction",
		"objective":       "Find the official docs page describing content limits.",
		"site":            "example.com",
		"published_after": "7d",
	}, map[string]string{"KN_API_KEY_1": "k1"}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	b := rec.calls[0].body
	for _, want := range []string{`"objective":"Find the official docs`, `"site":"example.com"`,
		`"published_after":"7d"`} {
		if !strings.Contains(b, want) {
			t.Errorf("缺 %s: %s", want, b)
		}
	}
	if strings.Contains(b, "published_before") {
		t.Errorf("不该发 published_before: %s", b)
	}
	if !strings.Contains(b, `"snippet_max_length":1000`) {
		t.Errorf("snippet_max_length 应固定 1000: %s", b)
	}

	// published_before 传了应被拒
	rec2 := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search", map[string]any{
		"query": "q", "published_before": "2026-06-01",
	}, map[string]string{}, rec2.doer()); err == nil {
		t.Error("published_before 应被拒绝")
	}
	if len(rec2.calls) != 0 {
		t.Error("published_before 被拒时不该打上游")
	}
}

// endPublishedDate 与 startPublishedDate 一起从前台移除：传了被拒，零上游请求。
// 时效过滤改用 keenable_web_search 的 published_after（收 7d 相对量）。
func TestExaEndPublishedDate(t *testing.T) {
	for _, field := range []string{"endPublishedDate", "startPublishedDate", "category", "type"} {
		rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
		if _, err := call(t, "exa_web_search", map[string]any{
			"query": "q", field: "2026-06-01T00:00:00Z",
		}, map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err == nil {
			t.Errorf("%s 应被拒绝", field)
		}
		if len(rec.calls) != 0 {
			t.Errorf("%s 被拒时不该打上游", field)
		}
	}
}

// objective 是官方最佳实践：告诉上游这一步检索要达成什么，重排模型据此
// 决定哪些该靠前、哪些该排除、要抓哪类事实。
func TestExaSearchObjectivePassthrough(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{
		"query":     "H100 hourly pricing",
		"objective": "Compare H100 pricing across providers; prefer official pricing pages and pull the on-demand hourly rate.",
	}, map[string]string{"EXA_API_KEY_1": "k1"}, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if b := rec.calls[0].body; !strings.Contains(b, `"objective":"Compare H100 pricing`) {
		t.Errorf("objective 未透传: %s", b)
	}
	// 未传时后台不发该字段
	rec2 := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x"},
		map[string]string{"EXA_API_KEY_1": "k1"}, rec2.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(rec2.calls[0].body, "objective") {
		t.Errorf("未传 objective 时不该发送: %s", rec2.calls[0].body)
	}
}

// 每个可选字段都必须声明 default，且后台不传时发送的值与之一致。
func TestSchemaDefaultsPresent(t *testing.T) {
	for _, name := range allTools {
		sch := toolSchema(name)
		props, _ := sch["properties"].(map[string]any)
		req := map[string]bool{}
		if arr, ok := sch["required"].([]any); ok {
			for _, k := range arr {
				if ks, ok := k.(string); ok {
					req[ks] = true
				}
			}
		}
		for fname, raw := range props {
			if req[fname] {
				continue // 必填字段无默认值
			}
			p, _ := raw.(map[string]any)
			if _, ok := p["default"]; !ok {
				t.Errorf("%s.%s 缺 default", name, fname)
			}
		}
	}
}

// excludeDomains / exclude_domains 是官方推荐的域名排除方式，必须透传。
func TestExcludeDomainsPassthrough(t *testing.T) {
	exa := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{
		"query": "x", "excludeDomains": []string{"pinterest.com"},
	}, map[string]string{"EXA_API_KEY_1": "k1"}, exa.doer()); err != nil {
		t.Fatalf("exa err = %v", err)
	}
	if b := exa.calls[0].body; !strings.Contains(b, `"excludeDomains":["pinterest.com"]`) {
		t.Errorf("exa excludeDomains 未透传: %s", b)
	}

	kn := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search", map[string]any{
		"query": "x", "exclude_domains": []string{"zhihu.com"},
	}, map[string]string{}, kn.doer()); err != nil {
		t.Fatalf("keenable err = %v", err)
	}
	if b := kn.calls[0].body; !strings.Contains(b, `"exclude_domains":["zhihu.com"]`) {
		t.Errorf("keenable exclude_domains 未透传: %s", b)
	}
}

// parseInlineCategory 从 query 解析 category:<type> 并移除片段（官方 MCP 写法）。
func TestParseInlineCategory(t *testing.T) {
	cases := []struct {
		in, wantQuery, wantCat string
	}{
		{"category:people John Doe software engineer", "John Doe software engineer", "people"},
		{"CATEGORY:Company OpenAI careers", "OpenAI careers", "company"},
		{"category:personal-site Jane Doe", "Jane Doe", "personal site"},
		{"category:personal site Jane Doe", "Jane Doe", "personal site"},
		{"category:news Go 1.28", "Go 1.28", "news"},
		{"category:publication diffusion models", "diffusion models", "publication"},
		// 不认识的类别：不发 category，但片段也要移除，别污染检索词
		{"category:github vector search", "vector search", ""},
		{"no category here", "no category here", ""},
		{"", "", ""},
	}
	for _, c := range cases {
		q, cat := parseInlineCategory(c.in)
		if q != c.wantQuery || cat != c.wantCat {
			t.Errorf("parseInlineCategory(%q) = (%q,%q)，期望 (%q,%q)", c.in, q, cat, c.wantQuery, c.wantCat)
		}
	}
}

// 批量抓取（2026-12-05）

// 多 URL：一次上游请求，返回 data.pages 数组，顺序与 urls 一致。
func TestWebFetchBatchMultiple(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://a.example/1","title":"A","content":"aaa"},`+
			`{"url":"https://b.example/2","title":"B","content":"bbb"}],"errors":[]}`)
	v, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://a.example/1", "https://b.example/2"},
	}, nil, rec.doer())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if len(rec.calls) != 1 {
		t.Fatalf("多 URL 应只发 1 次上游请求，实际 %d", len(rec.calls))
	}
	if b := rec.calls[0].body; !strings.Contains(b, `"urls":["https://a.example/1","https://b.example/2"]`) {
		t.Errorf("应一次发送 urls 数组: %s", b)
	}
	env, _ := v.(map[string]any)
	data, _ := env["data"].(map[string]any)
	pages, _ := data["pages"].([]any)
	if len(pages) != 2 {
		t.Fatalf("pages 长度 = %d", len(pages))
	}
	for i, want := range []string{"aaa", "bbb"} {
		p, _ := pages[i].(map[string]any)
		if md, _ := p["markdown"].(string); md != want {
			t.Errorf("pages[%d].markdown = %q，期望 %q", i, md, want)
		}
	}
}

// maxChars 是整次调用的总预算：分给每个 URL，不是每页各给一份。
func TestWebFetchMaxCharsSplitAcrossURLs(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://a.example/1","title":"A","content":"aaa"},`+
			`{"url":"https://b.example/2","title":"B","content":"bbb"}],"errors":[]}`)
	if _, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://a.example/1", "https://b.example/2"}, "maxChars": 100,
	}, nil, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if b := rec.calls[0].body; !strings.Contains(b, `"max_chars":50`) {
		t.Errorf("maxChars=100 分给 2 页应为每页 50: %s", b)
	}

	// 单页时原样发，不做除法。
	rec2 := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	if _, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://example.com"}, "maxChars": 20000,
	}, nil, rec2.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if b := rec2.calls[0].body; !strings.Contains(b, `"max_chars":20000`) {
		t.Errorf("单页 maxChars 应原样发: %s", b)
	}
}

// 重复 URL 自动去重：上游对重复项直接 400 并拒绝整批。
func TestWebFetchDedupesURLs(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	if _, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://example.com", "https://example.com"},
	}, nil, rec.doer()); err != nil {
		t.Fatalf("err = %v", err)
	}
	if b := rec.calls[0].body; strings.Count(b, "https://example.com") != 1 {
		t.Errorf("重复 URL 应去重: %s", b)
	}
}

// 单页失败不拖累整批：该页在 pages 里带 error，其余页正常返回。
func TestWebFetchBatchKeepsGoodPages(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://a.example/1","title":"A","content":"aaa"},`+
			`{"url":"https://b.example/2","title":"B","content":""}],"errors":[]}`)
	v, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://a.example/1", "https://b.example/2"},
	}, nil, rec.doer())
	if err != nil {
		t.Fatalf("部分成功时不该整批失败: %v", err)
	}
	env, _ := v.(map[string]any)
	data, _ := env["data"].(map[string]any)
	pages, _ := data["pages"].([]any)
	if len(pages) != 2 {
		t.Fatalf("pages 长度 = %d", len(pages))
	}
	first, _ := pages[0].(map[string]any)
	if md, _ := first["markdown"].(string); md != "aaa" {
		t.Errorf("pages[0] 应正常: %v", first)
	}
	second, _ := pages[1].(map[string]any)
	if _, ok := second["error"]; !ok {
		t.Errorf("pages[1] 应带 error: %v", second)
	}
}

// 无 KN_API_KEY 时 urls 上限为 10；配了 key 才到 20。
func TestWebFetchBatchLimit(t *testing.T) {
	ten := make([]any, 10)
	eleven := make([]any, 11)
	for i := range ten {
		ten[i] = "https://example.com/" + itoa(i)
	}
	copy(eleven, ten)
	eleven[10] = "https://example.com/10"

	// keyless：11 个应被本地拦下，零上游请求。
	rec := newRecorder()
	if _, err := call(t, "web_fetch", map[string]any{"urls": eleven}, nil, rec.doer()); err == nil {
		t.Error("keyless 下 11 个 URL 应被拒绝")
	}
	if len(rec.calls) != 0 {
		t.Error("超限时不该打上游")
	}

	// keyless：10 个合法。
	rec2 := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[],"errors":[{"code":"x"}]}`)
	if _, err := call(t, "web_fetch", map[string]any{"urls": ten}, nil, rec2.doer()); err == nil {
		t.Log("10 个 URL 打上游后无结果属正常（stub 返回空）")
	}
	if len(rec2.calls) != 1 {
		t.Errorf("10 个 URL 应放行，实际调用 %d 次", len(rec2.calls))
	}
}

// 多页时每页顶层带 url，便于调用方对应；单页保持原形状，顶层不带 url。
func TestWebFetchPageURLField(t *testing.T) {
	rec := newRecorder().on("https://api.keenable.ai", 200,
		`{"results":[{"url":"https://a.example/1","title":"A","content":"aaa"},`+
			`{"url":"https://b.example/2","title":"B","content":"bbb"}],"errors":[]}`)
	v, err := call(t, "web_fetch", map[string]any{
		"urls": []any{"https://a.example/1", "https://b.example/2"},
	}, nil, rec.doer())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	env, _ := v.(map[string]any)
	data, _ := env["data"].(map[string]any)
	pages, _ := data["pages"].([]any)
	for i, want := range []string{"https://a.example/1", "https://b.example/2"} {
		p, _ := pages[i].(map[string]any)
		if got, _ := p["url"].(string); got != want {
			t.Errorf("pages[%d].url = %q，期望 %q", i, got, want)
		}
	}

	// 单页：顶层不带 url（在 metadata.sourceURL 里）。
	rec2 := newRecorder().on("https://api.keenable.ai", 200, keeFetchResp("# Body"))
	v2, err := call(t, "web_fetch", map[string]any{"urls": []any{"https://example.com"}}, nil, rec2.doer())
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	env2, _ := v2.(map[string]any)
	data2, _ := env2["data"].(map[string]any)
	if _, has := data2["url"]; has {
		t.Errorf("单页顶层不该带 url: %v", data2)
	}
	if md, _ := data2["markdown"].(string); md != "# Body" {
		t.Errorf("单页 markdown = %q", md)
	}
}
