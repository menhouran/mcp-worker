//go:build !js || !wasm

package mcpserver

import "log"

// logError 服务端日志。宿主（测试）用标准 log；wasm 侧见 log_wasm.go。
func logError(msg string) {
	log.Print("[mcp-worker] " + msg)
}
