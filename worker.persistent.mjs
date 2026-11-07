// mcp-worker 的 CF 入口（常驻 Go 实例）
//
// 不使用 workers-assets-gen 生成的默认 worker.mjs 的原因：
//   默认版每个请求都执行 `new Go()` 与 `new WebAssembly.Instance(mod, ...)`，
//   即每请求重新执行一次 Go 运行时初始化。同机基准（Windows，Bun，同一 wasm）：
//     每请求新实例：wall 12.8 ms/请求，CPU 23.5 ms/请求
//     常驻实例    ：wall  0.7 ms/请求，CPU 约 0 ms/请求
//   Cloudflare 按 CPU 时间计费，免费计划单请求仅 10 ms CPU，
//   每请求重建 Go 运行时本身即可耗尽配额，同时抬高每个请求的延迟。
//
// 做法：Go 侧用 ServeNonBlock + 永久阻塞（main.go），Go 运行时只初始化一次；
//   JS 侧缓存同一个实例与 binding，所有请求复用。并发首批请求用 startPromise
//   串联，避免实例尚未就绪时接收请求。
//
// 语义差异（可接受）：
//   - env 取自**第一个**请求的上下文。CF 的 env 按 Worker 版本固定，
//     变量与绑定变更会产生新版本，从而切换 isolate，故等价。
//   - ctx（ExecutionContext）同样取自首个请求；本 Worker 不使用 waitUntil。
//   - Go panic 会导致整个实例失效（默认版仅影响单请求）。本项目代码路径已
//     避免 panic；isolate 被回收后由平台自动重建。
// 注意：本文件是 build.ps1 的输入模板，不可独立运行。
// build.ps1 会把 wasm_exec.js 的内容前置拼进来（见下），再覆盖 build/pkg/worker.mjs。
// 采用拼接而非 `import "./wasm_exec.js"`：wrangler 的 esbuild 会将无 export 的
// 裸 import 判定为无副作用并丢弃（ignored-bare-import），产出的 bundle 不含
// Go 运行时胶水，线上执行 `new Go()` 时抛出 ReferenceError。
import wasmImport from "./app.wasm";

// CF 下 `import "./app.wasm"` 直接给出 WebAssembly.Module；
// 本地 Bun 验证时给的是字符串，改用全局注入的已编译模块。
const wasmModule =
  wasmImport instanceof WebAssembly.Module ? wasmImport : globalThis.__WASM_MODULE__;

let binding;
let startPromise;

function ensureStarted(env, ctx) {
  if (startPromise === undefined) {
    startPromise = (async () => {
      binding = {};
      const go = new Go();
      let ready;
      const readyPromise = new Promise((resolve) => {
        ready = resolve;
      });
      const instance = new WebAssembly.Instance(wasmModule, {
        ...go.importObject,
        workers: {
          ready: () => ready(),
        },
      });
      go.run(instance, { env, ctx, binding });
      await readyPromise;
    })();
  }
  return startPromise;
}

export default {
  async fetch(req, env, ctx) {
    // 限流（Rate Limiting binding）：在进入 wasm 之前拦截，节省 CPU 并防止滥用。
    // 按 CF 提供的真实客户端 IP 分桶。鉴权由 Go 侧统一返回 401，
    // 此处不分支、不比对 token，减少密钥比较路径。
    const url = new URL(req.url);
    // 仅 POST /mcp 端点经过限流器。
    if (req.method === "POST" && url.pathname === "/mcp") {
      const limiter = env.MCP_RATE_LIMITER;
      if (limiter && typeof limiter.limit === "function") {
        const ip = req.headers.get("cf-connecting-ip") || "unknown";
        try {
          const { success } = await limiter.limit({ key: ip });
          if (!success) {
            const payload = {
              jsonrpc: "2.0",
              error: {
                code: -32000,
                message: "Rate limit exceeded",
              },
            };
            return new Response(
              JSON.stringify(payload),
              {
                status: 429,
                headers: {
                  "content-type": "application/json",
                  "access-control-allow-origin": "*",
                },
              }
            );
          }
        } catch {
          // 限流器故障时 fail-open，不阻断正常请求
        }
      }
    }

    await ensureStarted(env, ctx);
    return binding.handleRequest(req);
  },
};
