// liveeval：厂商全量能力实测（一次性脚本，不参与构建）。
// 判分：hit = 结果里出现期望域名/关键词。
// 输出：%TEMP%\mcp-liveeval-<ts>.jsonl + 终端汇总表。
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

type Case struct {
	ID     string
	Group  string
	Vendor string
	Tool   string
	// 网关调用
	Gateway string
	Args    map[string]any
	// 直连调用
	Method  string
	MCPTool string
	URL     string
	Body    any
	Headers map[string]string
	// 判分
	Want     []string
	MinBytes int
}

type Result struct {
	ID      string `json:"id"`
	Group   string `json:"group"`
	Vendor  string `json:"vendor"`
	Tool    string `json:"tool"`
	OK      bool   `json:"ok"`
	Status  int    `json:"status"`
	Ms      int64  `json:"ms"`
	Bytes   int    `json:"bytes"`
	URLs    int    `json:"urls"`
	Hit     bool   `json:"hit"`
	Want    string `json:"want"`
	TopHost string `json:"top_host"`
	Err     string `json:"err,omitempty"`
	Sample  string `json:"sample,omitempty"`
	Note    string `json:"note,omitempty"`
}

var urlRe = regexp.MustCompile(`https?://[^\s"'\\<>)]+`)

func main() {
	if ownerKey == "" {
		fmt.Fprintln(os.Stderr, "MCP_OWNER_KEY 未设置：未带凭据的请求会被网关 401 拒绝")
		os.Exit(2)
	}
	skipSleep := flag.Bool("fast", false, "不插入限速 sleep")
	flag.Parse()

	cases := buildCases()
	fmt.Printf("cases: %d\n\n", len(cases))

	var results []Result
	for i, c := range cases {
		r := runCase(c)
		results = append(results, r)
		status := "OK"
		if !r.OK {
			status = "FAIL"
		}
		hit := "-"
		if len(c.Want) > 0 {
			if r.Hit {
				hit = "HIT"
			} else {
				hit = "miss"
			}
		}
		fmt.Printf("[%2d/%2d] %-28s %-4s %-4s %6dms %7dB urls=%-2d %s %s\n",
			i+1, len(cases), c.ID, status, hit, r.Ms, r.Bytes, r.URLs, r.TopHost, r.Err)
		if !*skipSleep {
			time.Sleep(600 * time.Millisecond)
		}
	}

	out := filepath.Join(os.TempDir(), fmt.Sprintf("mcp-liveeval-%d.jsonl", time.Now().Unix()))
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

// case 定义

func buildCases() []Case {
	var cs []Case

	// 通用搜索题库：8 题，覆盖官方文档/论坛/学术/中文长尾/时效。
	queries := []struct {
		id   string
		q    string
		want []string
	}{
		{"go127", "Go 1.27 release notes", []string{"go.dev"}},
		{"cfdo", "Cloudflare Durable Objects alarm limits", []string{"developers.cloudflare.com"}},
		{"glinet", "GL.iNet BE3600 OpenWrt support", []string{"forum.openwrt.org", "openwrt.org", "gl-inet.com"}},
		{"v2ex", "v2ex 自建 VPS 推荐", []string{"v2ex.com"}},
		{"arxiv", "speculative decoding latency reduction paper", []string{"arxiv.org"}},
		{"synology", "群晖 DS923+ 最大内存 支持多少", []string{"synology.com", "synology.cn"}},
		{"xiaomi", "小米路由器 BE3600 刷 OpenWrt 固件", []string{"openwrt.org", "mi.com", "xiaomi.com"}},
		{"cfchangelog", "Cloudflare Workers changelog 2026", []string{"developers.cloudflare.com"}},
	}

	searchTools := []struct {
		gw     string
		name   string
		vendor string
	}{
		{"exa_web_search", "exa_web_search", "Exa"},
		{"keenable_web_search", "keenable_web_search", "Keenable"},
	}
	for _, t := range searchTools {
		for _, q := range queries {
			cs = append(cs, Case{
				ID: t.name + "/" + q.id, Group: "search", Vendor: t.vendor, Tool: t.name,
				Gateway: t.gw, Args: map[string]any{"query": q.q}, Want: q.want,
			})
		}
	}

	// 匿名 REST 搜索：Keenable（本机直连；AnySearch 已下线）
	for _, q := range queries {
		cs = append(cs, Case{
			ID: "keenable_web_search/" + q.id, Group: "search", Vendor: "Keenable", Tool: "keenable_web_search",
			Method: "POST", URL: "https://api.keenable.ai/v1/search/public",
			Headers: map[string]string{"X-Keenable-Title": "mcp-worker-eval"},
			Body:    map[string]any{"query": q.q, "max_results": 5, "mode": "pro", "snippet_max_length": 1000},
			Want:    q.want,
		})
	}

	// 抓取能力：两个工具 × 3 个 URL
	fetchURLs := []struct {
		id, u, want string
	}{
		{"cfwasm", "https://developers.cloudflare.com/workers/runtime-apis/webassembly/", "WebAssembly"},
		{"go127", "https://go.dev/doc/go1.27", "Go 1.27"},
		{"example", "https://example.com", "Example Domain"},
	}
	for _, u := range fetchURLs {
		cs = append(cs,
			Case{ID: "web_fetch/" + u.id, Group: "fetch", Vendor: "Keenable", Tool: "web_fetch",
				Gateway: "web_fetch", Args: map[string]any{"url": u.u}, Want: []string{u.want}},
			Case{ID: "keenable_fetch/" + u.id, Group: "fetch", Vendor: "Keenable", Tool: "keenable_fetch",
				Method: "GET", URL: "https://api.keenable.ai/v1/fetch/public?url=" + u.u + "&live=true",
				Headers: map[string]string{"X-Keenable-Title": "mcp-worker-eval"}, Want: []string{u.want}},
		)
	}

	// Keenable 其余能力：realtime / site 过滤 / 日期过滤 / MCP 两工具
	cs = append(cs,
		Case{ID: "keenable_realtime", Group: "extra", Vendor: "Keenable", Tool: "search(mode=realtime)",
			Method: "POST", URL: "https://api.keenable.ai/v1/search/public",
			Headers: map[string]string{"X-Keenable-Title": "mcp-worker-eval"},
			Body:    map[string]any{"query": "Cloudflare Workers changelog", "max_results": 3, "mode": "realtime"},
			Want:    []string{"developers.cloudflare.com"}},
		Case{ID: "keenable_site_filter", Group: "extra", Vendor: "Keenable", Tool: "search(site)",
			Method: "POST", URL: "https://api.keenable.ai/v1/search/public",
			Headers: map[string]string{"X-Keenable-Title": "mcp-worker-eval"},
			Body:    map[string]any{"query": "DS923+ memory", "max_results": 3, "site": "synology.com"},
			Want:    []string{"synology.com"}},
		Case{ID: "keenable_date_filter", Group: "extra", Vendor: "Keenable", Tool: "search(published_after)",
			Method: "POST", URL: "https://api.keenable.ai/v1/search/public",
			Headers: map[string]string{"X-Keenable-Title": "mcp-worker-eval"},
			Body:    map[string]any{"query": "AI search API", "max_results": 3, "published_after": "2026-10-01"}},
		Case{ID: "keenable_mcp/search", Group: "mcp-extra", Vendor: "Keenable", Tool: "keenable_web_search",
			Method: "MCP", URL: "https://api.keenable.ai/mcp",
			Body: map[string]any{"query": "Go 1.27 release notes", "max_results": 3}, Want: []string{"go.dev"}},
		Case{ID: "keenable_mcp/fetch", Group: "mcp-extra", Vendor: "Keenable", Tool: "fetch_page_content",
			Method: "MCP", URL: "https://api.keenable.ai/mcp",
			Body: map[string]any{"url": "https://example.com", "max_chars": 500}, Want: []string{"Example"}},
	)

	// Context7：REST 一次检索 + MCP 两步
	cs = append(cs,
		Case{ID: "context7_rest/search", Group: "docs", Vendor: "Context7", Tool: "v3 search",
			Method: "GET", URL: "https://context7.com/api/v3/search?query=next.js%20streaming%20route%20handler&type=json",
			Want: []string{"nextjs.org"}},
		Case{ID: "context7_mcp/resolve", Group: "docs", Vendor: "Context7", Tool: "resolve-library-id",
			Method: "MCP", URL: "https://mcp.context7.com/mcp",
			Body: map[string]any{"libraryName": "next.js", "query": "streaming route handler"},
			Want: []string{"/vercel/next.js"}},
		Case{ID: "context7_v2/search", Group: "docs", Vendor: "Context7", Tool: "v2 search",
			Method: "GET", URL: "https://context7.com/api/v2/search?query=next.js&type=json",
			Want: []string{"/vercel/next.js"}},
		// Exa 托管 MCP：官方声明免 Key，只有 agent_run 要鉴权。
		Case{ID: "exa_mcp/search", Group: "extra", Vendor: "Exa", Tool: "exa_web_search",
			Method: "MCP", URL: "https://mcp.exa.ai/mcp",
			Body: map[string]any{"query": "Go 1.27 release notes", "numResults": 5}, Want: []string{"go.dev"}},
		Case{ID: "context7_mcp/query", Group: "docs", Vendor: "Context7", Tool: "query-docs",
			Method: "MCP", URL: "https://mcp.context7.com/mcp",
			Body: map[string]any{"libraryId": "/vercel/next.js", "query": "streaming route handler"}, Want: []string{"streaming"}},
	)

	// DeepWiki：三个工具全测
	cs = append(cs,
		Case{ID: "deepwiki/structure", Group: "repo", Vendor: "DeepWiki", Tool: "read_wiki_structure",
			Method: "MCP", URL: "https://mcp.deepwiki.com/mcp",
			Body: map[string]any{"repoName": "golang/go"}, Want: []string{"Goroutine"}},
		Case{ID: "deepwiki/contents", Group: "repo", Vendor: "DeepWiki", Tool: "read_wiki_contents",
			Method: "MCP", URL: "https://mcp.deepwiki.com/mcp",
			Body: map[string]any{"repoName": "golang/go"}, Want: []string{"Go"}},
		Case{ID: "deepwiki/ask", Group: "repo", Vendor: "DeepWiki", Tool: "ask_wiki_question",
			Method: "MCP", URL: "https://mcp.deepwiki.com/mcp",
			Body: map[string]any{"repoName": "golang/go", "question": "How does the goroutine scheduler work?"},
			Want: []string{"goroutine", "scheduler", "P", "M"}},
	)

	// Cloudflare Docs：两个工具
	cs = append(cs,
		Case{ID: "cfdocs/search", Group: "cfspecific", Vendor: "Cloudflare Docs", Tool: "search_cloudflare_documentation",
			Method: "MCP", URL: "https://docs.mcp.cloudflare.com/mcp",
			Body: map[string]any{"query": "Durable Objects alarm limits"}, Want: []string{"Durable Objects"}},
		Case{ID: "cfdocs/migrate", Group: "cfspecific", Vendor: "Cloudflare Docs", Tool: "migrate_pages_to_workers_guide",
			Method: "MCP", URL: "https://docs.mcp.cloudflare.com/mcp",
			Body: map[string]any{}, Want: []string{"Pages", "Workers"}},
	)

	return cs
}

// 执行

func runCase(c Case) Result {
	r := Result{ID: c.ID, Group: c.Group, Vendor: c.Vendor, Tool: c.Tool, Want: strings.Join(c.Want, "|")}
	start := time.Now()

	var bodyText string
	var status int
	var err error

	switch {
	case c.Gateway != "":
		status, bodyText, err = callGateway(c.Gateway, c.Args)
	case c.Method == "MCP":
		bodyMap, _ := c.Body.(map[string]any)
		status, bodyText, err = callMCPTool(c.URL, mcpToolNames[c.ID], bodyMap)
	case c.Method == "POST":
		status, bodyText, err = callHTTP("POST", c.URL, c.Body, c.Headers)
	case c.Method == "GET":
		status, bodyText, err = callHTTP("GET", c.URL, nil, c.Headers)
	default:
		err = fmt.Errorf("bad case")
	}

	r.Ms = time.Since(start).Milliseconds()
	r.Status = status
	r.Bytes = len(bodyText)
	if err != nil {
		r.Err = truncate(err.Error(), 120)
		return r
	}

	text := unwrapText(bodyText)
	r.Status = status
	if status < 200 || status >= 300 {
		r.Err = fmt.Sprintf("HTTP %d", status)
		return r
	}
	if strings.Contains(bodyText, `"isError":true`) {
		r.Err = "tool error: " + truncate(firstNonSpace(text), 100)
		return r
	}
	if strings.TrimSpace(text) == "" {
		r.Err = "empty body"
		return r
	}
	r.OK = true

	urls := uniq(urlRe.FindAllString(text, -1))
	r.URLs = len(urls)
	if len(urls) > 0 {
		r.TopHost = hostOf(urls[0])
	}
	if len(c.Want) > 0 {
		low := strings.ToLower(text)
		for _, w := range c.Want {
			if strings.Contains(low, strings.ToLower(w)) {
				r.Hit = true
				break
			}
		}
	}
	if c.MinBytes > 0 && len(text) < c.MinBytes {
		r.OK = false
		r.Err = fmt.Sprintf("too short (%d < %d)", len(text), c.MinBytes)
	}
	r.Sample = truncate(firstNonSpace(text), 160)
	return r
}

func callGateway(tool string, args map[string]any) (int, string, error) {
	payload := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args},
	}
	raw, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", gatewayURL, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+ownerKey)
	req.Header.Set("Accept", "application/json, text/event-stream")
	return do(req, 110*time.Second)
}

