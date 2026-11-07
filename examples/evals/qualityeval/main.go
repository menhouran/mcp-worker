// qualityeval：看答案是否在返回内容里，不看域名命中。
// 三个维度：search（answer/top1/canonical/noise）、fetch（facts/结构/noise/trunc）、answer。
// 基准事实取自各上游官方文档页。
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

var (
	headingRe = regexp.MustCompile(`(?m)^#{1,6} `)
	rowRe     = regexp.MustCompile(`(?m)^\|.*\|`)
	urlRe     = regexp.MustCompile(`https?://[^\s"'\<>)\]]+`)
)

var gatewayURL = getEnv("MCP_GATEWAY_URL", "https://localhost:8787/mcp")

// ownerKey 只从环境变量读取，绝不写进仓库：wrangler.jsonc 里的 MY_OWN_KEY
// 是 gitignore 的明文密钥，复制到源码里等于把它提交进 git 历史。

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

var ownerKey = os.Getenv("MCP_OWNER_KEY")

// 搜索用例：每个问题都有一个可用正则核对的答案

type SearchCase struct {
	ID        string
	Query     string
	Answer    string   // 答案正则（大小写不敏感）
	Top1      string   // 更强约束：答案须在前 2000 字符（拿不到就退化）
	Canonical []string // 权威域名
	Noise     []string // 不该出现在前排的域名
}

// 权威来源 & 内容农场清单
var contentFarms = []string{
	"csdn.net", "baijiahao.baidu.com", "51cto.com", "jianshu.com",
	"sohu.com", "toutiao.com", "360doc.com", "docin.com", "cnblogs.com",
}

func searchCases() []SearchCase {
	return []SearchCase{
		{
			ID:        "go127-date",
			Query:     "Go 1.27 release date",
			Answer:    `(?i)august 2026`,
			Top1:      `(?i)august 2026`,
			Canonical: []string{"go.dev", "golang.org"},
		},
		{
			ID:        "do-cpu-limit",
			Query:     "Cloudflare Durable Objects CPU time limit per request",
			Answer:    `(?i)30 ?seconds?`,
			Top1:      `(?i)30 ?seconds?`,
			Canonical: []string{"developers.cloudflare.com"},
		},
		{
			ID:        "ds923-max-mem",
			Query:     "Synology DS923+ maximum memory capacity",
			Answer:    `(?i)\b32 ?GB\b`,
			Canonical: []string{"synology.com", "synology.cn"},
			// 二手信息常错称 64GB，正确答案是 32GB（16GB×2）
		},
		{
			ID:        "ds923-max-mem-zh",
			Query:     "群晖 DS923+ 最大内存 是多少",
			Answer:    `32 ?GB|32G`,
			Canonical: []string{"synology.com", "synology.cn"},
		},
		{
			ID:        "openwrt-2410-date",
			Query:     "OpenWrt 24.10.0 first stable release date",
			Answer:    `(?i)february 2025|2025-02-06|6\. ?February 2025`,
			Top1:      `(?i)february 2025|2025-02-06`,
			Canonical: []string{"openwrt.org"},
		},
		{
			ID:        "attention-year",
			Query:     "Attention Is All You Need paper arXiv submission year",
			Answer:    `2017`,
			Top1:      `2017`,
			Canonical: []string{"arxiv.org"},
		},
		{
			ID:        "tokio-spawn-send",
			Query:     "tokio spawn function requires Send bound documentation",
			Answer:    `(?i)\bSend\b`,
			Canonical: []string{"docs.rs", "tokio.rs"},
		},
		{
			ID:        "wasm-gc-proposal",
			Query:     "WebAssembly garbage collection proposal phase 4",
			Answer:    `(?i)garbage collection|GC`,
			Canonical: []string{"github.com", "webassembly.org", "w3.org"},
		},
	}
}

// 抓取用例：每条都连着「必须抓到的事实」

type FetchCase struct {
	ID       string
	URL      string
	Must     []string // 必须出现（任一命中算 fact 分）
	NeedAll  bool     // true=全部必须命中
	MinH2    int      // 期望标题数下限（结构完整性）
	MinCode  int      // 期望代码块数下限
	MinRow   int      // 期望表格行数下限
	MaxNoise int      // 允许的噪音标记出现次数上限
	MaxKB    int      // 期望体积上限（超过说明没做正文提取）
}

