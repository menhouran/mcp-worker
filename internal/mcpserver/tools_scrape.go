// 正文抓取后端（Keenable /v1/fetch），web_fetch 的唯一实现。
// 配置了 KN_API_KEY 走账号级端点，否则走 keyless /v1/fetch/public。
// content.disable_cards 只属于 /v1/search，/v1/fetch 收到会 400。

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// scrapeTimeoutMS 抓取超时 90 s：Keenable 官方建议为 30 s，但冷缓存大 PDF 会超过
// 30 s；Cloudflare 源站 Proxy Read Timeout 为 125 s，保留余量避免 524。
const scrapeTimeoutMS = 90_000

// maxFetchURLs 单次批量抓取上限。有 key 时官方允许 20，无 key 的
// /v1/fetch/public 只允许 10（超了上游 400）。schema 写 20，无 key 时入口挡。
const (
	maxFetchURLsKeyed   = 20
	maxFetchURLsKeyless = 10
)

// webFetch 抓取入口，只走 Keenable。
func webFetch(ctx context.Context, args map[string]any, env EnvGetter, doer Doer) (any, error) {
	urls, err := fetchURLsArg(args, env)
	if err != nil {
		return nil, err
	}
	return keenableFetch(ctx, urls, args, env, doer)
}

// fetchURLsArg 取并校验 urls：去重、逐一过 SSRF 预检、按是否有 key 判上限。
//
// 去重是必需的：上游对同一调用里的重复 URL 直接 400 并拒绝整批，
// 这里先去重避免调用方因为重复一页而全批失败。
func fetchURLsArg(args map[string]any, env EnvGetter) ([]string, error) {
	raw := stringListArg(args, "urls")
	if len(raw) == 0 {
		return nil, errors.New("urls 是必填项：传 1 到 20 个 http/https 地址")
	}
	seen := make(map[string]bool, len(raw))
	out := make([]string, 0, len(raw))
	for _, u := range raw {
		if seen[u] {
			continue
		}
		seen[u] = true
		if err := requirePublicURL(u); err != nil {
			return nil, fmt.Errorf("%s: %w", u, err)
		}
		out = append(out, u)
	}
	limit := maxFetchURLsKeyless
	if keys, kErr := collectKeys(env, "KN_API_KEY"); kErr == nil && len(keys) > 0 {
		limit = maxFetchURLsKeyed
	}
	if len(out) > limit {
		return nil, fmt.Errorf("urls 最多 %d 个（本轮配置下），收到 %d 个", limit, len(out))
	}
	return out, nil
}

// errKeenableWrongPage Keenable 返回的 finalUrl 与请求 URL 不是同一页。
// 上游会把同 id 不同路径的页面串回来（观测到 Reddit post id 跨 subreddit），
// 这种响应不能当成本页正文。
var errKeenableWrongPage = errors.New("抓取到的是另一个页面，与请求的 URL 不一致")

// samePage 判断最终落点与请求 URL 是否同一页。
// 只比 host + path（忽略 scheme 差异与 query/fragment），尾斜杠归一后相等即同页。
//
// 例外：Stack Overflow 的规范 URL —— /questions/6198325 会跳到
// /questions/6198294/slug/6198325，路径不同但最后一个 id 相同，仍是同一页。
func samePage(req, final string) bool {
	ru, err := url.Parse(req)
	if err != nil {
		return true // 请求本身解析不了，不拿这个当失败理由
	}
	fu, err := url.Parse(final)
	if err != nil {
		return true
	}
	if !strings.EqualFold(ru.Host, fu.Host) {
		return false
	}
	rp := strings.TrimSuffix(ru.Path, "/")
	fp := strings.TrimSuffix(fu.Path, "/")
	if rp == "" {
		rp = "/"
	}
	if fp == "" {
		fp = "/"
	}
	if strings.EqualFold(rp, fp) {
		return true
	}
	// 末段 id 相同即同页（覆盖 /questions/<id> → /questions/<id>/slug/<id>）。
	if id := lastID(rp); id != "" && id == lastID(fp) {
		return true
	}
	return false
}

// lastID 取路径最后一段（去掉 query/fragment 后），无末段时返回空串。
func lastID(p string) string {
	seg := p
	if i := strings.LastIndex(seg, "/"); i >= 0 {
		seg = seg[i+1:]
	}
	return seg
}