// mcpToolNames：MCP 直连 case 的 ID → 上游工具名。
var mcpToolNames = map[string]string{
	"keenable_mcp/search":  "keenable_web_search",
	"keenable_mcp/fetch":   "fetch_page_content",
	"exa_mcp/search":       "exa_web_search",
	"context7_mcp/resolve": "resolve-library-id",
	"context7_mcp/query":   "query-docs",
	"deepwiki/structure":   "read_wiki_structure",
	"deepwiki/contents":    "read_wiki_contents",
	"deepwiki/ask":         "ask_wiki_question",
	"cfdocs/search":        "search_cloudflare_documentation",
	"cfdocs/migrate":       "migrate_pages_to_workers_guide",
}

// callMCPTool 真实调用；name 由 case 的 Tool 字段给出。
func callMCPTool(endpoint, name string, args map[string]any) (int, string, error) {
	payload := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args},
	}
	raw, _ := json.Marshal(payload)
	req, _ := http.NewRequest("POST", endpoint, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	return do(req, 110*time.Second)
}

func callHTTP(method, url string, body any, headers map[string]string) (int, string, error) {
	var rdr io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rdr = bytes.NewReader(raw)
	}
	req, _ := http.NewRequest(method, url, rdr)
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	return do(req, 60*time.Second)
}

