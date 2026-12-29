const std = @import("std");
const builtin = @import("builtin");
const util = @import("util.zig");
const action = @import("action.zig");
const slot_mod = @import("slot.zig");
const engine = @import("engine.zig");
const clock = @import("clock.zig");
const sse = @import("sse.zig");
const keypool = @import("keypool.zig");
const tools = @import("tools.zig");
const netguard = @import("netguard.zig");

const gpa: std.mem.Allocator = if (builtin.target.cpu.arch == .wasm32)
    std.heap.wasm_allocator
else
    std.heap.page_allocator;

var shared_state: ?*slot_mod.SharedState = null;

fn getShared() *slot_mod.SharedState {
    if (shared_state) |sh| return sh;
    const sh = gpa.create(slot_mod.SharedState) catch @panic("alloc");
    sh.* = slot_mod.SharedState.init(gpa);
    shared_state = sh;
    return sh;
}

fn respondErr(sh: *slot_mod.SharedState, body: []const u8) u32 {
    return action.encodeAction(sh, .{ .respond = .{
        .status = 500,
        .preset = .cors_json,
        .body = body,
    } });
}

export fn z_slot_acquire() u32 {
    return getShared().acquireSlot() catch std.math.maxInt(u32);
}

export fn z_slot_release(slot_id: u32) void {
    getShared().releaseSlot(slot_id);
}

export fn z_in_buf(min_cap: u32) u32 {
    if (min_cap == 0) return 0;
    const sh = getShared();
    sh.in_buf.resize(sh.gpa, min_cap) catch return 0;
    return @intCast(@intFromPtr(sh.in_buf.items.ptr));
}

export fn z_resp_status() u32 {
    return getShared().resp_status;
}

export fn z_resp_header_preset() u32 {
    return @backingInt(getShared().resp_preset);
}

export fn z_meta_ptr() u32 {
    const sh = getShared();
    if (sh.meta_view.len == 0) return 0;
    return @intCast(@intFromPtr(sh.meta_view.ptr));
}

export fn z_meta_len() u32 {
    return @intCast(getShared().meta_view.len);
}

export fn z_body_ptr() u32 {
    const sh = getShared();
    if (sh.body_view.len == 0) return 0;
    return @intCast(@intFromPtr(sh.body_view.ptr));
}

export fn z_body_len() u32 {
    return @intCast(getShared().body_view.len);
}

export fn z_start(slot_id: u32, meta_len: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return respondErr(sh, "");
    s.beginRequest(clock.now());
    if (meta_len > sh.in_buf.items.len) return respondErr(sh, "");
    const arena = s.arena.allocator();
    const meta_copy = arena.dupe(u8, sh.in_buf.items[0..meta_len]) catch return respondErr(sh, "");
    if (sh.in_buf.capacity > slot_mod.MAX_RETAINED_IN_CAP) {
        sh.in_buf.shrinkAndFree(sh.gpa, 0);
    }
    var r = util.BinReader.init(meta_copy);
    const inflight_byte = r.readU8() catch return respondErr(sh, "");
    const method = r.readStr() catch return respondErr(sh, "");
    const url = r.readStr() catch return respondErr(sh, "");
    const path = r.readStr() catch return respondErr(sh, "");
    const headers = r.readPairs(arena) catch return respondErr(sh, "");
    const env = r.readPairs(arena) catch return respondErr(sh, "");

    s.env = env;
    s.headers = headers;
    s.method = method;
    s.url = url;
    s.inflight_full = inflight_byte != 0;

    return action.encodeAction(sh, engine.preCheck(s, path));
}

export fn z_body(slot_id: u32, body_len: u32, status_flag: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return respondErr(sh, "");
    const too_large = status_flag == 1;
    const body: []const u8 = if (too_large or body_len == 0 or body_len > sh.in_buf.items.len)
        ""
    else
        sh.in_buf.items[0..body_len];
    return action.encodeAction(sh, engine.onBody(s, body, too_large));
}

