// web_search（Exa /answer）：一次调用返回带引用的总结与引用列表。

package mcpserver

import (
	"context"
)

// exaAnswer 生成带引用的答案（Exa /answer）。
// 单次尝试、60 s 超时：重试会撞上客户端与源站的读超时，失败即返回。
// 不发送 text、不暴露 model：与 /search 保持一致，回答模型在上游指定。
func exaAnswer(ctx context.Context, args map[string]any, env EnvGetter, doer Doer) (any, error) {
	q, err := requiredString(args, "query")
	if err != nil {
		return nil, err
	}
	body := map[string]any{"query": q}
	return keyRetry(env, "EXA_API_KEY", 1, func(key string) (any, error) {
		return fetchJSONMS(ctx, doer, "https://api.exa.ai/answer",
			jsonPost(body, map[string]string{"x-api-key": key}), answerTimeoutMS)
	})
}

// 公共辅助

// fetchJSONMS 带自定义超时的 JSON 请求；非 200 时走与 fetchOKText 相同的
// 白名单错误字段策略。
func fetchJSONMS(ctx context.Context, doer Doer, url string, spec *upstreamReq, timeoutMS int) (any, error) {
	text, err := fetchOKText(ctx, doer, url, spec, timeoutMS)
	if err != nil {
		return nil, err
	}
	return parseJSON(text, "JSON 解析失败: ")
}
