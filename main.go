//go:build js && wasm

// mcp：Cloudflare Worker 上的 MCP 协议服务端
//
// 在配置的域名下提供 Streamable HTTP MCP 端点，上游密钥全部取自本
// script 的 Secrets。
//
// 部署时 script 名必须为 "mcp"：上游 API 密钥只存在于该 script 的
// Cloudflare Secrets 中，而 wrangler 无法读取 Secret 值，改名将导致全部
// 密钥不可见。
package main

import (
	"net/http"
	"runtime/debug"
	"time"

	"github.com/syumai/workers-go"
	"github.com/syumai/workers-go/cloudflare"
	"github.com/syumai/workers-go/cloudflare/fetch"

	"github.com/menhouran/mcp-worker/internal/mcpserver"
)

func main() {
	// Cloudflare isolate 内存上限为 128 MB，且 wasm linear memory 只增不缩。
	// 给 Go 堆设置软上限，让 GC 在接近上限时提前回收，避免触发 isolate 内存上限。
	debug.SetMemoryLimit(80 << 20)

	// workers-go 的 fetch transport 包装 CF 全局 fetch。
	client := fetch.NewClient().HTTPClient(fetch.RedirectModeFollow)
	doer := &httpDoer{client: client}

	// MCP 协议服务端（无状态；env 提供上游 API 密钥池）。
	mcpState := mcpserver.NewState()
	h := mcpserver.Handler(mcpState, cloudflare.Getenv, doer)

	// ServeNonBlock：注册 handler 但不等待 Done（Done 只在响应体关闭时触发）。
	workers.ServeNonBlock(h)
	// Ready：通知 JS 侧 Go 侧已就绪（worker.persistent.mjs 等这个信号）。
	workers.Ready()

	// 永久阻塞：Go 侧主 goroutine 不能退出，否则 wasm 运行时结束。
	for {
		time.Sleep(time.Hour)
	}
}

// httpDoer 用标准 *http.Client 发上游请求（wasm 侧 transport 走 CF fetch）。
type httpDoer struct {
	client *http.Client
}

// Do 实现 mcpserver.Doer 所需的方法集。
func (d *httpDoer) Do(req *http.Request) (*http.Response, error) {
	return d.client.Do(req)
}