export fn z_fetch_done(slot_id: u32, status: i32, retry_after_ms: u32, hdr_len: u32, body_len: u32, err_len: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return respondErr(sh, "");
    const total = @as(usize, hdr_len) + @as(usize, body_len) + @as(usize, err_len);
    if (total > sh.in_buf.items.len) return respondErr(sh, "");
    const buf = sh.in_buf.items;
    const hdr_bin = buf[0..hdr_len];
    const body = buf[hdr_len .. hdr_len + body_len];
    const err: ?[]const u8 = if (err_len != 0) buf[hdr_len + body_len .. total] else null;
    return action.encodeAction(sh, engine.onFetchDone(s, @intCast(@max(0, status)), retry_after_ms, hdr_bin, body, err));
}

export fn z_stream_open_done(slot_id: u32, status: i32, retry_after_ms: u32, hdr_len: u32, body_len: u32, err_len: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return respondErr(sh, "");
    const total = @as(usize, hdr_len) + @as(usize, body_len) + @as(usize, err_len);
    if (total > sh.in_buf.items.len) return respondErr(sh, "");
    const buf = sh.in_buf.items;
    const hdr_bin = buf[0..hdr_len];
    const body = buf[hdr_len .. hdr_len + body_len];
    const err: ?[]const u8 = if (err_len != 0) buf[hdr_len + body_len .. total] else null;
    return action.encodeAction(sh, engine.onStreamOpenDone(s, @intCast(@max(0, status)), retry_after_ms, hdr_bin, body, err));
}

export fn z_stream_chunk(slot_id: u32, len: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return action.encodeAction(sh, .{ .stream_done = "" });
    if (len > sh.in_buf.items.len) return action.encodeAction(sh, .{ .stream_done = "" });
    return action.encodeAction(sh, engine.onStreamChunk(s, sh.in_buf.items[0..len]));
}

export fn z_stream_eof(slot_id: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return action.encodeAction(sh, .{ .stream_done = "" });
    return action.encodeAction(sh, engine.onStreamEof(s));
}

export fn z_stream_fail(slot_id: u32, len: u32) u32 {
    const sh = getShared();
    const s = sh.getSlot(slot_id) orelse return action.encodeAction(sh, .{ .stream_done = "" });
    const msg: []const u8 = if (len > 0 and len <= sh.in_buf.items.len) sh.in_buf.items[0..len] else "";
    return action.encodeAction(sh, engine.onStreamFail(s, msg));
}

test "minimal" {
    try std.testing.expectEqual(@as(u8, 1), 1);
}

test "netguard IPv6 3fff::1 rejected" {
    try std.testing.expect(netguard.isPrivateHost("3fff::1"));
    try std.testing.expect(netguard.isPrivateHost("1000::1"));
    try std.testing.expect(netguard.isPrivateHost("2001:100::1"));
    try std.testing.expect(netguard.isPrivateHost("2001:db8::1"));
    try std.testing.expect(netguard.isPrivateHost("2002:c0a8::1"));
    try std.testing.expect(!netguard.isPrivateHost("2001:4860:4860::8888"));
    try std.testing.expect(netguard.isPrivateHost(".example.com"));
    try std.testing.expect(netguard.isPrivateHost("ex..ample.com"));
}

test "util.trim trims leading and trailing whitespace" {
    try std.testing.expectEqualStrings("abc", util.trim("  \t\r\n abc \t\n"));
    try std.testing.expectEqualStrings("hi", util.trim("\xc2\xa0hi\xc2\xa0"));
    try std.testing.expectEqualStrings("bom", util.trim("\xef\xbb\xbfbom\xef\xbb\xbf"));
    try std.testing.expectEqualStrings("", util.trim("   \xc2\xa0  "));
}

fn refJsonEscape(buf: *std.ArrayList(u8), alloc: std.mem.Allocator, s: []const u8) !void {
    for (s) |c| {
        switch (c) {
            '"' => try buf.appendSlice(alloc, "\\\""),
            '\\' => try buf.appendSlice(alloc, "\\\\"),
            '\n' => try buf.appendSlice(alloc, "\\n"),
            '\r' => try buf.appendSlice(alloc, "\\r"),
            '\t' => try buf.appendSlice(alloc, "\\t"),
            0x08 => try buf.appendSlice(alloc, "\\b"),
            0x0c => try buf.appendSlice(alloc, "\\f"),
            else => if (c < 0x20) {
                const hex = "0123456789abcdef";
                const esc = [_]u8{ '\\', 'u', '0', '0', hex[c >> 4], hex[c & 0xf] };
                try buf.appendSlice(alloc, &esc);
            } else {
                try buf.append(alloc, c);
            },
        }
    }
}

