// 上游 HTTP 辅助：请求构造 / 响应解析 / 密钥轮询 / 错误文案
package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// defaultTimeoutMS 默认上游超时（毫秒）。设上限是为了避免上游阻塞占满并发槽。
	defaultTimeoutMS = 30_000
	// answerTimeoutMS Exa /answer 上限：避免上游长时间无响应，限制为 60s。
	answerTimeoutMS = 60_000
	// maxKeyIndex 单次最多扫描的密钥编号上限。
	maxKeyIndex = 20
	// missingKeyBreak 连续多少个编号缺失即停止（密钥编号不连续）。
	missingKeyBreak = 3
)

// upstreamReq 一次上游调用的请求描述（method/body/headers/超时）。
type upstreamReq struct {
	method  string
	body    []byte
	headers map[string]string
	timeout time.Duration
	err     error
}

// EnvGetter 取环境变量。宿主测试注入 map 实现，wasm 侧注入 cloudflare.Getenv。
type EnvGetter func(name string) string

// Doer 发上游请求。宿主测试注入 stub，wasm 侧注入 CF fetch transport。
type Doer interface {
	Do(req *http.Request) (*http.Response, error)
}

// jsonPost 构造 JSON POST：Content-Type + 附加头。
func jsonPost(body map[string]any, headers map[string]string) *upstreamReq {
	raw, err := marshalJSON(body)
	h := map[string]string{"Content-Type": "application/json"}
	for k, v := range headers {
		h[k] = v
	}
	return &upstreamReq{method: http.MethodPost, body: raw, headers: h, timeout: time.Duration(defaultTimeoutMS) * time.Millisecond, err: err}
}

// ssePost 同 jsonPost，但声明接受 text/event-stream（上游据此选流式响应）。
func ssePost(body map[string]any, headers map[string]string) *upstreamReq {
	spec := jsonPost(body, headers)
	spec.headers["Accept"] = "text/event-stream"
	return spec
}

// newSSERequest 构造一个可直接交给 Doer 的流式请求（与 fetchTextRaw 同路径，
// 只是不预读 body——响应体要留给调用方逐块读）。
func newSSERequest(ctx context.Context, url string, spec *upstreamReq, timeoutMS int) (*http.Request, context.CancelFunc, error) {
	if spec.err != nil {
		return nil, nil, spec.err
	}
	var rdr io.Reader
	if spec.body != nil {
		rdr = bytes.NewReader(spec.body)
	}
	req, err := http.NewRequestWithContext(ctx, spec.method, url, rdr)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range spec.headers {
		req.Header.Set(k, v)
	}
	ctx2, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	return req.WithContext(ctx2), cancel, nil
}

// 上游调用（带超时）

// fetchOKText 发起请求并返回响应文本；HTTP 状态非 200 时按上游结构化错误生成文案。
// 超时转成请求 deadline（wasm 侧 AbortController 真 abort，宿主侧由 http.Client 原生处理）：
// 不设超时的话，上游阻塞会一直占用并发槽。
func fetchOKText(ctx context.Context, doer Doer, url string, spec *upstreamReq, timeoutMS int) (string, error) {
	if spec.err != nil {
		return "", spec.err
	}
	ctx2, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	for attempt := 0; ; attempt++ {
		// 请求体每次重建：重试时旧的 reader 已被读空，复用会发出空 body。
		var rdr io.Reader
		if spec.body != nil {
			rdr = bytes.NewReader(spec.body)
		}
		req, err := http.NewRequestWithContext(ctx2, spec.method, url, rdr)
		if err != nil {
			return "", err
		}
		for k, v := range spec.headers {
			req.Header.Set(k, v)
		}
		resp, err := doer.Do(req)
		if err != nil {
			return "", err
		}
		b, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr != nil {
			return "", rerr
		}
		if resp.StatusCode == http.StatusOK {
			return string(b), nil
		}
		// 上游原始错误体只写服务端日志：本函数的 Err 文案会经 handleToolCall
		// 原样返回给调用方，而上游 4xx/5xx body 常含账号、密钥片段、内部地址。
		logError(fmt.Sprintf("上游 %s 返回 %d: %s", url, resp.StatusCode, truncateRunes(string(b), 200)))
		// 但结构化错误的 msg/message/error + code 字段是上游**设计给调用方**的文案
		// （如 {"code":10010,"msg":"任务提交队列已满，请稍后重试"}），
		// 提取它进 Err 以保留诊断能力——只报「上游返回 HTTP 400」会丢失「队列满」这一信息。
		// 只取白名单字段，原始 body 依旧不外泄。
		ue := &upstreamHTTPError{
			Status:     resp.StatusCode,
			Detail:     upstreamErrorDetail(string(b)),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), string(b)),
		}
		// 429 按上游给出的等待重试一次：限流窗口内换 key 无效（额度按组织算）。
		if attempt == 0 && ue.Status == http.StatusTooManyRequests &&
			ue.RetryAfter > 0 && ue.RetryAfter <= maxRateLimitWait {
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(ue.RetryAfter):
				continue
			}
		}
		return "", ue
	}
}

