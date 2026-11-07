// shield-eval：反爬通过率评测。判分只看是否取得正文，不看结构细节。

package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"
)

var gatewayURL = getEnv("MCP_GATEWAY_URL", "https://localhost:8787/mcp")

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

var ownerKey = os.Getenv("MCP_OWNER_KEY")

// 拦截页特征：命中任一即视为返回的是拦截页而非正文。
// 只保留明确的质询/拦截标记；不要放 `验证`、`verify` 这类通用词——
// 正常中文正文也可能出现（知乎页面本身写着「验证」），存在误判。
var shieldMarks = []string{
	"just a moment", "cf-challenge", "challenge-platform", "_cf_chl",
	"cf-browser-verification", "cf-turnstile", "access denied", "datadome",
	"px-captcha", "请开启javascript", "请输入验证码", "安全验证",
	"prove your humanity",
}

// 失败信封：HTTP 200 但正文其实是错误说明。命中即视为抓取失败。
// 注意只放「确定是失败」的标记；`failed_results` 可能是空数组（表示全部成功），
// 不能一刀切按子串命中——Tavily 的 csdn 记录就是 results 有内容、failed_results 为 []。
var failureMarks = []string{
	"error fetching url", "failed to fetch url", "crawl_http_",
	"access_denied", "daily_cap_reached", "missing or invalid api key",
}

type ShieldCase struct {
	ID      string
	URL     string
	Must    []string // 正文里必须出现的特征
	NeedAll bool     // true 表示全部必须出现
	Shield  string   // 直连时被拦的凭证（报告里说明为什么选这个页）
}

func shieldCases() []ShieldCase {
	return []ShieldCase{
		{
			ID: "so-thread-process", URL: "https://stackoverflow.com/questions/25966371/what-is-the-difference-between-a-process-and-a-thread",
			Must: []string{`(?i)process`, `(?i)thread`}, Shield: "curl 403 + `Just a moment`（Cloudflare 质询页）",
		},
		{
			ID: "so-csharp-async", URL: "https://stackoverflow.com/questions/19594530/what-is-the-best-algorithm-for-checking-if-a-number-is-prime",
			Must: []string{`(?i)prime`}, Shield: "curl 403 + `Just a moment`",
		},
		{
			ID: "zhihu-cloud-computing", URL: "https://www.zhihu.com/question/19550610",
			Must: []string{`.`, `?`}, Shield: "curl 403，650 B 空壳（知乎反爬）",
		},
		{
			ID: "reddit-golang", URL: "https://www.reddit.com/r/golang/",
			Must: []string{`.`, `?`}, Shield: "curl 200 但只有 8 KB 前端壳，正文靠 JS",
		},
		{
			ID: "csdn-home", URL: "https://www.csdn.net/",
			Must: []string{`.`, `?`}, Shield: "curl 200 但页面内嵌「验证」字样",
		},
	}
}

type Result struct {
	ID     string   `json:"id"`
	Kind   string   `json:"kind"`
	Tool   string   `json:"tool"`
	OK     bool     `json:"ok"`
	Ms     int64    `json:"ms"`
	Bytes  int      `json:"bytes"`
	Shield bool     `json:"shield"` // 返回的是拦截页
	Answer bool     `json:"answer"`
	Head   string   `json:"head,omitempty"`
	Err    string   `json:"err,omitempty"`
	URLs   []string `json:"urls,omitempty"`
}

