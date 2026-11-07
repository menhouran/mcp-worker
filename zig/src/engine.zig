const std = @import("std");
const util = @import("util.zig");
const action = @import("action.zig");
const keypool = @import("keypool.zig");
const tools = @import("tools.zig");
const deepseek = @import("deepseek.zig");
const mcp = @import("mcp.zig");
const slot_mod = @import("slot.zig");

const Slot = slot_mod.Slot;
const Obj = std.json.ObjectMap;

const SEARCH_TIMEOUT_MS: u32 = 30_000;
const ANSWER_TIMEOUT_MS: u32 = 60_000;
const SCRAPE_TIMEOUT_MS: u32 = 90_000;

const Spec = struct {
    prefix: keypool.Prefix,
    url: []const u8,
    extra_headers: []const util.HeaderPair,
    body: []const u8,
    timeout_ms: u32,
    max_attempts: usize,
    pre_exec_only: bool,
    keyless: bool,
    retry_same_key_429: bool,
};

fn emptyHeaders(_: *Slot) []const util.HeaderPair {
    return &.{};
}

fn keyCount(slot: *Slot, prefix: keypool.Prefix) usize {
    const keys = util.envKeys(slot.env, keypool.prefixName(prefix), slot.arena.allocator()) catch return 0;
    return keys.len;
}

// ---- upstream error shaping ----

fn upstreamErrorDetail(slot: *Slot, body: []const u8) ![]const u8 {
    const gpa = slot.arena.allocator();
    const parsed = util.parseJ(gpa, body) catch return "";
    if (parsed != .object) return "";
    const obj = parsed.object;

    var msg: ?[]const u8 = null;
    for ([_][]const u8{ "msg", "message" }) |k| {
        if (obj.get(k)) |v| {
            if (v == .string and util.trim(v.string).len != 0) {
                msg = v.string;
                break;
            }
        }
    }
    if (msg == null) {
        if (obj.get("error")) |ef| {
            if (ef == .string) {
                if (util.trim(ef.string).len != 0) msg = ef.string;
            } else if (ef == .object) {
                if (ef.object.get("message")) |inner| {
                    if (inner == .string and util.trim(inner.string).len != 0) msg = inner.string;
                }
            }
        }
    }

    var code: ?[]const u8 = null;
    if (obj.get("code")) |cv| {
        switch (cv) {
            .string => |c| {
                const t = util.trim(c);
                if (t.len != 0) code = t;
            },
            .integer => |n| {
                code = try gpa.print("{d}", .{n});
            },
            else => {},
        }
    }

    const msg_t = if (msg) |m| util.trim(m) else "";
    const msg_c = util.truncateRunes(msg_t, 120);
    var code_c: ?[]const u8 = null;
    if (code) |c| {
        const t = util.trim(c);
        if (util.runeCount(t) <= 32) code_c = t;
    }
    if (code_c) |cc| {
        if (msg_c.len != 0) {
            return try gpa.print("（{s}: {s}）", .{ cc, msg_c });
        }
        return try gpa.print("（{s}）", .{cc});
    }
    if (msg_c.len != 0) return try gpa.print("（{s}）", .{msg_c});
    return "";
}

fn formatUpstreamHTTPError(
    slot: *Slot,
    status: u32,
    body: []const u8,
    retry_after_s: f64,
) ![]const u8 {
    const gpa = slot.arena.allocator();
    const detail = try upstreamErrorDetail(slot, body);
    if (status == 402) {
        return try gpa.print(
            "上游返回 HTTP 402 额度耗尽（所有可用的 key 都已用尽余额，需要充值后再调用，重试无效）{s}",
            .{detail},
        );
    }
    if (status == 429 and retry_after_s > 0) {
        const wait_sec = @max(1.0, @ceil(retry_after_s));
        const wait_int: u64 = @intFromFloat(wait_sec);
        return try gpa.print(
            "上游返回 HTTP 429 限流（{d} 秒后可重试）{s}",
            .{ wait_int, detail },
        );
    }
    return try gpa.print("上游返回 HTTP {d}{s}", .{ status, detail });
}

fn retrySeconds(res: keypool.FetchResult) f64 {
    return @as(f64, @floatFromInt(res.retry_after_ms)) / 1000.0;
}

fn isAuth(res: keypool.FetchResult) bool {
    return res.status == 401 or res.status == 402 or res.status == 403;
}

fn retryable(res: keypool.FetchResult) bool {
    if (res.err != null) return true;
    return isAuth(res) or res.status == 408 or res.status == 429 or res.status >= 500;
}

