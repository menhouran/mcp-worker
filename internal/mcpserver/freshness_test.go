package mcpserver

import (
	"strings"
	"testing"
)

// optionalStringArg：非空字符串才算传了，去空白后为空视为未传。
func TestOptionalStringArg(t *testing.T) {
	cases := []struct {
		in   map[string]any
		want string
		ok   bool
	}{
		{map[string]any{}, "", false},
		{map[string]any{"k": 1}, "", false},
		{map[string]any{"k": "  "}, "", false},
		{map[string]any{"k": " 2026-01-01 "}, "2026-01-01", true},
	}
	for _, c := range cases {
		got, ok := optionalStringArg(c.in, "k")
		if got != c.want || ok != c.ok {
			t.Errorf("optionalStringArg(%v) = (%q,%v)，期望 (%q,%v)", c.in, got, ok, c.want, c.ok)
		}
	}
}

// 时效参数只认 Keenable 的 published_after（收 7d 这类相对量）；
// Exa 的 startPublishedDate 已从前台移除，传了被拒。
func TestPublishedFiltersMappedPerProvider(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search",
		map[string]any{"query": "x", "startPublishedDate": "2026-01-01T00:00:00Z"},
		map[string]string{"EXA_API_KEY_1": "k"}, rec.doer()); err == nil {
		t.Error("exa startPublishedDate 应被拒绝")
	}
	if len(rec.calls) != 0 {
		t.Error("startPublishedDate 被拒时不该打上游")
	}

	rec2 := newRecorder().on("https://api.keenable.ai", 200, `{"results":[]}`)
	if _, err := call(t, "keenable_web_search",
		map[string]any{"query": "x", "published_after": "7d"},
		map[string]string{}, rec2.doer()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rec2.calls[0].body, `"published_after":"7d"`) {
		t.Errorf("keenable 未透传 published_after: %s", rec2.calls[0].body)
	}
}

// 非官方字段名（freshness 等）一律不认，且不打上游。
func TestLegacyFreshnessRejected(t *testing.T) {
	for _, name := range []string{"exa_web_search", "keenable_web_search"} {
		rec := newRecorder().on("https://api.", 200, `{"results":[]}`)
		_, err := call(t, name, map[string]any{"query": "x", "freshness": "week"},
			map[string]string{"EXA_API_KEY_1": "k"}, rec.doer())
		if err == nil {
			t.Errorf("%s 应拒绝非官方字段 freshness", name)
		}
		if len(rec.calls) != 0 {
			t.Errorf("%s 不该打上游（实际 %d 次）", name, len(rec.calls))
		}
	}
}

// 不传时效参数时不得写入任何时效字段（保持上游默认行为）。
func TestPublishedFilterOmittedByDefault(t *testing.T) {
	rec := newRecorder().on("https://api.exa.ai", 200, `{"results":[]}`)
	if _, err := call(t, "exa_web_search", map[string]any{"query": "x"},
		map[string]string{"EXA_API_KEY_1": "k"}, rec.doer()); err != nil {
		t.Fatal(err)
	}
	for _, unwanted := range []string{"startPublishedDate", "published_after"} {
		if strings.Contains(rec.calls[0].body, unwanted) {
			t.Errorf("未传时效参数仍写入 %s: %s", unwanted, rec.calls[0].body)
		}
	}
}
