// 工具注册表。
// allTools 与 toolsStr（tools/list 的返回源）必须一一对应，由 registry_test 保证；
// 漏登记的工具在线上表现为「调用被拒」。
package mcpserver

import (
	"encoding/json"
	"strings"
	"sync"
)

// allTools 全量工具白名单（与 toolsStr 一一对应，均按字母序排列）。
// 名称统一为「厂商_动作」。
var allTools = []string{
	"exa_web_search",
	"keenable_web_search",
	"web_fetch",
	"web_search",
}

// isKnownTool 判断工具名是否已注册，是 tools/call 的唯一白名单。
// 未知或已下线工具一律拒绝（fail-closed）。
func isKnownTool(name string) bool { return containsStr(allTools, name) }

// toolDefsOnce 工具定义只解析一次（启动时缓存）。
var toolDefsOnce sync.Once
var toolDefsCache []any

// toolDefs 返回解析后的工具定义数组。
func toolDefs() []any {
	toolDefsOnce.Do(func() {
		dec := json.NewDecoder(strings.NewReader(toolsStr))
		dec.UseNumber()
		var v any
		if err := dec.Decode(&v); err != nil {
			// 解析失败时返回空工具列表，并记服务端日志
			logError("工具定义解析失败: " + err.Error())
			toolDefsCache = []any{}
			return
		}
		arr, _ := v.([]any)
		toolDefsCache = arr
	})
	return toolDefsCache
}

// toolSchema 取指定工具的 inputSchema（找不到返回 nil）。
func toolSchema(name string) map[string]any {
	for _, t := range toolDefs() {
		m, ok := t.(map[string]any)
		if !ok {
			continue
		}
		if n, _ := m["name"].(string); n == name {
			s, _ := m["inputSchema"].(map[string]any)
			return s
		}
	}
	return nil
}

func containsStr(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