func main() {
	var only string
	flag.StringVar(&only, "only", "", "只跑 fetch 或 search")
	flag.Parse()
	if ownerKey == "" {
		fmt.Fprintln(os.Stderr, "MCP_OWNER_KEY 未设置")
		os.Exit(1)
	}
	c := &client{http: &http.Client{Timeout: 120 * time.Second}}
	var results []Result
	if only == "" || only == "fetch" {
		for _, sc := range shieldCases() {
			for _, v := range fetchVendors() {
				r := c.runFetch(sc, v)
				results = append(results, r)
				report(r)
				time.Sleep(400 * time.Millisecond)
			}
		}
	}
	if only == "" || only == "search" {
		for _, q := range shieldQueries() {
			for _, v := range searchVendors() {
				r := c.runSearch(q, v)
				results = append(results, r)
				report(r)
				time.Sleep(400 * time.Millisecond)
			}
		}
	}
	out := fmt.Sprintf("%s/shield-eval-%d.jsonl", os.TempDir(), time.Now().Unix())
	if f, err := os.Create(out); err == nil {
		defer f.Close()
		enc := json.NewEncoder(f)
		for _, r := range results {
			enc.Encode(r)
		}
		fmt.Println("\nraw:", out)
	}
	summary(results)
}

func summary(results []Result) {
	type k struct{ kind, tool string }
	type aggT struct {
		n, ok, shield int
		ms            []int64
	}
	agg := map[k]*aggT{}
	for _, r := range results {
		key := k{r.Kind, r.Tool}
		a := agg[key]
		if a == nil {
			a = &aggT{}
			agg[key] = a
		}
		a.n++
		if r.OK {
			a.ok++
		}
		if r.Shield {
			a.shield++
		}
		if r.Ms > 0 {
			a.ms = append(a.ms, r.Ms)
		}
	}
	fmt.Printf("\n%-8s %-14s %4s %5s %7s %8s\n", "kind", "tool", "n", "ok", "blocked", "p50ms")
	for key, a := range agg {
		sort.Slice(a.ms, func(i, j int) bool { return a.ms[i] < a.ms[j] })
		p50 := int64(0)
		if len(a.ms) > 0 {
			p50 = a.ms[len(a.ms)/2]
		}
		fmt.Printf("%-8s %-14s %4d %5d %7d %8d\n", key.kind, key.tool, a.n, a.ok, a.shield, p50)
	}
}

func report(r Result) {
	mark := func(b bool) string {
		if b {
			return "T"
		}
		return "F"
	}
	head := r.Head
	if len(head) > 90 {
		head = head[:90]
	}
	head = strings.ReplaceAll(head, "\n", " ")
	status := "OK"
	if !r.OK {
		status = "FAIL"
	}
	fmt.Printf("%-22s %-10s %-4s %6dms %8dB shield=%s ans=%s  %s\n",
		r.ID, r.Tool, status, r.Ms, r.Bytes, mark(r.Shield), mark(r.Answer), head)
	if r.Err != "" {
		fmt.Println("    err:", r.Err)
	}
}

// 抓取

type fetchVendor struct {
	Name    string
	Tool    string
	Direct  string
	Body    func(u string) map[string]any
	Keyless bool
}

func fetchVendors() []fetchVendor {
	return []fetchVendor{
		{Name: "keenable", Tool: "web_fetch"},
	}
}

type client struct {
	http *http.Client
}