func fetchCases() []FetchCase {
	return []FetchCase{
		{
			ID:    "go127",
			URL:   "https://go.dev/doc/go1.27",
			Must:  []string{`(?i)generic methods`, `(?i)august 2026`, `(?i)struct literal`},
			MinH2: 5, MinCode: 3, MaxNoise: 6, MaxKB: 200,
		},
		{
			ID:    "do-limits",
			URL:   "https://developers.cloudflare.com/durable-objects/platform/limits/",
			Must:  []string{`(?i)30 seconds`, `(?i)5 ?GB`, `(?i)simultaneous outgoing`},
			MinH2: 5, MinRow: 8, MaxNoise: 6, MaxKB: 150,
		},
		{
			ID:      "arxiv-abs",
			URL:     "https://arxiv.org/abs/1706.03762",
			Must:    []string{`(?i)attention is all you need`, `2017`, `(?i)vaswani`},
			NeedAll: true, MinH2: 2, MaxKB: 120,
		},
		{
			ID:      "tokio-spawn",
			URL:     "https://docs.rs/tokio/latest/tokio/task/fn.spawn.html",
			Must:    []string{`(?i)spawn`, `(?i)Send`, "```"},
			MinCode: 2, MaxKB: 150,
		},
		{
			ID:      "ds923-pdf",
			URL:     "https://global.download.synology.com/download/Document/Hardware/ProductSpec/DiskStation/23-year/DS923+/enu/Product_Spec_DS923+_enu.pdf",
			Must:    []string{`32 ?GB`, `(?i)DD?R4`, `(?i)923`},
			NeedAll: true, MinRow: 5, MaxKB: 300,
		},
		{
			ID:    "openwrt-notes",
			URL:   "https://openwrt.org/releases/24.10/notes-24.10.0",
			Must:  []string{`(?i)february 2025`, `24\.10`, `(?i)kernel`},
			MinH2: 5, MaxNoise: 8, MaxKB: 200,
		},
		{
			ID:    "wasm-core-2",
			URL:   "https://www.w3.org/TR/wasm-core-2/",
			Must:  []string{`(?i)webassembly`, `(?i)module`},
			MinH2: 5, MaxKB: 4000, // 超大页，看是否截断
		},
		{
			ID:      "example-control",
			URL:     "https://example.com",
			Must:    []string{`(?i)example domain`},
			NeedAll: true, MaxKB: 20,
		},
	}
}

// 通用

type Result struct {
	ID       string  `json:"id"`
	Kind     string  `json:"kind"` // search / fetch / answer
	Tool     string  `json:"tool"`
	OK       bool    `json:"ok"`
	Status   int     `json:"status"`
	Ms       int64   `json:"ms"`
	Bytes    int     `json:"bytes"`
	Score    float64 `json:"score"`  // 0..1 质量分
	Answer   bool    `json:"answer"` // 答案 token 是否出现
	Top1     bool    `json:"top1"`   // 答案是否在前 2000 字符
	Canon    bool    `json:"canon"`  // 权威域名是否出现
	Noise    int     `json:"noise"`  // 内容农场出现次数
	URLs     int     `json:"urls"`
	Headings int     `json:"headings"`
	Code     int     `json:"code"`
	Rows     int     `json:"rows"`
	Trunc    bool    `json:"trunc"`
	Err      string  `json:"err,omitempty"`
	Note     string  `json:"note,omitempty"`
	Sample   string  `json:"sample,omitempty"`
	Full     string  `json:"full,omitempty"` // 仅 answer 类：完整回答（截 6000 字符）
}

