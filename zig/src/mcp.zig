const std = @import("std");
const util = @import("util.zig");
const action = @import("action.zig");
const security = @import("security.zig");
const slot_mod = @import("slot.zig");
const tools = @import("tools.zig");

pub const MCP_VERSION = "1.0.0";
pub const SERVER_NAME = "worker-mcp-rs";
pub const TOOL_LIST_TTL_MS = 600_000;
pub const META_SERVER_INFO_KEY = "io.modelcontextprotocol/serverInfo";
pub const STANDARD_HEADERS_VERSION = "2026-07-28";
pub const MCP_VERSIONS = [_][]const u8{
    "2026-07-28",
    "2025-11-25",
    "2025-06-18",
    "2025-03-26",
};
pub const ERR_TOOL_DENIED = -32602;

const Obj = std.json.ObjectMap;
const MAX_BODY_BYTES = 10 * 1024 * 1024;
const JSON_HEADERS = [_]action.HeaderPair{.{ .k = "content-type", .v = "application/json" }};

// Wraps extra headers with content-type (when absent) and the CORS pairs,
// mirroring the TS jsonResponse helper.
pub fn respond(slot: *slot_mod.Slot, status: u16, headers: []const action.HeaderPair, body: []const u8) action.Action {
    const r = action.jsonRespond(slot.arena.allocator(), status, headers, body) catch {
        return .{ .respond = .{ .status = 500, .preset = .cors_json, .body = "" } };
    };
    return .{ .respond = r };
}

pub fn emptyRespond(slot: *slot_mod.Slot, status: u16) action.Action {
    _ = slot;
    return .{ .respond = action.emptyRespond(status) };
}

pub fn allowRespond(slot: *slot_mod.Slot, status: u16) action.Action {
    _ = slot;
    return .{ .respond = action.allowRespond(status) };
}

// Envelopes emitted before a JSON-RPC id exists (origin/auth/413/read errors)
// omit the "id" member, matching the TS inline jsonResponse calls.
pub fn preRpcError(slot: *slot_mod.Slot, status: u16, code: i64, message: []const u8) action.Action {
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("jsonrpc") catch {};
    j.string("2.0") catch {};
    j.key("error") catch {};
    j.beginObject() catch {};
    j.key("code") catch {};
    j.integer(code) catch {};
    j.key("message") catch {};
    j.string(message) catch {};
    j.endObject() catch {};
    j.endObject() catch {};
    return respond(slot, status, &JSON_HEADERS, j.out());
}

// ---- JSON envelope builders ----