// ---- MCP tool execution ----

fn buildSpec(slot: *Slot, name: []const u8, args: util.J) tools.Fail!Spec {
    if (std.mem.eql(u8, name, "exa_web_answer")) {
        var body = util.Json.init(slot.arena.allocator());
        try tools.buildAnswerBody(slot, args, &body, false);
        const n = keyCount(slot, .exa);
        return .{
            .prefix = .exa,
            .url = "https://api.exa.ai/answer",
            .extra_headers = emptyHeaders(slot),
            .body = body.out(),
            .timeout_ms = ANSWER_TIMEOUT_MS,
            .max_attempts = 0,
            .pre_exec_only = true,
            .keyless = false,
            .retry_same_key_429 = n <= 1,
        };
    }
    if (std.mem.eql(u8, name, "exa_web_search")) {
        var body = util.Json.init(slot.arena.allocator());
        try tools.buildExaSearchBody(slot, args, &body);
        const n = keyCount(slot, .exa);
        return .{
            .prefix = .exa,
            .url = "https://api.exa.ai/search",
            .extra_headers = emptyHeaders(slot),
            .body = body.out(),
            .timeout_ms = SEARCH_TIMEOUT_MS,
            .max_attempts = 3,
            .pre_exec_only = false,
            .keyless = false,
            .retry_same_key_429 = n <= 1,
        };
    }
    if (std.mem.eql(u8, name, "keenable_web_search")) {
        var body = util.Json.init(slot.arena.allocator());
        try tools.buildKeenableSearchBody(slot, args, &body);
        return try keenSpec(slot, "https://api.keenable.ai/v1/search", body.out(), SEARCH_TIMEOUT_MS, 3);
    }
    if (std.mem.eql(u8, name, "keenable_web_fetch")) {
        const keyed = keyCount(slot, .keen) > 0;
        var body = util.Json.init(slot.arena.allocator());
        const fb = try tools.buildKeenableFetchBody(slot, args, &body, keyed);
        slot.keen_urls = fb.urls;
        return try keenSpec(slot, "https://api.keenable.ai/v1/fetch", body.out(), SCRAPE_TIMEOUT_MS, 3);
    }
    return error.Fail;
}

fn keenSpec(slot: *Slot, url: []const u8, body: []const u8, timeout_ms: u32, max_attempts: usize) tools.Fail!Spec {
    const keyed = keyCount(slot, .keen) > 0;
    const final_url = if (keyed)
        url
    else
        try slot.arena.allocator().print("{s}/public", .{url});
    const extra: []const util.HeaderPair = if (keyed)
        emptyHeaders(slot)
    else
        &.{.{ .k = "X-Keenable-Title", .v = "mcp-worker" }};
    const n = keyCount(slot, .keen);
    return .{
        .prefix = .keen,
        .url = final_url,
        .extra_headers = extra,
        .body = body,
        .timeout_ms = timeout_ms,
        .max_attempts = if (keyed) max_attempts else 1,
        .pre_exec_only = false,
        .keyless = !keyed,
        .retry_same_key_429 = !keyed or n <= 1,
    };
}

fn setBusyProbeFailure(slot: *Slot, prefix: keypool.Prefix) void {
    const arena = slot.arena.allocator();
    const keys = util.envKeys(slot.env, keypool.prefixName(prefix), arena) catch &.{};
    if (slot.shared.pool.cachedCooldownErr(keys)) |ce| {
        const msg = arena.dupe(u8, ce.message) catch ce.message;
        if (slot.route == .mcp) {
            slot.setFailure(msg, 0, "");
        } else {
            const st: u16 = if (ce.status == 402) 402 else if (ce.status == 429) 429 else 502;
            const code = if (ce.status == 402) "insufficient_quota" else if (ce.status == 429) "rate_limit_exceeded" else if (ce.status == 401 or ce.status == 403) "upstream_auth" else "upstream_error";
            slot.setFailure(msg, st, code);
        }
    } else {
        const msg = arena.print("上游密钥均在冷却中，请稍后重试: {s}", .{keypool.prefixName(prefix)}) catch "上游密钥均在冷却中，请稍后重试";
        slot.setFailure(msg, 429, "rate_limit_exceeded");
    }
}