test "appendJsonEscaped SIMD boundaries" {
    const alloc = std.testing.allocator;
    const cases = [_][]const u8{
        "",
        "0123456789abcde",
        "0123456789abcdef",
        "0123456789abcdefg",
        "0123456789abcdef0123456789abcdef",
        "\"\\\n\r\t\x08\x0c\x01\x1f",
        "plain_16_bytes__\"quoted\"\\slash\n中文内容🎉0123456789abcdef\t\x02end",
        "aaaaaaaaaaaaaaaa\"bbbbbbbbbbbbbbb\\ccccccccccccccc\nddddddddddddddd\x01eeeeeeeeeeeeeeee",
    };
    for (cases) |tc| {
        var got: std.ArrayList(u8) = .empty;
        defer got.deinit(alloc);
        var want: std.ArrayList(u8) = .empty;
        defer want.deinit(alloc);
        try util.appendJsonEscaped(&got, alloc, tc);
        try refJsonEscape(&want, alloc, tc);
        try std.testing.expectEqualStrings(want.items, got.items);
    }
}

test "429 rotates to next key" {
    var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});
    defer std.debug.assert(safe.deinit() == 0);
    const alloc = safe.allocator();

    var sh = slot_mod.SharedState.init(alloc);
    defer sh.deinit();
    const id = try sh.acquireSlot();
    defer sh.releaseSlot(id);
    const s = sh.getSlot(id).?;
    s.route = .mcp;
    s.mcp_tool = "exa_web_search";
    s.id = .{ .integer = 1 };
    s.modern = false;
    s.env = &.{
        .{ .k = "MY_OWN_KEY", .v = "MY_OWN_KEY" },
        .{ .k = "EXA_API_KEY_1", .v = "k1" },
        .{ .k = "EXA_API_KEY_2", .v = "k2" },
    };

    var body = util.Json.init(s.arena.allocator());
    try body.beginObject();
    try body.key("query");
    try body.string("hello");
    try body.endObject();

    const plan = keypool.Pool.buildPlan(
        s.arena.allocator(),
        s.env,
        &sh.pool,
        .{
            .prefix = .exa,
            .url = "https://api.exa.ai/search",
            .extra_headers = &.{},
            .body = body.out(),
            .timeout_ms = 30_000,
            .max_attempts = 3,
            .pre_exec_only = false,
            .keyless = false,
            .retry_same_key_429 = false,
        },
        s.now(),
    ) catch return error.PlanFailed;
    s.plan = plan;
    s.pending = 0;

    const act1 = engine.onFetchDone(s, 429, 0, "", "{}", null);
    try std.testing.expect(act1 == .fetch);
    try std.testing.expectEqual(@as(usize, 1), act1.fetch.attempt);
}

test "401 rotates to next key" {
    var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});
    defer std.debug.assert(safe.deinit() == 0);
    const alloc = safe.allocator();

    var sh = slot_mod.SharedState.init(alloc);
    defer sh.deinit();
    const id = try sh.acquireSlot();
    defer sh.releaseSlot(id);
    const s = sh.getSlot(id).?;
    s.route = .mcp;
    s.mcp_tool = "exa_web_search";
    s.id = .{ .integer = 1 };
    s.modern = false;
    s.env = &.{
        .{ .k = "MY_OWN_KEY", .v = "MY_OWN_KEY" },
        .{ .k = "EXA_API_KEY_1", .v = "k1" },
        .{ .k = "EXA_API_KEY_2", .v = "k2" },
    };

    var body = util.Json.init(s.arena.allocator());
    try body.beginObject();
    try body.key("query");
    try body.string("hello");
    try body.endObject();

    const plan = keypool.Pool.buildPlan(
        s.arena.allocator(),
        s.env,
        &sh.pool,
        .{
            .prefix = .exa,
            .url = "https://api.exa.ai/search",
            .extra_headers = &.{},
            .body = body.out(),
            .timeout_ms = 30_000,
            .max_attempts = 3,
            .pre_exec_only = false,
            .keyless = false,
            .retry_same_key_429 = false,
        },
        s.now(),
    ) catch return error.PlanFailed;
    s.plan = plan;
    s.pending = 0;

    const act1 = engine.onFetchDone(s, 401, 0, "", "{\"msg\":\"invalid api key\"}", null);
    try std.testing.expect(act1 == .fetch);
    try std.testing.expectEqual(@as(usize, 1), act1.fetch.attempt);
}

