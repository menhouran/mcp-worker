// SEP-2243 HTTP 头标准化校验（纯逻辑，宿主机可测）。
// 依据：rmcp 官方 SDK mcp_headers.rs（MIT）+ MCP 2026-07-28 SEP-2243。
// Mcp-Method 必填且等于 body method；Mcp-Name 必填且一致。
// 版本 < 2026-07-28 不做强校验。
package mcpserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	standardHeadersVersion = "2026-07-28"
	headerMCPParamPrefix   = "Mcp-Param-"
	base64SentinelPrefix   = "=?base64?"
	base64SentinelSuffix   = "?="
)

// headerKV 小写化后的 (name, value)。调用方负责把名字转小写。
type headerKV struct {
	name  string
	value string
}

// validateSEP2243 校验入口：headers 为小写化后的 (name, value) 列表；version
// 为请求声明的协议版本（空串 = 未声明，不做强校验）；toolSchema 为 tools/call
// 目标工具的 inputSchema（其余方法传 nil）。返回 error = 校验失败。
func validateSEP2243(headers []headerKV, version string, request map[string]any, toolSchema map[string]any) error {
	// 版本门槛：< 2026-07-28 不做强校验
	if version == "" || version < standardHeadersVersion {
		return nil
	}
	method, ok := request["method"].(string)
	if !ok {
		return errors.New("请求缺少 method 字段")
	}
	params, _ := request["params"].(map[string]any)

	// Mcp-Method：必填且一致
	hdrMethod, ok := headerGet(headers, "mcp-method")
	if !ok {
		return errors.New("缺少必需的 Mcp-Method 请求头")
	}
	if hdrMethod != method {
		return fmt.Errorf("Mcp-Method 请求头 `%s` 与请求体 method `%s` 不一致", hdrMethod, method)
	}

	// Mcp-Name：按方法取来源键
	if expected, ok := nameSource(method, params); ok {
		raw, ok := headerGet(headers, "mcp-name")
		if !ok {
			return fmt.Errorf("方法 `%s` 缺少必需的 Mcp-Name 请求头", method)
		}
		decoded, ok := decodeHeaderValue(raw)
		if !ok {
			return errors.New("Mcp-Name 请求头不是合法的 Base64")
		}
		if decoded != expected {
			return fmt.Errorf("Mcp-Name 请求头 `%s` 与请求体取值 `%s` 不一致", decoded, expected)
		}
	}

	// Mcp-Param-*：x-mcp-header 注解属性 ↔ arguments 同名值
	if method == "tools/call" && toolSchema != nil {
		arguments, _ := params["arguments"].(map[string]any)
		for _, ann := range paramHeaderAnnotations(toolSchema) {
			full := headerMCPParamPrefix + ann.header
			headerValue, hasHeader := headerGet(headers, strings.ToLower(full))
			bodyValue, hasBody := bodyValueOf(arguments[ann.prop])

			switch {
			case !hasHeader && !hasBody:
				// 两侧都缺省：合法
			case hasHeader && !hasBody:
				return fmt.Errorf("`%s` 不存在于请求体，却带了 %s 请求头", ann.prop, full)
			case !hasHeader && hasBody:
				return fmt.Errorf("请求体含 `%s`，缺少对应的 %s 请求头", ann.prop, full)
			default:
				decoded, ok := decodeHeaderValue(headerValue)
				if !ok {
					return fmt.Errorf("%s 请求头不是合法的 Base64", full)
				}
				if decoded != bodyValue {
					return fmt.Errorf("%s 请求头 `%s` 与请求体取值 `%s` 不一致", full, decoded, bodyValue)
				}
			}
		}
	}
	return nil
}

// nameSource Mcp-Name 来源键：tools/call、prompts/get → name；resources/* → uri；
// tasks/* → taskId（SEP-2663）。其余方法无 Mcp-Name。
func nameSource(method string, params map[string]any) (string, bool) {
	var key string
	switch method {
	case "tools/call", "prompts/get":
		key = "name"
	case "resources/read", "resources/subscribe", "resources/unsubscribe":
		key = "uri"
	case "tasks/get", "tasks/update", "tasks/cancel":
		key = "taskId"
	default:
		return "", false
	}
	s, ok := params[key].(string)
	return s, ok
}

func headerGet(headers []headerKV, lowerName string) (string, bool) {
	for _, h := range headers {
		if h.name == lowerName {
			return h.value, true
		}
	}
	return "", false
}

// isTChar RFC 9110 token 字符
func isTChar(c rune) bool {
	if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
		return true
	}
	switch c {
	case '!', '#', '$', '%', '&', '\'', '*', '+', '-', '.', '^', '_', '`', '|', '~':
		return true
	}
	return false
}

// decodeHeaderValue `=?base64?<b64>?=` 哨兵解码；非哨兵值原样返回。
// 哨兵内非法 Base64/UTF-8 → ok=false。
func decodeHeaderValue(value string) (string, bool) {
	inner, found := strings.CutPrefix(value, base64SentinelPrefix)
	if !found {
		return value, true
	}
	inner, found = strings.CutSuffix(inner, base64SentinelSuffix)
	if !found {
		return "", false
	}
	return base64Decode(inner)
}

// base64Decode 无填充标准 Base64 解码（仅用于哨兵内值；接受带/不带 '=' padding）。
// 用位累加器而非 4 字符分组：trim_end_matches('=') 会产生 2/3 字符的末尾分组，
// 按分组移位的
func base64Decode(s string) (string, bool) {
	const tbl = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	out := make([]byte, 0, len(s)/4*3+3)
	var acc uint32
	var bits uint32
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '=' {
			break // 填充：剩余位丢弃
		}
		v := strings.IndexByte(tbl, c)
		if v < 0 {
			return "", false
		}
		acc = (acc << 6) | uint32(v)
		bits += 6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte((acc>>bits)&0xFF))
		}
	}
	if !utf8.Valid(out) {
		return "", false
	}
	return string(out), true
}

// paramAnnotation 工具 inputSchema 中带 `x-mcp-header` 注解的顶层属性。
type paramAnnotation struct {
	prop   string
	header string
}

// paramHeaderAnnotations 提取合法注解 → (属性名, 头名)。
// 注解约束：RFC 9110 token、非空、仅顶层 primitive 属性（string/integer/boolean）。
// 按属性名排序，保证多注解场景下报错顺序确定。
func paramHeaderAnnotations(schema map[string]any) []paramAnnotation {
	props, ok := schema["properties"].(map[string]any)
	if !ok {
		return nil
	}
	var out []paramAnnotation
	for prop, defAny := range props {
		def, ok := defAny.(map[string]any)
		if !ok {
			continue
		}
		header, ok := def["x-mcp-header"].(string)
		if !ok || header == "" {
			continue
		}
		valid := true
		for _, c := range header {
			if !isTChar(c) {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		typ, _ := def["type"].(string)
		if typ != "string" && typ != "integer" && typ != "boolean" {
			continue
		}
		out = append(out, paramAnnotation{prop: prop, header: header})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].prop < out[j].prop })
	return out
}

// bodyValueOf arguments 同名属性 → 头值字符串。对齐 serde 的
// as_str().or(as_bool()).or(as_u64())：只有非负整数才算数值，浮点/负数不算。
func bodyValueOf(v any) (string, bool) {
	switch x := v.(type) {
	case string:
		return x, true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	case json.Number:
		if u, err := strconv.ParseUint(x.String(), 10, 64); err == nil {
			return strconv.FormatUint(u, 10), true
		}
	}
	return "", false
}
