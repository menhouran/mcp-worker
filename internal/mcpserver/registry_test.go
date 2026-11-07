// 工具注册表与鉴权不变式
//
// 鉴权为单层：token → 放行/拒绝。
// 工具白名单也不再有层间差异。这里覆盖两条安全不变式：
//  1. matchesOwner：只有精确匹配的 owner key 能放行
//  2. isKnownTool：只有已注册工具能调用（fail-closed）
package mcpserver

import "testing"

const ownerKey = "owner-key-32-chars-long-0000000000"

// owner 凭据必须精确匹配；其余一切（任意 token / 空凭据）一律拒绝
func TestMatchesOwnerRequiresExactKey(t *testing.T) {
	if !matchesOwner(ownerKey, ownerKey) {
		t.Fatal("owner key 必须放行")
	}
	for _, tok := range []string{
		"whatever",
		"owner-key-32-chars-long-000000000",  // 少一位
		"OWNER-KEY-32-CHARS-LONG-0000000000", // 大小写不同不算匹配
		"tk_something",
		"",
	} {
		if matchesOwner(tok, ownerKey) {
			t.Errorf("token %q 必须被拒", tok)
		}
	}
}

// 空凭据/空配置都不放行：否则 MY_OWN_KEY 被误配为空串时，
// "Authorization: Bearer "（空凭据）会变成通行证
func TestMatchesOwnerNeverGrantsOnEmpty(t *testing.T) {
	if matchesOwner("", "") {
		t.Error("空对空必须被拒")
	}
	if matchesOwner("anything", "") {
		t.Error("空 owner key 必须被拒")
	}
}

// SEP-2243：Header 与 body 同时存在且不一致（trim 后）→ 必须拒绝
func TestSEP2243RejectsConflictingHeaderAndBody(t *testing.T) {
	s := func(v string) *string { return &v }
	if !sep2243Disagree(s("tools/call"), s("tools/list")) {
		t.Error("method 不一致必须拒绝")
	}
	if !sep2243Disagree(s("search"), s("exa_web_search")) {
		t.Error("name 不一致必须拒绝")
	}
}

func TestSEP2243AllowsAgreementOrMissingSide(t *testing.T) {
	s := func(v string) *string { return &v }
	if sep2243Disagree(s("tools/call"), s("tools/call")) {
		t.Error("一致不该拒绝")
	}
	// 空白差异不算不一致
	if sep2243Disagree(s(" tools/call "), s("tools/call")) {
		t.Error("空白差异不该拒绝")
	}
	// 单侧缺省 → 回退 body，不拒绝
	if sep2243Disagree(s("tools/call"), nil) {
		t.Error("单侧缺省不该拒绝")
	}
	if sep2243Disagree(nil, s("tools/call")) {
		t.Error("单侧缺省不该拒绝")
	}
	if sep2243Disagree(nil, nil) {
		t.Error("两侧都缺不该拒绝")
	}
}

// toolsStr 是内嵌 JSON，编译期不做合法性校验；畸形行会使线上所有工具
// 返回"未知工具"。此测试作为防回归校验。
func TestToolsStrIsValidJSON(t *testing.T) {
	v, err := unmarshalAny(toolsStr)
	if err != nil {
		t.Fatalf("toolsStr 必须是合法 JSON: %v", err)
	}
	arr, ok := v.([]any)
	if !ok {
		t.Fatal("toolsStr 顶层必须是数组")
	}
	if len(arr) == 0 {
		t.Fatal("toolsStr 不能为空")
	}
	// 每个工具必须有唯一 name
	names := make([]string, 0, len(arr))
	for _, tv := range arr {
		m, ok := tv.(map[string]any)
		if !ok {
			t.Fatal("工具必须是对象")
		}
		n, ok := m["name"].(string)
		if !ok {
			t.Fatal("工具必须有 name")
		}
		names = append(names, n)
	}
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			t.Fatalf("工具名必须唯一: %v", names)
		}
		seen[n] = true
	}
}

// allTools 必须与 toolsStr 一一对应：漏登记的工具线上表现为"调用被拒"
// （列表仍来自 toolsStr），多登记则会放过不存在的工具。两份来源之间
// 唯一的自动校验。
func TestAllToolsMatchToolsStr(t *testing.T) {
	v, err := unmarshalAny(toolsStr)
	if err != nil {
		t.Fatalf("toolsStr 必须是合法 JSON: %v", err)
	}
	arr, _ := v.([]any)
	declared := make([]string, 0, len(arr))
	for _, tv := range arr {
		m, _ := tv.(map[string]any)
		n, _ := m["name"].(string)
		declared = append(declared, n)
	}
	sortStrings(declared)
	listed := append([]string(nil), allTools...)
	sortStrings(listed)
	if len(declared) != len(listed) {
		t.Fatalf("allTools 与 toolsStr 数量不一致: %v vs %v", declared, listed)
	}
	for i := range declared {
		if declared[i] != listed[i] {
			t.Fatalf("allTools 与 toolsStr 必须一一对应: %v vs %v", declared, listed)
		}
	}
	uniq := map[string]bool{}
	for _, n := range listed {
		if uniq[n] {
			t.Fatalf("allTools 不能有重复项: %v", listed)
		}
		uniq[n] = true
	}
}

// 所有已注册工具对通过鉴权的调用者一视同仁
func TestAllRegisteredToolsAreKnown(t *testing.T) {
	for _, tool := range allTools {
		if !isKnownTool(tool) {
			t.Errorf("已注册工具 %s 应为已知", tool)
		}
	}
}

// 未知工具与已合并/已下线工具一律不放行（fail-closed）
func TestUnknownToolIsNotKnown(t *testing.T) {
	names := append([]string{"", "resolve-library-id"}, retiredToolNames()...)
	for _, name := range names {
		if isKnownTool(name) {
			t.Errorf("未注册工具 %q 不得放行", name)
		}
	}
}

// retiredToolNames 是本服务下线过的全部工具名，按上游分组。
// 逐个工具的下线原因见 examples/legacy-tools/legacy-17-tools.json 的
// x-retired-reason；这里只保证它们不会被重新注册。
func retiredToolNames() []string {
	return []string{
		// Exa：answer 改名为 web_search，/contents 因索引覆盖不全下线
		"exa_answer", "exa_web_fetch", "exa_contents", "exa_find_similar",
		"exa_fetch", "exa_mcp_fetch", "exa_mcp_search",
		// Keenable：search 改名 keenable_web_search，抓取统一到 web_fetch
		"keenable_search", "keenable_fetch", "search_web_pages",
		// Firecrawl：按 PDF 页计费无上限
		"firecrawl_scrape", "firecrawl_map", "firecrawl_crawl",
		"firecrawl_search", "firecrawl_extract",
		// Tavily：中文质量低于 Keenable
		"tavily_search", "tavily_extract", "tavily_map", "tavily_crawl",
		"tavily_research",
		// Linkup / TinyFish：质量不达标
		"linkup_search", "tinyfish_search", "tinyfish_fetch",
		// AnySearch：配额记在 Worker 出口 IP
		"anysearch_search", "anysearch_capabilities",
		// Context7：并入 web_fetch
		"context7_search",
		// DeepWiki：上游不再响应
		"deepwiki_ask", "deepwiki_structure", "deepwiki_contents",
		// Cloudflare Docs：范围太窄
		"cloudflare_docs_search",
		// Context.dev：抓取改走 Keenable，旧名不得回归
		"contextdev_scrape", "scrapedo_scrape",
		// 2026-12-04 前的旧自定义名
		"web_search_exa", "web_fetch_exa",
	}
}

func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}