test "single-flight probe guard and early release" {
    var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});
    defer std.debug.assert(safe.deinit() == 0);
    const alloc = safe.allocator();

    var sh = slot_mod.SharedState.init(alloc);
    defer sh.deinit();

    const env_pairs = [_]util.HeaderPair{
        .{ .k = "MY_OWN_KEY", .v = "secret" },
        .{ .k = "EXA_API_KEY_1", .v = "k1" },
    };
    const req_headers = [_]util.HeaderPair{
        .{ .k = "authorization", .v = "Bearer secret" },
        .{ .k = "content-type", .v = "application/json" },
    };

    // Cool down the only key with 429.
    const id0 = try sh.acquireSlot();
    const s0 = sh.getSlot(id0).?;
    s0.beginRequest(100);
    s0.env = &env_pairs;
    s0.headers = &req_headers;
    s0.method = "POST";
    _ = engine.preCheck(s0, "/mcp");
    const call0 = engine.onBody(s0, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"tools/call\",\"params\":{\"name\":\"exa_web_search\",\"arguments\":{\"query\":\"a\"}}}", false);
    try std.testing.expect(call0 == .fetch);
    const rl = engine.onFetchDone(s0, 429, 10_000, "", "{\"msg\":\"rl\"}", null);
    try std.testing.expect(rl == .respond);
    sh.releaseSlot(id0);

    // Slot 1 acquires the single-flight probe.
    const id1 = try sh.acquireSlot();
    const s1 = sh.getSlot(id1).?;
    s1.beginRequest(200);
    s1.env = &env_pairs;
    s1.headers = &req_headers;
    s1.method = "POST";
    _ = engine.preCheck(s1, "/mcp");
    const call1 = engine.onBody(s1, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/call\",\"params\":{\"name\":\"exa_web_search\",\"arguments\":{\"query\":\"b\"}}}", false);
    try std.testing.expect(call1 == .fetch);
    try std.testing.expect(s1.probe_prefix == .exa);

    // Slot 2 fails fast with cached error while slot 1 is probing.
    const id2 = try sh.acquireSlot();
    const s2 = sh.getSlot(id2).?;
    s2.beginRequest(201);
    s2.env = &env_pairs;
    s2.headers = &req_headers;
    s2.method = "POST";
    _ = engine.preCheck(s2, "/mcp");
    const call2 = engine.onBody(s2, "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/call\",\"params\":{\"name\":\"exa_web_search\",\"arguments\":{\"query\":\"c\"}}}", false);
    try std.testing.expect(call2 == .respond);
    try std.testing.expect(std.mem.indexOf(u8, call2.respond.body, "429") != null);
    sh.releaseSlot(id2);

    // Early release of slot 1 unlocks probing for slot 3.
    sh.releaseSlot(id1);
    try std.testing.expect(!sh.pool.probing[@backingInt(keypool.Prefix.exa)]);

    const id3 = try sh.acquireSlot();
    const s3 = sh.getSlot(id3).?;
    s3.beginRequest(202);
    s3.env = &env_pairs;
    s3.headers = &req_headers;
    s3.method = "POST";
    _ = engine.preCheck(s3, "/mcp");
    const call3 = engine.onBody(s3, "{\"jsonrpc\":\"2.0\",\"id\":4,\"method\":\"tools/call\",\"params\":{\"name\":\"exa_web_search\",\"arguments\":{\"query\":\"d\"}}}", false);
    try std.testing.expect(call3 == .fetch);
    const ok3 = engine.onFetchDone(s3, 200, 0, "", "{\"results\":[]}", null);
    try std.testing.expect(ok3 == .respond);
    try std.testing.expect(!sh.pool.probing[@backingInt(keypool.Prefix.exa)]);
    sh.releaseSlot(id3);
}

