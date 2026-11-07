import { bindings, defineConfig } from "cf/config";

export default defineConfig({
  worker: {
    name: "mcp",
    compatibilityDate: "2026-12-25",
    // Pure Web Standard bundle with zero node:* imports; disabling default Node
    // compat avoids isolate startup CPU overhead enabled since 2026-08-04.
    compatibilityFlags: ["no_nodejs_compat", "no_nodejs_compat_v2"],
    entrypoint: "zig/zig-out/worker-cf.mjs",
    workersDev: false,
    placement: {
      mode: "smart",
    },
    observability: {
      enabled: true,
      redactQueryString: true,
      logs: {
        enabled: true,
        invocationLogs: true,
        headSamplingRate: 0.1,
      },
      traces: {
        enabled: false,
        headSamplingRate: 0.1,
      },
    },
    // custom_domain route; string domains serve production traffic.
    domains: ["mcp.yidee.dpdns.org"],
    env: {
      MY_OWN_KEY: bindings.secret(),
      MCP_RATE_LIMITER: bindings.rateLimit({
        namespace: "87234012",
        simple: {
          limit: 2000,
          period: 60,
        },
      }),
    },
  },
});