func (c *client) runFetch(sc ShieldCase, v fetchVendor) Result {
	r := Result{ID: sc.ID, Kind: "fetch", Tool: v.Name}
	var text string
	var ms int64
	var err error
	if v.Tool != "" {
		args := map[string]any{"url": sc.URL}
		var b int
		text, b, ms, err = c.gatewayCall(v.Tool, args)
		r.Bytes = b
	} else if strings.HasPrefix(v.Direct, "mcp:") {
		rest := strings.TrimPrefix(v.Direct, "mcp:")
		i := strings.LastIndex(rest, ":")
		ep, tool := rest, ""
		if i >= 0 {
			ep, tool = rest[:i], rest[i+1:]
		}
		var b int
		text, b, ms, err = c.mcpCall(ep, tool, map[string]any{
			"urls": []any{sc.URL}, "maxCharacters": 20000,
		})
		r.Bytes = b
	} else if v.Body != nil {
		// POST JSON 类上游
		payload, _ := json.Marshal(v.Body(sc.URL))
		req, _ := http.NewRequest("POST", v.Direct, bytes.NewReader(payload))
		req.Header.Set("content-type", "application/json")
		started := time.Now()
		resp, ierr := c.http.Do(req)
		if ierr != nil {
			err = ierr
			ms = time.Since(started).Milliseconds()
		} else {
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			ms, r.Bytes = time.Since(started).Milliseconds(), len(raw)
			if resp.StatusCode != 200 {
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
				r.Head = clip(string(raw), 80)
			} else {
				text = string(raw)
			}
		}
	} else {
		// Keenable：GET，URL 必须编码，且要带 title 头
		u := strings.Replace(v.Direct, "{u}", urlEncode(sc.URL), 1)
		req, _ := http.NewRequest("GET", u, nil)
		req.Header.Set("X-Keenable-Title", "mcp-worker-eval")
		started := time.Now()
		resp, ierr := c.http.Do(req)
		if ierr != nil {
			err = ierr
			ms = time.Since(started).Milliseconds()
		} else {
			raw, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			ms, r.Bytes = time.Since(started).Milliseconds(), len(raw)
			if resp.StatusCode != 200 {
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
				r.Head = clip(string(raw), 80)
			} else {
				text = string(raw)
			}
		}
	}
	r.Ms, r.OK = ms, err == nil

	// 网关/厂商把失败包成 200 + {"error": ...}，必须识别，否则会被当成"抓到了"。
	if emsg, isErr := errorEnvelope(text); isErr {
		err = fmt.Errorf("upstream: %s", emsg)
		r.Err = err.Error()
		r.OK = false
		text = emsg
	}

	low := strings.ToLower(text)
	for _, m := range shieldMarks {
		if strings.Contains(low, strings.ToLower(m)) {
			r.Shield = true
			break
		}
	}
	for _, m := range failureMarks {
		if strings.Contains(low, strings.ToLower(m)) {
			r.OK = false
			r.Err = "upstream returned failure envelope"
			break
		}
	}
	if r.OK && !r.Shield && r.Bytes < 200 {
		// 正文实质性判据：长度 >= 200 字符才算真正拿到了页面正文。
		// 短返回基本都是空结果或结构化错误，不计入成功。
		r.OK = false
		r.Err = "short response without real body text"
	}
	// 取得拦截页不算成功：页面被质询或拦截，返回的是验证壳而非正文。
	if r.Shield {
		r.OK = false
		r.Err = "shield page returned instead of body"
	}

	// Must 关键词只用于参考，不影响 OK：它衡量「内容是否和该页相关」，
	// 不衡量「是否抓到了正文」。两者不能混为一谈。
	if sc.NeedAll {
		ok := len(sc.Must) > 0
		for _, p := range sc.Must {
			if !matchAny(p, text) {
				ok = false
			}
		}
		r.Answer = ok
	} else {
		r.Answer = false
		for _, p := range sc.Must {
			if matchAny(p, text) {
				r.Answer = true
				break
			}
		}
	}
	r.Head = clip(text, 120)
	return r
}

// 搜索（有反爬站点的站内检索）

type shieldQuery struct {
	ID    string
	Query string
	Must  []string
}

type searchVendor struct {
	Name   string
	Tool   string
	Direct string
}

func searchVendors() []searchVendor {
	return []searchVendor{
		{Name: "exa", Tool: "exa_web_search"},
		{Name: "keenable", Tool: "keenable_web_search"},
	}
}

func shieldQueries() []shieldQuery {
	return []shieldQuery{
		{
			ID:    "so-process-thread",
			Query: "stackoverflow difference between process and thread",
			Must:  []string{`(?i)thread`, `(?i)process`},
		},
		{
			ID:    "zhihu-vs",
			Query: "知乎 线程和进程的区别",
			Must:  []string{`(?i)线程`, `(?i)进程`},
		},
		{
			ID:    "reddit-r-golang",
			Query: "site:reddit.com r/golang best practices 2026",
			Must:  []string{`(?i)golang`, `(?i)reddit\.com`},
		},
	}
}

