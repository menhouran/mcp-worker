package mcpserver

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// sseResp 造一个 text/event-stream 响应（逐块可读，模拟真实上游）。
func sseResp(status int, frames ...string) *http.Response {
	var b strings.Builder
	for _, f := range frames {
		b.WriteString("data: ")
		b.WriteString(f)
		b.WriteString("\n\n")
	}
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
		Body:       io.NopCloser(strings.NewReader(b.String())),
	}
}

// sseDoer 返回固定的一组响应。
type sseDoer struct {
	resps []*http.Response
	idx   int
}

func (d *sseDoer) Do(req *http.Request) (*http.Response, error) {
	if d.idx >= len(d.resps) {
		return jsonResp(500, `{"error":"no more"}`), nil
	}
	r := d.resps[d.idx]
	d.idx++
	return r, nil
}

// captureSink 记录收到的增量。
type captureSink struct{ parts []string }

func (c *captureSink) delta(text string) error {
	c.parts = append(c.parts, text)
	return nil
}

func TestSSEDecoderParsesDataLines(t *testing.T) {
	raw := ": keep-alive\n\ndata: {\"a\":1}\n\ndata: {\"b\":2}\n\n"
	dec := newSSEDecoder(strings.NewReader(raw))
	ev, err := dec.next()
	if err != nil {
		t.Fatalf("next: %v", err)
	}
	if ev.data != `{"a":1}` {
		t.Errorf("ev.data = %q", ev.data)
	}
	ev, err = dec.next()
	if err != nil {
		t.Fatalf("next 2: %v", err)
	}
	if ev.data != `{"b":2}` {
		t.Errorf("ev2.data = %q", ev.data)
	}
	if _, err := dec.next(); err != io.EOF {
		t.Errorf("want EOF, got %v", err)
	}
}

func TestParseExaAnswerFrameKinds(t *testing.T) {
	f, done, err := parseExaAnswerFrame(`{"choices":[{"delta":{"content":"hi"}}]}`)
	if err != nil || done || f == nil {
		t.Fatalf("delta frame: %v %v", done, err)
	}
	if len(f.Choices) != 1 || f.Choices[0].Delta.Content != "hi" {
		t.Errorf("delta = %+v", f.Choices)
	}

	f, done, err = parseExaAnswerFrame(`{"citations":[{"title":"t","url":"u"}]}`)
	if err != nil || done || len(f.Citations) != 1 {
		t.Fatalf("citations frame: %v %v", done, err)
	}

	f, _, _ = parseExaAnswerFrame(`{"costDollars":{"total":0.005},"requestId":"r"}`)
	if f.CostDollars == nil || f.RequestID != "r" {
		t.Errorf("cost frame = %+v", f)
	}

	f, _, _ = parseExaAnswerFrame(`{"tag":"ERROR","payload":{"error":{"code":429,"message":"rate"}}}`)
	if f.Tag != "ERROR" || f.Payload.Error.Code != 429 {
		t.Errorf("error frame = %+v", f)
	}

	if _, done, err := parseExaAnswerFrame("[DONE]"); err != nil || !done {
		t.Errorf("[DONE] should be done: %v %v", done, err)
	}
}

func TestExaAnswerStreamedAggregatesDeltas(t *testing.T) {
	doer := &sseDoer{resps: []*http.Response{sseResp(200,
		`{"choices":[{"delta":{"content":"Hello "}}]}`,
		`{"choices":[{"delta":{"content":"world"}}]}`,
		`{"citations":[{"title":"t","url":"u"}]}`,
		`{"costDollars":{"total":0.005}}`,
	)}}
	sink := &captureSink{}
	answer, citations, cost, err := exaAnswerStreamed(context.Background(),
		map[string]any{"query": "q"}, envMap(map[string]string{"EXA_API_KEY_1": "k"}), doer, sink)
	if err != nil {
		t.Fatalf("err = %v", err)
	}
	if answer != "Hello world" {
		t.Errorf("answer = %q", answer)
	}
	if len(sink.parts) != 2 || sink.parts[0] != "Hello " {
		t.Errorf("sink parts = %v", sink.parts)
	}
	if len(citations) != 1 {
		t.Errorf("citations = %v", citations)
	}
	if cost == nil {
		t.Error("cost should be set")
	}
}

