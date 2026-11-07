// Zig WASM 与 Cloudflare Workers 之间的薄桥（单实例多槽位 + 二进制零 JSON ABI）。
// 只做 I/O 搬运：请求体读取、上游 fetch/429 同 key 重试、SSE 流驱动与心跳、平台限流；
// 路由/鉴权/编排/KeyPool 单飞探活/错误信封/缓存全部在 Zig。
const WASM_SOURCE = __WASM_SOURCE__;

const MAX_BODY = 10 * 1024 * 1024;
const MAX_UPSTREAM = 16 * 1024 * 1024;
const MAX_STREAM = 32 * 1024 * 1024;
const MAX_INFLIGHT = 50;
const SAME_KEY_RETRY_MAX_MS = 3000;
const DEFAULT_SSE_HEARTBEAT_MS = 15_000;

const TAG_RESPOND = 0;
const TAG_READ_BODY = 1;
const TAG_FETCH = 2;
const TAG_STREAM = 3;
const TAG_STREAM_PUMP = 4;
const TAG_STREAM_EMIT = 5;
const TAG_STREAM_DONE = 6;

const PRESET_HEADERS = Object.freeze({
  1: Object.freeze({
    "content-type": "application/json",
    "access-control-allow-origin": "*",
    "access-control-expose-headers": "ETag, WWW-Authenticate",
  }),
  2: Object.freeze({
    "access-control-allow-origin": "*",
    "access-control-expose-headers": "ETag, WWW-Authenticate",
  }),
  3: Object.freeze({
    allow: "POST, OPTIONS",
    "access-control-allow-origin": "*",
    "access-control-expose-headers": "ETag, WWW-Authenticate",
  }),
  4: Object.freeze({
    "content-type": "text/event-stream",
    "cache-control": "no-cache",
    "x-accel-buffering": "no",
    "access-control-allow-origin": "*",
    "access-control-expose-headers": "ETag, WWW-Authenticate",
  }),
});

const encoder = new TextEncoder();
const decoder = new TextDecoder();
const READ_FAIL_MARK = encoder.encode("__READ_FAIL__");
const KEEPALIVE_BYTES = encoder.encode(": keepalive\n\n");
const IMPORTS = { env: { now_ms: () => Date.now() } };

let exportsPromise;

async function getExports() {
  if (!exportsPromise) {
    exportsPromise = (async () => {
      const mod =
        WASM_SOURCE instanceof WebAssembly.Module
          ? WASM_SOURCE
          : await WebAssembly.compile(
              typeof Uint8Array.fromBase64 === "function"
                ? Uint8Array.fromBase64(WASM_SOURCE)
                : Uint8Array.from(atob(WASM_SOURCE), (c) => c.charCodeAt(0)),
            );
      const instance = await WebAssembly.instantiate(mod, IMPORTS);
      return instance.exports;
    })().catch((err) => {
      exportsPromise = undefined;
      throw err;
    });
  }
  return exportsPromise;
}

function utf8Max(s) {
  return s.length * 3;
}

function writeStrInto(buf, dv, pos, s) {
  const { written } = encoder.encodeInto(s, buf.subarray(pos + 4));
  dv.setUint32(pos, written, true);
  return pos + 4 + written;
}

function writePairsInto(buf, dv, pos, pairs) {
  dv.setUint32(pos, pairs.length, true);
  pos += 4;
  for (let i = 0; i < pairs.length; i += 1) {
    pos = writeStrInto(buf, dv, pos, pairs[i][0]);
    pos = writeStrInto(buf, dv, pos, pairs[i][1]);
  }
  return pos;
}

function collectHeaderPairs(h) {
  const arr = [];
  if (h) h.forEach((v, k) => arr.push([k, v]));
  return arr;
}

function collectEnvPairs(env) {
  const arr = [];
  if (env && typeof env === "object") {
    for (const [k, v] of Object.entries(env)) {
      if (typeof v === "string") arr.push([k, v]);
    }
  }
  return arr;
}

function pairsMaxBytes(pairs) {
  let total = 4;
  for (let i = 0; i < pairs.length; i += 1) {
    total += 8 + utf8Max(pairs[i][0]) + utf8Max(pairs[i][1]);
  }
  return total;
}