func (c *client) runSearch(q shieldQuery, v searchVendor) Result {
	r := Result{ID: q.ID, Kind: "search", Tool: v.Name}
	var text string
	var b int
	var ms int64
	var err error
	if v.Tool != "" {
		text, b, ms, err = c.gatewayCall(v.Tool, map[string]any{"query": q.Query})
	} else {
		text, b, ms, err = c.restCall(v.Direct, q.Query)
	}
	r.Ms, r.Bytes, r.OK = ms, b, err == nil
	if err != nil {
		r.Err = err.Error()
		return r
	}
	for _, p := range q.Must {
		if matchAny(p, text) {
			r.Answer = true
		}
	}
	r.Head = clip(text, 120)
	return r
}

// HTTP

func (c *client) gatewayCall(tool string, args map[string]any) (string, int, int64, error) {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	req, _ := http.NewRequest("POST", gatewayURL, bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", "Bearer "+ownerKey)
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, time.Since(started).Milliseconds(), err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ms := time.Since(started).Milliseconds()
	if resp.StatusCode != 200 {
		return "", len(raw), ms, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return unwrap(string(raw)), len(raw), ms, nil
}

func (c *client) restCall(url, query string) (string, int, int64, error) {
	req, _ := http.NewRequest("GET", url, nil)
	if query != "" {
		req, _ = http.NewRequest("POST", url, strings.NewReader(query))
		req.Header.Set("content-type", "application/json")
	}
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, time.Since(started).Milliseconds(), err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ms := time.Since(started).Milliseconds()
	if resp.StatusCode != 200 {
		return "", len(raw), ms, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return string(raw), len(raw), ms, nil
}

func (c *client) mcpCall(endpoint, tool string, args map[string]any) (string, int, int64, error) {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	req, _ := http.NewRequest("POST", endpoint, bytes.NewReader(payload))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	started := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		return "", 0, time.Since(started).Milliseconds(), err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ms := time.Since(started).Milliseconds()
	if resp.StatusCode != 200 {
		return "", len(raw), ms, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return unwrap(string(raw)), len(raw), ms, nil
}

// unwrap 从 MCP 响应里取出正文；支持 JSON 与 SSE 两种形态。
func unwrap(body string) string {
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal([]byte(body), &env); err == nil && len(env.Result.Content) > 0 {
		text := env.Result.Content[0].Text
		var wrapper struct {
			Data json.RawMessage `json:"data"`
		}
		if json.Unmarshal([]byte(text), &wrapper) == nil && len(wrapper.Data) > 0 {
			return string(wrapper.Data)
		}
		return text
	}
	var out []string
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var m struct {
			Result struct {
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if json.Unmarshal([]byte(payload), &m) == nil && len(m.Result.Content) > 0 {
			for _, ct := range m.Result.Content {
				out = append(out, ct.Text)
			}
		}
	}
	return strings.Join(out, "\n")
}

func matchAny(pattern, text string) bool {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(text)
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) > n {
		return s[:n]
	}
	return s
}

func urlEncode(s string) string {
	var b strings.Builder
	for _, c := range []byte(s) {
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') ||
			c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

// errorEnvelope 识别「HTTP 200 但里面是失败信封」的返回，
// 返回 (消息, 是否失败)。这是本评测最容易误判的地方：
// 不识别的话，抓取失败会被记成「成功但内容很短」。
func errorEnvelope(text string) (string, bool) {
	t := strings.TrimSpace(text)
	if !strings.HasPrefix(t, "{") {
		return "", false
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(t), &m); err != nil {
		return "", false
	}
	// {"elapsed_ms":..,"error":"...","tool":".."}
	if e, ok := m["error"]; ok {
		if s, ok := e.(string); ok && s != "" {
			return s, true
		}
	}
	// {"data":{"error":...}} 或顶层 "isError"
	if d, ok := m["data"].(map[string]any); ok {
		if e, ok := d["error"]; ok {
			if s, ok := e.(string); ok && s != "" {
				return s, true
			}
		}
	}
	if b, ok := m["isError"].(bool); ok && b {
		return "isError=true", true
	}
	return "", false
}
