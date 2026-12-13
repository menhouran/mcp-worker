// 上游工具实现（exa_web_search、web_search、keenable_web_search、web_fetch）。
// 全部为 owner-only 工具，结果保持上游 JSON 结构。
// keyRetry 顺序轮转多 key 并失败切换（见 upstream.go）。
package mcpserver

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// callTool 根据工具名匹配对应的处理函数。
//
// 入口先按 inputSchema 校验参数名：未声明的字段一律拒绝（报错、不打上游）。
// 工具只暴露上游官方字段，旧名/非官方名没有兼容别名。
func callTool(ctx context.Context, name string, args map[string]any, env EnvGetter, doer Doer) (any, error) {
	if err := rejectUnknownArgs(name, args); err != nil {
		return nil, err
	}
	switch name {
	case "web_fetch":
		return webFetch(ctx, args, env, doer)
	case "exa_web_search":
		return exaSearch(ctx, args, env, doer)
	case "keenable_web_search":
		return keenableSearch(ctx, args, env, doer)
	case "web_search":
		return exaAnswer(ctx, args, env, doer)
	}
	return nil, fmt.Errorf("未知工具: %s", name)
}

// rejectUnknownArgs 按工具的 inputSchema 拒绝未声明的参数名。
// 只校验名字，不校验类型/取值（由各工具自行处理）。
func rejectUnknownArgs(name string, args map[string]any) error {
	var schema map[string]any
	for _, t := range toolDefs() {
		m, ok := t.(map[string]any)
		if !ok || m["name"] != name {
			continue
		}
		schema, _ = m["inputSchema"].(map[string]any)
		break
	}
	if schema == nil {
		return fmt.Errorf("未知工具: %s", name)
	}
	props, _ := schema["properties"].(map[string]any)
	allowed := make([]string, 0, len(props))
	for k := range props {
		allowed = append(allowed, k)
	}
	for k := range args {
		if _, ok := props[k]; !ok {
			return fmt.Errorf("参数 %q 不是 %s 的参数；可用参数: %s", k, name, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// 时效参数
//
// Keenable = published_after（ISO 日期 / 时间戳 / 相对量如 7d），前台开放。
// Exa 的 startPublishedDate / endPublishedDate 不在前台：官方 MCP 不暴露它们，
// 且官方明确「硬过滤会丢掉无发布日期或日期标错的页面」，近期性应写进 query。
// 需要时效过滤时用 keenable_web_search 的 published_after（它收 7d 这类相对量）。

// optionalStringArg 返回非空字符串参数（去空白后为空视为未传）。
func optionalStringArg(args map[string]any, key string) (string, bool) {
	v, ok := args[key].(string)
	if !ok {
		return "", false
	}
	v = strings.TrimSpace(v)
	return v, v != ""
}

// 通用网页搜索工具

// exaSearch Exa 搜索（REST key 池，owner 专属）。
// 前台只留 query、objective、numResults、includeDomains、excludeDomains。
// type/category/highlights/moderation 固定在后台：官方 MCP 也不暴露，且
// moderation 只有 false 一个可用值。
func exaSearch(ctx context.Context, args map[string]any, env EnvGetter, doer Doer) (any, error) {
	rawQuery, err := requiredString(args, "query")
	if err != nil {
		return nil, err
	}
	// category:<type> 内联解析（官方 MCP 写法）：从 query 取出并移除，
	// 让调用方不必为了「查某人/某公司」再多传一个枚举参数。
	query, category := parseInlineCategory(rawQuery)
	body := map[string]any{
		"query": query,
		// type 固定 auto：官方默认值与官方 MCP 的硬编码值，实测质量优于 lite。
		"type":       "auto",
		"moderation": false,
		"contents":   map[string]any{"highlights": map[string]any{"dynamic": true, "verbosity": "medium"}},
	}
	if category != "" {
		body["category"] = category
	}
	// numResults 默认 10（官方默认）：基础价含 10 条，超出按 $1/1k 计费。
	// 本层封顶 10 条，超出直接报错而不是静默截断——静默截断会让调用方
	// 误以为拿到了想要的条数。
	body["numResults"] = 10
	if n, ok := optionalIntArg(args, "numResults"); ok && n > 0 {
		if n > 10 {
			return nil, fmt.Errorf("numResults=%d 超出范围：必须在 1 到 10 之间", n)
		}
		body["numResults"] = n
	}
	// objective（可选）：官方最佳实践——把这一步检索要达成什么告诉上游，
	// 重排模型据此决定哪些该靠前、哪些该排除、要抓哪类具体事实。
	if obj, ok := optionalStringArg(args, "objective"); ok {
		body["objective"] = obj
	}
	// includeDomains（可选数组）：官方最佳实践——仅用于"无法使用该域名外结果"的硬约束
	// （JSON 解码后是 []any；宿主直调时也可能是 []string，两个都认）
	if domains := stringListArg(args, "excludeDomains"); len(domains) > 0 {
		body["excludeDomains"] = domains
	}
	if domains := stringListArg(args, "includeDomains"); len(domains) > 0 {
		body["includeDomains"] = domains
	}
	// 已移除的字段一律拒绝而不是静默忽略：调用方要能知道自己以为生效的
	// 筛选条件没生效。时效过滤请改用 keenable_web_search 的 published_after。
	for _, k := range []string{"startPublishedDate", "endPublishedDate", "category", "type", "moderation"} {
		if _, present := args[k]; present {
			return nil, fmt.Errorf("%s 不是 exa_web_search 的参数：%s", k, exaRemovedFieldReason(k))
		}
	}
	return keyRetry(env, "EXA_API_KEY", 3, func(key string) (any, error) {
		headers := map[string]string{
			"x-api-key": key,
			// Dynamic Highlights 必须 Exa-Beta header
			"Exa-Beta": "dynamic-highlights-2026-08-28",
		}
		// 原样透传：上游 { results: [{ title, url, highlights[], text, publishedDate, author }] }
		return fetchJSON(ctx, doer, "https://api.exa.ai/search", jsonPost(body, headers))
	})
}

// exaInlineCategories 是 query 内联写法（category:<type>）接受的取值，
// 与官方 MCP 的解析正则一致（company|publication|news|personal\s*site|people）。
// 官方 spec 的 category 还收 financial report，但官方 MCP 的内联写法不收，
// 本层与 MCP 齐平。
var exaInlineCategories = map[string]bool{
	"company":       true,
	"publication":   true,
	"news":          true,
	"personal site": true,
	"people":        true,
}

// parseInlineCategory 从查询词里取出 category:<type> 并把它从查询词中删掉，
// 与 Exa 官方 MCP（src/tools/webSearch.ts）的做法一致。
// personal site 里的空格可以写成多个空白或连字符。
// 没有 category: 片段时原样返回查询词、category 为空。
func parseInlineCategory(q string) (string, string) {
	re := regexp.MustCompile(`(?i)\bcategory:\s*([a-z]+(?:[\s-]+(?:site|report))?|personal[\s-]+site)`)
	loc := re.FindStringSubmatchIndex(q)
	if loc == nil {
		return strings.TrimSpace(q), ""
	}
	cat := normalizeExaCategory(q[loc[2]:loc[3]])
	if cat == "" {
		// 不认识的类别：不猜，也不把 category: 片段留在检索词里污染语义。
		return strings.TrimSpace(strings.Join(strings.Fields(strings.Replace(q, q[loc[0]:loc[1]], " ", 1)), " ")), ""
	}
	cleaned := strings.TrimSpace(strings.Join(strings.Fields(strings.Replace(q, q[loc[0]:loc[1]], " ", 1)), " "))
	return cleaned, cat
}

// normalizeExaCategory 把内联写法里的写法归一成官方取值（连字符/多空白 → 单空格），
// 不在官方取值内的返回空串。
func normalizeExaCategory(raw string) string {
	norm := strings.ToLower(strings.Join(strings.Fields(strings.ReplaceAll(raw, "-", " ")), " "))
	if exaInlineCategories[norm] {
		return norm
	}
	return ""
}

// exaRemovedFieldReason 给被移除字段一句可操作的替代说明。
func exaRemovedFieldReason(field string) string {
	switch field {
	case "category":
		return "数据类别请写在 query 里（category:people、category:company、category:news、category:publication、category:personal site）"
	case "startPublishedDate", "endPublishedDate":
		return "不支持发布日期过滤：会漏掉没有发布时间的页面。取近期请用 keenable_web_search 的 published_after（支持 7d 这类相对区间），或把时间范围写进 query"
	case "type":
		return "检索模式已固定为自动，无需设置；需要结论请用 web_search"
	case "moderation":
		return "内容过滤已固定关闭"
	}
	return "不再开放"
}

// Keenable（REST：api.keenable.ai/v1）。
// 配了 KN_API_KEY 走账号级 /v1/search，否则退回匿名 /v1/search/public。
// published_after 直通（ISO 日期 / 时间戳 / 相对量如 7d）。

// keenableSearch Keenable 搜索。
// 前台参数与官方 MCP 的 search_web_pages 一致；mode 与 snippet_max_length
// 固定在后台：同 query 下 pro 与 realtime 无可测差异，长度固定 1000。
func keenableSearch(ctx context.Context, args map[string]any, env EnvGetter, doer Doer) (any, error) {
	query, err := requiredString(args, "query")
	if err != nil {
		return nil, err
	}
	body := map[string]any{
		"query":              query,
		"max_results":        10,
		"snippet_max_length": 1000,
		// 卡片结果的 URL 只活一天，而本工具的下一步通常是 web_fetch；
		// 关掉卡片后由普通页面补位，条数不变，引用与抓取都能持续。
		"disable_cards": true,
	}
	if n, ok := optionalIntArg(args, "max_results"); ok && n > 0 {
		body["max_results"] = n
	}
	if domains := stringListArg(args, "exclude_domains"); len(domains) > 0 {
		body["exclude_domains"] = domains
	}
	if obj, ok := optionalStringArg(args, "objective"); ok {
		body["objective"] = obj
	}
	if site, ok := optionalStringArg(args, "site"); ok {
		body["site"] = site
	}
	if d, ok := optionalStringArg(args, "published_after"); ok {
		body["published_after"] = d
	}
	// 已移除的字段一律拒绝而不是静默忽略。
	for _, k := range []string{"snippet_max_length", "published_before"} {
		if _, present := args[k]; present {
			return nil, fmt.Errorf("%s 不是 keenable_web_search 的参数：%s", k, keenableRemovedFieldReason(k))
		}
	}
	// 若配置了 KN_API_KEY → 走账号级 /v1/search（100,000 次/月），
	// 绕开公共池 1,000 次/小时/IP 的共享限流。没配 key 时仍回退匿名 public 端点
	// （公共池 1,000 次/小时 + 10 RPS per IP），保证工具在任何部署下都能用。
	if keys, kErr := collectKeys(env, "KN_API_KEY"); kErr == nil && len(keys) > 0 {
		return keyRetry(env, "KN_API_KEY", 3, func(key string) (any, error) {
			return fetchJSON(ctx, doer, "https://api.keenable.ai/v1/search",
				jsonPost(body, map[string]string{"X-API-Key": key}))
		})
	}
	return fetchJSON(ctx, doer, "https://api.keenable.ai/v1/search/public",
		jsonPost(body, map[string]string{"X-Keenable-Title": "mcp-worker"}))
}

// keenableRemovedFieldReason 给被移除字段一句可操作的替代说明。
func keenableRemovedFieldReason(field string) string {
	switch field {
	case "snippet_max_length":
		return "摘要长度已固定，无需设置"
	case "published_before":
		return "只支持取近期（published_after），不支持发布时间上界"
	}
	return "不再开放"
}