fn fetchAction(slot: *Slot, i: usize) action.Action {
    const p = slot.plan orelse return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    if (i >= p.order.len) return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    const kr = p.order[i];
    const arena = slot.arena.allocator();
    var headers = std.ArrayList(util.HeaderPair).empty;
    headers.append(arena, .{ .k = "content-type", .v = "application/json" }) catch {};
    for (p.extra_headers) |h| headers.append(arena, h) catch {};
    if (!p.keyless) {
        const hname = if (p.prefix == .exa) "x-api-key" else "X-API-Key";
        headers.append(arena, .{ .k = hname, .v = kr.key }) catch {};
    }
    return .{ .fetch = .{
        .url = p.url,
        .method = "POST",
        .headers = headers.toOwnedSlice(arena) catch &.{},
        .body = p.body,
        .timeout_ms = p.timeout_ms,
        .retry_same_key_429 = p.retry_same_key_429,
        .attempt = i,
    } };
}

fn startPlan(slot: *Slot, spec: Spec) action.Action {
    const plan = keypool.Pool.buildPlan(
        slot.arena.allocator(),
        slot.env,
        &slot.shared.pool,
        .{
            .prefix = spec.prefix,
            .url = spec.url,
            .extra_headers = spec.extra_headers,
            .body = spec.body,
            .timeout_ms = spec.timeout_ms,
            .max_attempts = spec.max_attempts,
            .pre_exec_only = spec.pre_exec_only,
            .keyless = spec.keyless,
            .retry_same_key_429 = spec.retry_same_key_429,
        },
        slot.now(),
    ) catch |err| {
        if (err == error.BusyProbe) {
            setBusyProbeFailure(slot, spec.prefix);
            return failureAction(slot, null);
        }
        const msg = slot.arena.allocator().print(
            "未找到有效的密钥: {s}",
            .{keypool.prefixName(spec.prefix)},
        ) catch "未找到有效的密钥";
        slot.setFailure(msg, 0, "");
        return failureAction(slot, null);
    };
    if (plan.used_probe) slot.probe_prefix = spec.prefix;
    slot.plan = plan;
    slot.pending = 0;
    return fetchAction(slot, 0);
}

fn hasNextAttempt(slot: *Slot, p: *const keypool.Plan, res: keypool.FetchResult) bool {
    const max_i = @min(p.max_attempts, p.order.len);
    if (slot.pending + 1 >= max_i) return false;
    if (slot.pending < p.order.len and p.order[slot.pending].probe) return false;
    if (!retryable(res)) return false;
    if (p.pre_exec_only and !keypool.isPreExec(res)) return false;
    return true;
}

fn failureAction(slot: *Slot, res: ?keypool.FetchResult) action.Action {
    if (slot.route == .mcp) {
        const msg = failureMessage(slot, res);
        const text = mcp.mcpErrorText(slot, slot.mcp_tool, msg) catch
            "{\\\"error\\\":\\\"internal error\\\",\\\"tool\\\":\\\"\\\",\\\"elapsed_ms\\\":0}";
        return mcp.mcpToolResult(slot, slot.id, slot.mcp_tool, text, true, slot.modern);
    }
    return dsFailure(slot, res);
}

fn failureMessage(slot: *Slot, res: ?keypool.FetchResult) []const u8 {
    if (slot.failure) |f| return f.message;
    if (res) |r| {
        if (r.err) |e| return e;
        return formatUpstreamHTTPError(slot, r.status, r.body, retrySeconds(r)) catch r.body;
    }
    return "上游请求失败";
}

fn dsFailure(slot: *Slot, res: ?keypool.FetchResult) action.Action {
    if (slot.failure) |f| {
        if (f.status != 0) return mcp.dsError(slot, f.status, f.code, f.message);
        if (slot.route == .ds_fetch and
            (std.mem.startsWith(u8, f.message, "页面没有正文") or
                std.mem.startsWith(u8, f.message, "没有读到内容")))
        {
            return mcp.dsError(slot, 404, "content_unavailable", f.message);
        }
        const gpa = slot.arena.allocator();
        const wrapped = gpa.print(
            "上游请求失败：{s}",
            .{f.message},
        ) catch f.message;
        return mcp.dsError(slot, 502, "upstream_error", wrapped);
    }
    if (res) |r| {
        const gpa = slot.arena.allocator();
        if (r.err != null or r.status == 0) {
            const msg = gpa.print(
                "上游请求失败：{s}",
                .{r.err orelse "未知错误"},
            ) catch "上游请求失败：未知错误";
            return mcp.dsError(slot, 502, "upstream_error", msg);
        }
        const msg = formatUpstreamHTTPError(slot, r.status, r.body, retrySeconds(r)) catch r.body;
        switch (r.status) {
            402 => {
                const wrapped = gpa.print("上游额度不足：{s}", .{msg}) catch msg;
                return mcp.dsError(slot, 402, "insufficient_quota", wrapped);
            },
            429 => {
                const wrapped = gpa.print("上游限流：{s}", .{msg}) catch msg;
                return mcp.dsError(slot, 429, "rate_limit_exceeded", wrapped);
            },
            401, 403 => {
                const wrapped = gpa.print("上游鉴权失败：{s}", .{msg}) catch msg;
                return mcp.dsError(slot, 502, "upstream_auth", wrapped);
            },
            else => {
                const wrapped = gpa.print("上游失败：{s}", .{msg}) catch msg;
                return mcp.dsError(slot, 502, "upstream_error", wrapped);
            },
        }
    }
    return mcp.dsError(slot, 502, "upstream_error", "上游请求失败");
}