function writeStartMeta(ex, inflightFull, method, url, path, reqHeaders, env) {
  const hPairs = collectHeaderPairs(reqHeaders);
  const ePairs = collectEnvPairs(env);
  const est =
    1 +
    4 +
    utf8Max(method) +
    4 +
    utf8Max(url) +
    4 +
    utf8Max(path) +
    pairsMaxBytes(hPairs) +
    pairsMaxBytes(ePairs);
  const ptr = ex.z_in_buf(est) >>> 0;
  if (!ptr) throw new Error("wasm alloc failed");
  const buf = new Uint8Array(ex.memory.buffer, ptr, est);
  const dv = new DataView(ex.memory.buffer, ptr, est);
  let pos = 0;
  buf[pos++] = inflightFull ? 1 : 0;
  pos = writeStrInto(buf, dv, pos, method);
  pos = writeStrInto(buf, dv, pos, url);
  pos = writeStrInto(buf, dv, pos, path);
  pos = writePairsInto(buf, dv, pos, hPairs);
  pos = writePairsInto(buf, dv, pos, ePairs);
  return pos;
}

function writeBytesToIn(ex, bytes) {
  if (bytes.length === 0) return 0;
  const ptr = ex.z_in_buf(bytes.length) >>> 0;
  if (!ptr) throw new Error("wasm alloc failed");
  new Uint8Array(ex.memory.buffer, ptr, bytes.length).set(bytes);
  return bytes.length;
}

function writeStrToIn(ex, s) {
  if (!s) return 0;
  const est = utf8Max(s);
  const ptr = ex.z_in_buf(est) >>> 0;
  if (!ptr) throw new Error("wasm alloc failed");
  const { written } = encoder.encodeInto(s, new Uint8Array(ex.memory.buffer, ptr, est));
  return written;
}

function writeFetchPayload(ex, respHeaders, bodyBytes, errStr) {
  const hPairs = collectHeaderPairs(respHeaders);
  const hdrMax = pairsMaxBytes(hPairs);
  const bodyLen = bodyBytes ? bodyBytes.length : 0;
  const errMax = errStr ? utf8Max(errStr) : 0;
  const est = hdrMax + bodyLen + errMax;
  if (est === 0) return { hdrLen: 0, bodyLen: 0, errLen: 0 };
  const ptr = ex.z_in_buf(est) >>> 0;
  if (!ptr) throw new Error("wasm alloc failed");
  const buf = new Uint8Array(ex.memory.buffer, ptr, est);
  const dv = new DataView(ex.memory.buffer, ptr, est);
  const hdrLen = writePairsInto(buf, dv, 0, hPairs);
  if (bodyLen > 0) buf.set(bodyBytes, hdrLen);
  const errLen = errStr ? encoder.encodeInto(errStr, buf.subarray(hdrLen + bodyLen)).written : 0;
  return { hdrLen, bodyLen, errLen };
}

function decodeBinaryHeaders(ex) {
  const mLen = ex.z_meta_len() >>> 0;
  if (mLen === 0) return undefined;
  const mPtr = ex.z_meta_ptr() >>> 0;
  const buf = new Uint8Array(ex.memory.buffer, mPtr, mLen);
  const dv = new DataView(ex.memory.buffer, mPtr, mLen);
  const count = dv.getUint32(0, true);
  let pos = 4;
  const headers = new Headers();
  for (let i = 0; i < count; i += 1) {
    const kLen = dv.getUint32(pos, true);
    pos += 4;
    const k = decoder.decode(buf.subarray(pos, pos + kLen));
    pos += kLen;
    const vLen = dv.getUint32(pos, true);
    pos += 4;
    const v = decoder.decode(buf.subarray(pos, pos + vLen));
    pos += vLen;
    headers.append(k, v);
  }
  return headers;
}

function readFetchSpec(ex) {
  const mLen = ex.z_meta_len() >>> 0;
  const mPtr = ex.z_meta_ptr() >>> 0;
  const buf = new Uint8Array(ex.memory.buffer, mPtr, mLen);
  const dv = new DataView(ex.memory.buffer, mPtr, mLen);
  let pos = 0;
  const readStr = () => {
    const len = dv.getUint32(pos, true);
    pos += 4;
    const s = decoder.decode(buf.subarray(pos, pos + len));
    pos += len;
    return s;
  };
  const url = readStr();
  const method = readStr();
  const timeoutMs = dv.getUint32(pos, true);
  pos += 4;
  const retrySameKey429 = buf[pos++] !== 0;
  const attempt = dv.getUint32(pos, true);
  pos += 4;
  const hCount = dv.getUint32(pos, true);
  pos += 4;
  const headers = new Headers();
  for (let i = 0; i < hCount; i += 1) {
    const k = readStr();
    const v = readStr();
    headers.append(k, v);
  }
  const bLen = ex.z_body_len() >>> 0;
  const body = bLen > 0 ? decoder.decode(new Uint8Array(ex.memory.buffer, ex.z_body_ptr() >>> 0, bLen)) : undefined;
  return { url, method, timeoutMs, retrySameKey429, attempt, headers, body };
}

