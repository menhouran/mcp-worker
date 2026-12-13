// MCP 服务端编排（平台无关，宿主机可测）。
// 公开契约（不得改动）：路径 /mcp、错误码与文案、resultType 只对
// 2026-07-28+ 请求 stamp、isError 置于 CallToolResult 顶层、单层鉴权
// （owner 全量；未带正确 MY_OWN_KEY 一律 401）、50 并发上限、413/429 错误体。
// HTTP 状态码按协议版本门控：modern 走 400/404/403，legacy 恒 200。
package mcpserver

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	// Version 是本项目（Go 版 MCP Worker）自己的版本，出现在 initialize 响应的
	// serverInfo.version 里；每次发布改这里。
	Version = "1.0.0"
	// maxBody 请求体上限 10 MB。
	maxBody = 10 * 1024 * 1024
	// maxConcurrent 并发上限：最多 50 个同时处理的请求（超限返回 429）。
	maxConcurrent = 50
	serverName    = "worker-mcp-rs"
	// toolListTTLMS tools/list 等列表结果的 TTL 提示（SEP-2549）。
	// 工具集变更极少，10 分钟足够；客户端据此避免重复拉取。
	toolListTTLMS = 600_000
	// metaServerInfoKey 是 2026-07-28 规范的 per-response 字段键名：
	// 服务端在每个 result 的 _meta 里自报身份（因为 initialize 握手已移除，
	// 没有别的时机介绍自己）。规范级别 SHOULD。
	metaServerInfoKey = "io.modelcontextprotocol/serverInfo"
	// errToolDenied 是「工具不存在或不可用」的错误码：-32602（Invalid Params）。
	// 请求本身合法，只是工具名这个参数不指向已注册工具；官方 SDK 对未知工具
	// 同样回 -32602。工具不存在是它唯一的含义。
	// 不能自造 -3200x：2026-07-28 把 -32000~-32019 划为 legacy 区间（新码
	// MUST NOT 分配），-32020~-32099 是规范保留区（MUST NOT 自造）。
	errToolDenied = -32602
)

// mcpVersions 按推荐优先级排序。
// 2026-07-28: 无状态核心、Header 路由、resultType 必填、MRTR、授权加固
// 2025-11-25: 上一稳定版本
var mcpVersions = []string{"2026-07-28", "2025-11-25", "2025-06-18", "2025-03-26"}

const mcpDefaultVersion = "2026-07-28"

// State 每 isolate 一份的可变状态（并发计数）。
type State struct {
	inflight atomic.Int32
}

// NewState 建初始状态。
func NewState() *State { return &State{} }

// server 把 env / fetch 依赖与状态绑在一起。
type server struct {
	state *State
	env   EnvGetter
	doer  Doer
}

// Handler 返回 mcp-worker 的 HTTP handler。
func Handler(state *State, env EnvGetter, doer Doer) http.Handler {
	s := &server{state: state, env: env, doer: doer}
	return http.HandlerFunc(s.serve)
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	// CORS 预检
	if r.Method == http.MethodOptions {
		writeCORSPreflight(w)
		return
	}

	switch r.URL.Path {
	// DeepSeek Search/Fetch API 兼容端点（见 deepseek.go）：
	// POST /v1/tools/search → Exa /search，响应投影为 DeepSeek 格式
	// POST /v1/tools/fetch → Keenable /v1/fetch，响应投影为 DeepSeek 格式
	// DeepSeek 兼容客户端支持
	case deepseekSearchPath:
		if r.Method != http.MethodPost {
			writeEmpty(w, http.StatusMethodNotAllowed)
			return
		}
		s.handleDeepSeekSearch(w, r)
	case deepseekFetchPath:
		if r.Method != http.MethodPost {
			writeEmpty(w, http.StatusMethodNotAllowed)
			return
		}
		s.handleDeepSeekFetch(w, r)
	case "/mcp":
		// Origin 校验（规范 MUST）：防止 DNS rebinding 攻击。
		// 浏览器发起的跨源请求带 Origin；恶意站点可让浏览器把请求打到本服务，
		// 若不校验 Origin，攻击者就能借受害者浏览器调用本地/内网 MCP。
		// 规则：Origin 存在时必须是 http/https 的绝对 URL；否则 403。
		// 非浏览器客户端（Claude Code / cursor 等）不带 Origin，不受影响。
		if !originAllowed(r.Header.Get("origin")) {
			writeJSON(w, http.StatusForbidden,
				`{"jsonrpc":"2.0","error":{"code":-32600,"message":"Origin 不被允许"}}`)
			return
		}
		switch r.Method {
		case http.MethodPost:
			s.handleMCPPost(w, r)
		case http.MethodGet:
			writeEmpty(w, http.StatusMethodNotAllowed)
		case http.MethodDelete:
			// 2026-07-28 移除了协议级 session（SEP-2575）：GET 流端点已删、
			// DELETE 会话终止不再存在。规范：此类请求 MUST 回 405。
			writeEmpty(w, http.StatusMethodNotAllowed)
		default:
			writeEmpty(w, http.StatusMethodNotAllowed)
		}
	default:
		writeJSON(w, http.StatusNotFound, `{"error":"未找到"}`)
	}
}