fn onUpstreamSuccess(slot: *Slot, res: keypool.FetchResult) action.Action {
    if (slot.route == .ds_search or slot.route == .ds_fetch) {
        deepseek.onSuccess(slot, res.body) catch {
            return dsFailure(slot, res);
        };
        const result = slot.ds_result orelse return mcp.dsError(slot, 502, "upstream_error", "上游请求失败");
        return mcp.dsJson(slot, result);
    }

    switch (slot.tool) {
        .keen_fetch => {
            const parsed = util.parseJ(slot.arena.allocator(), res.body) catch {
                slot.setFailure("上游返回非法 JSON", 0, "");
                return failureAction(slot, null);
            };
            var out = util.Json.init(slot.arena.allocator());
            tools.keenableFetchResultJson(slot, parsed, slot.keen_urls, &out) catch {
                return failureAction(slot, res);
            };
            return mcp.mcpToolSuccessDirect(slot, slot.id, slot.mcp_tool, out.out(), slot.modern);
        },
        else => {
            const trimmed = std.mem.trim(u8, res.body, " \t\r\n");
            const ok_json = std.json.validate(slot.arena.allocator(), trimmed) catch false;
            if (!ok_json) {
                slot.setFailure("上游返回非法 JSON", 0, "");
                return failureAction(slot, null);
            }
            return mcp.mcpToolSuccessDirect(slot, slot.id, slot.mcp_tool, trimmed, slot.modern);
        },
    }
}

// ---- MCP request dispatch ----

fn isSupportedVersion(v: []const u8) bool {
    for (mcp.MCP_VERSIONS) |v0| {
        if (std.mem.eql(u8, v, v0)) return true;
    }
    return false;
}

fn wantsSse(slot: *Slot) bool {
    const raw = util.header(slot.headers, "accept") orelse return false;
    var it = std.mem.splitScalar(u8, raw, ',');
    while (it.next()) |part| {
        const media = part[0 .. std.mem.indexOfScalar(u8, part, ';') orelse part.len];
        if (std.mem.eql(u8, std.mem.trim(u8, media, " \t\r\n"), "text/event-stream")) return true;
    }
    return false;
}

fn argsObject(params: ?util.J) util.J {
    const empty: util.J = .{ .object = Obj.empty };
    const p = params orelse return empty;
    if (p != .object) return empty;
    const a = p.object.get("arguments") orelse return empty;
    return if (a == .object) a else empty;
}

fn progressTokenOf(params: ?util.J) ?util.J {
    const p = params orelse return null;
    if (p != .object) return null;
    const mv = p.object.get("_meta") orelse return null;
    if (mv != .object) return null;
    const tok = mv.object.get("progressToken") orelse return null;
    return switch (tok) {
        .string => tok,
        .integer => tok,
        .float => |f| if (std.math.isFinite(f)) tok else null,
        else => null,
    };
}