func do(req *http.Request, timeout time.Duration) (int, string, error) {
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 12<<20))
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(b), nil
}

// unwrapText 网关响应是 {result:{content:[{text:"<json>"}]}}；剥出里面那层
// JSON 字符串再统一做命中判断。原生 MCP 的 SSE 也取 data: 行。
func unwrapText(body string) string {
	var outer map[string]any
	if json.Unmarshal([]byte(body), &outer) == nil {
		if res, ok := outer["result"].(map[string]any); ok {
			if cs, ok := res["content"].([]any); ok && len(cs) > 0 {
				if m, ok := cs[0].(map[string]any); ok {
					if s, ok := m["text"].(string); ok {
						return s
					}
				}
			}
		}
	}
	if strings.HasPrefix(strings.TrimSpace(body), "event:") || strings.Contains(body, "\ndata: ") {
		var last string
		for _, line := range strings.Split(body, "\n") {
			line = strings.TrimRight(line, "\r")
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" || payload == "[DONE]" {
				continue
			}
			last = payload
			if strings.Contains(payload, `"result"`) || strings.Contains(payload, `"error"`) {
				return payload
			}
		}
		if last != "" {
			return last
		}
	}
	return body
}

func hostOf(u string) string {
	u = strings.TrimPrefix(u, "https://")
	u = strings.TrimPrefix(u, "http://")
	if i := strings.IndexAny(u, "/?#"); i >= 0 {
		u = u[:i]
	}
	return u
}

