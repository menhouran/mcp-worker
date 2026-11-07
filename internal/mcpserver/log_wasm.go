//go:build js && wasm

package mcpserver

import "syscall/js"

// logError 服务端日志（wasm 侧写 Workers console）。
func logError(msg string) {
	js.Global().Get("console").Call("error", "[mcp-worker] "+msg)
}