fn handleToolsCall(slot: *Slot, id: util.J, params: ?util.J, modern: bool) action.Action {
    const gpa = slot.arena.allocator();
    const body_name: ?[]const u8 = if (params) |p|
        if (p == .object) blk: {
            const n = p.object.get("name") orelse break :blk null;
            break :blk if (n == .string) n.string else null;
        } else null
    else
        null;

    var hdr_name: ?[]const u8 = null;
    if (util.header(slot.headers, "mcp-name")) |raw| {
        hdr_name = mcp.decodeHeaderValue(gpa, raw) orelse {
            return mcp.mcpError(slot, id, -32020, "Mcp-Name 请求头不是合法的 Base64", 400, null);
        };
    }
    if (hdr_name) |hn| {
        if (body_name) |bn| {
            if (!std.mem.eql(u8, hn, bn)) {
                return mcp.mcpError(slot, id, -32020, "Mcp-Name Header 与请求体 name 不一致", 400, null);
            }
        }
    }
    const name = hdr_name orelse body_name orelse "";
    slot.mcp_tool = name;
    slot.modern = modern;

    if (modern) {
        const sep_params: util.J = blk: {
            if (body_name != null) break :blk params orelse .{ .null = {} };
            if (name.len == 0) break :blk params orelse .{ .null = {} };
            var j = util.Json.init(gpa);
            j.beginObject() catch {};
            j.key("name") catch {};
            j.string(name) catch {};
            if (params) |p| {
                if (p == .object) {
                    if (p.object.get("arguments")) |a| {
                        j.key("arguments") catch {};
                        j.value(a) catch {};
                    }
                    if (p.object.get("_meta")) |m| {
                        j.key("_meta") catch {};
                        j.value(m) catch {};
                    }
                }
            }
            j.endObject() catch {};
            break :blk util.parseJ(gpa, j.out()) catch .{ .null = {} };
        };
        const schema = if (mcp.isKnownTool(name)) mcp.toolSchema(slot, name) else null;
        const sep_msg = mcp.validateSEP2243(gpa, slot.headers, "tools/call", sep_params, slot.proto_version, schema) catch null;
        if (sep_msg) |msg| {
            return mcp.mcpError(slot, id, -32020, msg, 400, null);
        }
    }

    if (name.len == 0) {
        return mcp.mcpError(slot, id, -32602, "工具名称为必填项", 200, null);
    }
    if (!mcp.isKnownTool(name)) {
        return mcp.mcpError(slot, id, mcp.ERR_TOOL_DENIED, "该工具在当前权限下不可用", 200, null);
    }

    var args = argsObject(params);
    slot.tool = switch (name.len) {
        0 => .none,
        else => if (std.mem.eql(u8, name, "exa_web_answer"))
            .exa_answer
        else if (std.mem.eql(u8, name, "exa_web_search"))
            .exa_search
        else if (std.mem.eql(u8, name, "keenable_web_fetch"))
            .keen_fetch
        else
            .keen_search,
    };

    if (std.mem.eql(u8, name, "exa_web_answer")) {
        if (args == .object) {
            if (args.object.get("stream") != null) _ = args.object.swapRemove("stream");
        }
        if (std.mem.eql(u8, name, "exa_web_answer") and wantsSse(slot)) {
            return beginStream(slot, name, args, modern, params);
        }
        tools.rejectUnknownArgs(slot, name, args) catch {
            const msg = if (slot.failure) |f| f.message else "invalid argument";
            const text = mcp.mcpErrorText(slot, name, msg) catch "";
            return mcp.mcpToolResult(slot, id, name, text, true, slot.modern);
        };
    } else {
        tools.rejectUnknownArgs(slot, name, args) catch {
            const msg = if (slot.failure) |f| f.message else "invalid argument";
            const text = mcp.mcpErrorText(slot, name, msg) catch "";
            return mcp.mcpToolResult(slot, id, name, text, true, slot.modern);
        };
    }
    return runTool(slot, name, args);
}

fn runTool(slot: *Slot, name: []const u8, args: util.J) action.Action {
    const spec = buildSpec(slot, name, args) catch {
        const msg = if (slot.failure) |f| f.message else "invalid argument";
        const text = mcp.mcpErrorText(slot, name, msg) catch "";
        return mcp.mcpToolResult(slot, slot.id, name, text, true, slot.modern);
    };
    return startPlan(slot, spec);
}

// ---- streaming ----

fn streamAction(slot: *Slot, i: usize) action.Action {
    const p = slot.stream_plan orelse return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    if (i >= p.order.len) return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    const kr = p.order[i];
    const arena = slot.arena.allocator();
    var headers = std.ArrayList(util.HeaderPair).empty;
    headers.append(arena, .{ .k = "content-type", .v = "application/json" }) catch {};
    headers.append(arena, .{ .k = "accept", .v = "text/event-stream" }) catch {};
    for (p.extra_headers) |h| headers.append(arena, h) catch {};
    if (!p.keyless) headers.append(arena, .{ .k = "x-api-key", .v = kr.key }) catch {};
    return .{ .stream = .{
        .headers = &.{},
        .upstream = .{
            .url = p.url,
            .method = "POST",
            .headers = headers.toOwnedSlice(arena) catch &.{},
            .body = p.body,
            .timeout_ms = p.timeout_ms,
            .retry_same_key_429 = p.retry_same_key_429,
            .attempt = i,
        },
    } };
}

