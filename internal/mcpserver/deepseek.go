// DeepSeek Search / Fetch API 兼容端点（POST /search、/fetch，Bearer 鉴权）。
// search 响应每条必须含 title/url/snippet；fetch 必须有 content。
// 错误体 OpenAI 风格，HTTP 状态码承载语义。
// 与 MCP 工具共用上游与 key 池，但信封不同：这里投影成 DeepSeek 字段。
package mcpserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

const (
	// deepseekSearchPath / deepseekFetchPath 是 harness 拼接出的两个端点：
	// searchBaseURL 去掉尾斜杠后追加 /search，fetchBaseURL 追加 /fetch。
	deepseekSearchPath = "/v1/tools/search"
	deepseekFetchPath  = "/v1/tools/fetch"

	// dsDefaultCount / dsMaxCount 对齐官方 SearchRequest：默认 10，范围 1~50。
	dsDefaultCount = 10
	dsMaxCount     = 50

	// dsQueryRunes 是官方 query 上限（1~128 Unicode 码点）。
	dsQueryRunes = 128

	// dsSnippetRunes / dsSummaryRunes 对齐官方字段说明：snippet 100~200 字符，
	// summary 600~800 字符。Exa 只给 highlights，这两种摘要都由它截出来。
	dsSnippetRunes = 200
	dsSummaryRunes = 800

	// dsContentRunes 是 need_content=true 时每条正文的上限。该 harness 恒发送
	// need_content=false，此分支只服务其他 DeepSeek 兼容客户端。
	dsContentRunes = 4000

	// dsFetchURLMax 是官方 fetch 请求的 url 上限（8192 字符）。
	dsFetchURLMax = 8192

	// dsMaxRerank 是官方 rerank_score 的上界（0~3，≥1.5 视为优质）。
	dsMaxRerank = 3.0
)

// dsError 是一次 DeepSeek 兼容响应的失败：HTTP 状态码 + OpenAI 风格错误码。
type dsError struct {
	status int
	code   string
	msg    string
}

func (e *dsError) Error() string { return e.msg }

// dsFail 按 DeepSeek 的错误信封写出失败响应。
func dsFail(w http.ResponseWriter, e *dsError) {
	body, err := marshalJSON(map[string]any{
		"error": map[string]any{
			"message": e.msg,
			"type":    "invalid_request_error",
			"param":   nil,
			"code":    e.code,
		},
	})
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, `{"error":{"message":"内部错误","type":"api_error"}}`)
		return
	}
	writeJSON(w, e.status, string(body))
}

func dsBadRequest(msg, code string) *dsError {
	return &dsError{status: http.StatusBadRequest, code: code, msg: msg}
}