function readBodyBytesCopy(ex) {
  const bLen = ex.z_body_len() >>> 0;
  if (bLen === 0) return null;
  return new Uint8Array(ex.memory.buffer, ex.z_body_ptr() >>> 0, bLen).slice();
}

function buildResponse(ex) {
  const status = ex.z_resp_status() >>> 0;
  const preset = ex.z_resp_header_preset() >>> 0;
  const headers = preset !== 0 ? PRESET_HEADERS[preset] : decodeBinaryHeaders(ex);
  const body = readBodyBytesCopy(ex);
  return new Response(body, { status: status || 200, headers });
}

async function readLimited(body, max) {
  if (!body) return { ok: true, bytes: new Uint8Array(0) };
  const reader = body.getReader();
  const chunks = [];
  let total = 0;
  try {
    for (;;) {
      const { value, done } = await reader.read();
      if (done) break;
      if (!value || value.byteLength === 0) continue;
      total += value.byteLength;
      if (total > max) {
        await reader.cancel().catch(() => {});
        return { ok: false, tooLarge: true };
      }
      chunks.push(value);
    }
  } catch {
    return { ok: false, tooLarge: false };
  } finally {
    reader.releaseLock();
  }
  if (chunks.length === 0) return { ok: true, bytes: new Uint8Array(0) };
  if (chunks.length === 1) return { ok: true, bytes: chunks[0] };
  const out = new Uint8Array(total);
  let off = 0;
  for (const c of chunks) {
    out.set(c, off);
    off += c.byteLength;
  }
  return { ok: true, bytes: out };
}

async function readUpstreamBody(resp) {
  const cl = resp.headers.get("content-length")?.trim();
  if (cl && /^\d+$/.test(cl) && Number(cl) > MAX_UPSTREAM) {
    await resp.body?.cancel().catch(() => {});
    return { ok: false, tooLarge: true };
  }
  return readLimited(resp.body, MAX_UPSTREAM);
}

function parseRetryAfterMs(resp) {
  const raw = resp.headers.get("retry-after")?.trim();
  if (!raw) return 0;
  const n = Number(raw);
  if (Number.isFinite(n) && n > 0) return Math.min(0xffffffff, Math.round(n * 1000));
  const ts = Date.parse(raw);
  if (Number.isFinite(ts)) {
    const delta = ts - Date.now();
    if (delta > 0) return Math.min(0xffffffff, Math.round(delta));
  }
  return 0;
}

function bodyRetryAfterMs(bytes) {
  if (!bytes || bytes.length === 0) return 0;
  try {
    const parsed = JSON.parse(decoder.decode(bytes));
    const v = parsed?.retry_after_seconds;
    if (typeof v === "number" && Number.isFinite(v) && v > 0) {
      return Math.min(0xffffffff, Math.round(v * 1000));
    }
  } catch {}
  return 0;
}