fn beginStream(slot: *Slot, name: []const u8, args: util.J, modern: bool, params: ?util.J) action.Action {
    _ = modern;
    var body = util.Json.init(slot.arena.allocator());
    tools.buildAnswerBody(slot, args, &body, true) catch {
        const msg = if (slot.failure) |f| f.message else "invalid argument";
        const text = mcp.mcpErrorText(slot, name, msg) catch "";
        return mcp.mcpToolResult(slot, slot.id, name, text, true, slot.modern);
    };

    const extra = emptyHeaders(slot);
    const n = keyCount(slot, .exa);
    const plan = keypool.Pool.buildPlan(
        slot.arena.allocator(),
        slot.env,
        &slot.shared.pool,
        .{
            .prefix = .exa,
            .url = "https://api.exa.ai/answer",
            .extra_headers = extra,
            .body = body.out(),
            .timeout_ms = ANSWER_TIMEOUT_MS,
            .max_attempts = 0,
            .pre_exec_only = true,
            .keyless = false,
            .retry_same_key_429 = n <= 1,
        },
        slot.now(),
    ) catch |err| {
        if (err == error.BusyProbe) {
            setBusyProbeFailure(slot, .exa);
        } else {
            slot.setFailure("未找到有效的密钥: EXA_API_KEY", 0, "");
        }
        return failureAction(slot, null);
    };
    if (plan.used_probe) slot.probe_prefix = .exa;
    slot.stream_plan = plan;
    slot.stream_pending = 0;
    slot.progress_token = progressTokenOf(params);

    const output_schema = if (args == .object) (args.object.get("outputSchema") != null) else false;
    slot.initStream(slot.id, slot.progress_token, slot.modern, name, output_schema);

    return streamAction(slot, 0);
}

fn hasNextStream(slot: *Slot, p: *const keypool.Plan, res: keypool.FetchResult) bool {
    const max_i = @min(p.max_attempts, p.order.len);
    if (slot.stream_pending + 1 >= max_i) return false;
    if (slot.stream_pending < p.order.len and p.order[slot.stream_pending].probe) return false;
    return keypool.isPreExec(res);
}

pub fn onStreamOpenDone(
    slot: *Slot,
    status: u32,
    retry_after_ms_hint: u32,
    headers_bin: []const u8,
    body: []const u8,
    err: ?[]const u8,
) action.Action {
    slot.storeResult(status, retry_after_ms_hint, headers_bin, body, err);
    const p = slot.stream_plan orelse return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    if (slot.stream_pending >= p.results.len) {
        return .{ .stream_done = slot.stream.failFinal("内部错误") };
    }
    const res = p.results[slot.stream_pending] orelse
        return .{ .stream_done = slot.stream.failFinal("内部错误") };
    const err_msg = if (!res.ok and keypool.isPreExec(res)) failureMessage(slot, res) else "";
    keypool.Pool.commit(&slot.shared.pool, &p, slot.stream_pending, res, slot.now(), err_msg);
    if (slot.stream_pending < p.order.len and p.order[slot.stream_pending].probe) slot.probe_prefix = null;
    if (res.ok) return .{ .stream_pump = {} };
    if (hasNextStream(slot, &p, res)) {
        slot.stream_pending += 1;
        return streamAction(slot, slot.stream_pending);
    }
    const msg = failureMessage(slot, res);
    const text = slot.stream.failFinal(msg);
    if (text.len == 0) return .{ .stream_pump = {} };
    return .{ .stream_done = text };
}

pub fn onStreamChunk(slot: *Slot, chunk: []const u8) action.Action {
    const feed = slot.stream.feed(chunk);
    return switch (feed) {
        .none => .{ .stream_pump = {} },
        .emit => |text| .{ .stream_emit = text },
        .final => |text| .{ .stream_done = text },
    };
}

pub fn onStreamEof(slot: *Slot) action.Action {
    const text = slot.stream.finalize();
    if (text.len == 0) return .{ .stream_done = "" };
    return .{ .stream_done = text };
}

pub fn onStreamFail(slot: *Slot, msg: []const u8) action.Action {
    const text = slot.stream.failFinal(msg);
    if (text.len == 0) return .{ .stream_done = "" };
    return .{ .stream_done = text };
}

// ---- entry points ----

