// 真实 Cloudflare 线上验收：协议加固、上游工具、SSE 流式与 DeepSeek 兼容端点。
// 用法: MY_OWN_KEY=... bun zig/live.mjs
const base = (process.env.MCP_LIVE_URL || "https://mcp.yidee.dpdns.org").replace(/\/$/, "");
const key = process.env.MY_OWN_KEY;
if (!key) throw new Error("MY_OWN_KEY is required");

const auth = { authorization: `Bearer ${key}` };
const checks = [];
let mockFetch = false;

async function run(name, fn) {
  const t0 = performance.now();
  try {
    const r = await fn();
    const pass = typeof r === "object" ? Boolean(r.pass) : Boolean(r);
    const detail = typeof r === "object" ? r.detail : "";
    checks.push({ name, pass, ms: Math.round(performance.now() - t0), detail });
  } catch (err) {
    checks.push({
      name,
      pass: false,
      ms: Math.round(performance.now() - t0),
      detail: `EXC: ${err instanceof Error ? err.message : String(err)}`,
    });
  }
  const c = checks.at(-1);
  console.log(`${c.pass ? "PASS" : "FAIL"} ${c.name} (${c.ms}ms)${c.pass ? "" : " :: " + c.detail}`);
}

function rpc(id, method, params, headers = {}) {
  return fetch(`${base}/mcp`, {
    method: "POST",
    headers: {
      "content-type": "application/json",
      ...auth,
      ...headers,
    },
    body: JSON.stringify(
      params === undefined
        ? { jsonrpc: "2.0", id, method }
        : { jsonrpc: "2.0", id, method, params },
    ),
  });
}

async function jsonOf(res) {
  const text = await res.text();
  try {
    return { text, json: JSON.parse(text) };
  } catch {
    return { text, json: null };
  }
}

function callTool(name, args, headers = {}) {
  return rpc(1, "tools/call", { name, arguments: args }, headers);
}

// ---- 协议与边界 ----
await run("1. GET /mcp 405 Allow: POST, OPTIONS", async () => {
  const r = await fetch(`${base}/mcp`, { method: "GET" });
  return {
    pass: r.status === 405 && r.headers.get("allow") === "POST, OPTIONS",
    detail: `status=${r.status}, allow=${JSON.stringify(r.headers.get("allow"))}`,
  };
});

await run("2. OPTIONS /mcp 204 + CORS", async () => {
  const r = await fetch(`${base}/mcp`, { method: "OPTIONS" });
  return {
    pass: r.status === 204 && r.headers.get("access-control-allow-origin") === "*",
    detail: `status=${r.status}, acao=${r.headers.get("access-control-allow-origin")}`,
  };
});

await run("3. 无鉴权 401 -32001", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: "{}",
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 401 && json?.error?.code === -32001, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("4. 错误 Bearer 401 -32001", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json", authorization: "Bearer wrong-key" },
    body: "{}",
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 401 && json?.error?.code === -32001, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("5. 413 超大请求鉴权前拦截", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json" },
    body: "x".repeat(10 * 1024 * 1024 + 1024),
  });
  return { pass: r.status === 413, detail: `status=${r.status}` };
});

await run("6. initialize 2025-03-26 协商", async () => {
  const r = await rpc(1, "initialize", {
    protocolVersion: "2025-03-26",
    capabilities: {},
    clientInfo: { name: "live-check", version: "1" },
  }, { "mcp-protocol-version": "2025-03-26" });
  const { json } = await jsonOf(r);
  return {
    pass: r.status === 200 && json?.result?.protocolVersion === "2025-03-26",
    detail: `status=${r.status}, version=${json?.result?.protocolVersion}`,
  };
});

await run("7. tools/list 4 个工具 + 弱 ETag", async () => {
  const r = await rpc(2, "tools/list");
  const etag = r.headers.get("etag") ?? "";
  const { json } = await jsonOf(r);
  const names = (json?.result?.tools ?? []).map((t) => t.name).sort();
  const want = ["exa_web_answer", "exa_web_search", "keenable_web_fetch", "keenable_web_search"];
  return {
    pass: r.status === 200 && etag.startsWith('W/"') && JSON.stringify(names) === JSON.stringify(want),
    detail: `status=${r.status}, etag=${JSON.stringify(etag)}, names=${JSON.stringify(names)}`,
  };
});

