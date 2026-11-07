# mcp-worker

Go 写、编译成 WASM 跑在 Cloudflare Workers 上的 MCP 服务端。提供 4 个检索与抓取工具。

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
| `exa_web_search` | Exa `/search` |
| `web_search` | Exa `/answer` |
| `keenable_web_search` | Keenable `/v1/search` |
| `web_fetch` | Keenable `/v1/fetch` |

## 部署

```bash
cp wrangler.example.jsonc wrangler.jsonc   # 填 name、routes、namespace_id
wrangler secret put MY_OWN_KEY
wrangler secret put EXA_API_KEY_1          # 可选
wrangler secret put KN_API_KEY_1           # 可选

pwsh -NoProfile -File build.ps1
wrangler deploy --config wrangler.jsonc
```

密钥可配多个（`EXA_API_KEY_1`、`EXA_API_KEY_2`…），按顺序轮换。

## 本地

```bash
go test ./...
GOOS=js GOARCH=wasm go build ./...

pwsh -NoProfile -File build.ps1
wrangler dev --config wrangler.jsonc
```

## 许可

MIT