fn emptyResultJson(slot: *Slot, modern: bool) []const u8 {
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    if (modern) {
        j.key("resultType") catch {};
        j.string("complete") catch {};
        mcp.stampModernMeta(&j) catch {};
    }
    j.endObject() catch {};
    return j.out();
}

fn initializeResult(slot: *Slot, params: ?util.J) []const u8 {
    const negotiated = blk: {
        const v = if (params) |p|
            if (p == .object) p.object.get("protocolVersion") else null
        else
            null;
        if (v) |val| {
            if (val == .string and isSupportedVersion(val.string)) break :blk val.string;
        }
        break :blk mcp.STANDARD_HEADERS_VERSION;
    };
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("protocolVersion") catch {};
    j.string(negotiated) catch {};
    j.key("capabilities") catch {};
    j.beginObject() catch {};
    j.key("tools") catch {};
    j.beginObject() catch {};
    j.key("listChanged") catch {};
    j.boolean(false) catch {};
    j.endObject() catch {};
    j.endObject() catch {};
    j.key("serverInfo") catch {};
    j.beginObject() catch {};
    j.key("name") catch {};
    j.string(mcp.SERVER_NAME) catch {};
    j.key("version") catch {};
    j.string(mcp.MCP_VERSION) catch {};
    j.endObject() catch {};
    j.endObject() catch {};
    return j.out();
}

fn envelope(slot: *Slot, id: util.J, result_json: []const u8) []const u8 {
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("jsonrpc") catch {};
    j.string("2.0") catch {};
    j.key("id") catch {};
    j.value(id) catch {};
    j.key("result") catch {};
    j.raw(result_json) catch {};
    j.endObject() catch {};
    return j.out();
}

fn dispatchMcp(slot: *Slot, body: []const u8) action.Action {
    const gpa = slot.arena.allocator();
    const root = util.parseJ(gpa, body) catch {
        return mcp.mcpError(slot, .{ .null = {} }, -32700, "解析错误", 400, null);
    };
    if (root != .object) {
        return mcp.mcpError(slot, .{ .null = {} }, -32600, "无效的 JSON-RPC 请求", 400, null);
    }
    const obj = root.object;
    const null_val: util.J = .{ .null = {} };
    const jsonrpc = obj.get("jsonrpc") orelse null_val;
    if (!(jsonrpc == .string and std.mem.eql(u8, jsonrpc.string, "2.0"))) {
        return mcp.mcpError(slot, .{ .null = {} }, -32600, "无效的 JSON-RPC 请求", 400, null);
    }
    const method_v = obj.get("method");
    const method: []const u8 = if (method_v) |m| (switch (m) {
        .string => |s| s,
        else => return mcp.mcpError(slot, .{ .null = {} }, -32600, "无效的 JSON-RPC 请求", 400, null),
    }) else "";
    const id = obj.get("id") orelse null_val;
    if (obj.get("id")) |iv| {
        const id_ok = switch (iv) {
            .null, .string, .integer => true,
            .float => |f| std.math.isFinite(f),
            else => false,
        };
        if (!id_ok) {
            return mcp.mcpError(slot, .{ .null = {} }, -32600, "无效的 JSON-RPC 请求", 400, null);
        }
    }
    // params 存在但不是对象时 400（TS mcp.ts 的 isPlainObject 校验）。
    const params: ?util.J = if (obj.get("params")) |p| blk: {
        if (p != .object) {
            return mcp.mcpError(slot, id, -32602, "params 必须是 JSON 对象", 400, null);
        }
        break :blk p;
    } else null;

    slot.id = id;
    slot.params = params;
    slot.rpc_method = method;

    const proto_hdr = util.header(slot.headers, "mcp-protocol-version");
    if (proto_hdr) |h| {
        if (!isSupportedVersion(h)) {
            var data = util.Json.init(gpa);
            data.beginObject() catch {};
            data.key("supportedVersions") catch {};
            data.beginArray() catch {};
            for (mcp.MCP_VERSIONS) |v| data.string(v) catch {};
            data.endArray() catch {};
            data.endObject() catch {};
            const msg = gpa.print("Unsupported protocol version: {s}", .{h}) catch "Unsupported protocol version";
            return mcp.mcpError(slot, id, -32022, msg, 400, util.J{ .string = data.out() });
        }
    }
    slot.proto_version = if (proto_hdr) |h| h else "";
    const modern = if (proto_hdr) |h| std.mem.order(u8, h, mcp.STANDARD_HEADERS_VERSION) != .lt else false;

    const hdr_method = util.header(slot.headers, "mcp-method");
    if (hdr_method) |hm| {
        if (method.len != 0 and !std.mem.eql(u8, hm, method)) {
            return mcp.mcpError(slot, id, -32020, "Mcp-Method Header 与请求体 method 不一致", 400, null);
        }
    }
    const method_final = hdr_method orelse method;

    if (modern and !std.mem.eql(u8, method_final, "tools/call")) {
        const sep_msg = mcp.validateSEP2243(gpa, slot.headers, method_final, params, slot.proto_version, null) catch null;
        if (sep_msg) |msg| {
            return mcp.mcpError(slot, id, -32020, msg, 400, null);
        }
    }

    if (std.mem.eql(u8, method_final, "initialize")) {
        const result_json = initializeResult(slot, params);
        const env = envelope(slot, id, result_json);
        return mcp.respond(slot, 200, &.{.{ .k = "content-type", .v = "application/json" }}, env);
    }
    if (std.mem.eql(u8, method_final, "ping") or std.mem.eql(u8, method_final, "logging/setLevel")) {
        const result_json = emptyResultJson(slot, modern);
        const env = envelope(slot, id, result_json);
        return mcp.respond(slot, 200, &.{.{ .k = "content-type", .v = "application/json" }}, env);
    }
    if (std.mem.startsWith(u8, method_final, "notifications/")) {
        return mcp.emptyRespond(slot, 202);
    }
    if (std.mem.eql(u8, method_final, "tools/list") or
        std.mem.eql(u8, method_final, "resources/list") or
        std.mem.eql(u8, method_final, "prompts/list") or
        std.mem.eql(u8, method_final, "server/discover"))
    {
        return mcp.staticResponse(slot, method_final, modern, id);
    }
    if (std.mem.eql(u8, method_final, "tools/call")) {
        return handleToolsCall(slot, id, params, modern);
    }
    const not_found_msg = gpa.print("未找到方法: {s}", .{method_final}) catch "未找到方法";
    return mcp.mcpError(slot, id, -32601, not_found_msg, if (modern) 404 else 200, null);
}