func main() {
	if ownerKey == "" {
		fmt.Fprintln(os.Stderr, "MCP_OWNER_KEY 未设置：未带凭据的请求会被网关 401 拒绝")
		os.Exit(2)
	}
	only := flag.String("only", "", "只跑 search / fetch / answer")
	flag.Parse()

	var results []Result
	c := &client{}

	if *only == "" || *only == "search" {
		for _, sc := range searchCases() {
			for _, v := range searchVendors() {
				r := c.runSearch(sc, v)
				results = append(results, r)
				report(r)
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
	if *only == "" || *only == "fetch" {
		for _, fc := range fetchCases() {
			for _, v := range fetchVendors() {
				r := c.runFetch(fc, v)
				results = append(results, r)
				report(r)
				time.Sleep(500 * time.Millisecond)
			}
		}
	}
	if *only == "" || *only == "answer" {
		for _, a := range answerCases() {
			r := c.runAnswer(a)
			results = append(results, r)
			report(r)
			time.Sleep(500 * time.Millisecond)
		}
	}

	out := filepath.Join(os.TempDir(), fmt.Sprintf("mcp-quality-%d.jsonl", time.Now().Unix()))
	f, _ := os.Create(out)
	w := bufio.NewWriter(f)
	for _, r := range results {
		b, _ := json.Marshal(r)
		w.Write(b)
		w.WriteByte('\n')
	}
	w.Flush()
	f.Close()
	fmt.Printf("\nraw: %s\n\n", out)
	summarize(results)
}

func report(r Result) {
	flag := "OK  "
	if !r.OK {
		flag = "FAIL"
	}
	marks := ""
	if r.Kind == "search" {
		marks = fmt.Sprintf("ans=%-3t top1=%-3t canon=%-3t noise=%d",
			r.Answer, r.Top1, r.Canon, r.Noise)
	} else if r.Kind == "fetch" {
		marks = fmt.Sprintf("h=%-3d code=%-2d rows=%-3d trunc=%-3t noise=%-2d",
			r.Headings, r.Code, r.Rows, r.Trunc, r.Noise)
	}
	fmt.Printf("%-26s %-18s %-4s %6dms %8dB  %s score=%.2f %s\n",
		r.ID, r.Tool, flag, r.Ms, r.Bytes, marks, r.Score, r.Err)
}

// HTTP

type client struct{ hc *http.Client }

func (c *client) do() *http.Client {
	if c.hc == nil {
		c.hc = &http.Client{Timeout: 180 * time.Second}
	}
	return c.hc
}

// gatewayCall 走线上网关，返回扁平化的正文文本 + 原始字节数。
func (c *client) gatewayCall(tool string, args map[string]any) (string, int, int64, error) {
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	req, _ := http.NewRequest("POST", gatewayURL, bytes.NewReader(body))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("authorization", "Bearer "+ownerKey)

	started := time.Now()
	resp, err := c.do().Do(req)
	if err != nil {
		return "", 0, time.Since(started).Milliseconds(), err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ms := time.Since(started).Milliseconds()

	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return string(raw), len(raw), ms, nil
	}
	// JSON-RPC 层错误（未知工具/权限不足）必须报错，不能当正文。
	if env.Error != nil {
		return "", len(raw), ms, fmt.Errorf("rpc %d: %s", env.Error.Code, env.Error.Message)
	}
	if len(env.Result.Content) == 0 {
		return string(raw), len(raw), ms, nil
	}
	text := env.Result.Content[0].Text
	if env.Result.IsError {
		return text, len(raw), ms, fmt.Errorf("isError")
	}
	// 网关信封：{"tool":..,"elapsed_ms":..,"data":..}
	var wrapper struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(text), &wrapper); err == nil && len(wrapper.Data) > 0 {
		return string(wrapper.Data), len(raw), ms, nil
	}
	return text, len(raw), ms, nil
}

// 搜索

type searchVendor struct {
	Name string
	Tool string // 网关工具名（空则走直连）
	// 直连模式（线上 Worker 还没部署新工具时用；测的是厂商质量，不是网关）
	Direct  string // REST URL（query 由 queryParam 指定）
	Param   string // query 参数名
	Body    func(q string) map[string]any
	MCP     string // MCP 端点（与 MCPTool 配合）
	MCPTool string
}

func searchVendors() []searchVendor {
	return []searchVendor{
		{Name: "exa", Tool: "exa_web_search"},
		{Name: "keenable", Tool: "keenable_web_search"},
	}
}

// directCall 直连上游 REST/MCP，返回正文文本 + 响应字节数。
func (c *client) directCall(v searchVendor, q string) (string, int, int64, error) {
	if v.Direct == "__mcp__" {
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0", "id": 1, "method": "tools/call",
			"params": map[string]any{"name": v.MCPTool, "arguments": v.Body(q)},
		})
		req, _ := http.NewRequest("POST", v.MCP, bytes.NewReader(payload))
		req.Header.Set("content-type", "application/json")
		req.Header.Set("accept", "application/json, text/event-stream")
		started := time.Now()
		resp, err := c.do().Do(req)
		if err != nil {
			return "", 0, time.Since(started).Milliseconds(), err
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return sseText(string(raw)), len(raw), time.Since(started).Milliseconds(), nil
	}

	payload, _ := json.Marshal(v.Body(q))
	req, _ := http.NewRequest("POST", v.Direct, bytes.NewReader(payload))
	req.Header.Set("content-type", "application/json")
	if strings.Contains(v.Direct, "keenable") {
		req.Header.Set("X-Keenable-Title", "mcp-worker")
	}
	started := time.Now()
	resp, err := c.do().Do(req)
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

// sseText 从 SSE 响应里取 result.content[].text 拼起来；不是 SSE 就原样返回。
func sseText(body string) string {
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
		if err := json.Unmarshal([]byte(payload), &m); err == nil && len(m.Result.Content) > 0 {
			for _, c := range m.Result.Content {
				out = append(out, c.Text)
			}
		}
	}
	if len(out) > 0 {
		return strings.Join(out, "\n")
	}
	return body
}

func (c *client) runSearch(sc SearchCase, v searchVendor) Result {
	r := Result{ID: sc.ID, Kind: "search", Tool: v.Name}
	var text string
	var bytesN int
	var ms int64
	var err error
	if v.Tool != "" {
		text, bytesN, ms, err = c.gatewayCall(v.Tool, map[string]any{"query": sc.Query})
	} else {
		text, bytesN, ms, err = c.directCall(v, sc.Query)
	}
	r.Ms, r.Bytes, r.OK = ms, bytesN, err == nil
	if err != nil {
		r.Err = err.Error()
		return r
	}

	lower := strings.ToLower(text)
	r.Answer = matchAny(sc.Answer, text)
	if sc.Top1 != "" {
		head := text
		if len(head) > 2000 {
			head = head[:2000]
		}
		r.Top1 = matchAny(sc.Top1, head)
	} else {
		r.Top1 = r.Answer
	}
	for _, host := range sc.Canonical {
		if strings.Contains(lower, host) {
			r.Canon = true
			break
		}
	}
	for _, n := range contentFarms {
		r.Noise += strings.Count(lower, n)
	}
	r.URLs = len(urlRe.FindAllString(text, -1))

	// 质量分：答案 0.55 + 前排 0.2 + 权威 0.15 + 无农场 0.1
	r.Score = 0
	if r.Answer {
		r.Score += 0.55
	}
	if r.Top1 {
		r.Score += 0.2
	}
	if r.Canon {
		r.Score += 0.15
	}
	if r.Noise == 0 {
		r.Score += 0.1
	}
	if len(text) > 240 {
		r.Sample = text[:240]
	} else {
		r.Sample = text
	}
	return r
}

// 抓取

type fetchVendor struct {
	Name   string
	Tool   string
	Direct string // 直连 REST 模板，{u} 会被替换成 URL 编码后的目标
}

func fetchVendors() []fetchVendor {
	return []fetchVendor{
		{Name: "keenable", Tool: "web_fetch"},
	}
}

func (c *client) runFetch(fc FetchCase, v fetchVendor) Result {
	r := Result{ID: fc.ID, Kind: "fetch", Tool: v.Name}
	var text string
	var bytesN int
	var ms int64
	var err error
	switch {
	case v.Tool != "":
		text, bytesN, ms, err = c.gatewayCall(v.Tool, map[string]any{"url": fc.URL})
	case strings.HasPrefix(v.Direct, "mcp:"):
		ep, tool := splitMCP(v.Direct)
		text, bytesN, ms, err = c.mcpCall(ep, tool, map[string]any{
			"urls": []any{fc.URL}, "maxCharacters": 20000,
		})
	default:
		url := strings.Replace(v.Direct, "{u}", urlEncode(fc.URL), 1)
		req, _ := http.NewRequest("GET", url, nil)
		if strings.Contains(url, "keenable") {
			req.Header.Set("X-Keenable-Title", "mcp-worker")
		}
		started := time.Now()
		resp, ierr := c.do().Do(req)
		if ierr != nil {
			err = ierr
			break
		}
		raw, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		ms, bytesN = time.Since(started).Milliseconds(), len(raw)
		if resp.StatusCode != 200 {
			err = fmt.Errorf("HTTP %d", resp.StatusCode)
			break
		}
		text = string(raw)
	}
	r.Ms, r.Bytes, r.OK = ms, bytesN, err == nil
	if err != nil {
		r.Err = err.Error()
		return r
	}
	// JSON 里的正文是转义过的；取最长字符串（即正文）再统计结构。
	if article := longestText(text); len(article) > 40 {
		text = article
	}

	hits := 0
	for _, m := range fc.Must {
		if matchAny(m, text) {
			hits++
		}
	}
	r.Answer = hits > 0
	if fc.NeedAll {
		r.Answer = hits == len(fc.Must)
	}
	r.Headings = len(headingRe.FindAllString(text, -1))
	r.Code = strings.Count(text, "```") / 2
	r.Rows = len(rowRe.FindAllString(text, -1))
	lower := strings.ToLower(text)
	for _, n := range []string{"skip to content", "cookie", "subscribe to our newsletter",
		"accept all", "privacy policy", "sign in to continue"} {
		r.Noise += strings.Count(lower, n)
	}
	r.Trunc = bytesN > fc.MaxKB*1024

	// 质量分：事实 0.5 + 结构 0.3 + 干净 0.2
	r.Score = 0
	if r.Answer {
		r.Score += 0.5
	}
	structScore := 0.0
	if fc.MinH2 > 0 && r.Headings >= fc.MinH2 {
		structScore += 0.1
	}
	if fc.MinCode > 0 && r.Code >= fc.MinCode {
		structScore += 0.1
	}
	if fc.MinRow > 0 && r.Rows >= fc.MinRow {
		structScore += 0.1
	}
	if fc.MaxNoise > 0 && r.Noise <= fc.MaxNoise {
		structScore += 0.1
	}
	if !r.Trunc {
		structScore += 0.1
	}
	if structScore > 0.3 {
		structScore = 0.3
	}
	r.Score += structScore
	if r.Noise <= 3 {
		r.Score += 0.2
	} else if r.Noise <= 8 {
		r.Score += 0.1
	}
	if len(text) > 240 {
		r.Sample = text[:240]
	}
	return r
}

// 合成型工具

// mcpCall 直连某家托管 MCP 的通用调用。
func (c *client) mcpCall(endpoint, tool string, args map[string]any) (string, int, int64, error) {
	payload, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	})
	req, _ := http.NewRequest("POST", endpoint, bytes.NewReader(payload))
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	started := time.Now()
	resp, err := c.do().Do(req)
	if err != nil {
		return "", 0, time.Since(started).Milliseconds(), err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	ms := time.Since(started).Milliseconds()
	if resp.StatusCode != 200 {
		return "", len(raw), ms, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return sseText(string(raw)), len(raw), ms, nil
}

// splitMCP 拆 "mcp:<endpoint>:<tool>"。endpoint 自身含冒号，必须从右往左切。
func splitMCP(spec string) (string, string) {
	rest := strings.TrimPrefix(spec, "mcp:")
	i := strings.LastIndex(rest, ":")
	if i < 0 {
		return rest, ""
	}
	return rest[:i], rest[i+1:]
}

func urlEncode(s string) string {
	var b strings.Builder
	for _, ch := range []byte(s) {
		switch {
		case ch >= 'a' && ch <= 'z', ch >= 'A' && ch <= 'Z', ch >= '0' && ch <= '9',
			ch == '-', ch == '_', ch == '.', ch == '~':
			b.WriteByte(ch)
		default:
			fmt.Fprintf(&b, "%%%02X", ch)
		}
	}
	return b.String()
}

type AnswerCase struct {
	ID     string
	Name   string
	Direct string // mcp:endpoint:tool | get:url
	Args   map[string]any
	Must   []string // 答案里必须出现的内容
	Cite   []string // 必须给出的出处线索
}

func answerCases() []AnswerCase {
	return []AnswerCase{
		{
			ID:     "web-search-gc",
			Name:   "web_search",
			Direct: "gw:web_search",
			Args:   map[string]any{"query": "How does the Go garbage collector decide when to start a cycle?"},
			Must:   []string{`(?i)GC|heap|trigger`},
			Cite:   []string{"go.dev", "http"},
		},
		{
			ID:     "web-search-tokio",
			Name:   "web_search",
			Direct: "gw:web_search",
			Args:   map[string]any{"query": "What happens when you call tokio spawn outside a runtime?"},
			Must:   []string{`(?i)panic|runtime`},
			Cite:   []string{"tokio.rs", "http"},
		},
	}
}

// directAnswer 直连上游（线上网关还没部署这四个工具）。
func (c *client) directAnswer(a AnswerCase) (string, int, int64, error) {
	switch {
	case strings.HasPrefix(a.Direct, "mcp:"):
		ep, tool := splitMCP(a.Direct)
		return c.mcpCall(ep, tool, a.Args)
	case strings.HasPrefix(a.Direct, "get:"):
		raw := strings.TrimPrefix(a.Direct, "get:")
		q, _ := a.Args["query"].(string)
		raw = strings.Replace(raw, "{q}", urlEncode(q), 1)
		req, _ := http.NewRequest("GET", raw, nil)
		started := time.Now()
		resp, err := c.do().Do(req)
		if err != nil {
			return "", 0, time.Since(started).Milliseconds(), err
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		ms := time.Since(started).Milliseconds()
		if resp.StatusCode != 200 {
			return "", len(body), ms, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return string(body), len(body), ms, nil
	case strings.HasPrefix(a.Direct, "gw:"):
		tool := strings.TrimPrefix(a.Direct, "gw:")
		return c.gatewayCall(tool, a.Args)
	}
	return "", 0, 0, fmt.Errorf("未知调用方式: %s", a.Direct)
}

func (c *client) runAnswer(a AnswerCase) Result {
	r := Result{ID: a.ID, Kind: "answer", Tool: a.Name}
	text, bytesN, ms, err := c.directAnswer(a)
	r.Ms, r.Bytes, r.OK = ms, bytesN, err == nil
	if err != nil {
		r.Err = err.Error()
		return r
	}
	hit, cite := 0, 0
	for _, m := range a.Must {
		if matchAny(m, text) {
			hit++
		}
	}
	for _, m := range a.Cite {
		if strings.Contains(text, m) {
			cite++
		}
	}
	r.Answer = hit == len(a.Must)
	r.Canon = cite > 0
	r.Score = 0
	if r.Answer {
		r.Score += 0.6
	}
	if r.Canon {
		r.Score += 0.4
	}
	if len(text) > 240 {
		r.Sample = text[:240]
	}
	if len(text) > 6000 {
		r.Full = text[:6000]
	} else {
		r.Full = text
	}
	return r
}

// 工具函数

// longestText 在任意 JSON 里找最长的字符串值——抓取结果的正文字段
// （firecrawl 的 markdown / keenable 的 content / exa 的 text）都满足这一点。
func longestText(raw string) string {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		return raw
	}
	best := ""
	var walk func(any)
	walk = func(x any) {
		switch t := x.(type) {
		case string:
			if len(t) > len(best) {
				best = t
			}
		case []any:
			for _, e := range t {
				walk(e)
			}
		case map[string]any:
			for _, e := range t {
				walk(e)
			}
		}
	}
	walk(v)
	return best
}

func matchAny(pattern, text string) bool {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return strings.Contains(strings.ToLower(text), strings.ToLower(pattern))
	}
	return re.MatchString(text)
}

func summarize(rs []Result) {
	type key struct{ kind, tool string }
	agg := map[key][]Result{}
	for _, r := range rs {
		k := key{r.Kind, r.Tool}
		agg[k] = append(agg[k], r)
	}
	keys := make([]key, 0, len(agg))
	for k := range agg {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].kind != keys[j].kind {
			return keys[i].kind < keys[j].kind
		}
		return keys[i].tool < keys[j].tool
	})

	fmt.Printf("%-8s %-18s %3s %5s %8s %8s %8s\n",
		"kind", "tool", "n", "ok", "p50ms", "avgKB", "score")
	fmt.Println(strings.Repeat("-", 62))
	for _, k := range keys {
		items := agg[k]
		ms := make([]int64, len(items))
		var bytesSum, okN int
		var scoreSum float64
		for i, r := range items {
			ms[i] = r.Ms
			bytesSum += r.Bytes
			scoreSum += r.Score
			if r.OK {
				okN++
			}
		}
		sort.Slice(ms, func(i, j int) bool { return ms[i] < ms[j] })
		fmt.Printf("%-8s %-18s %3d %5d %8d %8d %8.2f\n",
			k.kind, k.tool, len(items), okN, ms[len(ms)/2],
			bytesSum/len(items)/1024, scoreSum/float64(len(items)))
	}
}
