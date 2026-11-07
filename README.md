# mcp-worker

零运行时依赖的 Zig WASM Cloudflare Workers MCP 服务端，提供 4 个检索与抓取工具。核心逻辑编译为 Zig 0.17.1 freestanding WASM，由 `zig/worker.mjs` 薄桥接入 Workers 的 fetch/stream 原语。

## 端点

| 端点 | 协议 |
|---|---|
| `POST /mcp` | MCP（Streamable HTTP） |
| `POST /v1/tools/search` | DeepSeek Search 兼容 |
| `POST /v1/tools/fetch` | DeepSeek Fetch 兼容 |

全部端点使用 `Authorization: Bearer <MY_OWN_KEY>` 鉴权。

## 工具

| 工具 | 上游 |
|---|---|
| `exa_web_answer` | Exa `/answer`（支持 SSE 流式进度推送） |
| `exa_web_search` | Exa `/search` |
| `keenable_web_search` | Keenable `/v1/search` |
| `keenable_web_fetch` | Keenable `/v1/fetch` |

## 开发与部署

```bash
bun install
bun run typecheck                             # tsc --noEmit（cloudflare.config.ts）
bun run test:zig                              # Zig 单元测试（需 zig 0.17.1）
bun run smoke:zig                             # 本地冒烟（Bun 加载 wasm，mock 上游）
bun run build                                 # zig build -Doptimize=fast + bundle -> .cloudflare/output/v1/
bun run deploy                                # 构建 + bunx cf deploy --prebuilt
MY_OWN_KEY=... bun run live:zig               # 真实 Cloudflare 线上验收
```

密钥配置：

```bash
bunx cf workers secrets update MY_OWN_KEY     # 每个 Secret 单独设
bunx cf workers secrets update EXA_API_KEY_1  # 可选，支持 _1.._20 轮转
bunx cf workers secrets update KN_API_KEY_1   # 可选，支持 _1.._20 轮转；未配置时回退公共端点
```

> **部署警告**：`cloudflare.config.ts` 只声明了 `MY_OWN_KEY`。`cf deploy --prebuilt --dry-run` 不验证远端未声明 Secret 是否会被继承；首次用 `cf deploy` 上线前，先在临时 test worker 设 2 个未声明 Secret、部署、确认仍在，再部署 `mcp`（script 名固定，Secret 丢失不可恢复）。

## 许可

MIT