// upstreamHTTPError 上游非 200 的结构化错误，保留状态码供重试策略判断。
type upstreamHTTPError struct {
	Status     int
	Detail     string
	RetryAfter time.Duration
}

// parseRetryAfter 解析上游建议的等待：Retry-After 秒数优先，
// 其次响应体 retry_after_seconds 字段。无法解析返回 0。
func parseRetryAfter(header string, body string) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(header)); err == nil && n >= 0 {
		return time.Duration(n) * time.Second
	}
	if x, err := strconv.ParseFloat(strings.TrimSpace(header), 64); err == nil && x >= 0 {
		return time.Duration(x * float64(time.Second))
	}
	v, err := unmarshalAny(body)
	if err != nil {
		return 0
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return 0
	}
	if x, ok := obj["retry_after_seconds"]; ok {
		if n, ok := dsFloat(x); ok && n >= 0 {
			return time.Duration(n * float64(time.Second))
		}
	}
	return 0
}

func (e *upstreamHTTPError) Error() string {
	// 402 官方要求停止而不是继续重试：补一句可操作的说明，让调用方知道
	// 该去充值而不是重发同一个请求。
	if e.Status == http.StatusPaymentRequired {
		return fmt.Sprintf("上游返回 HTTP 402 额度耗尽（所有可用的 key 都已用尽余额，需要充值后再调用，重试无效）%s", e.Detail)
	}
	// 429 带等待时长：调用方照着等再重试，而不是立刻重发继续吃限流。
	if e.Status == http.StatusTooManyRequests && e.RetryAfter > 0 {
		return fmt.Sprintf("上游返回 HTTP 429 限流（%d 秒后可重试）%s", int(e.RetryAfter.Seconds()), e.Detail)
	}
	return fmt.Sprintf("上游返回 HTTP %d%s", e.Status, e.Detail)
}

// retryableKeyError 判断某次上游失败是否值得切换 key 重试。
//
// 401/402/403 表示该 key 本身不可用（失效、额度耗尽或无权限），切换 key 有效；
// 429 是限流，换 key 能绕开；5xx 是上游抖动，换 key 同样可能恢复。
// 402 官方要求停止：本层按 key 池换下一个 key（每个 key 余额独立），全部
// 402 时由 describeUpstreamError 如实说明「额度耗尽」，避免调用方反复重试。
// 400/404/422 等是请求本身的问题（URL 不对、参数错），换 key 只会再烧一次额度，
// 因此直接失败。无状态码的错误（网络中断/超时）无法定性，按可重试处理。
func retryableKeyError(err error) bool {
	var ue *upstreamHTTPError
	if errors.As(err, &ue) {
		switch ue.Status {
		case http.StatusUnauthorized, http.StatusPaymentRequired, http.StatusForbidden,
			http.StatusRequestTimeout, http.StatusTooManyRequests:
			return true
		}
		return ue.Status >= 500
	}
	return true
}

// fetchJSON 发起请求并解析 JSON 响应（默认超时），非 200 返回带上游 detail 的错误。
func fetchJSON(ctx context.Context, doer Doer, url string, spec *upstreamReq) (any, error) {
	text, err := fetchOKText(ctx, doer, url, spec, defaultTimeoutMS)
	if err != nil {
		return nil, err
	}
	return parseJSON(text, "JSON 解析失败: ")
}

// maxRateLimitWait 单次 429 等待的上限：上游建议的等待超过这个值时
// 直接把错误交给调用方，让它决定是等还是换路径。
const maxRateLimitWait = 3 * time.Second

// parseJSON 解析 JSON 文本；prefix 用于区分不同调用点的错误上下文。
// UseNumber 保住上游数字的字面量，避免 float64 往返改写成不同文本。
func parseJSON(text, prefix string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("%s%v", prefix, err)
	}
	return v, nil
}