// dsReadBody 读并解析 JSON 对象请求体（与 MCP 侧同一条 10 MB 上限）。
func dsReadBody(r *http.Request) (map[string]any, *dsError) {
	if r.ContentLength > maxBody {
		return nil, &dsError{http.StatusRequestEntityTooLarge, "request_too_large", "请求体过大"}
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, dsBadRequest("读取请求体失败", "invalid_json")
	}
	if len(raw) > maxBody {
		return nil, &dsError{http.StatusRequestEntityTooLarge, "request_too_large", "请求体过大"}
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, dsBadRequest("请求体为空", "invalid_json")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil || m == nil {
		return nil, dsBadRequest("请求体必须是 JSON 对象", "invalid_json")
	}
	return m, nil
}

// 搜索

// handleDeepSeekSearch 处理 POST /v1/tools/search：DeepSeek 的请求体落 Exa
// /search，再把 Exa 的 results[].highlights 投影成 DeepSeek 的
// title/url/snippet/summary/date。
func (s *server) handleDeepSeekSearch(w http.ResponseWriter, r *http.Request) {
	if !authorized(r, s.env) {
		dsFail(w, &dsError{http.StatusUnauthorized, "invalid_api_key", "未授权：需要 Bearer <MY_OWN_KEY>"})
		return
	}
	body, derr := dsReadBody(r)
	if derr != nil {
		dsFail(w, derr)
		return
	}

	query, _ := body["query"].(string)
	query = strings.TrimSpace(query)
	if query == "" {
		dsFail(w, dsBadRequest("query 不能为空", "invalid_query"))
		return
	}
	if len([]rune(query)) > dsQueryRunes {
		dsFail(w, dsBadRequest("query 超过 128 个字符", "invalid_query"))
		return
	}

	count := int64(dsDefaultCount)
	if n, ok := numberField(body, "count"); ok {
		count = n
	}
	if count < 1 {
		count = 1
	}
	if count > dsMaxCount {
		count = dsMaxCount
	}
	needContent, _ := body["need_content"].(bool)

	cleaned, filters := dsParseQuery(query)
	if strings.TrimSpace(cleaned) == "" {
		dsFail(w, dsBadRequest("query 去掉站内过滤后为空", "invalid_query"))
		return
	}

	contents := map[string]any{
		"highlights": map[string]any{"dynamic": true, "verbosity": "medium"},
	}
	if needContent {
		contents["text"] = map[string]any{"maxCharacters": dsContentRunes}
	}
	exaBody := map[string]any{
		"query":      cleaned,
		"numResults": count,
		"type":       "lite",
		"moderation": false,
		"contents":   contents,
	}
	filters.apply(exaBody)

	v, err := keyRetry(s.env, "EXA_API_KEY", 3, func(key string) (any, error) {
		return fetchJSON(r.Context(), s.doer, "https://api.exa.ai/search",
			jsonPost(exaBody, map[string]string{
				"x-api-key": key,
				"Exa-Beta":  "dynamic-highlights-2026-08-28",
			}))
	})
	if err != nil {
		dsFail(w, dsUpstreamError(err))
		return
	}

	results, derr := dsMapSearchResults(v, needContent)
	if derr != nil {
		dsFail(w, derr)
		return
	}
	out, err := marshalJSON(map[string]any{"results": results})
	if err != nil {
		dsFail(w, &dsError{http.StatusInternalServerError, "internal_error", "响应序列化失败"})
		return
	}
	writeJSON(w, http.StatusOK, string(out))
}

// dsMapSearchResults 把 Exa /search 的结果投影成 DeepSeek 的 results 数组。
// 没有 highlights 的结果直接丢弃：snippet 是必需字段，编不出来就是坏结果。
func dsMapSearchResults(v any, needContent bool) ([]any, *dsError) {
	m, ok := v.(map[string]any)
	if !ok {
		return nil, &dsError{http.StatusBadGateway, "upstream_error", "检索响应结构异常"}
	}
	raw, _ := m["results"].([]any)
	out := make([]any, 0, len(raw))
	for _, item := range raw {
		rm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		link, _ := rm["url"].(string)
		link = strings.TrimSpace(link)
		if link == "" {
			continue
		}
		highlights := dsHighlights(rm)
		if len(highlights) == 0 {
			continue
		}
		title, _ := rm["title"].(string)
		host := dsHostOf(link)
		if strings.TrimSpace(title) == "" {
			title = host
		}
		snippet := truncateRunes(dsCollapseSpace(highlights[0]), dsSnippetRunes)
		summary := truncateRunes(dsCollapseSpace(strings.Join(highlights, " ")), dsSummaryRunes)
		if summary == "" {
			summary = snippet
		}
		entry := map[string]any{
			"title":        title,
			"url":          link,
			"snippet":      snippet,
			"summary":      summary,
			"content":      "",
			"site_name":    host,
			"site_icon":    nil,
			"date":         dsDate(rm["publishedDate"]),
			"rerank_score": dsRerank(rm["score"]),
			"authority":    -1,
		}
		if needContent {
			if text, _ := rm["text"].(string); strings.TrimSpace(text) != "" {
				entry["content"] = truncateRunes(text, dsContentRunes)
			}
		}
		out = append(out, entry)
	}
	return out, nil
}

// dsHighlights 取 Exa 结果里 highlights 的字符串数组（官方摘要只回这一种）。
func dsHighlights(m map[string]any) []string {
	raw, _ := m["highlights"].([]any)
	if len(raw) == 0 {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, h := range raw {
		if s, ok := h.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, s)
		}
	}
	return out
}

// dsCollapseSpace 把连续空白压成一个空格：highlights 是带换行的 Markdown 片段，
// 直接写入 snippet 会使 harness 的卡片渲染出大量空行。
func dsCollapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// dsHostOf 取 URL 的主机名（去掉 www.），用作 site_name 与 title 的默认回退值。
func dsHostOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
}