fn dispatchDs(slot: *Slot, body: []const u8) action.Action {
    const trimmed = std.mem.trim(u8, body, " \t\r\n");
    if (trimmed.len == 0) return mcp.dsError(slot, 400, "invalid_json", "请求体为空");
    const root = util.parseJ(slot.arena.allocator(), body) catch {
        return mcp.dsError(slot, 400, "invalid_json", "请求体必须是 JSON 对象");
    };
    if (root != .object) return mcp.dsError(slot, 400, "invalid_json", "请求体必须是 JSON 对象");
    slot.root = root;
    slot.ds_root = root;
    deepseek.prepare(slot) catch {
        return dsFailure(slot, null);
    };
    if (slot.plan == null) return mcp.dsError(slot, 502, "upstream_error", "上游请求失败");
    return fetchAction(slot, 0);
}

pub fn onBody(slot: *Slot, body: []const u8, too_large: bool) action.Action {
    if (too_large) {
        if (slot.route == .mcp) {
            return mcp.preRpcError(slot, 413, -32600, "请求体过大");
        }
        return mcp.dsError(slot, 413, "request_too_large", "请求体过大");
    }
    if (slot.route == .mcp) return dispatchMcp(slot, body);
    return dispatchDs(slot, body);
}

pub fn onFetchDone(
    slot: *Slot,
    status: u32,
    retry_after_ms_hint: u32,
    headers_bin: []const u8,
    body: []const u8,
    err: ?[]const u8,
) action.Action {
    slot.storeResult(status, retry_after_ms_hint, headers_bin, body, err);
    const p = slot.plan orelse return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    if (slot.pending >= p.results.len or p.results[slot.pending] == null) {
        return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    }
    const res = p.results[slot.pending].?;
    const err_msg = if (!res.ok and keypool.isPreExec(res)) failureMessage(slot, res) else "";
    keypool.Pool.commit(&slot.shared.pool, &p, slot.pending, res, slot.now(), err_msg);
    if (slot.pending < p.order.len and p.order[slot.pending].probe) slot.probe_prefix = null;
    if (res.ok) return onUpstreamSuccess(slot, res);
    if (hasNextAttempt(slot, &p, res)) {
        slot.pending += 1;
        return fetchAction(slot, slot.pending);
    }
    return failureAction(slot, res);
}

pub fn preCheck(slot: *Slot, pathname: []const u8) action.Action {
    return mcp.preCheck(slot, pathname);
}