// keenableFetch Keenable 正文抓取。
//
// max_age_hours 必须嵌在 retrieval 里：顶层传会报 unknown_parameter。
// 前台只开放 url、maxChars、prompt，其余固定。
func keenableFetch(ctx context.Context, urls []string, args map[string]any, env EnvGetter, doer Doer) (any, error) {
	body := map[string]any{"urls": urls}

	// maxChars 是「整次调用的总预算」，平均分给每个 URL——与官方 MCP 的
	// fetch_page_content 同语义（20,000 分给 20 页即每页 1,000）。
	// 若按页独立计算，10 页 × 20,000 = 200,000 字符会直接撑爆上下文。
	content := map[string]any{}
	if n, ok := optionalIntArg(args, "maxChars"); ok && n > 0 {
		per := n / len(urls)
		if per < 1 {
			per = 1
		}
		content["max_chars"] = per
	}
	if s, ok := optionalStringArg(args, "prompt"); ok {
		content["prompt"] = s
	}
	// 已移除的字段一律拒绝而不是静默忽略：调用方要能知道自己以为生效的选项没生效。
	for _, k := range []string{"links", "images", "schema", "maxAgeHours"} {
		if _, present := args[k]; present {
			return nil, fmt.Errorf("%s 不是 web_fetch 的参数：%s", k, fetchRemovedFieldReason(k))
		}
	}
	body["content"] = content

	// max_age_hours 固定 0 = 强制实时。官方「省略」是接受任意年龄的索引副本，
	// 与 0 不同（kn-f.md:246），所以必须显式发，否则会拿到旧缓存。
	body["retrieval"] = map[string]any{"max_age_hours": 0}

	var v any
	var err error
	if keys, kErr := collectKeys(env, "KN_API_KEY"); kErr == nil && len(keys) > 0 {
		v, err = keyRetry(env, "KN_API_KEY", 3, func(key string) (any, error) {
			return fetchJSONMS(ctx, doer, "https://api.keenable.ai/v1/fetch",
				jsonPost(body, map[string]string{"X-API-Key": key}), scrapeTimeoutMS)
		})
	} else {
		v, err = fetchJSONMS(ctx, doer, "https://api.keenable.ai/v1/fetch/public",
			jsonPost(body, map[string]string{"X-Keenable-Title": "mcp-worker"}), scrapeTimeoutMS)
	}
	if err != nil {
		return nil, err
	}
	return keenableFetchResult(v, urls)
}

// keenableFetchResult 把 Keenable 响应转成网关标准结构。
// 上游形状：{"results":[{url,title,content,description,author,published_at,
// image,favicon,truncated,total_chars}],"errors":[...]}
//
// results[i] 对应 urls[i]，上游保证顺序一致。
// 单个 URL 时保持原有形状（data.markdown + data.metadata）；
// 多个 URL 时返回 data.pages 数组（每页一项）与 data.errors。
func keenableFetchResult(v any, urls []string) (any, error) {
	m, _ := v.(map[string]any)
	if m == nil {
		return nil, errors.New("读取服务响应结构异常")
	}
	results, _ := m["results"].([]any)
	if len(results) == 0 {
		if errs, ok := m["errors"].([]any); ok && len(errs) > 0 {
			return nil, fmt.Errorf("没有读到内容: %v", errs[0])
		}
		return nil, fmt.Errorf("没有读到内容: %s", strings.Join(urls, ", "))
	}

	// 统计可读页：全部失败时才算整个调用失败。
	pages := make([]any, 0, len(results))
	var lastErr error
	for i, raw := range results {
		want := ""
		if i < len(urls) {
			want = urls[i]
		}
		page, err := fetchPage(raw, want)
		if err != nil {
			lastErr = err
			pages = append(pages, map[string]any{"url": want, "error": err.Error()})
			continue
		}
		pages = append(pages, page)
	}
	if len(pages) == 1 {
		if e, ok := pages[0].(map[string]any)["error"]; ok {
			return nil, fmt.Errorf("%v", e)
		}
	}
	if errs, ok := m["errors"].([]any); ok && len(errs) > 0 && lastErr == nil {
		lastErr = fmt.Errorf("没有读到内容: %v", errs[0])
	}
	if lastErr != nil && len(pages) == 0 {
		return nil, lastErr
	}

	if len(pages) == 1 {
		// 单页：保持原有形状，不把调用方已经用的 data.markdown 变成数组。
		// url 已在 metadata.sourceURL 里，顶层不再重复。
		if p, ok := pages[0].(map[string]any); ok {
			delete(p, "url")
			return map[string]any{"success": true, "data": p}, nil
		}
	}
	out := map[string]any{"pages": pages}
	if errs, ok := m["errors"].([]any); ok && len(errs) > 0 {
		out["errors"] = errs
	}
	return map[string]any{"success": true, "data": out}, nil
}

// fetchPage 把上游单条结果转成一页（markdown + metadata），并核对落点是否本页。
func fetchPage(raw any, want string) (map[string]any, error) {
	r, _ := raw.(map[string]any)
	if r == nil {
		return nil, fmt.Errorf("读取结果结构异常: %s", want)
	}
	text, _ := r["content"].(string)
	if strings.TrimSpace(text) == "" {
		return nil, fmt.Errorf("页面没有正文: %s", want)
	}
	meta := map[string]any{
		"sourceURL": want,
		"backend":   "keenable",
	}
	for _, k := range []string{"title", "description", "author", "published_at", "favicon"} {
		if s, _ := r[k].(string); s != "" {
			meta[k] = s
		}
	}
	// 重定向后的落点：核对「抓到的是不是这一页」靠它（SO 短链会跳 slug 全路径）。
	if s, _ := r["url"].(string); s != "" {
		if !samePage(want, s) {
			return nil, fmt.Errorf("%w: 请求 %s，返回 %s", errKeenableWrongPage, want, s)
		}
		meta["finalUrl"] = s
	}
	for _, k := range []string{"truncated", "total_chars", "stale"} {
		if x, ok := r[k]; ok {
			meta[k] = x
		}
	}
	return map[string]any{"url": want, "markdown": text, "metadata": meta}, nil
}

// fetchRemovedFieldReason 给被移除字段一句可操作的替代说明。
func fetchRemovedFieldReason(field string) string {
	switch field {
	case "links", "images":
		return "不提供页面链接与图片列表；要发现链接请用检索工具"
	case "schema":
		return "结构化抽取请写在 prompt 里，说明需要哪些字段"
	case "maxAgeHours":
		return "始终实时读取源站，不接受缓存时效设置"
	}
	return "不再开放"
}
