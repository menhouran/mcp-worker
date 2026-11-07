// polyglot-eval：多语言 / 多角度 query 的搜索质量实测。
// 语言（英/中/日/混合）× 问法（关键词/完整问句/口语）× 角度（事实/代码/报错/对比/时效/教程）。
// 判分同 qualityeval。

package main

import (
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

func getEnv(key, fallback string) string {
	if val := os.Getenv(key); val != "" {
		return val
	}
	return fallback
}

var ownerKey = os.Getenv("MCP_OWNER_KEY")

type PolyCase struct {
	ID        string
	Fact      string // 这道题考的事实（用于分组报告）
	Lang      string // en / zh / ja / mix
	Style     string // keyword / question / colloquial
	Angle     string // fact / code / error / compare / fresh / howto
	Query     string
	Answer    string
	Top1      string
	Canonical []string
}

func polyCases() []PolyCase {
	return []PolyCase{
		// ── 事实 · 英文 · 关键词式（基线，对照 qualityeval）
		{
			ID: "en-kw-fact-go127", Fact: "go127", Lang: "en", Style: "keyword", Angle: "fact",
			Query:  "Go 1.27 release date",
			Answer: `(?i)august 2026`, Top1: `(?i)august 2026`,
			Canonical: []string{"go.dev", "golang.org"},
		},
		// ── 事实 · 英文 · 完整问句
		{
			ID: "en-q-fact-go127", Fact: "go127", Lang: "en", Style: "question", Angle: "fact",
			Query:  "When exactly was Go 1.27 released?",
			Answer: `(?i)august 2026|2026-08-19`, Top1: `(?i)august 2026|2026-08-19`,
			Canonical: []string{"go.dev", "golang.org"},
		},
		// ── 事实 · 英文 · 口语化
		{
			ID: "en-c-fact-go127", Fact: "go127", Lang: "en", Style: "colloquial", Angle: "fact",
			Query:  "so when did go 1.27 actually come out? need the date",
			Answer: `(?i)august 2026|2026-08-19`, Top1: `(?i)august 2026|2026-08-19`,
			Canonical: []string{"go.dev", "golang.org"},
		},
		// ── 事实 · 中文 · 关键词式
		{
			ID: "zh-kw-fact-go127", Fact: "go127", Lang: "zh", Style: "keyword", Angle: "fact",
			Query:     "Go 1.27 发布时间",
			Answer:    `(?i)2026 ?年 ?8 ?月|2026-08|8 ?月 ?19`,
			Canonical: []string{"go.dev", "golang.org", "zhihu.com", "cnblogs.com"},
		},
		// ── 事实 · 中文 · 完整问句
		{
			ID: "zh-q-fact-go127", Fact: "go127", Lang: "zh", Style: "question", Angle: "fact",
			Query:     "Go 1.27 是什么时候发布的？",
			Answer:    `(?i)2026 ?年 ?8 ?月|2026-08|8 ?月 ?19`,
			Canonical: []string{"go.dev", "golang.org", "zhihu.com", "cnblogs.com"},
		},
		// ── 事实 · 中文 · 口语化
		{
			ID: "zh-c-fact-go127", Fact: "go127", Lang: "zh", Style: "colloquial", Angle: "fact",
			Query:     "Go 1.27 到底啥时候发布的来着",
			Answer:    `(?i)2026 ?年 ?8 ?月|2026-08|8 ?月 ?19`,
			Canonical: []string{"go.dev", "golang.org", "zhihu.com", "cnblogs.com"},
		},

		// ── 事实 · 日文
		{
			ID: "ja-q-fact-go127", Fact: "go127", Lang: "ja", Style: "question", Angle: "fact",
			Query:     "Go 1.27 のリリース日はいつですか",
			Answer:    `(?i)august 2026|2026-08-19|2026 ?年 ?8 ?月`,
			Canonical: []string{"go.dev", "golang.org"},
		},
		// ── 事实 · 中英混合
		{
			ID: "mix-q-fact-go127", Fact: "go127", Lang: "mix", Style: "question", Angle: "fact",
			Query:     "Go 1.27 release date 是哪天 published？",
			Answer:    `(?i)august 2026|2026-08-19`,
			Canonical: []string{"go.dev", "golang.org"},
		},

		// ── 代码角度 · 英文问句
		{
			ID: "en-q-code-tokio", Fact: "tokio", Lang: "en", Style: "question", Angle: "code",
			Query:     "Why does tokio::spawn require the future to be Send?",
			Answer:    `(?i)\bSend\b`,
			Canonical: []string{"tokio.rs", "docs.rs"},
		},
		// ── 代码角度 · 中文问句
		{
			ID: "zh-q-code-tokio", Fact: "tokio", Lang: "zh", Style: "question", Angle: "code",
			Query:     "为什么 tokio::spawn 要求 future 实现 Send？",
			Answer:    `(?i)\bSend\b`,
			Canonical: []string{"tokio.rs", "docs.rs"},
		},
		// ── 代码角度 · 口语化中文
		{
			ID: "zh-c-code-tokio", Fact: "tokio", Lang: "zh", Style: "colloquial", Angle: "code",
			Query:     "tokio spawn 报 Send 不满足是咋回事",
			Answer:    `(?i)\bSend\b`,
			Canonical: []string{"tokio.rs", "docs.rs"},
		},

		// ── 报错角度 · 英文
		{
			ID: "en-q-error-tokio", Fact: "tokio", Lang: "en", Style: "question", Angle: "error",
			Query:     "error: future cannot be sent between threads safely tokio spawn how to fix",
			Answer:    `(?i)\bSend\b`,
			Canonical: []string{"tokio.rs", "docs.rs", "github.com"},
		},
		// ── 报错角度 · 中文
		{
			ID: "zh-q-error-tokio", Fact: "tokio", Lang: "zh", Style: "question", Angle: "error",
			Query:     "tokio spawn 编译报 future 不能在线程间安全发送 怎么解决",
			Answer:    `(?i)\bSend\b`,
			Canonical: []string{"tokio.rs", "docs.rs", "github.com"},
		},

		// ── 对比角度 · 英文
		{
			ID: "en-q-compare-ds923", Fact: "ds923", Lang: "en", Style: "question", Angle: "compare",
			Query:     "Compare Synology DS923+ and DS423+ maximum memory capacity",
			Answer:    `(?i)\b32 ?GB\b`,
			Canonical: []string{"synology.com", "synology.cn"},
		},
		// ── 对比角度 · 中文
		{
			ID: "zh-q-compare-ds923", Fact: "ds923", Lang: "zh", Style: "question", Angle: "compare",
			Query:     "群晖 DS923+ 和 DS423+ 内存上限分别是多少 对比一下",
			Answer:    `(?i)\b32 ?GB\b`,
			Canonical: []string{"synology.com", "synology.cn"},
		},
		// ── 对比角度 · 口语化中文
		{
			ID: "zh-c-compare-ds923", Fact: "ds923", Lang: "zh", Style: "colloquial", Angle: "compare",
			Query:     "DS923+ 和 DS423+ 能插到多大的内存啊",
			Answer:    `(?i)\b32 ?GB\b`,
			Canonical: []string{"synology.com", "synology.cn"},
		},

		// ── 时效角度 · 英文
		{
			ID: "en-q-fresh-do", Fact: "do-cpu", Lang: "en", Style: "question", Angle: "fresh",
			Query:     "What is the current Cloudflare Durable Objects CPU time limit per request right now?",
			Answer:    `(?i)30 ?seconds?`,
			Canonical: []string{"developers.cloudflare.com"},
		},
		// ── 时效角度 · 中文
		{
			ID: "zh-q-fresh-do", Fact: "do-cpu", Lang: "zh", Style: "question", Angle: "fresh",
			Query:     "Cloudflare Durable Objects 单次请求的 CPU 时长上限目前是多少",
			Answer:    `(?i)30 ?秒|30 ?seconds?`,
			Canonical: []string{"developers.cloudflare.com"},
		},

		// ── 教程角度 · 中文
		{
			ID: "zh-q-howto-openwrt", Fact: "openwrt", Lang: "zh", Style: "question", Angle: "howto",
			Query:     "OpenWrt 24.10 正式版是什么时候发布的 现在刷哪个版本",
			Answer:    `(?i)february 2025|2025-02-06|2025 ?年 ?2 ?月`,
			Canonical: []string{"openwrt.org"},
		},
		// ── 教程角度 · 英文
		{
			ID: "en-q-howto-openwrt", Fact: "openwrt", Lang: "en", Style: "question", Angle: "howto",
			Query:     "Which OpenWrt 24.10 release should I flash and when did it come out?",
			Answer:    `(?i)february 2025|2025-02-06`,
			Canonical: []string{"openwrt.org"},
		},
	}
}

var contentFarms = []string{
	"csdn.net", "baijiahao.baidu.com", "51cto.com", "jianshu.com",
	"sohu.com", "toutiao.com", "360doc.com", "docin.com", "cnblogs.com",
}

type Result struct {
	ID     string  `json:"id"`
	Fact   string  `json:"fact"`
	Lang   string  `json:"lang"`
	Style  string  `json:"style"`
	Angle  string  `json:"angle"`
	Tool   string  `json:"tool"`
	OK     bool    `json:"ok"`
	Ms     int64   `json:"ms"`
	Bytes  int     `json:"bytes"`
	Answer bool    `json:"answer"`
	Top1   bool    `json:"top1"`
	Canon  bool    `json:"canon"`
	Noise  int     `json:"noise"`
	Score  float64 `json:"score"`
	Err    string  `json:"err,omitempty"`
}

type vendor struct {
	Name   string
	Tool   string
	Direct string
	Body   func(q string) map[string]any
}

func vendors() []vendor {
	return []vendor{
		{Name: "exa", Tool: "exa_web_search"},
		{
			Name:   "keenable",
			Direct: "https://api.keenable.ai/v1/search/public",
			Body: func(q string) map[string]any {
				return map[string]any{"query": q, "max_results": 8, "mode": "pro", "snippet_max_length": 1200}
			},
		},
	}
}

func main() {
	flag.Parse()
	if ownerKey == "" {
		fmt.Fprintln(os.Stderr, "MCP_OWNER_KEY 未设置")
		os.Exit(1)
	}
	c := &client{http: &http.Client{Timeout: 90 * time.Second}}
	var results []Result
	for _, pc := range polyCases() {
		for _, v := range vendors() {
			r := c.run(pc, v)
			results = append(results, r)
			fmt.Printf("%-24s %-10s %-9s %6dms %8dB ans=%-5s top1=%-5s canon=%-5s noise=%d score=%.2f\n",
				r.ID, r.Tool, langStyle(r.Lang, r.Style), r.Ms, r.Bytes,
				mark(r.Answer), mark(r.Top1), mark(r.Canon), r.Noise, r.Score)
			time.Sleep(300 * time.Millisecond)
		}
	}
	out := filepath.Join(os.TempDir(), fmt.Sprintf("polyglot-eval-%d.jsonl", time.Now().Unix()))
	if f, err := os.Create(out); err == nil {
		defer f.Close()
		enc := json.NewEncoder(f)
		for _, r := range results {
			enc.Encode(r)
		}
		fmt.Println("\nraw:", out)
	}
	report(results)
}

func langStyle(lang, style string) string {
	return lang + "/" + style[:3]
}

func mark(b bool) string {
	if b {
		return "true"
	}
	return "false"
}

// report 按三个维度分别汇总：工具 / 语言 / 问法。
func report(results []Result) {
	fmt.Println()
	group := func(title string, key func(Result) string) {
		type aggT struct {
			n, ok, ans, top1, canon int
			sum                     float64
			ms                      []int64
		}
		agg := map[string]*aggT{}
		for _, r := range results {
			k := key(r)
			a := agg[k]
			if a == nil {
				a = &aggT{}
				agg[k] = a
			}
			a.n++
			if r.OK {
				a.ok++
			}
			if r.Answer {
				a.ans++
			}
			if r.Top1 {
				a.top1++
			}
			if r.Canon {
				a.canon++
			}
			a.sum += r.Score
			if r.Ms > 0 {
				a.ms = append(a.ms, r.Ms)
			}
		}
		fmt.Printf("\n== %s ==\n%-16s %4s %5s %6s %6s %7s %9s %8s\n", title, "group", "n", "ok", "ans", "top1", "canon", "avgScore", "p50ms")
		keys := make([]string, 0, len(agg))
		for k := range agg {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			a := agg[k]
			sort.Slice(a.ms, func(i, j int) bool { return a.ms[i] < a.ms[j] })
			p50 := int64(0)
			if len(a.ms) > 0 {
				p50 = a.ms[len(a.ms)/2]
			}
			fmt.Printf("%-16s %4d %5d %6d %6d %7d %9.2f %8d\n",
				k, a.n, a.ok, a.ans, a.top1, a.canon, a.sum/float64(a.n), p50)
		}
	}
	group("按工具", func(r Result) string { return r.Tool })
	group("按语言", func(r Result) string { return r.Lang })
	group("按问法", func(r Result) string { return r.Style })
	group("按角度", func(r Result) string { return r.Angle })
}

type client struct {
	http *http.Client
}

func (c *client) run(pc PolyCase, v vendor) Result {
	r := Result{ID: pc.ID, Fact: pc.Fact, Lang: pc.Lang, Style: pc.Style, Angle: pc.Angle, Tool: v.Name}
	var text string
	var ms int64
	var err error
	if v.Tool != "" {
		var b int
		text, b, ms, err = c.gatewayCall(v.Tool, map[string]any{"query": pc.Query})
		r.Bytes = b
	} else {
		payload, _ := json.Marshal(v.Body(pc.Query))
		req, _ := http.NewRequest("POST", v.Direct, bytes.NewReader(payload))
		req.Header.Set("content-type", "application/json")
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
			} else {
				text = string(raw)
			}
		}
	}
	r.Ms, r.OK = ms, err == nil
	if err != nil {
		r.Err = err.Error()
		return r
	}
	// 判分口径与 examples/evals/qualityeval 的搜索分支一致：直接对原始 JSON 判分，不做展平。
	// 原因：展平会把「最长的那个字段」单独拎出来，域名字段与日期字段随之丢失，
	// 导致 Tavily 权威域名误判为 0、日期题误判为未作答。
	r.Answer = matchAny(pc.Answer, text)
	head := text
	if len(head) > 2000 {
		head = head[:2000]
	}
	if pc.Top1 != "" {
		r.Top1 = matchAny(pc.Top1, head)
	} else {
		r.Top1 = r.Answer
	}
	low := strings.ToLower(text)
	for _, h := range pc.Canonical {
		if strings.Contains(low, h) {
			r.Canon = true
			break
		}
	}
	for _, f := range contentFarms {
		r.Noise += strings.Count(low, f)
	}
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
	return r
}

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
	var env struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &env); err != nil {
		return string(raw), len(raw), ms, nil
	}
	if env.Error != nil {
		return "", len(raw), ms, fmt.Errorf("rpc: %s", env.Error.Message)
	}
	if len(env.Result.Content) == 0 {
		return string(raw), len(raw), ms, nil
	}
	text := env.Result.Content[0].Text
	var wrapper struct {
		Data json.RawMessage `json:"data"`
	}
	if json.Unmarshal([]byte(text), &wrapper) == nil && len(wrapper.Data) > 0 {
		return string(wrapper.Data), len(raw), ms, nil
	}
	return text, len(raw), ms, nil
}

func matchAny(pattern, text string) bool {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(text)
}