test "SSE line limit rejects oversized newline-terminated and tail lines" {
    var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});
    defer std.debug.assert(safe.deinit() == 0);
    var arena = std.heap.ArenaAllocator.init(safe.allocator());
    defer arena.deinit();
    const a = arena.allocator();

    const big = try a.alloc(u8, 1024 * 1024 + 64);
    @memset(big, 'x');
    @memcpy(big[0..6], "data: ");
    big[big.len - 1] = '\n';

    var st1 = sse.StreamState.init(a, .{ .integer = 1 }, null, false, "exa_web_answer", false, 0);
    const f1 = st1.feed(big);
    try std.testing.expect(f1 == .final);
    try std.testing.expect(std.mem.indexOf(u8, f1.final, "1 MiB") != null);

    var st2 = sse.StreamState.init(a, .{ .integer = 2 }, null, false, "exa_web_answer", false, 0);
    const tail = big[0 .. big.len - 1];
    try st2.buf.appendSlice(a, tail);
    const fin = st2.finalize();
    try std.testing.expect(std.mem.indexOf(u8, fin, "1 MiB") != null);
}

test "decisions, exclude_domains, formatTopLevelError, extractSingleFetchPage" {
    var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});
    defer std.debug.assert(safe.deinit() == 0);
    var sh = slot_mod.SharedState.init(safe.allocator());
    defer sh.deinit();
    const id = try sh.acquireSlot();
    defer sh.releaseSlot(id);
    const s = sh.getSlot(id).?;
    const a = s.arena.allocator();

    // Unknown top-level field in decisions.
    const d_unknown = try util.parseJ(a, "{\"questions\":{\"q\":{\"type\":\"noul\",\"instructions\":\"ok?\"}},\"extra\":1}");
    var j1 = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_unknown, &j1));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "未知字段") != null);

    // Flat single-question object: fields belong under decisions.questions.
    const d_flat = try util.parseJ(a, "{\"type\":\"noul\",\"instructions\":\"ok?\"}");
    var dfw = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_flat, &dfw));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "decisions.questions") != null);

    // Question-level checks: name pattern, unknown field, criteria value types, length limits.
    const d_badname = try util.parseJ(a, "{\"questions\":{\"bad name\":{\"type\":\"noul\",\"instructions\":\"ok?\"}}}");
    var jbn = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_badname, &jbn));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "问题名") != null);

    const d_qextra = try util.parseJ(a, "{\"questions\":{\"q\":{\"type\":\"noul\",\"instructions\":\"ok?\",\"extra\":1}}}");
    var jqe = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_qextra, &jqe));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "未知字段") != null);

    const d_noulcrit = try util.parseJ(a, "{\"questions\":{\"q\":{\"type\":\"noul\",\"instructions\":\"ok?\",\"criteria\":[\"a\"]}}}");
    var jnc = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_noulcrit, &jnc));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "noul criteria") != null);

    const d_choiceval = try util.parseJ(a, "{\"questions\":{\"q\":{\"type\":\"choice\",\"instructions\":\"ok?\",\"criteria\":{\"a\":1,\"b\":\"x\"}}}}");
    var jcv = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_choiceval, &jcv));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "必须是字符串") != null);

    const d_scoreval = try util.parseJ(a, "{\"questions\":{\"q\":{\"type\":\"score\",\"instructions\":\"ok?\",\"criteria\":[1,2]}}}");
    var jsv = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_scoreval, &jsv));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "必须是字符串") != null);

    const instr_long = try a.alloc(u8, 5001);
    @memset(instr_long, 'a');
    const qlong_json = try a.print("{{\"questions\":{{\"q\":{{\"type\":\"noul\",\"instructions\":\"{s}\"}}}}}}", .{instr_long});
    const d_qlong = try util.parseJ(a, qlong_json);
    var jql = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_qlong, &jql));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "5,000") != null);

    // Valid decisions pass through.
    const d_ok = try util.parseJ(a, "{\"questions\":{\"q\":{\"type\":\"noul\",\"instructions\":\"ok?\"}}}");
    var jok = util.Json.init(a);
    try tools.parseExaDecisions(s, d_ok, &jok);
    try std.testing.expect(std.mem.indexOf(u8, jok.out(), "questions") != null);

    // exa_web_search objective > 4096 rejected before upstream.
    const obj_long = try a.alloc(u8, 4097);
    @memset(obj_long, 'b');
    const obj_json = try a.print("{{\"query\":\"q\",\"objective\":\"{s}\"}}", .{obj_long});
    const obj_args = try util.parseJ(a, obj_json);
    var jobj = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.buildExaSearchBody(s, obj_args, &jobj));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "4,096") != null);

    // exa_web_search includeDomains > 1200 rejected before upstream.
    var dom_buf: std.ArrayList(u8) = .empty;
    try dom_buf.appendSlice(a, "{\"query\":\"q\",\"includeDomains\":[");
    for (0..1201) |i| {
        if (i != 0) try dom_buf.append(a, ',');
        const dom = try a.print("\"d{d}.example\"", .{i});
        try dom_buf.appendSlice(a, dom);
    }
    try dom_buf.appendSlice(a, "]}");
    const dom_args = try util.parseJ(a, dom_buf.items);
    var jdom = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.buildExaSearchBody(s, dom_args, &jdom));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "1,200") != null);

    // decisionPrompt > 5000 runes rejected.
    const long_buf = try a.alloc(u8, 5001);
    @memset(long_buf, 'a');
    const dp_json = try a.print("{{\"questions\":{{\"q\":{{\"type\":\"noul\",\"instructions\":\"ok?\"}}}},\"decisionPrompt\":\"{s}\"}}", .{long_buf});
    const d_long = try util.parseJ(a, dp_json);
    var j2 = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.parseExaDecisions(s, d_long, &j2));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "5,000") != null);

    // exclude_domains > 2048 bytes rejected.
    const huge = try a.alloc(u8, 2049);
    @memset(huge, 'd');
    const ex_json = try a.print("{{\"query\":\"q\",\"exclude_domains\":[\"{s}.com\"]}}", .{huge});
    const ex_args = try util.parseJ(a, ex_json);
    var j3 = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.buildKeenableSearchBody(s, ex_args, &j3));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "2,048") != null);

    // exclude_domains > 1000 distinct rejected.
    var list_buf: std.ArrayList(u8) = .empty;
    try list_buf.appendSlice(a, "{\"query\":\"q\",\"exclude_domains\":[");
    for (0..1001) |i| {
        if (i != 0) try list_buf.append(a, ',');
        const dom = try a.print("\"d{d}.example\"", .{i});
        try list_buf.appendSlice(a, dom);
    }
    try list_buf.appendSlice(a, "]}");
    const ex_many = try util.parseJ(a, list_buf.items);
    var j4 = util.Json.init(a);
    try std.testing.expectError(error.Fail, tools.buildKeenableSearchBody(s, ex_many, &j4));
    try std.testing.expect(std.mem.indexOf(u8, s.failure.?.message, "1,000") != null);

    // formatTopLevelError formats objects cleanly.
    const e1 = try util.parseJ(a, "{\"code\":\"fetch_failed\",\"message\":\"boom\"}");
    try std.testing.expectEqualStrings("fetch_failed: boom", tools.formatTopLevelError(a, e1));
    const e2 = try util.parseJ(a, "{\"status\":502}");
    try std.testing.expectEqualStrings("{\"status\":502}", tools.formatTopLevelError(a, e2));

    // extractSingleFetchPage avoids double parse.
    const fp = try util.parseJ(a, "{\"results\":[{\"url\":\"https://example.com/a\",\"title\":\"Hi\",\"content\":\"Body\"}]}");
    const page = try tools.extractSingleFetchPage(s, fp, "https://example.com/a");
    try std.testing.expectEqualStrings("Hi", page.title);
    try std.testing.expectEqualStrings("Body", page.markdown);
}

