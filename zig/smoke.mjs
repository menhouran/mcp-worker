// 冒烟：直接以 Bun 加载生成的 worker.mjs，mock 上游 fetch，验证主要路径。
const worker = (await import("./zig-out/worker.mjs")).default;

const env = {
  MY_OWN_KEY: "secret",
  EXA_API_KEY_1: "exa-1",
  EXA_API_KEY_2: "exa-2",
};

const realFetch = globalThis.fetch;
const calls = [];
globalThis.fetch = async (url, init) => {
  calls.push([String(url), init?.method, init?.headers && Object.fromEntries(new Headers(init.headers).entries())]);
  const u = String(url);
  if (u.includes("api.exa.ai/search")) {
    return new Response(
      JSON.stringify({
        results: [
          {
            title: "Exa",
            url: "https://exa.ai/",
            highlights: ["a search engine", "for AI"],
            publishedDate: "2025-01-02",
            score: 0.5,
          },
        ],
      }),
      { status: 200, headers: { "content-type": "application/json" } },
    );
  }
  if (u.includes("api.exa.ai/answer")) {
    const body = init?.body ? JSON.parse(init.body) : {};
    if (body.stream) {
      const enc = new TextEncoder();
      const chunks = [
        'data: {"choices":[{"delta":{"content":"Hel"}}]}\n\n',
        'data: {"choices":[{"delta":{"content":"lo"}}]}\n\n',
        "data: [DONE]\n\n",
      ];
      const stream = new ReadableStream({
        start(c) {
          for (const ch of chunks) c.enqueue(enc.encode(ch));
          c.close();
        },
      });
      return new Response(stream, { status: 200, headers: { "content-type": "text/event-stream" } });
    }
    return new Response(
      JSON.stringify({ answer: "42", citations: [{ url: "https://exa.ai/" }], costDollars: { total: 0.01 } }),
      { status: 200, headers: { "content-type": "application/json" } },
    );
  }
  if (u.includes("api.keenable.ai/v1/fetch")) {
    return new Response(
      JSON.stringify({
        results: [
          {
            url: "https://example.com/a",
            title: "A",
            content: "# Heading\n\nBody text",
            published_at: "2025-01-01",
          },
        ],
      }),
      { status: 200, headers: { "content-type": "application/json" } },
    );
  }
  if (u.includes("api.keenable.ai/v1/search")) {
    return new Response(
      JSON.stringify({
        results: [
          { url: "https://example.com/a", title: "A", highlights: ["body"], text: "full text", score: 0.4 },
        ],
      }),
      { status: 200, headers: { "content-type": "application/json" } },
    );
  }
  return new Response("not found", { status: 404 });
};

const base = "https://worker.test";
const auth = { authorization: "Bearer secret" };

function req(path, { method = "POST", headers = {}, body } = {}) {
  return new Request(base + path, { method, headers: { ...headers }, body });
}

const results = [];
function check(name, cond, detail = "") {
  results.push([name, !!cond, detail]);
  console.log(`${cond ? "PASS" : "FAIL"} ${name}${cond ? "" : " :: " + detail}`);
}

// 1. OPTIONS
{
  const r = await worker.fetch(req("/mcp", { method: "OPTIONS" }), env);
  check("OPTIONS 204", r.status === 204 && r.headers.get("access-control-allow-origin") === "*");
}

// 2. 未授权
{
  const r = await worker.fetch(
    req("/mcp", { body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: {} }) }),
    env,
  );
  const j = await r.json();
  check("401 未授权", r.status === 401 && j.error?.code === -32001, JSON.stringify(j));
}

// 3. initialize
{
  const r = await worker.fetch(
    req("/mcp", {
      headers: { ...auth, "content-type": "application/json" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 1, method: "initialize", params: { protocolVersion: "2026-07-28" } }),
    }),
    env,
  );
  const j = await r.json();
  check(
    "initialize 200",
    r.status === 200 && j.result?.protocolVersion === "2026-07-28" && j.result?.serverInfo?.name === "worker-mcp-rs",
    JSON.stringify(j),
  );
}

// 4. tools/list
{
  const r = await worker.fetch(
    req("/mcp", {
      headers: { ...auth, "content-type": "application/json" },
      body: JSON.stringify({ jsonrpc: "2.0", id: 2, method: "tools/list", params: {} }),
    }),
    env,
  );
  const j = await r.json();
  const names = (j.result?.tools ?? []).map((t) => t.name);
  check("tools/list 4 个工具", names.length === 4 && names.includes("exa_web_search"), JSON.stringify(names) + " " + JSON.stringify(j).slice(0, 200));
}

// 5. tools/call exa_web_search
{
  const r = await worker.fetch(
    req("/mcp", {
      headers: { ...auth, "content-type": "application/json" },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 3,
        method: "tools/call",
        params: { name: "exa_web_search", arguments: { query: "exa" } },
      }),
    }),
    env,
  );
  const j = await r.json();
  const text = j.result?.content?.[0]?.text ?? "";
  let inner = null;
  try {
    inner = JSON.parse(text);
  } catch {}
  check(
    "tools/call exa_web_search",
    r.status === 200 && j.result?.isError !== true && inner?.tool === "exa_web_search" && inner?.data?.results?.length === 1,
    JSON.stringify(j).slice(0, 400),
  );
}

// 6. tools/call exa_web_answer 流式
{
  const r = await worker.fetch(
    req("/mcp", {
      headers: { ...auth, "content-type": "application/json", accept: "text/event-stream" },
      body: JSON.stringify({
        jsonrpc: "2.0",
        id: 4,
        method: "tools/call",
        params: { name: "exa_web_answer", arguments: { query: "hi" }, _meta: { progressToken: "p1" } },
      }),
    }),
    env,
  );
  const body = await r.text();
  check(
    "SSE 流式 answer",
    r.status === 200 && body.includes("notifications/progress") && body.includes('\\"answer\\":\\"Hello\\"') && body.includes("event: message"),
    body.slice(0, 400),
  );
}

// 7. DS /v1/tools/search
{
  const r = await worker.fetch(
    req("/v1/tools/search", {
      headers: { ...auth, "content-type": "application/json" },
      body: JSON.stringify({ query: "exa", count: 5 }),
    }),
    env,
  );
  const j = await r.json();
  check(
    "DS search 200",
    r.status === 200 && Array.isArray(j.results) && j.results.length === 1 && j.results[0].url === "https://exa.ai/",
    JSON.stringify(j).slice(0, 400),
  );
}

// 8. 405
{
  const r = await worker.fetch(req("/mcp", { method: "GET" }), env);
  check("GET /mcp 405", r.status === 405);
}

// 9. 404
{
  const r = await worker.fetch(req("/nope"), env);
  check("未知路径 404", r.status === 404);
}

const failed = results.filter((r) => !r[1]);
console.log(`\n${results.length - failed.length}/${results.length} 通过`);
globalThis.fetch = realFetch;
process.exit(failed.length ? 1 : 0);