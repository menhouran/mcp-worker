// web_search 的流式实现（Exa /answer, stream:true）。
//
// 帧型为 AnswerStreamChunk 的四种：choices[].delta.content 增量文本、
// citations[] 引用列表、costDollars+requestId 计费、tag="ERROR" 错误帧。
// 流以 citations/cost 帧收尾，`data: [DONE]` 也当结束。

package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
)

// answerStreamSink 接收流式增量。
//
// 上层用它把 delta 转成 MCP notifications/progress 或直接拼进最终响应；
// 返回 error 表示「下游已断开/不想继续」，流式读取随即中止。
type answerStreamSink interface {
	// delta 收到一段答案文本（可能为空串，表示心跳）。
	delta(text string) error
}

// exaAnswerStreamed 发起流式 /answer，把增量交给 sink，返回聚合后的答案。
//
// 返回 (answer, citations, costDollars, error)：
//   - answer 是累积的完整答案文本（与非流式 /answer 的 answer 字段等价）
//   - citations / costDollars 透传上游最后一帧（无则 nil）
//
// 与 exaAnswer 的差别仅在「是否流式」：参数体多一个 stream:true，
// 响应按 SSE 逐帧读，不把整个 body 读进内存。
func exaAnswerStreamed(ctx context.Context, args map[string]any, env EnvGetter, doer Doer,
	sink answerStreamSink) (string, []any, any, error) {

	q, err := requiredString(args, "query")
	if err != nil {
		return "", nil, nil, err
	}
	body := map[string]any{"query": q, "stream": true}

	// 单次尝试（与 exaAnswer 一致）：流一旦开了头就不能换 key 重来——
	// 上游已经产出 token，重试只会重复计费。key 失效会在第一帧前以
	// HTTP 状态暴露，此时 keyRetry 的换 key 逻辑仍然生效。
	var (
		answer    strings.Builder
		citations []any
		cost      any
	)
	n, err := keyRetry(env, "EXA_API_KEY", 1, func(key string) (any, error) {
		req, cancel, rerr := newSSERequest(ctx, "https://api.exa.ai/answer",
			ssePost(body, map[string]string{"x-api-key": key}), answerTimeoutMS)
		if rerr != nil {
			return nil, rerr
		}
		defer cancel()
		resp, derr := doer.Do(req)
		if derr != nil {
			return nil, derr
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
			logError(fmt.Sprintf("上游 /answer 返回 %d: %s", resp.StatusCode, truncateRunes(string(b), 200)))
			return nil, &upstreamHTTPError{
				Status:     resp.StatusCode,
				Detail:     upstreamErrorDetail(string(b)),
				RetryAfter: parseRetryAfter(resp.Header.Get("Retry-After"), string(b)),
			}
		}
		dec := newSSEDecoder(resp.Body)
		answer.Reset()
		citations = nil
		cost = nil
		for {
			ev, rerr := dec.next()
			if errors.Is(rerr, io.EOF) {
				return struct{}{}, nil
			}
			if rerr != nil {
				return nil, rerr
			}
			frame, done, perr := parseExaAnswerFrame(ev.data)
			if perr != nil {
				return nil, perr
			}
			if done {
				return struct{}{}, nil
			}
			if frame == nil {
				continue
			}
			switch {
			case len(frame.Choices) > 0:
				for _, ch := range frame.Choices {
					if ch.Delta.Content == "" {
						continue
					}
					answer.WriteString(ch.Delta.Content)
					if sink != nil {
						if serr := sink.delta(ch.Delta.Content); serr != nil {
							return nil, serr
						}
					}
				}
			case len(frame.Citations) > 0:
				citations = frame.Citations
			case frame.Tag == "ERROR":
				return nil, fmt.Errorf("上游错误帧（%d: %s）", frame.Payload.Error.Code, frame.Payload.Error.Message)
			case frame.CostDollars != nil:
				cost = frame.CostDollars
			}
		}
	})
	_ = n
	if err != nil {
		return "", nil, nil, err
	}
	return answer.String(), citations, cost, nil
}