fn rpcEnvelope(slot: *slot_mod.Slot, id: util.J, result_json: []const u8) []const u8 {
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

fn rpcErrorEnvelope(slot: *slot_mod.Slot, id: util.J, code: i64, message: []const u8, data: ?util.J) []const u8 {
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("jsonrpc") catch {};
    j.string("2.0") catch {};
    j.key("id") catch {};
    j.value(id) catch {};
    j.key("error") catch {};
    j.beginObject() catch {};
    j.key("code") catch {};
    j.integer(code) catch {};
    j.key("message") catch {};
    j.string(message) catch {};
    if (data) |d| {
        j.key("data") catch {};
        j.value(d) catch {};
    }
    j.endObject() catch {};
    j.endObject() catch {};
    return j.out();
}

pub fn stampModernMeta(j: *util.Json) !void {
    try j.key("_meta");
    try j.beginObject();
    try j.key(META_SERVER_INFO_KEY);
    try j.beginObject();
    try j.key("name");
    try j.string(SERVER_NAME);
    try j.key("version");
    try j.string(MCP_VERSION);
    try j.endObject();
    try j.endObject();
}

// ---- public: pre-checks (route/origin/verb/inflight/413/401) ----

pub fn preCheck(slot: *slot_mod.Slot, pathname: []const u8) action.Action {
    const route: slot_mod.Route = if (std.mem.eql(u8, pathname, "/mcp"))
        .mcp
    else if (std.mem.eql(u8, pathname, "/v1/tools/search"))
        .ds_search
    else if (std.mem.eql(u8, pathname, "/v1/tools/fetch"))
        .ds_fetch
    else
        .not_found;
    slot.route = route;
    if (route == .not_found) {
        return respond(slot, 404, &JSON_HEADERS, "{\"error\":\"未找到\"}");
    }

    const is_mcp = route == .mcp;
    // MCP checks Origin before the HTTP verb; the DeepSeek routes check the
    // verb first.
    if (is_mcp) {
        if (!originOk(slot)) {
            return preRpcError(slot, 403, -32600, "Origin 不被允许");
        }
        if (!util.equalsIgnoreCase(slot.method, "POST")) {
            return allowRespond(slot, 405);
        }
    } else {
        if (!util.equalsIgnoreCase(slot.method, "POST")) {
            return allowRespond(slot, 405);
        }
        if (!originOk(slot)) {
            return dsError(slot, 403, "forbidden_origin", "Origin 不被允许");
        }
    }

    if (slot.inflight_full) {
        if (is_mcp) {
            return preRpcError(slot, 429, -32000, "并发请求数过多");
        }
        return dsError(slot, 429, "rate_limit_exceeded", "并发请求数过多");
    }

    if (is_mcp and security.declaredContentLengthTooLarge(slot.headers, MAX_BODY_BYTES)) {
        return preRpcError(slot, 413, -32600, "请求体过大");
    }

    const owner = util.envString(slot.env, "MY_OWN_KEY") orelse "";
    const auth = security.authorizedCached(
        util.header(slot.headers, "authorization"),
        owner,
        &slot.shared.auth_key_cache,
        &slot.shared.auth_key_digest,
        slot.shared.gpa,
    );
    if (auth != .ok) {
        if (is_mcp) {
            const auth_headers = [_]action.HeaderPair{
                .{ .k = "content-type", .v = "application/json" },
                .{ .k = "www-authenticate", .v = "Bearer realm=\"mcp\"" },
            };
            var body: []const u8 = "";
            var j = util.Json.init(slot.arena.allocator());
            j.beginObject() catch {};
            j.key("jsonrpc") catch {};
            j.string("2.0") catch {};
            j.key("error") catch {};
            j.beginObject() catch {};
            j.key("code") catch {};
            j.integer(-32001) catch {};
            j.key("message") catch {};
            j.string("未授权：需要 Bearer <MY_OWN_KEY>") catch {};
            j.endObject() catch {};
            j.endObject() catch {};
            body = j.out();
            return respond(slot, 401, &auth_headers, body);
        }
        return dsError(slot, 401, "invalid_api_key", "未授权：需要 Bearer <MY_OWN_KEY>");
    }

    return .read_body;
}

fn originOk(slot: *slot_mod.Slot) bool {
    const origin = util.header(slot.headers, "origin") orelse "";
    return security.originAllowed(origin);
}

// ---- public: static cacheable responses ----

fn staticKindOf(method: []const u8, eff_modern: bool) slot_mod.StaticKind {
    if (std.mem.eql(u8, method, "tools/list")) {
        return if (eff_modern) .tools_modern else .tools_legacy;
    }
    if (std.mem.eql(u8, method, "resources/list")) {
        return if (eff_modern) .resources_modern else .resources_legacy;
    }
    if (std.mem.eql(u8, method, "prompts/list")) {
        return if (eff_modern) .prompts_modern else .prompts_legacy;
    }
    return .discover;
}

fn buildStaticResultAlloc(gpa: std.mem.Allocator, method: []const u8, modern: bool) ![]u8 {
    var j = util.Json.init(gpa);
    errdefer j.deinit();
    try j.beginObject();
    if (std.mem.eql(u8, method, "tools/list")) {
        try j.key("tools");
        try j.raw(tools.tools_json_raw);
    } else if (std.mem.eql(u8, method, "resources/list")) {
        try j.key("resources");
        try j.beginArray();
        try j.endArray();
    } else if (std.mem.eql(u8, method, "prompts/list")) {
        try j.key("prompts");
        try j.beginArray();
        try j.endArray();
    } else {
        try j.key("supportedVersions");
        try j.beginArray();
        for (MCP_VERSIONS) |v| try j.string(v);
        try j.endArray();
        try j.key("serverInfo");
        try j.beginObject();
        try j.key("name");
        try j.string(SERVER_NAME);
        try j.key("version");
        try j.string(MCP_VERSION);
        try j.endObject();
        try j.key("capabilities");
        try j.beginObject();
        try j.key("tools");
        try j.beginObject();
        try j.key("listChanged");
        try j.boolean(false);
        try j.endObject();
        try j.endObject();
    }
    if (modern) {
        try j.key("ttlMs");
        try j.integer(TOOL_LIST_TTL_MS);
        try j.key("cacheScope");
        try j.string("public");
        try j.key("resultType");
        try j.string("complete");
        try stampModernMeta(&j);
    }
    try j.endObject();
    j.stack.deinit(gpa);
    return try j.buf.toOwnedSlice(gpa);
}

fn buildStaticEntry(gpa: std.mem.Allocator, method: []const u8, eff_modern: bool) !slot_mod.StaticCacheEntry {
    const result_json = try buildStaticResultAlloc(gpa, method, eff_modern);
    errdefer gpa.free(result_json);
    const etag = security.computeJSONETag(result_json);

    const base_headers = [_]action.HeaderPair{
        .{ .k = "etag", .v = &etag },
        .{ .k = "cache-control", .v = "public, max-age=600" },
        .{ .k = "vary", .v = "Authorization, MCP-Protocol-Version, Mcp-Method" },
        .{ .k = "access-control-allow-origin", .v = "*" },
        .{ .k = "access-control-expose-headers", .v = "ETag, WWW-Authenticate" },
    };
    const headers_200 = [_]action.HeaderPair{
        base_headers[0],
        base_headers[1],
        base_headers[2],
        base_headers[3],
        base_headers[4],
        .{ .k = "content-type", .v = "application/json" },
    };

    var h304: std.ArrayList(u8) = .empty;
    errdefer h304.deinit(gpa);
    var w304 = util.BinWriter.init(&h304, gpa);
    try w304.writeHeaders(&base_headers);

    var h200: std.ArrayList(u8) = .empty;
    errdefer h200.deinit(gpa);
    var w200 = util.BinWriter.init(&h200, gpa);
    try w200.writeHeaders(&headers_200);

    return .{
        .result_json = result_json,
        .etag = etag,
        .headers_200_bin = try h200.toOwnedSlice(gpa),
        .headers_304_bin = try h304.toOwnedSlice(gpa),
    };
}

fn appendJsonId(buf: *std.ArrayList(u8), gpa: std.mem.Allocator, id: util.J) !void {
    switch (id) {
        .null => try buf.appendSlice(gpa, "null"),
        .bool => |b| try buf.appendSlice(gpa, if (b) "true" else "false"),
        .integer => |n| {
            var tmp: [32]u8 = undefined;
            try buf.appendSlice(gpa, try std.fmt.bufPrint(&tmp, "{d}", .{n}));
        },
        .float => |f| {
            var tmp: [128]u8 = undefined;
            const s = std.fmt.bufPrint(&tmp, "{d}", .{f}) catch "null";
            try buf.appendSlice(gpa, s);
        },
        .number_string => |s| try buf.appendSlice(gpa, s),
        .string => |s| try util.appendJsonString(buf, gpa, s),
        else => try buf.appendSlice(gpa, "null"),
    }
}

pub fn staticResponse(
    slot: *slot_mod.Slot,
    method: []const u8,
    modern: bool,
    id: util.J,
) action.Action {
    // server/discover always answers in the modern shape, even for legacy
    // requests.
    const eff_modern = std.mem.eql(u8, method, "server/discover") or modern;
    const kind = staticKindOf(method, eff_modern);
    const idx = @backingInt(kind);
    const sh = slot.shared;
    const entry = sh.static_cache[idx] orelse blk: {
        const built = buildStaticEntry(sh.gpa, method, eff_modern) catch {
            return mcpError(slot, id, -32603, "内部错误", 500, null);
        };
        sh.static_cache[idx] = built;
        break :blk built;
    };

    if (security.etagMatches(util.header(slot.headers, "if-none-match"), &entry.etag)) {
        return .{ .respond = .{
            .status = 304,
            .preset = .custom,
            .prebuilt_headers_bin = entry.headers_304_bin,
            .body = "",
        } };
    }

    sh.body_out.clearRetainingCapacity();
    const out = &sh.body_out;
    out.ensureUnusedCapacity(sh.gpa, entry.result_json.len + 64) catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    out.appendSlice(sh.gpa, "{\"jsonrpc\":\"2.0\",\"id\":") catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    appendJsonId(out, sh.gpa, id) catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    out.appendSlice(sh.gpa, ",\"result\":") catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    out.appendSlice(sh.gpa, entry.result_json) catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    out.append(sh.gpa, '}') catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    return .{ .respond = .{
        .status = 200,
        .preset = .custom,
        .prebuilt_headers_bin = entry.headers_200_bin,
        .body = out.items,
    } };
}

pub fn mcpToolSuccessDirect(
    slot: *slot_mod.Slot,
    id: util.J,
    name: []const u8,
    raw_data_json: []const u8,
    modern: bool,
) action.Action {
    const sh = slot.shared;
    sh.body_out.clearRetainingCapacity();
    const out = &sh.body_out;
    const est = raw_data_json.len + raw_data_json.len / 8 + 256;
    out.ensureUnusedCapacity(sh.gpa, est) catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    const elapsed: i64 = @max(0, slot.now() - slot.start_ms);
    var pbuf: [256]u8 = undefined;
    const prefix = std.fmt.bufPrint(&pbuf, "{{\"tool\":\"{s}\",\"elapsed_ms\":{d},\"data\":", .{ name, elapsed }) catch {
        return mcpError(slot, id, -32603, "内部错误", 500, null);
    };
    out.appendSlice(sh.gpa, "{\"jsonrpc\":\"2.0\",\"id\":") catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    appendJsonId(out, sh.gpa, id) catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    out.appendSlice(sh.gpa, ",\"result\":{\"content\":[{\"type\":\"text\",\"text\":\"") catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    util.appendJsonEscaped(out, sh.gpa, prefix) catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    util.appendJsonEscaped(out, sh.gpa, raw_data_json) catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    if (modern) {
        out.appendSlice(sh.gpa, "}\"}],\"resultType\":\"complete\",\"_meta\":{\"" ++ META_SERVER_INFO_KEY ++ "\":{\"name\":\"" ++ SERVER_NAME ++ "\",\"version\":\"" ++ MCP_VERSION ++ "\"}}}}") catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    } else {
        out.appendSlice(sh.gpa, "}\"}]}}") catch return mcpError(slot, id, -32603, "内部错误", 500, null);
    }
    return .{ .respond = .{
        .status = 200,
        .preset = .cors_json,
        .body = out.items,
    } };
}

// ---- public: MCP envelopes ----

pub fn mcpError(
    slot: *slot_mod.Slot,
    id: util.J,
    code: i64,
    message: []const u8,
    status: u16,
    data: ?util.J,
) action.Action {
    const body = rpcErrorEnvelope(slot, id, code, message, data);
    return respond(slot, status, &JSON_HEADERS, body);
}

pub fn mcpToolResult(
    slot: *slot_mod.Slot,
    id: util.J,
    name: []const u8,
    text: []const u8,
    is_error: bool,
    modern: bool,
) action.Action {
    _ = name;
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("content") catch {};
    j.beginArray() catch {};
    j.beginObject() catch {};
    j.key("type") catch {};
    j.string("text") catch {};
    j.key("text") catch {};
    j.string(text) catch {};
    j.endObject() catch {};
    j.endArray() catch {};
    if (is_error) {
        j.key("isError") catch {};
        j.boolean(true) catch {};
    }
    if (modern) {
        j.key("resultType") catch {};
        j.string("complete") catch {};
        j.key("_meta") catch {};
        j.beginObject() catch {};
        j.key(META_SERVER_INFO_KEY) catch {};
        j.beginObject() catch {};
        j.key("name") catch {};
        j.string(SERVER_NAME) catch {};
        j.key("version") catch {};
        j.string(MCP_VERSION) catch {};
        j.endObject() catch {};
        j.endObject() catch {};
    }
    j.endObject() catch {};
    const env = rpcEnvelope(slot, id, j.out());
    return respond(slot, 200, &JSON_HEADERS, env);
}

pub fn mcpToolText(slot: *slot_mod.Slot, name: []const u8, data_json: []const u8, modern: bool) ![]const u8 {
    _ = modern;
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("tool") catch {};
    j.string(name) catch {};
    j.key("elapsed_ms") catch {};
    j.integer(@intCast(@max(0, slot.now() - slot.start_ms))) catch {};
    j.key("data") catch {};
    j.raw(data_json) catch {};
    j.endObject() catch {};
    return j.out();
}

pub fn mcpErrorText(slot: *slot_mod.Slot, name: []const u8, message: []const u8) ![]const u8 {
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("error") catch {};
    j.string(message) catch {};
    j.key("tool") catch {};
    j.string(name) catch {};
    j.key("elapsed_ms") catch {};
    j.integer(@intCast(@max(0, slot.now() - slot.start_ms))) catch {};
    j.endObject() catch {};
    return j.out();
}

// ---- public: DS envelope ----

pub fn dsError(slot: *slot_mod.Slot, status: u16, code: []const u8, message: []const u8) action.Action {
    var j = util.Json.init(slot.arena.allocator());
    j.beginObject() catch {};
    j.key("error") catch {};
    j.beginObject() catch {};
    j.key("message") catch {};
    j.string(message) catch {};
    j.key("type") catch {};
    j.string("invalid_request_error") catch {};
    j.key("param") catch {};
    j.nullValue() catch {};
    j.key("code") catch {};
    j.string(code) catch {};
    j.endObject() catch {};
    j.endObject() catch {};
    return respond(slot, status, &JSON_HEADERS, j.out());
}

pub fn dsJson(slot: *slot_mod.Slot, body: []const u8) action.Action {
    return respond(slot, 200, &JSON_HEADERS, body);
}

// ---- SEP-2243 ----

fn b64val(c: u8) ?u8 {
    return switch (c) {
        'A'...'Z' => c - 'A',
        'a'...'z' => c - 'a' + 26,
        '0'...'9' => c - '0' + 52,
        '+' => 62,
        '/' => 63,
        else => null,
    };
}

fn decodeB64(padded: []const u8, out: []u8) ?[]const u8 {
    var out_len: usize = 0;
    var buf: u32 = 0;
    var bits: u32 = 0;
    for (padded) |c| {
        if (c == '=') break;
        const v = b64val(c) orelse return null;
        buf = (buf << 6) | v;
        bits += 6;
        if (bits >= 8) {
            bits -= 8;
            if (out_len >= out.len) return null;
            out[out_len] = @truncate((@as(u32, buf) >> @intCast(bits)) & 0xff);
            out_len += 1;
        }
    }
    return out[0..out_len];
}

fn plainAsciiOk(s: []const u8) bool {
    for (s) |c| {
        if (c < 0x20 or c > 0x7e) return false;
    }
    return true;
}

/// Strict RFC 4648 base64 with the same fatal UTF-8 rule as the TS helper.
/// Returns the decoded value, or null when the header is malformed.
pub fn decodeHeaderValue(gpa: std.mem.Allocator, raw: []const u8) ?[]const u8 {
    if (!util.startsWith(raw, "=?base64?")) {
        return if (plainAsciiOk(raw)) raw else null;
    }
    if (!util.endsWith(raw, "?=")) return null;
    const inner = raw[9 .. raw.len - 2];
    if (inner.len == 0) return gpa.dupe(u8, "") catch return null;
    if (inner.len % 4 != 0) return null;
    var pad: usize = 0;
    for (inner, 0..) |c, i| {
        if (c == '=') {
            pad = inner.len - i;
            if (pad > 2) return null;
            for (inner[i..]) |c2| {
                if (c2 != '=') return null;
            }
            break;
        }
        if (!((c >= 'A' and c <= 'Z') or (c >= 'a' and c <= 'z') or
            (c >= '0' and c <= '9') or c == '+' or c == '/')) return null;
    }
    const unpadded = inner[0 .. inner.len - pad];
    if (unpadded.len == 0) return null;
    if (unpadded.len % 4 == 1) return null;
    if (pad != 0 and inner.len % 4 != 0) return null;
    const last = b64val(unpadded[unpadded.len - 1]) orelse return null;
    if (unpadded.len % 4 == 2 and (last & 0x0f) != 0) return null;
    if (unpadded.len % 4 == 3 and (last & 0x03) != 0) return null;
    if (unpadded.len > 4096) return null;
    var padded_buf: [4096]u8 = undefined;
    var out_buf: [4096]u8 = undefined;
    @memcpy(padded_buf[0..unpadded.len], unpadded);
    var padded_len = unpadded.len;
    while (padded_len % 4 != 0) : (padded_len += 1) padded_buf[padded_len] = '=';
    const decoded = decodeB64(padded_buf[0..padded_len], &out_buf) orelse return null;
    if (!std.unicode.utf8ValidateSlice(decoded)) return null;
    return gpa.dupe(u8, decoded) catch return null;
}

fn tcharOk(s: []const u8) bool {
    if (s.len == 0) return false;
    for (s) |c| {
        const ok = (c >= 'a' and c <= 'z') or (c >= 'A' and c <= 'Z') or
            (c >= '0' and c <= '9') or c == '!' or c == '#' or c == '$' or
            c == '%' or c == '&' or c == '\'' or c == '*' or c == '+' or
            c == '-' or c == '.' or c == '^' or c == '_' or c == '`' or
            c == '|' or c == '~';
        if (!ok) return false;
    }
    return true;
}

fn bodyValueOf(gpa: std.mem.Allocator, v: util.J) ?[]const u8 {
    return switch (v) {
        .string => |s| s,
        .bool => |b| if (b) "true" else "false",
        .integer => |n| if (n >= 0) gpa.print("{d}", .{n}) catch null else null,
        .float => |f| if (f == @trunc(f) and f >= 0 and f <= 9.2e18)
            gpa.print("{d}", .{@as(i64, @intFromFloat(f))}) catch null
        else
            null,
        else => null,
    };
}

pub fn validateSEP2243(
    gpa: std.mem.Allocator,
    headers: []const util.HeaderPair,
    method: []const u8,
    params: ?util.J,
    proto_version: []const u8,
    tool_schema: ?util.J,
) !?[]const u8 {
    const hdr_method = util.header(headers, "mcp-method") orelse
        return "缺少必需的 Mcp-Method 请求头";
    if (!plainAsciiOk(hdr_method)) return "Mcp-Method 请求头含非法字符";
    if (!std.mem.eql(u8, hdr_method, method)) {
        return try gpa.print("Mcp-Method 请求头 `{s}` 与请求体 method `{s}` 不一致", .{ hdr_method, method });
    }

    const name_key: ?[]const u8 = if (std.mem.eql(u8, method, "tools/call") or std.mem.eql(u8, method, "prompts/get"))
        "name"
    else if (std.mem.eql(u8, method, "resources/read") or
        std.mem.eql(u8, method, "resources/subscribe") or
        std.mem.eql(u8, method, "resources/unsubscribe"))
        "uri"
    else if (std.mem.eql(u8, method, "tasks/get") or std.mem.eql(u8, method, "tasks/update") or
        std.mem.eql(u8, method, "tasks/cancel"))
        "taskId"
    else
        null;

    if (name_key) |nk| {
        if (params) |p| {
            if (p == .object) {
                if (p.object.get(nk)) |v| {
                    if (v == .string) {
                        const expected = v.string;
                        const raw_name = util.header(headers, "mcp-name") orelse
                            return try gpa.print("方法 `{s}` 缺少必需的 Mcp-Name 请求头", .{method});
                        const dec = decodeHeaderValue(gpa, raw_name) orelse
                            return "Mcp-Name 请求头不是合法的 Base64";
                        if (!std.mem.eql(u8, dec, expected)) {
                            return try gpa.print(
                                "Mcp-Name 请求头 `{s}` 与请求体取值 `{s}` 不一致",
                                .{ dec, expected },
                            );
                        }
                    }
                }
            }
        }
    }

    const meta_v: ?util.J = if (params) |p|
        if (p == .object) p.object.get("_meta") else null
    else
        null;
    if (meta_v) |m| {
        if (m == .object) {
            if (m.object.get("io.modelcontextprotocol/protocolVersion")) |mv| {
                if (mv == .string and !std.mem.eql(u8, mv.string, proto_version)) {
                    return "MCP-Protocol-Version Header 与 body _meta.protocolVersion 不一致";
                }
            }
        }
    }

    if (tool_schema) |schema| {
        if (schema == .object) {
            const props_v = schema.object.get("properties") orelse return null;
            if (props_v != .object) return null;
            const props = props_v.object;
            const empty_obj: Obj = Obj.empty;
            var args_map: Obj = Obj.empty;
            if (params) |p| {
                if (p == .object) {
                    if (p.object.get("arguments")) |a| {
                        if (a == .object) args_map = a.object;
                    }
                }
            }
            const args: *const Obj = &args_map;
            _ = empty_obj;

            var names = std.ArrayList([]const u8).empty;
            var it = props.iterator();
            while (it.next()) |e| try names.append(gpa, e.key_ptr.*);
            std.mem.sort([]const u8, names.items, {}, struct {
                fn lt(_: void, a: []const u8, b: []const u8) bool {
                    return std.mem.lessThan(u8, a, b);
                }
            }.lt);

            for (names.items) |prop_name| {
                const def = props.get(prop_name) orelse continue;
                if (def != .object) continue;
                const t = def.object.get("type") orelse continue;
                if (t != .string) continue;
                if (!std.mem.eql(u8, t.string, "string") and
                    !std.mem.eql(u8, t.string, "integer") and
                    !std.mem.eql(u8, t.string, "boolean")) continue;
                const hdr_suffix = def.object.get("x-mcp-header") orelse continue;
                if (hdr_suffix != .string) continue;
                if (!tcharOk(hdr_suffix.string)) continue;
                const hdr_key = try gpa.print("Mcp-Param-{s}", .{hdr_suffix.string});
                const raw_val = util.header(headers, hdr_key);
                const body_val: ?[]const u8 = if (args.get(prop_name)) |v| bodyValueOf(gpa, v) else null;

                if (raw_val == null and body_val == null) continue;
                if (raw_val != null and body_val == null) {
                    return try gpa.print(
                        "`{s}` 不存在于请求体，却带 {s} 请求头",
                        .{ prop_name, hdr_key },
                    );
                }
                if (raw_val == null and body_val != null) {
                    return try gpa.print(
                        "请求体含 `{s}`，缺少对应的 {s} 请求头",
                        .{ prop_name, hdr_key },
                    );
                }
                const dec = decodeHeaderValue(gpa, raw_val.?) orelse
                    return try gpa.print("{s} 请求头不是合法的 Base64", .{hdr_key});
                if (!std.mem.eql(u8, dec, body_val.?)) {
                    return try gpa.print(
                        "{s} 请求头 `{s}` 与请求体取值 `{s}` 不一致",
                        .{ hdr_key, dec, body_val.? },
                    );
                }
            }
        }
    }
    return null;
}

// ---- tool schema lookup (for SEP) ----

pub fn isKnownTool(name: []const u8) bool {
    if (name.len == 0) return false;
    for ([_][]const u8{
        "exa_web_answer",
        "exa_web_search",
        "keenable_web_fetch",
        "keenable_web_search",
    }) |known| {
        if (std.mem.eql(u8, name, known)) return true;
    }
    return false;
}

pub fn toolSchema(slot: *slot_mod.Slot, name: []const u8) ?util.J {
    const doc = tools.toolsDocument(slot);
    if (doc != .array) return null;
    for (doc.array.items) |desc| {
        if (desc != .object) continue;
        if (desc.object.get("name")) |n| {
            if (n == .string and std.mem.eql(u8, n.string, name)) {
                return desc.object.get("inputSchema");
            }
        }
    }
    return null;
}
