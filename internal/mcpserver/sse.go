// SSE 上游流式读取
//
// Exa /answer 与 /search 支持 stream:true，返回 text/event-stream：
// 每个事件是 `data: <json>`，流以 `data: [DONE]` 结束（/search）；
// /answer 无 [DONE]，以 citations/cost 块收尾。
//
// 本文件只负责「把上游 SSE 拆成事件」，与 MCP 的输出形态解耦：
// 调用方决定事件是变成 notifications/progress 还是别的什么。

package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// sseEvent 是一个 SSE 事件：data 行的内容（多行以 \n 连接）。
type sseEvent struct {
	data string
}

// sseDecoder 增量解析 text/event-stream。
//
// 用 bufio.Scanner 而非 ReadString：SSE 允许一行很长（单个 JSON 块
// 可能几十 KB），Scanner 的默认 64KB 上限要显式抬高，且超长行要报错
// 而不是静默截断。
type sseDecoder struct {
	sc *bufio.Scanner
}

// newSSEDecoder 基于一个 reader 建 SSE 解析器。
func newSSEDecoder(r io.Reader) *sseDecoder {
	sc := bufio.NewScanner(r)
	// 单行上限 1 MB：单个 SSE 事件（一个 JSON 块）远小于此，
	// 超限说明上游发了非 SSE 内容或流损坏。
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return &sseDecoder{sc: sc}
}

// next 取下一个 SSE 事件；流结束返回 io.EOF。
//
// 只认 data: 字段——Exa 的流里没有 event: 行（官方 schema 明确
// 「Each event is emitted as `data: <json>`」）。注释行（以 : 开头）按
// SSE 规范忽略。
func (d *sseDecoder) next() (sseEvent, error) {
	var data []string
	for {
		if !d.sc.Scan() {
			if err := d.sc.Err(); err != nil {
				return sseEvent{}, err
			}
			if len(data) > 0 {
				return sseEvent{data: strings.Join(data, "\n")}, nil
			}
			return sseEvent{}, io.EOF
		}
		line := d.sc.Text()
		if line == "" {
			// 空行 = 事件结束
			if len(data) > 0 {
				return sseEvent{data: strings.Join(data, "\n")}, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // 注释/keep-alive
		}
		field, value, found := strings.Cut(line, ":")
		if !found {
			continue // 无字段名的行，按 SSE 规范忽略
		}
		// SSE 规范：冒号后若有单个空格则去掉
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "data":
			data = append(data, value)
		}
	}
}

// fetchSSE 发起一次请求并把响应体当 SSE 流读，逐事件回调。
//
// 与 fetchJSON 的差别：这里不把响应体读进内存，而是边读边回调；
// 调用方可以在收到第一个事件时就往下游转发，实现「首字尽快到达」。
//
// 返回 (事件数, 错误)。HTTP 状态非 200 时按上游结构化错误生成文案
// （与 fetchOKText 同策略：不外泄原始 body）。
func fetchSSE(ctx context.Context, doer Doer, url string, spec *upstreamReq, timeoutMS int,
	onEvent func(sseEvent) error) (int, error) {
	if spec.err != nil {
		return 0, spec.err
	}
	var rdr io.Reader
	if spec.body != nil {
		rdr = strings.NewReader(string(spec.body))
	}
	req, err := http.NewRequestWithContext(ctx, spec.method, url, rdr)
	if err != nil {
		return 0, err
	}
	for k, v := range spec.headers {
		req.Header.Set(k, v)
	}
	ctx2, cancel := context.WithTimeout(ctx, time.Duration(timeoutMS)*time.Millisecond)
	defer cancel()
	resp, err := doer.Do(req.WithContext(ctx2))
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		logError(fmt.Sprintf("上游 %s 返回 %d: %s", url, resp.StatusCode, truncateRunes(string(b), 200)))
		return 0, &upstreamHTTPError{
			Status:     resp.StatusCode,
			Detail:     upstreamErrorDetail(string(b)),
			RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), string(b)),
		}
	}
	dec := newSSEDecoder(resp.Body)
	n := 0
	for {
		ev, err := dec.next()
		if errors.Is(err, io.EOF) {
			return n, nil
		}
		if err != nil {
			return n, err
		}
		if ev.data == "" {
			continue
		}
		n++
		if err := onEvent(ev); err != nil {
			return n, err
		}
	}
}

// Exa /answer 的流式块

// exaAnswerStream 是 Exa /answer 流式响应里的一帧。
// AnswerStreamChunk 的四种帧靠字段存在与否区分，故用一个结构体带上全部字段。
type exaAnswerStream struct {
	Choices []struct {
		Delta struct {
			Content string `json:"content"`
		} `json:"delta"`
	} `json:"choices"`
	Citations   []any  `json:"citations"`
	CostDollars any    `json:"costDollars"`
	RequestID   string `json:"requestId"`
	Tag         string `json:"tag"`
	Payload     struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	} `json:"payload"`
}

// parseExaAnswerFrame 解析一帧 SSE 数据。
//
// "[DONE]" 不是 JSON，先行判定并跳过（上游若发它表示流结束）。
func parseExaAnswerFrame(data string) (*exaAnswerStream, bool, error) {
	data = strings.TrimSpace(data)
	if data == "" {
		return nil, false, nil
	}
	if data == "[DONE]" {
		return nil, true, nil
	}
	var f exaAnswerStream
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return nil, false, fmt.Errorf("SSE 帧解析失败: %v", err)
	}
	return &f, false, nil
}
