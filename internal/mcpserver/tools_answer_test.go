package mcpserver

import (
	"strings"
	"testing"
)

// web_search（Exa /answer）请求形态，以及退役工具的回归清单
//
// web_search 是四个在产工具中唯一的答案式入口。其余已下线/已合并的工具
// （Tavily / Firecrawl / AnySearch / TinyFish / Context7 / DeepWiki /
// Context.dev / Exa 抓取）的 schema 归档在 examples/legacy-tools/，
// 这里只保留一条「不得回归」的白名单断言。

func TestExaAnswerRequestShape(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"answer":"x"}`)
	if _, err := call(t, "web_search", map[string]any{"query": "what is wasm"}, map[string]string{"EXA_API_KEY_1": "k"}, rec.doer()); err != nil {
		t.Fatalf("answer err = %v", err)
	}
	a := rec.calls[0]
	if a.url != "https://api.exa.ai/answer" {
		t.Fatalf("url = %s", a.url)
	}
	if !strings.Contains(a.body, `"query":"what is wasm"`) {
		t.Errorf("answer 缺 query: %s", a.body)
	}
	// 不发 text：answer 的定位就是直达结论，带全文会退化成 fetch（体积 34 倍）
	if strings.Contains(a.body, `"text"`) {
		t.Errorf("不该发 text: %s", a.body)
	}
	// 不暴露 model：4 档在典型问题上无明显差异，无稳定选型依据
	if strings.Contains(a.body, `"model"`) {
		t.Errorf("不该发 model: %s", a.body)
	}
}

// text 已下线：前台传了要被参数校验拒掉，且不打上游
func TestExaAnswerTextRetired(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"answer":"x"}`)
	_, err := call(t, "web_search", map[string]any{"query": "q", "text": true}, map[string]string{"EXA_API_KEY_1": "k"}, rec.doer())
	if err == nil {
		t.Fatal("text 已下线，不应被接受")
	}
	if len(rec.calls) != 0 {
		t.Errorf("应在参数校验阶段拒绝，不该打上游: %s", rec.calls[0].body)
	}
}

func TestProbeToolsRequireParams(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"web_search", map[string]any{}},
	}
	for _, c := range cases {
		if _, err := call(t, c.tool, c.args, nil, newRecorder().doer()); err == nil {
			t.Errorf("%s 缺参应报错", c.tool)
		}
	}
}

// 收口时合并掉的抓取端点不得留在注册表里。
func TestRemovedProbeToolsAbsent(t *testing.T) {
	for _, name := range retiredToolNames() {
		if isKnownTool(name) {
			t.Errorf("已合并的 %s 不应再注册", name)
		}
	}
}

// SSRF 预检必须覆盖所有带 URL 的工具：内网/loopback 直接拒，不打上游。
func TestFetchToolsRejectPrivateURL(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"web_fetch", map[string]any{"urls": []any{"http://127.0.0.1:8080/x"}}},
		{"web_fetch", map[string]any{"urls": []any{"http://localhost/x"}}},
		{"web_fetch", map[string]any{"urls": []any{"http://169.254.169.254/latest/meta-data/"}}},
	}
	for _, c := range cases {
		rec := newRecorder()
		if _, err := call(t, c.tool, c.args, map[string]string{"KN_API_KEY_1": "k"}, rec.doer()); err == nil {
			t.Errorf("%s 应拒绝内网 URL", c.tool)
		}
		if len(rec.calls) != 0 {
			t.Errorf("%s 不该把内网 URL 发给上游", c.tool)
		}
	}
}

// 空串参数必须在网关拦截：上游对空 query 一律返回 400，产生无效请求并消耗额度。
func TestEmptyStringParamsRejectedLocally(t *testing.T) {
	cases := []struct {
		tool string
		args map[string]any
	}{
		{"web_search", map[string]any{"query": ""}},
		{"web_fetch", map[string]any{"url": " "}},
		{"exa_web_search", map[string]any{"query": " "}},
		{"keenable_web_search", map[string]any{"query": ""}},
	}
	for _, c := range cases {
		rec := newRecorder()
		_, err := call(t, c.tool, c.args, map[string]string{"EXA_API_KEY_1": "k", "KN_API_KEY_1": "k"}, rec.doer())
		if err == nil {
			t.Errorf("%s 空参数应报错", c.tool)
		}
		if len(rec.calls) != 0 {
			t.Errorf("%s 空参数不该发给上游", c.tool)
		}
	}
}

// web_search 改为单次尝试：一台 key 超时/失败就返回，不再拖 3 分钟。
func TestExaAnswerSingleAttempt(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai/answer", 429, `{"error":"rate limited"}`)
	env := map[string]string{"EXA_API_KEY_1": "e1", "EXA_API_KEY_2": "e2", "EXA_API_KEY_3": "e3"}
	if _, err := call(t, "web_search", map[string]any{"query": "q"}, env, rec.doer()); err == nil {
		t.Fatal("429 应返回错误")
	}
	if len(rec.calls) != 1 {
		t.Fatalf("web_search 应只尝试 1 次，实际 %d 次", len(rec.calls))
	}
}