func uniq(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		s = strings.TrimRight(s, ".,;")
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func firstNonSpace(s string) string {
	s = strings.TrimSpace(s)
	s = strings.ReplaceAll(s, "\n", " ")
	return s
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// 汇总

func summarize(rs []Result) {
	type agg struct {
		n, ok, hit, hitScored int
		lat                   []int64
		bytes                 int
		fails                 []string
	}
	m := map[string]*agg{}
	for _, r := range rs {
		key := r.Vendor + " / " + r.Tool
		a := m[key]
		if a == nil {
			a = &agg{}
			m[key] = a
		}
		a.n++
		if r.OK {
			a.ok++
		} else {
			a.fails = append(a.fails, r.ID)
		}
		if r.Want != "" {
			a.hitScored++
			if r.Hit {
				a.hit++
			}
		}
		a.lat = append(a.lat, r.Ms)
		a.bytes += r.Bytes
	}

	fmt.Printf("%-42s %5s %5s %7s %8s %7s  %s\n", "厂商 / 工具", "n", "ok", "hit", "p50ms", "avgKB", "失败")
	fmt.Println(strings.Repeat("-", 110))
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		a := m[k]
		sort.Slice(a.lat, func(i, j int) bool { return a.lat[i] < a.lat[j] })
		p50 := a.lat[len(a.lat)/2]
		hitStr := "-"
		if a.hitScored > 0 {
			hitStr = fmt.Sprintf("%d/%d", a.hit, a.hitScored)
		}
		fails := ""
		if len(a.fails) > 0 {
			fails = strings.Join(a.fails, ",")
			if len(fails) > 30 {
				fails = fails[:30] + "…"
			}
		}
		fmt.Printf("%-42s %5d %5d %7s %7dms %7.1f  %s\n", k, a.n, a.ok, hitStr, p50, float64(a.bytes)/float64(a.n)/1024, fails)
	}
}