// MCP POST 处理

func (s *server) handleMCPPost(w http.ResponseWriter, r *http.Request) {
	// 并发限流：超限返回 429，而非冒泡成 500
	if s.state.inflight.Add(1) > maxConcurrent {
		s.state.inflight.Add(-1)
		writeJSON(w, http.StatusTooManyRequests,
			`{"jsonrpc":"2.0","error":{"code":-32000,"message":"并发请求数过多"}}`)
		return
	}
	defer s.state.inflight.Add(-1)

	// Content-Length 大小检查（缺失/chunked 时交给下面读体后的长度复查）
	if cl := r.Header.Get("content-length"); cl != "" {
		if n, err := strconv.Atoi(cl); err == nil && n > maxBody {
			writeJSON(w, http.StatusRequestEntityTooLarge,
				`{"jsonrpc":"2.0","error":{"code":-32600,"message":"请求体过大"}}`)
			return
		}
	}

	// 读体上限 maxBody+1：多读一个字节即可判定超限，避免把 100MB 全吃进内存
	// （Go wasm 的 linear memory 只涨不缩，128MB isolate 限制下这是硬约束）
	body, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		writeJSON(w, http.StatusBadRequest,
			`{"jsonrpc":"2.0","error":{"code":-32700,"message":"读取请求体失败"}}`)
		return
	}

	// Single-tier authentication: 本服务只对 owner 开放。
	// 匿名/错误 token 一律 401，不降级成受限层。
	// 出口 IP 的免费额度交给全网，且权限分支本身就是一条多余的攻击面）。
	// 放在 413/429 之后：超大请求仍按 413 处理，不因无凭据先吃一遍读体。
	if !authorized(r, s.env) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="mcp"`)
		writeJSON(w, http.StatusUnauthorized,
			`{"jsonrpc":"2.0","error":{"code":-32001,"message":"未授权：需要 Bearer <MY_OWN_KEY>"}}`)
		return
	}
	s.handleRPC(w, r, body)
}

// JSON-RPC 请求处理
// 两种路由方式（向后兼容）：
//   2026-07-28: 从 Mcp-Method / Mcp-Name Header 读取
//   旧版本: 从 JSON-RPC body 的 method 字段读取
// 支持的方法：initialize, ping, notifications/*, tools/list, tools/call,
//             resources/list, prompts/list, server/discover

func (s *server) handleRPC(w http.ResponseWriter, r *http.Request, body []byte) {
	// 请求体大小检查（content-length 可缺失，故按实际长度复查）
	if len(body) > maxBody {
		rpcErr(w, nil, -32600, "请求体过大")
		return
	}

	req, ok := parseRPCRequest(body)
	if !ok {
		// 解析失败：id 读不出来 → 规范允许回 HTTP 400 且 JSON-RPC 无 id。
		// 2026-07-28 起解析错误属 transport 层失败，回 400 而非 200。
		rpcErrStatus(w, nil, http.StatusBadRequest, -32700, "解析错误")
		return
	}

	// 协议版本（头 + body _meta 双来源必须一致）：
	//   - 头缺失 → legacy（2025-11-25 及更早客户端没这个头，按 2025-03-26 处理）
	//   - 头存在但不支持 → 400 + UnsupportedProtocolVersion(-32022)（列出支持版本）
	//   - 头与 body _meta.protocolVersion 不一致 → 400 + HeaderMismatch(-32020)
	protoVersion, hasProto := headerValue(r.Header, "MCP-Protocol-Version")
	if hasProto && !containsStr(mcpVersions, protoVersion) {
		rpcErrData(w, req.id, http.StatusBadRequest, -32022,
			"Unsupported protocol version: "+protoVersion,
			map[string]any{"supportedVersions": mcpVersions})
		return
	}
	modern := hasProto && protoVersion >= standardHeadersVersion

	// 2026-07-28 SEP-2243: 优先从 Mcp-Method Header 读取方法名（网关/路由友好）；
	// Header 与 body.method 同时存在且不一致时拒绝
	hdrMethod, hasHdrMethod := headerValue(r.Header, "Mcp-Method")
	var bodyMethod *string
	if req.method != "" {
		bodyMethod = &req.method
	}
	var hdrMethodPtr *string
	if hasHdrMethod {
		hdrMethodPtr = &hdrMethod
	}
	if sep2243Disagree(hdrMethodPtr, bodyMethod) {
		rpcErrStatus(w, req.id, http.StatusBadRequest, -32020,
			"Mcp-Method Header 与请求体 method 不一致")
		return
	}
	method := req.method
	if hasHdrMethod {
		method = hdrMethod
	}

	// SEP-2243 强校验（rmcp 对齐）：仅当请求声明 2026-07-28+ 协议版本时启用；
	// 旧版本客户端零影响。tools/call 的 Mcp-Param-* 在分发臂内带工具 schema 二次校验。
	if modern {
		// 校验对象用**已解析的 method**（Header 优先）而非原始 body：本协议允许
		// body 省略 method、只走 Mcp-Method 头，直接序列化 rpc 会让 hdr≠body 比较
		// 把合法的 header 路由请求全部判 -32020，与「单侧缺失回退」语义矛盾。
		rpcVal := map[string]any{"method": method, "params": req.params}
		if err := validateSEP2243(lowerHeaders(r.Header), standardHeadersVersion, rpcVal, nil); err != nil {
			rpcErrStatus(w, req.id, http.StatusBadRequest, -32020, err.Error())
			return
		}
		// body _meta.protocolVersion 与头一致性（规范 MUST）。
		if params, ok := req.params.(map[string]any); ok {
			if meta, ok := params["_meta"].(map[string]any); ok {
				if bv, ok := meta["io.modelcontextprotocol/protocolVersion"].(string); ok && bv != protoVersion {
					rpcErrStatus(w, req.id, http.StatusBadRequest, -32020,
						"MCP-Protocol-Version Header 与 body _meta.protocolVersion 不一致")
					return
				}
			}
		}
	}

	switch {
	// MCP 初始化握手：版本协商
	case method == "initialize":
		clientVersion := ""
		if params, ok := req.params.(map[string]any); ok {
			if v, ok := params["protocolVersion"].(string); ok {
				clientVersion = v
			}
		}
		negotiated := mcpDefaultVersion
		for _, v := range mcpVersions {
			if v == clientVersion {
				negotiated = clientVersion
				break
			}
		}
		// 兼容降级：initialize 响应只保留旧版规范字段，避免严格 SDK 反序列化失败
		// （旧版客户端 InitializeResult 为严格强类型，遇 resultType 等未知字段会失败）
		rpcOKLegacy(w, req.id, map[string]any{
			"protocolVersion": negotiated,
			"capabilities":    serverCapabilities(),
			"serverInfo":      serverInfo(),
		})

	// 心跳检测
	case method == "ping":
		rpcOK(w, req.id, map[string]any{}, modern)

	// 通知类消息（无需响应数据，返回 202）
	case strings.HasPrefix(method, "notifications/"):
		writeEmpty(w, http.StatusAccepted)

	// 工具列表：单层鉴权后返回全量
	case method == "tools/list":
		tools := make([]any, 0, len(allTools))
		for _, t := range toolDefs() {
			m, ok := t.(map[string]any)
			if !ok {
				continue
			}
			tools = append(tools, m)
		}
		result := map[string]any{"tools": tools}
		// ttlMs/cacheScope 为 2026-07-28 缓存元数据（SEP-2549），仅现代客户端下发。
		// 规范 MUST：tools/list 的 complete 结果必须带缓存提示。
		if modern {
			result["ttlMs"] = toolListTTLMS // 客户端缓存 10 分钟
			result["cacheScope"] = "public"
		}
		rpcOKCacheable(w, req.id, result, modern)

	// 工具调用：分发到 callTool
	case method == "tools/call":
		params, _ := req.params.(map[string]any)
		hdrName, hasHdrName := headerValue(r.Header, "Mcp-Name")
		var bodyName *string
		if s, ok := params["name"].(string); ok {
			bodyName = &s
		}
		var hdrNamePtr *string
		if hasHdrName {
			hdrNamePtr = &hdrName
		}
		if sep2243Disagree(hdrNamePtr, bodyName) {
			rpcErrStatus(w, req.id, http.StatusBadRequest, -32020,
				"Mcp-Name Header 与请求体 name 不一致")
			return
		}
		name := ""
		switch {
		case hasHdrName:
			name = hdrName
		case bodyName != nil:
			name = *bodyName
		}

		if name == "" {
			rpcErr(w, req.id, -32602, "工具名称为必填项")
			return
		}
		// 白名单：仅已注册工具可调用（单层鉴权后无层间差异）
		if !isKnownTool(name) {
			rpcErr(w, req.id, errToolDenied, "该工具在当前权限下不可用")
			return
		}

		// SEP-2243 Mcp-Param-* 校验（2026-07-28 客户端）：带工具 schema 二次校验
		if modern {
			fullReq := map[string]any{
				"method": "tools/call",
				"params": map[string]any{"name": name, "arguments": params["arguments"]},
			}
			if err := validateSEP2243(lowerHeaders(r.Header), standardHeadersVersion, fullReq, toolSchema(name)); err != nil {
				rpcErrStatus(w, req.id, http.StatusBadRequest, -32020, err.Error())
				return
			}
		}

		args, _ := params["arguments"].(map[string]any)
		s.handleToolCall(w, r, req.id, name, args, modern, params)

	// 资源/提示列表（当前为空，仅返回空数组）
	case method == "resources/list" || method == "prompts/list":
		result := map[string]any{}
		if method == "resources/list" {
			result["resources"] = []any{}
		} else {
			result["prompts"] = []any{}
		}
		// SEP-2549：list 类结果 MUST 带缓存提示
		if modern {
			result["ttlMs"] = toolListTTLMS
			result["cacheScope"] = "public"
		}
		rpcOKCacheable(w, req.id, result, modern)

	// logging/setLevel：legacy 兼容空实现。
	// SEP-2577（Final 2026-07-28）弃用 logging 能力，2026-07-28 起日志级别走
	// 每请求 _meta.io.modelcontextprotocol/logLevel；但 2025-06-18/2025-11-25
	// 线的客户端与官方 conformance 仍会调用 setLevel。空结果应答即可，
	// 不宣告 logging 能力（宣告少于实现是合法的，反之是违规）。
	case method == "logging/setLevel":
		rpcOK(w, req.id, map[string]any{}, modern)

	// 服务发现（2026-07-28 新增词汇，现代协议专用 → 恒按新规范响应）
	case method == "server/discover":
		result := map[string]any{
			"supportedVersions": mcpVersions,
			"serverInfo":        serverInfo(),
			"capabilities":      serverCapabilities(),
		}
		// SEP-2549：server/discover 的 complete 结果 MUST 带缓存提示
		if modern {
			result["ttlMs"] = toolListTTLMS
			result["cacheScope"] = "public"
		}
		rpcOKCacheable(w, req.id, result, true)

	// 未知方法：modern 回 404 + -32601；legacy 恒 200（老 SDK 不解析
	// 非 200 响应体里的 JSON-RPC 错误）。
	default:
		if modern {
			rpcErrStatus(w, req.id, http.StatusNotFound, -32601, "未找到方法: "+method)
		} else {
			rpcErr(w, req.id, -32601, "未找到方法: "+method)
		}
	}
}

// handleToolCall 手写工具调用处理器：验证工具名 → 调用 → 包装为 MCP 格式。
// 工具输出为上游原始 JSON，信封只带网关自有元数据（工具名/耗时）。
//
// 流式：web_search 在客户端 Accept 含 text/event-stream 时走 SSE 响应——
// 上游每来一段 token 就发一个 notifications/progress，最后一个事件是
// 完整的 JSON-RPC 响应（与非流式等价）。
func (s *server) handleToolCall(w http.ResponseWriter, r *http.Request, id json.RawMessage, name string, args map[string]any, modern bool, params map[string]any) {
	started := time.Now()

	// 手写工具：验证工具名（避免重复解析）
	exists := false
	for _, t := range toolDefs() {
		if m, ok := t.(map[string]any); ok && m["name"] == name {
			exists = true
			break
		}
	}
	if !exists {
		rpcErr(w, id, -32602, "未知工具: "+name)
		return
	}

	// stream 只是传输提示，不是上游参数：不移除的话，非 SSE 回退会被
	// rejectUnknownArgs 当成未知参数拒绝。
	if name == "web_search" {
		delete(args, "stream")
	}

	// 流式路径：仅 web_search 支持（唯一上游可流式的工具），且客户端接受 SSE。
	if name == "web_search" && wantsSSE(r) {
		if err := rejectUnknownArgs(name, args); err != nil {
			rpcErr(w, id, -32602, err.Error())
			return
		}
		s.handleToolCallStream(w, r, id, name, args, modern, started, params)
		return
	}

	data, err := callTool(r.Context(), name, args, s.env, s.doer)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		// 错误也包装为 MCP 格式响应；isError 置于 CallToolResult 顶层（规范位置），
		// 调用方按 isError 分流，不再误读 content 内嵌标记
		text, _ := marshalJSON(map[string]any{
			"error":      err.Error(),
			"tool":       name,
			"elapsed_ms": elapsed,
		})
		rpcOKContent(w, id, map[string]any{"type": "text", "text": string(text)}, modern, true)
		return
	}
	// 透传模式：data 为上游原始 JSON，网关不加中间件——
	//   不清洗、不归一、不截断；信封只带网关自有元数据（工具名/耗时）
	text, _ := marshalJSON(map[string]any{
		"tool":       name,
		"elapsed_ms": elapsed,
		"data":       data,
	})
	rpcOKContent(w, id, map[string]any{"type": "text", "text": string(text)}, modern, false)
}

// wantsSSE 判断客户端是否接受 SSE 响应（2026-07-28 传输层 MUST：客户端
// 必须在 Accept 里同时列 application/json 与 text/event-stream）。
//
// 只认显式声明：Accept 缺失或不含 text/event-stream 时一律走 JSON，
// 避免把不支持分流的旧客户端拉进流式路径。
func wantsSSE(r *http.Request) bool {
	for _, v := range r.Header.Values("Accept") {
		for _, part := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(strings.SplitN(part, ";", 2)[0]), "text/event-stream") {
				return true
			}
		}
	}
	return false
}

// handleToolCallStream 以 SSE 输出 web_search 的结果。
//
// 线格式（对齐官方 go-sdk 的 writeEvent）：
//
//	event: message\ndata: {"jsonrpc":"2.0","method":"notifications/progress","params":{...}}\n\n
//	event: message\ndata: {"jsonrpc":"2.0","id":1,"result":{...}}\n\n
//
// 最后一个事件后流即关闭（规范：最终响应 SHOULD 终止流）。
func (s *server) handleToolCallStream(w http.ResponseWriter, r *http.Request, id json.RawMessage,
	name string, args map[string]any, modern bool, started time.Time, params map[string]any) {

	flusher, _ := w.(http.Flusher)
	w.Header().Set("content-type", "text/event-stream")
	w.Header().Set("cache-control", "no-cache")
	// 规范 SHOULD：让 nginx 等反代关掉缓冲，否则事件会被攒住。
	w.Header().Set("x-accel-buffering", "no")
	w.Header().Set("access-control-allow-origin", "*")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}

	// 未收到客户端 progressToken 时不得发送 notifications/progress（2026-07-28 MUST）。
	token, hasToken := progressTokenOf(params)
	// 用接口类型而不是具体指针：指向 nil 的具体指针装进接口后不等于 nil，
	// exaAnswerStreamed 的 nil 判断会失效。
	var sink answerStreamSink
	if hasToken {
		sink = &sseProgressSink{w: w, flusher: flusher, token: token}
	}

	answer, citations, cost, err := exaAnswerStreamed(r.Context(), args, s.env, s.doer, sink)
	elapsed := time.Since(started).Milliseconds()

	var result map[string]any
	if err != nil {
		text, _ := marshalJSON(map[string]any{
			"error":      err.Error(),
			"tool":       name,
			"elapsed_ms": elapsed,
		})
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}, "isError": true}
	} else {
		data := map[string]any{"answer": answer}
		if citations != nil {
			data["citations"] = citations
		}
		if cost != nil {
			data["costDollars"] = cost
		}
		text, _ := marshalJSON(map[string]any{
			"tool":       name,
			"elapsed_ms": elapsed,
			"data":       data,
		})
		result = map[string]any{"content": []any{map[string]any{"type": "text", "text": string(text)}}}
	}
	if modern {
		result["resultType"] = "complete"
		stampServerInfo(result)
	}

	env := rpcEnvelope{JSONRPC: "2.0", ID: id, Result: rawResult(result)}
	raw, merr := marshalJSON(env)
	if merr != nil {
		raw = []byte(`{"jsonrpc":"2.0","error":{"code":-32603,"message":"内部错误"}}`)
	}
	_, _ = w.Write([]byte("event: message\ndata: "))
	_, _ = w.Write(raw)
	_, _ = w.Write([]byte("\n\n"))
	if flusher != nil {
		flusher.Flush()
	}
}

// rawResult 序列化结果；失败时回退成 JSON-RPC 错误体（调用方拿到可解析的响应）。
func rawResult(result map[string]any) json.RawMessage {
	raw, err := marshalJSON(result)
	if err != nil {
		return json.RawMessage(`{"jsonrpc":"2.0","error":{"code":-32603,"message":"内部错误"}}`)
	}
	return raw
}

// progressTokenOf 取客户端在 params._meta.progressToken 里给的值；
// 未给则返回 hasToken=false，调用方不得发送 progress 通知。
func progressTokenOf(params map[string]any) (any, bool) {
	meta, ok := params["_meta"].(map[string]any)
	if !ok {
		return nil, false
	}
	token, ok := meta["progressToken"]
	if !ok || token == nil {
		return nil, false
	}
	switch token.(type) {
	case string, json.Number, float64, int, int64:
		return token, true
	}
	return nil, false
}

// sseProgressSink 把答案增量写成 notifications/progress 事件。
type sseProgressSink struct {
	w       http.ResponseWriter
	flusher http.Flusher
	token   any
	n       int
}

func (s *sseProgressSink) delta(text string) error {
	s.n++
	note := map[string]any{
		"jsonrpc": "2.0",
		"method":  "notifications/progress",
		"params": map[string]any{
			"progressToken": s.token,
			"progress":      s.n,
			"message":       text,
		},
	}
	raw, err := marshalJSON(note)
	if err != nil {
		return err
	}
	if _, err := s.w.Write([]byte("event: message\ndata: ")); err != nil {
		return err
	}
	if _, err := s.w.Write(raw); err != nil {
		return err
	}
	if _, err := s.w.Write([]byte("\n\n")); err != nil {
		return err
	}
	if s.flusher != nil {
		s.flusher.Flush()
	}
	return nil
}

// 认证鉴权

// authorized 单层鉴权：只接受 Authorization: Bearer <MY_OWN_KEY>，其余一律拒绝。
//
// 单层的原因：多数上游的配额按本 Worker 出口 IP 计，对匿名开放等于把
// 自家配额交给全网；因此不提供匿名层。
func authorized(r *http.Request, env EnvGetter) bool {
	owner := env("MY_OWN_KEY")
	auth := r.Header.Get("authorization")
	if len(auth) < len("bearer ") || !strings.EqualFold(auth[:len("bearer ")], "bearer ") {
		return false
	}
	return matchesOwner(auth[len("bearer "):], owner)
}

// matchesOwner 是鉴权的安全不变式，抽成纯函数便于宿主单测：
// 凭据必须与配置 key 精确匹配（timing-safe），空凭据/空配置 key 一律不通过
// ——否则 MY_OWN_KEY 被误配为空串时，"Authorization: Bearer " 会变成通行证。
func matchesOwner(token, ownerKey string) bool {
	return ownerKey != "" && token != "" && timingSafeEqual(token, ownerKey)
}

// JSON-RPC 数据结构

// rpcRequest 解析后的请求。字段名对齐 serde 的 JsonRpcRequest：
// jsonrpc 必填且必须为字符串；method 可省略（默认 ""）；id/params 可省略。
type rpcRequest struct {
	jsonrpc string
	method  string
	id      json.RawMessage
	params  any
}

// parseRPCRequest 解析 JSON-RPC 请求；ok=false → -32700 解析错误。
func parseRPCRequest(body []byte) (*rpcRequest, bool) {
	dec := json.NewDecoder(bytes.NewReader(body))
	var raw map[string]json.RawMessage
	if err := dec.Decode(&raw); err != nil {
		return nil, false
	}
	// serde_json::from_str 要求整个输入是一个 JSON 值：拒绝尾随垃圾
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, false
	}

	jsonrpcRaw, ok := raw["jsonrpc"]
	if !ok {
		return nil, false
	}
	jsonrpc, ok := decodeJSONString(jsonrpcRaw)
	if !ok {
		return nil, false
	}

	method := ""
	if m, ok := raw["method"]; ok {
		if method, ok = decodeJSONString(m); !ok {
			return nil, false
		}
	}

	var params any
	if p, ok := raw["params"]; ok {
		d := json.NewDecoder(bytes.NewReader(p))
		d.UseNumber()
		if err := d.Decode(&params); err != nil {
			return nil, false
		}
	}

	return &rpcRequest{
		jsonrpc: jsonrpc,
		method:  method,
		// id 缺失 → nil（序列化为 null，与 serde Option<Value> 一致）；
		// 用 RawMessage 原样回显，不经过浮点往返
		id:     raw["id"],
		params: params,
	}, true
}

// decodeJSONString 只接受 JSON 字符串（serde 的 String 字段不接受 null/数字）。
func decodeJSONString(raw json.RawMessage) (string, bool) {
	if len(raw) == 0 || raw[0] != '"' {
		return "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", false
	}
	return s, true
}

// sep2243Disagree Header 与 body 同时存在且（trim 后）不一致 → 必须拒绝。
// 单侧缺省时回退 body（兼容旧版客户端）。
func sep2243Disagree(header, body *string) bool {
	if header == nil || body == nil {
		return false
	}
	return strings.TrimSpace(*header) != strings.TrimSpace(*body)
}

// 响应辅助

type rpcEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

// rpcOK 构造 JSON-RPC 成功响应。
// modern=true（请求声明 MCP-Protocol-Version >= 2026-07-28）时按规范补
// resultType: "complete"；legacy 请求不 stamp——旧版 SDK（如 Goose/rmcp）
// 严格反序列化会被未知字段击碎（对齐官方 go-sdk PR #1060）。
func rpcOK(w http.ResponseWriter, id json.RawMessage, result any, modern bool) {
	if modern {
		// 仅对 object 结果补默认值——对非 object 的值索引字符串键没有意义
		if m, ok := result.(map[string]any); ok {
			if _, exists := m["resultType"]; !exists {
				m["resultType"] = "complete"
			}
			stampServerInfo(m)
		}
	}
	raw, err := marshalJSON(result)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, `{"error":"内部错误","code":"internal_error"}`)
		return
	}
	writeRPC(w, rpcEnvelope{JSONRPC: "2.0", ID: id, Result: raw})
}

// stampServerInfo 在结果的 _meta 里写入 io.modelcontextprotocol/serverInfo。
//
// 2026-07-28 移除了 initialize 握手（SEP-2575），服务端没有别的时机自报身份，
// 规范因此要求「每个 result 的 _meta 都带 serverInfo」（级别 SHOULD）。
//
// 仅 modern 路径调用：legacy 客户端的 result schema 更窄，额外塞 _meta 有
// 触发严格反序列化失败的风险（与 resultType 同理）。
func stampServerInfo(result map[string]any) {
	meta, ok := result["_meta"].(map[string]any)
	if !ok {
		meta = map[string]any{}
		result["_meta"] = meta
	}
	if _, exists := meta[metaServerInfoKey]; exists {
		return
	}
	meta[metaServerInfoKey] = serverInfo()
}

// rpcOKCacheable 构造可缓存的列表类响应（SEP-2549）：
// 同时下发协议层 ttlMs/cacheScope 与 HTTP 层 Cache-Control/ETag，
// 让 CDN 与客户端两层都能命中缓存。
//
// ETag 由响应体哈希得出——工具集不变则 ETag 不变，客户端可做条件请求。
func rpcOKCacheable(w http.ResponseWriter, id json.RawMessage, result map[string]any, modern bool) {
	if modern {
		result["resultType"] = "complete"
		stampServerInfo(result)
	}
	raw, err := marshalJSON(result)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, `{"error":"内部错误","code":"internal_error"}`)
		return
	}
	env := rpcEnvelope{JSONRPC: "2.0", ID: id, Result: raw}
	body, err := marshalJSON(env)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, `{"error":"内部错误","code":"internal_error"}`)
		return
	}
	// ETag 必须是 body 的强校验值：内容变了必须变。
	sum := sha256.Sum256(body)
	etag := `"` + hex.EncodeToString(sum[:16]) + `"`
	w.Header().Set("etag", etag)
	w.Header().Set("cache-control", "public, max-age=600")
	w.Header().Set("vary", "Authorization, MCP-Protocol-Version")
	w.Header().Set("content-type", "application/json")
	w.Header().Set("access-control-allow-origin", "*")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
}

// rpcOKLegacy 构造旧版 JSON-RPC 成功响应（不强加 resultType）——initialize 握手专用。
func rpcOKLegacy(w http.ResponseWriter, id json.RawMessage, result any) {
	raw, err := marshalJSON(result)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, `{"error":"内部错误","code":"internal_error"}`)
		return
	}
	writeRPC(w, rpcEnvelope{JSONRPC: "2.0", ID: id, Result: raw})
}

// rpcOKContent 构造工具调用的成功响应（MCP 格式：content 数组包裹 text 类型）。
// is_error=true 时按 2025-03-26+ 规范在 CallToolResult 顶层置 isError，
// 成功路径省略（规范默认 false）——legacy 客户端零影响。
func rpcOKContent(w http.ResponseWriter, id json.RawMessage, content any, modern, isError bool) {
	body := map[string]any{"content": []any{content}}
	if isError {
		body["isError"] = true
	}
	if modern {
		body["resultType"] = "complete"
	}
	rpcOK(w, id, body, modern)
}

// rpcErr 构造 JSON-RPC 错误响应。
// legacy（无 MCP-Protocol-Version 头）→ 恒 200；modern → 按规范给 400/404。
func rpcErr(w http.ResponseWriter, id json.RawMessage, code int, message string) {
	writeRPC(w, rpcEnvelope{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}})
}

// rpcErrStatus 带显式 HTTP 状态码的错误写入（modern 路径专用）。
// id 为 nil 时按规范回 null（无 id 的错误响应，如解析失败前的拒绝）。
func rpcErrStatus(w http.ResponseWriter, id json.RawMessage, status int, code int, message string) {
	writeRPCStatus(w, rpcEnvelope{JSONRPC: "2.0", ID: id, Error: &rpcError{Code: code, Message: message}}, status)
}

// rpcErrData 带 `error.data` 的错误写入：UnsupportedProtocolVersion 的
// `supported` 版本列表、MissingRequiredClientCapability 的 missingCapabilities
// 都靠 data 传递（规范要求携带这些结构）。
func rpcErrData(w http.ResponseWriter, id json.RawMessage, status int, code int, message string, data any) {
	raw, err := marshalJSON(data)
	if err != nil {
		writeRPCStatus(w, rpcEnvelope{JSONRPC: "2.0", ID: id,
			Error: &rpcError{Code: code, Message: message}}, status)
		return
	}
	writeRPCStatus(w, rpcEnvelope{JSONRPC: "2.0", ID: id,
		Error: &rpcError{Code: code, Message: message, Data: raw}}, status)
}

// writeRPC 写出 JSON-RPC 响应。
// 带 access-control-allow-origin：浏览器侧 MCP 客户端（MCP Apps / Web 控制台）
// 跨源读取响应需要它；MCP 用 Authorization 头而非 cookie，`*` 无凭证泄露面。
func writeRPC(w http.ResponseWriter, env rpcEnvelope) {
	writeRPCStatus(w, env, http.StatusOK)
}

// writeRPCStatus 带显式 HTTP 状态码写出（2026-07-28 规范 MUST：400/404/403）。
func writeRPCStatus(w http.ResponseWriter, env rpcEnvelope, status int) {
	b, err := marshalJSON(env)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, `{"error":"内部错误","code":"internal_error"}`)
		return
	}
	w.Header().Set("content-type", "application/json")
	w.Header().Set("access-control-allow-origin", "*")
	w.WriteHeader(status)
	_, _ = w.Write(b)
}

// writeJSON 通用 JSON 响应（带 CORS 头）。
func writeJSON(w http.ResponseWriter, status int, body string) {
	w.Header().Set("content-type", "application/json")
	w.Header().Set("access-control-allow-origin", "*")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// writeEmpty 空响应（带 CORS 头）。
func writeEmpty(w http.ResponseWriter, status int) {
	w.Header().Set("access-control-allow-origin", "*")
	w.WriteHeader(status)
}

// writeCORSPreflight CORS 预检响应。
func writeCORSPreflight(w http.ResponseWriter) {
	h := w.Header()
	h.Set("access-control-allow-origin", "*")
	h.Set("access-control-allow-methods", "POST, GET, DELETE, OPTIONS")
	h.Set("access-control-allow-headers", "Authorization, Content-Type, Mcp-Method, Mcp-Name, MCP-Protocol-Version")
	h.Set("access-control-max-age", "86400")
	w.WriteHeader(http.StatusNoContent)
}

// 公共辅助

// originAllowed 校验 Origin 头（规范 MUST，防 DNS rebinding）。
// 无 Origin 头放行（非浏览器客户端不发）；"null" 拒绝；跨源本身不拒绝。
func originAllowed(origin string) bool {
	if origin == "" {
		return true
	}
	if origin == "null" {
		return false
	}
	u, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return u.Host != ""
}

func serverInfo() map[string]any {
	return map[string]any{"name": serverName, "version": Version}
}

// serverCapabilities 只声明真正实现的能力：本服务器只有 tools。
// 宣告了却返回 -32601 会让客户端按「有该能力」协商后失败。
func serverCapabilities() map[string]any {
	return map[string]any{
		"tools": map[string]any{"listChanged": false},
	}
}

// headerValue 取第一个同名头（大小写不敏感）。第二个返回值区分「缺失」与「空串」。
func headerValue(h http.Header, name string) (string, bool) {
	vs := h.Values(name)
	if len(vs) == 0 {
		return "", false
	}
	return vs[0], true
}

// lowerHeaders 转成小写化 (name, value) 列表。排序只为确定性
// 。
func lowerHeaders(h http.Header) []headerKV {
	out := make([]headerKV, 0, len(h))
	for k, vs := range h {
		lk := strings.ToLower(k)
		for _, v := range vs {
			out = append(out, headerKV{name: lk, value: v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].name < out[j].name })
	return out
}