// dsDate 把 Exa 的 publishedDate 转成 DeepSeek 的 date 字段：没有就是 null。
func dsDate(v any) any {
	s, ok := v.(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

// dsRerank 把 Exa 的 0~1 相关度线性映射到 DeepSeek 的 0~3 分制（≥1.5 即优质）。
func dsRerank(v any) float64 {
	f, ok := dsFloat(v)
	if !ok {
		return 0
	}
	score := f * dsMaxRerank
	if score < 0 {
		score = 0
	}
	if score > dsMaxRerank {
		score = dsMaxRerank
	}
	return math.Round(score*100) / 100
}

func dsFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := strconv.ParseFloat(x.String(), 64)
		return f, err == nil
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

// 站内过滤语法翻译：DeepSeek 的 site:/after:/before: 映射到 Exa 的
// includeDomains / excludeDomains / startPublishedDate / endPublishedDate。
// lang: 与双引号短语原样保留。

// dsFilters 是一次搜索翻译出来的结构化过滤条件。
type dsFilters struct {
	includeDomains []string
	excludeDomains []string
	startPublished string
	endPublished   string
}

// apply 把过滤条件写进 Exa 请求体（空值不写，保持上游默认）。
func (f dsFilters) apply(body map[string]any) {
	if len(f.includeDomains) > 0 {
		body["includeDomains"] = f.includeDomains
	}
	if len(f.excludeDomains) > 0 {
		body["excludeDomains"] = f.excludeDomains
	}
	if f.startPublished != "" {
		body["startPublishedDate"] = f.startPublished
	}
	if f.endPublished != "" {
		body["endPublishedDate"] = f.endPublished
	}
}

// dsParseQuery 切词并摘掉可用结构化参数表达的过滤词。
func dsParseQuery(raw string) (string, dsFilters) {
	var f dsFilters
	kept := make([]string, 0, 8)
	for _, tok := range dsSplitQuery(raw) {
		lower := strings.ToLower(tok)
		switch {
		case strings.HasPrefix(lower, "-site:"):
			if d := dsDomain(tok[len("-site:"):]); d != "" {
				f.excludeDomains = append(f.excludeDomains, d)
				continue
			}
		case strings.HasPrefix(lower, "site:"):
			if d := dsDomain(tok[len("site:"):]); d != "" {
				f.includeDomains = append(f.includeDomains, d)
				continue
			}
		case strings.HasPrefix(lower, "after:"):
			if d, ok := dsDateBound(tok[len("after:"):]); ok {
				f.startPublished = d
				continue
			}
		case strings.HasPrefix(lower, "before:"):
			if d, ok := dsDateBound(tok[len("before:"):]); ok {
				f.endPublished = d
				continue
			}
		}
		kept = append(kept, tok)
	}
	return strings.Join(kept, " "), f
}

// dsSplitQuery 按空白切词，双引号内的内容整体算一个词（引号保留）。
func dsSplitQuery(q string) []string {
	tokens := make([]string, 0, 8)
	var cur strings.Builder
	inQuote := false
	for _, r := range q {
		switch {
		case r == 0x22: // 双引号：toggle，不切词
			inQuote = !inQuote
			cur.WriteRune(r)
		case !inQuote && unicode.IsSpace(r):
			if cur.Len() > 0 {
				tokens = append(tokens, cur.String())
				cur.Reset()
			}
		default:
			cur.WriteRune(r)
		}
	}
	if cur.Len() > 0 {
		tokens = append(tokens, cur.String())
	}
	return tokens
}

// dsDomain 从 site: 的值里取纯域名（容忍 scheme 与路径）。
func dsDomain(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if strings.Contains(s, "://") {
		if u, err := url.Parse(s); err == nil {
			s = u.Host
		}
	}
	if i := strings.IndexAny(s, "/?#"); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimPrefix(strings.ToLower(s), "www.")
	if s == "" || strings.ContainsAny(s, " \t\n") {
		return ""
	}
	return s
}

// dsDateBound 把 after:/before: 的 YYYY、YYYY-MM、YYYY-MM-DD 补成 Exa 要求的
// ISO 8601 时间戳；认不出来就返回 false，由调用方把该词留在查询里。
func dsDateBound(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	switch len(s) {
	case 4:
		if !dsAllDigits(s) {
			return "", false
		}
		return s + "-01-01T00:00:00.000Z", true
	case 7:
		if !dsAllDigits(s[:4]) || s[4] != '-' || !dsAllDigits(s[5:]) {
			return "", false
		}
		return s + "-01T00:00:00.000Z", true
	case 10:
		if !dsAllDigits(s[:4]) || s[4] != '-' || !dsAllDigits(s[5:7]) || s[7] != '-' || !dsAllDigits(s[8:]) {
			return "", false
		}
		return s + "T00:00:00.000Z", true
	}
	return "", false
}

func dsAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// 抓取

// handleDeepSeekFetch 处理 POST /v1/tools/fetch：DeepSeek 的 {url} 落 Exa
// /contents，回 {title, content}。
func (s *server) handleDeepSeekFetch(w http.ResponseWriter, r *http.Request) {
	if !authorized(r, s.env) {
		dsFail(w, &dsError{http.StatusUnauthorized, "invalid_api_key", "未授权：需要 Bearer <MY_OWN_KEY>"})
		return
	}
	body, derr := dsReadBody(r)
	if derr != nil {
		dsFail(w, derr)
		return
	}
	raw, _ := body["url"].(string)
	link := strings.TrimSpace(raw)
	if link == "" {
		dsFail(w, dsBadRequest("url 不能为空", "invalid_url"))
		return
	}
	if len(link) > dsFetchURLMax {
		dsFail(w, dsBadRequest("url 超过 8192 个字符", "invalid_url"))
		return
	}
	parsed, err := url.Parse(link)
	if err != nil || parsed.Host == "" {
		dsFail(w, dsBadRequest("url 必须带 host 的 http/https 地址", "invalid_url"))
		return
	}
	if parsed.User != nil {
		dsFail(w, dsBadRequest("url 不能带用户名密码", "invalid_url"))
		return
	}
	if err := requirePublicURL(link); err != nil {
		dsFail(w, dsBadRequest(err.Error(), "invalid_url"))
		return
	}

	v, err := webFetch(r.Context(), map[string]any{"urls": []string{link}}, s.env, s.doer)
	if err != nil {
		dsFail(w, dsFetchError(err))
		return
	}
	resp, _ := v.(map[string]any)
	payload, _ := resp["data"].(map[string]any)
	content, _ := payload["markdown"].(string)
	if strings.TrimSpace(content) == "" {
		dsFail(w, &dsError{http.StatusNotFound, "content_unavailable", "未取到可用正文：" + link})
		return
	}
	title := ""
	if meta, ok := payload["metadata"].(map[string]any); ok {
		title, _ = meta["title"].(string)
	}
	out, err := marshalJSON(map[string]any{"title": title, "content": content})
	if err != nil {
		dsFail(w, &dsError{http.StatusInternalServerError, "internal_error", "响应序列化失败"})
		return
	}
	writeJSON(w, http.StatusOK, string(out))
}

// 错误映射

// dsUpstreamError 把 Exa 的失败翻成 DeepSeek 的状态码：客户端据此决定是改
// 请求、等一会儿，还是换凭据。
func dsUpstreamError(err error) *dsError {
	var ue *upstreamHTTPError
	if errors.As(err, &ue) {
		switch {
		case ue.Status == http.StatusPaymentRequired:
			return &dsError{http.StatusPaymentRequired, "insufficient_quota", "上游额度不足：" + ue.Error()}
		case ue.Status == http.StatusTooManyRequests:
			return &dsError{http.StatusTooManyRequests, "rate_limit_exceeded", "上游限流：" + ue.Error()}
		case ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden:
			return &dsError{http.StatusBadGateway, "upstream_auth", "上游鉴权失败：" + ue.Error()}
		default:
			return &dsError{http.StatusBadGateway, "upstream_error", "上游失败：" + ue.Error()}
		}
	}
	return &dsError{http.StatusBadGateway, "upstream_error", "上游请求失败：" + err.Error()}
}

// dsFetchError 区分「页面本身取不到」（404，客户端该换 URL）与「上游故障」
// （502，该重试）。Keenable 把取不到正文的情况报成中文错误串，这里按前缀判定。
func dsFetchError(err error) *dsError {
	msg := err.Error()
	if strings.HasPrefix(msg, "页面没有正文") ||
		strings.HasPrefix(msg, "没有读到内容") ||
		strings.HasPrefix(msg, "抓取到的是另一个页面") {
		return &dsError{http.StatusNotFound, "content_unavailable", msg}
	}
	return dsUpstreamError(err)
}