// unmarshalAny 同 parseJSON，但用于内部响应（错误文案由调用方决定）。
func unmarshalAny(text string) (any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	return v, dec.Decode(&v)
}

// upstreamErrorDetail 从上游错误体提取 (code, msg) 白名单字段。
//
// 两条约束：
//   - msg 为 JSON null 时不阻断后续字段的依次尝试（serde 的 get 对 null 键返回
//     Some(Null)，直接 and_then 会让 message/error 整条链提前终止）；
//   - code 与 msg 都按字符截断，防止上游在字段里放长串变相回显原始 body。
func upstreamErrorDetail(text string) string {
	v, err := unmarshalAny(text)
	if err != nil {
		return ""
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	// field_text: 字符串值，或对象里的 message 字符串
	fieldText := func(x any) (string, bool) {
		if x == nil {
			return "", false
		}
		if s, ok := x.(string); ok {
			return s, true
		}
		if m, ok := x.(map[string]any); ok {
			if s, ok := m["message"].(string); ok {
				return s, true
			}
		}
		return "", false
	}

	msg, hasMsg := "", false
	for _, k := range []string{"msg", "message", "error"} {
		if x, exists := obj[k]; exists && x != nil {
			if s, ok := fieldText(x); ok {
				msg, hasMsg = truncateRunes(s, 120), true
				break
			}
		}
	}

	code, hasCode := "", false
	if x, exists := obj["code"]; exists && x != nil {
		if s, ok := x.(string); ok {
			code, hasCode = truncateRunes(s, 32), true
		} else if n, ok := x.(json.Number); ok {
			if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
				code, hasCode = strconv.FormatInt(i, 10), true
			}
		}
	}

	switch {
	case hasCode && hasMsg:
		return "（" + code + ": " + msg + "）"
	case hasCode:
		return "（" + code + "）"
	case hasMsg:
		return "（" + msg + "）"
	}
	return ""
}

// 密钥轮询
// 从环境变量中按编号查找密钥（如 EXA_API_KEY_1, EXA_API_KEY_2...）。
//
// 顺序轮转 + 死 key 隔离：
// 按全局游标顺序抽取有效 key，遇到 401/403 时在进程内隔离该 key，
// 避免后续请求重复命中已知失效凭据。

// keyCursor 是 {PREFIX} 各自的轮转游标（key 为 prefix）。
var (
	keyCursorMu sync.Mutex
	keyCursors  = map[string]int{}
)

// deadKeys 记录已判定失效的 key（401/403），进程内有效。
// Worker 实例被复用，游标与死 key 表随之延续；冷启动后重新学习一次。
var deadKeys = map[string]bool{}

// collectKeys 收集 {PREFIX}_1..20 的所有有效密钥（连续 3 个缺失停止）。
func collectKeys(env EnvGetter, prefix string) ([]string, error) {
	var keys []string
	missing := 0
	for i := 1; i <= maxKeyIndex; i++ {
		v := env(fmt.Sprintf("%s_%d", prefix, i))
		if v != "" {
			keys = append(keys, v)
			missing = 0
		} else {
			missing++
		}
		if missing >= missingKeyBreak {
			break
		}
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("未找到有效的密钥: %s", prefix)
	}
	return keys, nil
}

// nextKey 按游标顺序取下一个可用 key，跳过已知失效的 key。
// 游标只前进不回退，因此连续调用会将负载分摊到池中每个 key。
func nextKey(prefix string, keys []string) string {
	keyCursorMu.Lock()
	defer keyCursorMu.Unlock()
	n := len(keys)
	start := keyCursors[prefix] % n
	for i := 0; i < n; i++ {
		idx := (start + i) % n
		k := keys[idx]
		if deadKeys[k] {
			continue
		}
		keyCursors[prefix] = (idx + 1) % n
		return k
	}
	// 全池都被标记为死 key：返回游标所指那把，让上游再判一次，
	// 避免一次误判把整池锁死。
	k := keys[start]
	keyCursors[prefix] = (start + 1) % n
	return k
}

// markDead 把 401/403 的 key 记入死 key 表，后续请求直接跳过。
func markDead(key string) {
	keyCursorMu.Lock()
	deadKeys[key] = true
	keyCursorMu.Unlock()
}