await run("8. tools/list If-None-Match 304", async () => {
  const r1 = await rpc(3, "tools/list");
  const etag = r1.headers.get("etag") ?? "";
  await r1.text();
  const r2 = await rpc(4, "tools/list", undefined, { "if-none-match": etag });
  await r2.body?.cancel();
  return { pass: Boolean(etag) && r2.status === 304, detail: `etag=${Boolean(etag)}, status=${r2.status}` };
});

await run("9. 非法 JSON 400 -32700", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json", ...auth },
    body: "{bad",
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32700, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("10. 非对象 JSON 400 -32600", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json", ...auth },
    body: "[]",
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32600, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("11. 非法 id:{} 400 -32600", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json", ...auth },
    body: JSON.stringify({ jsonrpc: "2.0", id: {}, method: "ping" }),
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32600, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("12. 非对象 params:[] 400 -32602", async () => {
  const r = await fetch(`${base}/mcp`, {
    method: "POST",
    headers: { "content-type": "application/json", ...auth },
    body: JSON.stringify({ jsonrpc: "2.0", id: 5, method: "ping", params: [] }),
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32602, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("13. SEP-2243 无填充 Base64 400 -32020", async () => {
  const r = await callTool("exa_web_search", { query: "q" }, {
    "mcp-protocol-version": "2026-07-28",
    "mcp-method": "tools/call",
    "mcp-name": "=?base64?SGVsbG8?=",
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32020, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("14. SEP-2243 空白哨兵 Mcp-Name 400 -32020", async () => {
  const r = await callTool("exa_web_search", { query: "q" }, {
    "mcp-name": `=?base64?${btoa(" exa_web_search ")}?=`,
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32020, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("15. SEP-2243 Mcp-Name 与请求体不一致 400 -32020", async () => {
  const r = await callTool("exa_web_search", { query: "q" }, {
    "mcp-name": "keenable_web_search",
    "mcp-protocol-version": "2026-07-28",
  });
  const { json } = await jsonOf(r);
  return { pass: r.status === 400 && json?.error?.code === -32020, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("16. 未知方法 200 -32601", async () => {
  const r = await rpc(6, "nope/nope");
  const { json } = await jsonOf(r);
  return { pass: r.status === 200 && json?.error?.code === -32601, detail: `status=${r.status}, code=${json?.error?.code}` };
});

await run("17. 未知工具拒绝", async () => {
  const r = await callTool("no_such_tool", {});
  const { json } = await jsonOf(r);
  return {
    pass: r.status === 200 && json?.error?.code === -32602 && json?.error?.message === "该工具在当前权限下不可用",
    detail: `status=${r.status}, code=${json?.error?.code}, body=${JSON.stringify(json).slice(0, 120)}`,
  };
});

await run("18. 严格参数 includeDomains 字符串拒绝", async () => {
  const r = await callTool("exa_web_search", { query: "test", includeDomains: "a.com" });
  const { json } = await jsonOf(r);
  const text = json?.result?.content?.[0]?.text ?? "";
  return { pass: r.status === 200 && json?.result?.isError === true, detail: `isError=${json?.result?.isError}, body=${text.slice(0, 120)}` };
});

await run("19. SSRF 拦截 RFC 9637 [3fff::1]", async () => {
  const r = await callTool("keenable_web_fetch", { urls: ["http://[3fff::1]/"] });
  const { json } = await jsonOf(r);
  const text = json?.result?.content?.[0]?.text ?? "";
  return { pass: r.status === 200 && json?.result?.isError === true, detail: `isError=${json?.result?.isError}, body=${text.slice(0, 120)}` };
});

await run("20. SSRF 拦截 RFC 5180 [2001:2::1]", async () => {
  const r = await callTool("keenable_web_fetch", { urls: ["http://[2001:2::1]/"] });
  const { json } = await jsonOf(r);
  return { pass: r.status === 200 && json?.result?.isError === true, detail: `isError=${json?.result?.isError}` };
});

await run("21. SSRF 拦截 127.0.0.1", async () => {
  const r = await callTool("keenable_web_fetch", { urls: ["http://127.0.0.1/x"] });
  const { json } = await jsonOf(r);
  return { pass: r.status === 200 && json?.result?.isError === true, detail: `isError=${json?.result?.isError}` };
});

await run("22. 未知路径 404", async () => {
  const r = await fetch(`${base}/nope`, { method: "GET" });
  return { pass: r.status === 404, detail: `status=${r.status}` };
});

// ---- 真实上游工具 ----
await run("23. 真实 exa_web_search", async () => {
  const r = await callTool("exa_web_search", { query: "Zig 0.17.1 release notes ziglang.org", numResults: 3 });
  const { json } = await jsonOf(r);
  const text = json?.result?.content?.[0]?.text ?? "";
  let inner = null;
  try {
    inner = JSON.parse(text);
  } catch {}
  const count = inner?.data?.results?.length ?? 0;
  return {
    pass: r.status === 200 && json?.result?.isError !== true && count > 0,
    detail: `isError=${json?.result?.isError}, results=${count}, len=${text.length}, body=${text.slice(0, 120)}`,
  };
});

await run("24. 真实 keenable_web_search", async () => {
  const r = await callTool("keenable_web_search", { query: "Zig 0.17.1 release notes", max_results: 3 });
  const { json } = await jsonOf(r);
  const text = json?.result?.content?.[0]?.text ?? "";
  let inner = null;
  try {
    inner = JSON.parse(text);
  } catch {}
  const count = inner?.data?.results?.length ?? 0;
  return {
    pass: r.status === 200 && json?.result?.isError !== true && count > 0,
    detail: `isError=${json?.result?.isError}, results=${count}, len=${text.length}, body=${text.slice(0, 120)}`,
  };
});

await run("25. 真实 keenable_web_fetch", async () => {
  const r = await callTool("keenable_web_fetch", { urls: ["https://example.com"], maxChars: 2000 });
  const { json } = await jsonOf(r);
  const text = json?.result?.content?.[0]?.text ?? "";
  return {
    pass: r.status === 200 && json?.result?.isError !== true && text.includes("Example Domain"),
    detail: `isError=${json?.result?.isError}, len=${text.length}, body=${text.slice(0, 160)}`,
  };
});

await run("26. 真实 exa_web_answer（JSON）", async () => {
  const r = await callTool("exa_web_answer", { query: "What is 2+2? Reply with only the digit." });
  const { json } = await jsonOf(r);
  const text = json?.result?.content?.[0]?.text ?? "";
  let inner = null;
  try {
    inner = JSON.parse(text);
  } catch {}
  const answer = inner?.data?.answer ?? "";
  return {
    pass: r.status === 200 && json?.result?.isError !== true && String(answer).includes("4"),
    detail: `isError=${json?.result?.isError}, answer=${JSON.stringify(String(answer).slice(0, 80))}, len=${text.length}`,
  };
});

await run("27. 真实 exa_web_answer（SSE 流式）", async () => {
  const r = await callTool(
    "exa_web_answer",
    { query: "What is 2+2? Reply with only the digit.", _meta: { progressToken: "live-1" } },
    { accept: "text/event-stream" },
  );
  const ct = r.headers.get("content-type") ?? "";
  const body = await r.text();
  return {
    pass: r.status === 200 && ct.startsWith("text/event-stream") && body.includes("event: message") && body.includes('"result"'),
    detail: `status=${r.status}, ct=${ct}, len=${body.length}, head=${body.slice(0, 100).replaceAll("\n", "\\n")}`,
  };
});

// ---- DeepSeek 兼容端点 ----
await run("28. POST /v1/tools/search", async () => {
  const r = await fetch(`${base}/v1/tools/search`, {
    method: "POST",
    headers: { "content-type": "application/json", ...auth },
    body: JSON.stringify({ query: "Zig 0.17.1 release notes", numResults: 3 }),
  });
  const { text, json } = await jsonOf(r);
  const count = json?.results?.length ?? 0;
  return { pass: r.status === 200 && count > 0, detail: `status=${r.status}, results=${count}, len=${text.length}, body=${text.slice(0, 120)}` };
});

await run("29. POST /v1/tools/fetch", async () => {
  const r = await fetch(`${base}/v1/tools/fetch`, {
    method: "POST",
    headers: { "content-type": "application/json", ...auth },
    body: JSON.stringify({ url: "https://example.com" }),
  });
  const { text, json } = await jsonOf(r);
  return {
    pass: r.status === 200 && text.includes("Example Domain"),
    detail: `status=${r.status}, len=${text.length}, body=${text.slice(0, 120)}`,
  };
});

await run("30. GET /v1/tools/search 405", async () => {
  const r = await fetch(`${base}/v1/tools/search`, { method: "GET", headers: auth });
  return { pass: r.status === 405, detail: `status=${r.status}` };
});

const passed = checks.filter((c) => c.pass).length;
console.log(`\n${passed}/${checks.length} 通过`);
const out = process.env.LIVE_OUT;
if (out) {
  const { writeFileSync } = await import("node:fs");
  writeFileSync(out, JSON.stringify({ base, passed, total: checks.length, checks }, null, 2));
}
process.exit(passed === checks.length ? 0 : 1);