function sleepAbortable(ms, signal) {
  if (signal?.aborted) {
    return Promise.reject(signal.reason instanceof Error ? signal.reason : new Error("请求已取消"));
  }
  return new Promise((resolve, reject) => {
    const onAbort = () => {
      clearTimeout(timer);
      reject(signal?.reason instanceof Error ? signal.reason : new Error("请求已取消"));
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

// 上游 fetch：单次请求（含同 key 429 驻留重试，重试结束后才提交结果到 Zig）。
async function doFetch(ex, slotId, signal) {
  const spec = readFetchSpec(ex);
  let retried = false;
  for (;;) {
    const ac = new AbortController();
    const timer = spec.timeoutMs ? setTimeout(() => ac.abort(), spec.timeoutMs) : undefined;
    const onAbort = () => ac.abort();
    if (signal) {
      if (signal.aborted) ac.abort();
      else signal.addEventListener("abort", onAbort, { once: true });
    }
    let resp;
    try {
      resp = await fetch(spec.url, {
        method: spec.method || "POST",
        headers: spec.headers,
        body: spec.body,
        redirect: "error",
        signal: ac.signal,
      });
    } catch (err) {
      if (timer !== undefined) clearTimeout(timer);
      if (signal) signal.removeEventListener("abort", onAbort);
      const msg = err && err.message ? String(err.message) : String(err);
      const p = writeFetchPayload(ex, null, null, msg);
      return ex.z_fetch_done(slotId, 0, 0, p.hdrLen, p.bodyLen, p.errLen) >>> 0;
    }
    if (timer !== undefined) clearTimeout(timer);
    if (signal) signal.removeEventListener("abort", onAbort);

    const br = await readUpstreamBody(resp);
    if (!br.ok) {
      const msg = br.tooLarge ? "上游响应超过 16MiB 上限" : "上游响应读取失败";
      const p = writeFetchPayload(ex, null, null, msg);
      return ex.z_fetch_done(slotId, 0, 0, p.hdrLen, p.bodyLen, p.errLen) >>> 0;
    }
    const hdrRetryMs = resp.status === 429 ? parseRetryAfterMs(resp) : 0;
    if (spec.retrySameKey429 && !retried && resp.status === 429 && !signal?.aborted) {
      const waitMs = hdrRetryMs || bodyRetryAfterMs(br.bytes);
      if (waitMs > 0 && waitMs <= SAME_KEY_RETRY_MAX_MS) {
        retried = true;
        try {
          await sleepAbortable(waitMs, signal);
        } catch (err) {
          const msg = err && err.message ? String(err.message) : String(err);
          const p = writeFetchPayload(ex, null, null, msg);
          return ex.z_fetch_done(slotId, 0, 0, p.hdrLen, p.bodyLen, p.errLen) >>> 0;
        }
        continue;
      }
    }
    const p = writeFetchPayload(ex, resp.headers, br.bytes, "");
    return ex.z_fetch_done(slotId, resp.status, hdrRetryMs, p.hdrLen, p.bodyLen, p.errLen) >>> 0;
  }
}

// SSE 流：接管 slotId 与 inFlight 生命周期，含 15s 心跳注释与非 2xx 错误体/429 短重试。
function handleStream(ex, slotId, clientSignal, env, doneCleanup) {
  let released = false;
  const releaseOnce = () => {
    if (!released) {
      released = true;
      doneCleanup();
    }
  };

  const initialSpec = readFetchSpec(ex);
  const controllerRef = { ctrl: null, closed: false, upstreamAbort: null, timer: undefined, hbTimer: undefined };
  const stopHeartbeat = () => {
    if (controllerRef.hbTimer !== undefined) {
      clearInterval(controllerRef.hbTimer);
      controllerRef.hbTimer = undefined;
    }
  };
  const stream = new ReadableStream({
    start(c) {
      controllerRef.ctrl = c;
    },
    cancel() {
      controllerRef.closed = true;
      stopHeartbeat();
      if (controllerRef.upstreamAbort) controllerRef.upstreamAbort();
      if (controllerRef.timer !== undefined) clearTimeout(controllerRef.timer);
    },
  });

  const emitBytes = (bytes) => {
    if (controllerRef.closed || !bytes || bytes.length === 0) return;
    try {
      controllerRef.ctrl.enqueue(bytes);
    } catch {
      controllerRef.closed = true;
      stopHeartbeat();
    }
  };
  const close = () => {
    stopHeartbeat();
    if (controllerRef.closed) return;
    controllerRef.closed = true;
    try {
      controllerRef.ctrl.close();
    } catch {}
  };
  const onClientAbort = () => {
    controllerRef.closed = true;
    stopHeartbeat();
    if (controllerRef.upstreamAbort) controllerRef.upstreamAbort();
  };
  if (clientSignal) {
    if (clientSignal.aborted) controllerRef.closed = true;
    else clientSignal.addEventListener("abort", onClientAbort, { once: true });
  }

  const hbMs = Number(env && env.__SSE_HEARTBEAT_MS) > 0 ? Number(env.__SSE_HEARTBEAT_MS) : DEFAULT_SSE_HEARTBEAT_MS;
  controllerRef.hbTimer = setInterval(() => {
    if (controllerRef.closed) {
      stopHeartbeat();
      return;
    }
    emitBytes(KEEPALIVE_BYTES);
  }, hbMs);
  if (controllerRef.hbTimer && typeof controllerRef.hbTimer.unref === "function") {
    controllerRef.hbTimer.unref();
  }

  let currentResp = null;

  async function doStreamFetch(spec) {
    let retried = false;
    for (;;) {
      const ac = new AbortController();
      controllerRef.upstreamAbort = () => ac.abort();
      controllerRef.timer = spec.timeoutMs ? setTimeout(() => ac.abort(), spec.timeoutMs) : undefined;
      try {
        const resp = await fetch(spec.url, {
          method: spec.method || "POST",
          headers: spec.headers,
          body: spec.body,
          redirect: "error",
          signal: ac.signal,
        });
        if (controllerRef.timer !== undefined) clearTimeout(controllerRef.timer);
        controllerRef.timer = undefined;
        currentResp = resp;
        if (resp.ok) {
          const p = writeFetchPayload(ex, resp.headers, null, "");
          return ex.z_stream_open_done(slotId, resp.status, 0, p.hdrLen, 0, 0) >>> 0;
        }
        const br = await readUpstreamBody(resp);
        if (!br.ok) {
          const msg = br.tooLarge ? "上游响应超过 16MiB 上限" : "上游响应读取失败";
          const p = writeFetchPayload(ex, null, null, msg);
          return ex.z_stream_open_done(slotId, 0, 0, p.hdrLen, 0, p.errLen) >>> 0;
        }
        const hdrRetryMs = resp.status === 429 ? parseRetryAfterMs(resp) : 0;
        if (spec.retrySameKey429 && !retried && resp.status === 429 && !controllerRef.closed) {
          const waitMs = hdrRetryMs || bodyRetryAfterMs(br.bytes);
          if (waitMs > 0 && waitMs <= SAME_KEY_RETRY_MAX_MS) {
            retried = true;
            await sleepAbortable(waitMs, ac.signal);
            continue;
          }
        }
        const p = writeFetchPayload(ex, resp.headers, br.bytes, "");
        return ex.z_stream_open_done(slotId, resp.status, hdrRetryMs, p.hdrLen, p.bodyLen, 0) >>> 0;
      } catch (err) {
        const msg = err && err.message ? String(err.message) : String(err);
        const p = writeFetchPayload(ex, null, null, msg);
        return ex.z_stream_open_done(slotId, 0, 0, p.hdrLen, 0, p.errLen) >>> 0;
      } finally {
        if (controllerRef.timer !== undefined) clearTimeout(controllerRef.timer);
        controllerRef.timer = undefined;
        controllerRef.upstreamAbort = null;
      }
    }
  }

  (async () => {
    let current = initialSpec;
    try {
      for (let hops = 0; hops < 32; hops += 1) {
        if (controllerRef.closed) return;
        const tag = await doStreamFetch(current);
        if (controllerRef.closed) return;
        if (tag === TAG_STREAM) {
          current = readFetchSpec(ex);
          continue;
        }
        if (tag === TAG_STREAM_PUMP) {
          if (!currentResp.body) {
            const finTag = ex.z_stream_eof(slotId) >>> 0;
            if (finTag === TAG_STREAM_DONE) emitBytes(readBodyBytesCopy(ex));
            close();
            return;
          }
          const reader = currentResp.body.getReader();
          let total = 0;
          try {
            for (;;) {
              const { value, done } = await reader.read();
              if (done) break;
              if (controllerRef.closed) {
                await reader.cancel().catch(() => {});
                break;
              }
              if (!value || value.byteLength === 0) continue;
              total += value.byteLength;
              if (total > MAX_STREAM) {
                await reader.cancel().catch(() => {});
                throw new Error("SSE 流超过 32MiB 上限");
              }
              const len = writeBytesToIn(ex, value);
              const rTag = ex.z_stream_chunk(slotId, len) >>> 0;
              if (rTag === TAG_STREAM_EMIT) emitBytes(readBodyBytesCopy(ex));
              else if (rTag === TAG_STREAM_DONE) {
                emitBytes(readBodyBytesCopy(ex));
                close();
                return;
              }
            }
          } finally {
            reader.releaseLock();
          }
          const finTag = ex.z_stream_eof(slotId) >>> 0;
          if (finTag === TAG_STREAM_DONE) emitBytes(readBodyBytesCopy(ex));
          close();
          return;
        }
        if (tag === TAG_STREAM_DONE) {
          emitBytes(readBodyBytesCopy(ex));
          close();
          return;
        }
        close();
        return;
      }
    } catch (err) {
      if (!controllerRef.closed) {
        const msg = err && err.message ? String(err.message) : String(err);
        const len = writeStrToIn(ex, msg);
        const rTag = ex.z_stream_fail(slotId, len) >>> 0;
        if (rTag === TAG_STREAM_DONE) emitBytes(readBodyBytesCopy(ex));
      }
    } finally {
      if (clientSignal) clientSignal.removeEventListener("abort", onClientAbort);
      close();
      releaseOnce();
    }
  })();

  return new Response(stream, { status: 200, headers: PRESET_HEADERS[4] });
}

function preflightResponse() {
  return new Response(null, {
    status: 204,
    headers: {
      "access-control-allow-origin": "*",
      "access-control-allow-methods": "POST, GET, DELETE, OPTIONS",
      "access-control-allow-headers":
        "Authorization, Content-Type, Mcp-Method, Mcp-Name, MCP-Protocol-Version, If-None-Match",
      "access-control-max-age": "86400",
    },
  });
}

function rateLimitResponse(pathname) {
  const body =
    pathname === "/mcp"
      ? '{"jsonrpc":"2.0","error":{"code":-32000,"message":"Rate limit exceeded"}}'
      : '{"error":{"message":"Rate limit exceeded","type":"invalid_request_error","param":null,"code":"rate_limit_exceeded"}}';
  return new Response(body, { status: 429, headers: PRESET_HEADERS[1] });
}

function extractPathname(rawUrl) {
  const schemeEnd = rawUrl.indexOf("://");
  const authStart = schemeEnd >= 0 ? schemeEnd + 3 : 0;
  const q = rawUrl.indexOf("?", authStart);
  const h = rawUrl.indexOf("#", authStart);
  let end = rawUrl.length;
  if (q >= 0 && q < end) end = q;
  if (h >= 0 && h < end) end = h;
  const start = rawUrl.indexOf("/", authStart);
  if (start < 0 || start >= end) return "/";
  return rawUrl.slice(start, end);
}

let inFlight = 0;

export default {
  async fetch(req, env) {
    if (req.method === "OPTIONS") return preflightResponse();
    const pathname = extractPathname(req.url);
    const isKnownRoute =
      pathname === "/mcp" || pathname === "/v1/tools/search" || pathname === "/v1/tools/fetch";
    if (req.method === "POST" && isKnownRoute) {
      const limiter = env && env.MCP_RATE_LIMITER;
      if (limiter && typeof limiter.limit === "function") {
        const ip = req.headers.get("cf-connecting-ip") || "unknown";
        try {
          const { success } = await limiter.limit({ key: ip });
          if (!success) return rateLimitResponse(pathname);
        } catch {
          // fail-open：平台限流故障不阻断请求
        }
      }
    }

    inFlight += 1;
    let ex;
    let slotId = 0xffffffff;
    let handedOff = false;
    try {
      ex = await getExports();
      slotId = ex.z_slot_acquire() >>> 0;
      if (slotId === 0xffffffff) throw new Error("wasm slot alloc failed");
      const metaLen = writeStartMeta(ex, inFlight > MAX_INFLIGHT, req.method, req.url, pathname, req.headers, env);
      let tag = ex.z_start(slotId, metaLen) >>> 0;
      for (;;) {
        if (tag === TAG_RESPOND) return buildResponse(ex);
        if (tag === TAG_READ_BODY) {
          const br = await readLimited(req.body, MAX_BODY);
          if (!br.ok) {
            if (br.tooLarge) {
              tag = ex.z_body(slotId, 0, 1) >>> 0;
            } else {
              const len = writeBytesToIn(ex, READ_FAIL_MARK);
              tag = ex.z_body(slotId, len, 2) >>> 0;
            }
          } else {
            const len = writeBytesToIn(ex, br.bytes);
            tag = ex.z_body(slotId, len, 0) >>> 0;
          }
          continue;
        }
        if (tag === TAG_FETCH) {
          tag = await doFetch(ex, slotId, req.signal);
          continue;
        }
        if (tag === TAG_STREAM) {
          handedOff = true;
          const ownedEx = ex;
          const ownedSlotId = slotId;
          return handleStream(ownedEx, ownedSlotId, req.signal, env, () => {
            ownedEx.z_slot_release(ownedSlotId);
            inFlight -= 1;
          });
        }
        return new Response("internal bridge error", { status: 500 });
      }
    } catch (err) {
      console.error("worker error:", err);
      return new Response(
        '{"error":"内部错误","code":"internal_error"}',
        { status: 500, headers: PRESET_HEADERS[1] },
      );
    } finally {
      if (!handedOff) {
        if (ex && slotId !== 0xffffffff) ex.z_slot_release(slotId);
        inFlight -= 1;
      }
    }
  },
};