// keyRetry 上游重试（顺序轮转 + 死 key 隔离）。
// attempts <= 0 表示遍历全部可用密钥。请求本身有问题时不换 key。
// 401/403 额外把该 key 标记为死 key。
func keyRetry(env EnvGetter, prefix string, attempts int, call func(key string) (any, error)) (any, error) {
	keys, err := collectKeys(env, prefix)
	if err != nil {
		return nil, err
	}
	if attempts <= 0 || attempts > len(keys) {
		attempts = len(keys)
	}
	failed := make(map[string]bool, len(keys))
	var lastErr error
	for i := 0; i < attempts; i++ {
		key := nextKey(prefix, keys)
		if failed[key] {
			break
		}
		v, err := call(key)
		if err == nil {
			return v, nil
		}
		lastErr = err
		failed[key] = true
		if !retryableKeyError(err) {
			return nil, err
		}
		var ue *upstreamHTTPError
		if errors.As(err, &ue) && (ue.Status == http.StatusUnauthorized || ue.Status == http.StatusForbidden) {
			markDead(key)
		}
	}
	if lastErr == nil {
		return nil, errors.New("上游调用失败")
	}
	return nil, lastErr
}

// 公共辅助

// requiredString 取必填字符串参数；空串/纯空白视为缺失。
// 空串必须在这里拦：上游对空 query 一律回 400，语义相同但会把请求
// 产生一次无效的上游请求，并消耗一次匿名额度。
func requiredString(args map[string]any, key string) (string, error) {
	if s, ok := args[key].(string); ok {
		if strings.TrimSpace(s) == "" {
			return "", fmt.Errorf("%s 不能为空", key)
		}
		return s, nil
	}
	return "", fmt.Errorf("%s 是必填项", key)
}

// stringListArg 取可选字符串数组参数，丢弃空项。
// JSON 解码（UseNumber）后数组是 []any；宿主直调时可能是 []string，两个都认。
func stringListArg(args map[string]any, key string) []string {
	switch v := args[key].(type) {
	case []string:
		out := make([]string, 0, len(v))
		for _, s := range v {
			if strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, e := range v {
			if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	}
	return nil
}

// optionalIntArg 取可选整数参数；缺失或非整数返回 (0, false)。
// MCP 参数经 UseNumber 解码，数字是 json.Number；宿主直调可能是 int/float64。
func optionalIntArg(args map[string]any, key string) (int, bool) {
	n, ok := optionalInt64Arg(args, key)
	return int(n), ok
}

// optionalInt64Arg 同 optionalIntArg，返回 int64——用于超出 32 位 int 的毫秒级
// 常量（TinyGo 的 int 是 32 位，标准 js/wasm 是 64 位，两者都要能编）。
func optionalInt64Arg(args map[string]any, key string) (int64, bool) {
	switch v := args[key].(type) {
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n, true
		}
	case int:
		return int64(v), true
	case int64:
		return v, true
	case float64:
		return int64(v), true
	}
	return 0, false
}

// requirePublicURL SSRF 预检：URL 必须是公网地址。
// 实现见 netguard.go（原在 worker-common，已内联）。
func requirePublicURL(raw string) error {
	_, host, err := parseHTTPURL(raw)
	if err != nil {
		return err
	}
	if isPrivateIP(host) {
		return errors.New("URL 必须是公网地址")
	}
	return nil
}

// numberField 取对象里的整数字段（UseNumber 与普通解码都兼容）。
func numberField(m map[string]any, key string) (int64, bool) {
	v, ok := m[key]
	if !ok {
		return 0, false
	}
	switch x := v.(type) {
	case json.Number:
		if n, err := strconv.ParseInt(x.String(), 10, 64); err == nil {
			return n, true
		}
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	}
	return 0, false
}

// truncateRunes 按字符数截取（避免字节切片在多字节 UTF-8 边界切坏）。
func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// encodeURIComponent 与 JS encodeURIComponent 等价（不保留的字符一律 UTF-8 百分号编码）。
// 不能用 url.QueryEscape：它把空格编成 '+'，且保留集合不同。
func encodeURIComponent(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' ||
			c == '-' || c == '_' || c == '.' || c == '!' || c == '~' ||
			c == '*' || c == '\'' || c == '(' || c == ')' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hexDigits[c>>4])
		b.WriteByte(hexDigits[c&0x0F])
	}
	return b.String()
}

// marshalJSON 序列化（不转义 <>&，与 serde_json 行为一致；去掉 Encoder 追加的换行）。
func marshalJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}