func TestExaAnswerStreamedSendsStreamTrue(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200,
		"data: {\"choices\":[{\"delta\":{\"content\":\"x\"}}]}\n\n")
	// recorder 返回 JSON；改用 sseDoer 才能真流式，这里只断言请求体。
	_ = rec
	var got string
	doer := stubDoer{fn: func(req *http.Request) (*http.Response, error) {
		b, _ := io.ReadAll(req.Body)
		got = string(b)
		return sseResp(200, `{"choices":[{"delta":{"content":"x"}}]}`), nil
	}}
	if _, _, _, err := exaAnswerStreamed(context.Background(),
		map[string]any{"query": "q"}, envMap(map[string]string{"EXA_API_KEY_1": "k"}), doer, nil); err != nil {
		t.Fatalf("err = %v", err)
	}
	if !strings.Contains(got, `"stream":true`) {
		t.Errorf("请求体应含 stream:true: %s", got)
	}
}

func TestWantsSSE(t *testing.T) {
	cases := []struct {
		accept string
		want   bool
	}{
		{"application/json, text/event-stream", true},
		{"text/event-stream", true},
		{"TEXT/EVENT-STREAM", true},
		{"application/json", false},
		{"", false},
	}
	for _, c := range cases {
		r := httptest.NewRequest(http.MethodPost, "/mcp", nil)
		if c.accept != "" {
			r.Header.Set("Accept", c.accept)
		}
		if got := wantsSSE(r); got != c.want {
			t.Errorf("wantsSSE(%q) = %v, want %v", c.accept, got, c.want)
		}
	}
}

// 端到端：Accept 含 text/event-stream → SSE 响应，
// 最后一个事件是完整 JSON-RPC 响应。
func TestHandleToolCallStreamsSSE(t *testing.T) {
	frames := []string{
		`{"choices":[{"delta":{"content":"Hi"}}]}`,
		`{"citations":[{"title":"t","url":"u"}]}`,
	}
	doer := &sseDoer{resps: []*http.Response{sseResp(200, frames...)}}
	h := newTestHandler(map[string]string{"EXA_API_KEY_1": "k"}, doer)

	body := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q","stream":true},"_meta":{"progressToken":"tok-1"}}}`
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+ownerKey)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if ct := w.Header().Get("content-type"); ct != "text/event-stream" {
		t.Fatalf("content-type = %q", ct)
	}
	out := w.Body.String()
	if !strings.Contains(out, "event: message") {
		t.Errorf("缺少 event 行: %s", out)
	}
	if !strings.Contains(out, "notifications/progress") {
		t.Errorf("缺少 progress 通知: %s", out)
	}
	if !strings.Contains(out, `"progressToken":"tok-1"`) {
		t.Errorf("progress 应回显客户端 token: %s", out)
	}
	if !strings.Contains(out, `Hi`) {
		t.Errorf("最终答案缺增量内容: %s", out)
	}
}

// 客户端未提供 progressToken 时不得主动下发 notifications/progress，
// 否则 SSE 客户端会把意外事件当成协议错误。
func TestHandleToolCallStreamsNoProgressWithoutToken(t *testing.T) {
	doer := &sseDoer{resps: []*http.Response{sseResp(200,
		`{"choices":[{"delta":{"content":"Hi"}}]}`,
	)}}
	h := newTestHandler(map[string]string{"EXA_API_KEY_1": "k"}, doer)

	body := `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q","stream":true}}}`
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+ownerKey)
	r.Header.Set("Accept", "application/json, text/event-stream")
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	out := w.Body.String()
	if strings.Contains(out, "notifications/progress") {
		t.Errorf("未提供 token 时不应有 progress: %s", out)
	}
	if !strings.Contains(out, `\"Hi\"`) {
		t.Errorf("最终答案缺增量内容: %s", out)
	}
}

// Accept 不含 text/event-stream 时即使带 stream 也走 JSON，且 stream
// 作为传输提示不能变成未知参数错误。
func TestHandleToolCallFallsBackToJSON(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"answer":"ok","citations":[]}`)
	h := newTestHandler(map[string]string{"EXA_API_KEY_1": "k"}, rec.doer())

	body := `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"web_search","arguments":{"query":"q","stream":true}}}`
	r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+ownerKey)
	r.Header.Set("Accept", "application/json")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)

	if ct := w.Header().Get("content-type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("content-type = %q", ct)
	}
	if strings.Contains(w.Body.String(), "notifications/progress") {
		t.Errorf("不应有 progress: %s", w.Body.String())
	}
	out := w.Body.String()
	if strings.Contains(out, `"isError":true`) {
		t.Errorf("JSON 回退不应报错误: %s", out)
	}
	if !strings.Contains(out, "ok") {
		t.Errorf("JSON 回退应返回答案: %s", out)
	}
}