test "SafeAllocator lifecycle zero leaks" {
    var safe: std.heap.SafeAllocator = .init(std.heap.page_allocator, .{});
    defer std.debug.assert(safe.deinit() == 0);
    const alloc = safe.allocator();

    var sh = slot_mod.SharedState.init(alloc);
    defer sh.deinit();
    const id = try sh.acquireSlot();
    defer sh.releaseSlot(id);
    const s = sh.getSlot(id).?;

    const env_pairs = [_]util.HeaderPair{
        .{ .k = "MY_OWN_KEY", .v = "secret" },
        .{ .k = "EXA_API_KEY_1", .v = "k1" },
        .{ .k = "EXA_API_KEY_2", .v = "k2" },
    };
    const req_headers = [_]util.HeaderPair{
        .{ .k = "authorization", .v = "Bearer secret" },
        .{ .k = "content-type", .v = "application/json" },
    };

    // 1. initialize
    s.beginRequest(100);
    s.env = &env_pairs;
    s.headers = &req_headers;
    s.method = "POST";
    s.url = "https://mcp.test/mcp";
    try std.testing.expect(engine.preCheck(s, "/mcp") == .read_body);
    const init_act = engine.onBody(s, "{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"initialize\",\"params\":{\"protocolVersion\":\"2025-11-25\"}}", false);
    try std.testing.expect(init_act == .respond and init_act.respond.status == 200);
    try std.testing.expect(action.encodeAction(&sh, init_act) == @backingInt(action.ActionTag.respond));

    // 2. tools/list miss -> hit -> 304
    s.beginRequest(101);
    s.env = &env_pairs;
    s.headers = &req_headers;
    s.method = "POST";
    s.url = "https://mcp.test/mcp";
    _ = engine.preCheck(s, "/mcp");
    const list1 = engine.onBody(s, "{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":\"tools/list\"}", false);
    try std.testing.expect(list1 == .respond and list1.respond.status == 200);
    try std.testing.expect(action.encodeAction(&sh, list1) == @backingInt(action.ActionTag.respond));

    const cached_etag = sh.static_cache[@backingInt(slot_mod.StaticKind.tools_legacy)].?.etag;
    const inm_headers = [_]util.HeaderPair{
        .{ .k = "authorization", .v = "Bearer secret" },
        .{ .k = "content-type", .v = "application/json" },
        .{ .k = "if-none-match", .v = &cached_etag },
    };
    s.beginRequest(102);
    s.env = &env_pairs;
    s.headers = &inm_headers;
    s.method = "POST";
    s.url = "https://mcp.test/mcp";
    _ = engine.preCheck(s, "/mcp");
    const list304 = engine.onBody(s, "{\"jsonrpc\":\"2.0\",\"id\":3,\"method\":\"tools/list\"}", false);
    try std.testing.expect(list304 == .respond and list304.respond.status == 304);
    try std.testing.expectEqual(@as(usize, 0), list304.respond.body.len);

    // 3. tools/call 200 OK direct write
    s.beginRequest(103);
    s.env = &env_pairs;
    s.headers = &req_headers;
    s.method = "POST";
    s.url = "https://mcp.test/mcp";
    _ = engine.preCheck(s, "/mcp");
    const call_act = engine.onBody(s, "{\"jsonrpc\":\"2.0\",\"id\":4,\"method\":\"tools/call\",\"params\":{\"name\":\"exa_web_search\",\"arguments\":{\"query\":\"zig\"}}}", false);
    try std.testing.expect(call_act == .fetch);
    const ok_act = engine.onFetchDone(s, 200, 0, "", "{\"results\":[{\"title\":\"Zig \\\"0.17\\\"\\n中文\",\"url\":\"https://ziglang.org\"}]}", null);
    try std.testing.expect(ok_act == .respond and ok_act.respond.status == 200);
    try std.testing.expect(std.mem.indexOf(u8, ok_act.respond.body, "ziglang.org") != null);

    // 4. 429 rotate -> 200 recover
    s.beginRequest(104);
    s.env = &env_pairs;
    s.headers = &req_headers;
    s.method = "POST";
    s.url = "https://mcp.test/mcp";
    _ = engine.preCheck(s, "/mcp");
    _ = engine.onBody(s, "{\"jsonrpc\":\"2.0\",\"id\":5,\"method\":\"tools/call\",\"params\":{\"name\":\"exa_web_search\",\"arguments\":{\"query\":\"zig\"}}}", false);
    const rot = engine.onFetchDone(s, 429, 0, "", "{}", null);
    try std.testing.expect(rot == .fetch);
    const rec = engine.onFetchDone(s, 200, 0, "", "{\"results\":[]}", null);
    try std.testing.expect(rec == .respond and rec.respond.status == 200);

    // 5. 401 unauthorized (custom header with www-authenticate)
    const no_auth = [_]util.HeaderPair{.{ .k = "content-type", .v = "application/json" }};
    s.beginRequest(105);
    s.env = &env_pairs;
    s.headers = &no_auth;
    s.method = "POST";
    s.url = "https://mcp.test/mcp";
    const unauth = engine.preCheck(s, "/mcp");
    try std.testing.expect(unauth == .respond and unauth.respond.status == 401);
    try std.testing.expect(unauth.respond.preset == .custom);
}
