const std = @import("std");
const util = @import("util.zig");
const security = @import("security.zig");
const slot_mod = @import("slot.zig");

pub const HeaderPair = util.HeaderPair;
pub const HeaderPreset = slot_mod.HeaderPreset;

pub const ActionTag = enum(u32) {
    respond = 0,
    read_body = 1,
    fetch = 2,
    stream = 3,
    stream_pump = 4,
    stream_emit = 5,
    stream_done = 6,
};

pub const Respond = struct {
    status: u16,
    preset: HeaderPreset = .custom,
    headers: []const HeaderPair = &.{},
    prebuilt_headers_bin: ?[]const u8 = null,
    body: []const u8,
};

pub const Fetch = struct {
    url: []const u8,
    method: []const u8,
    headers: []const HeaderPair,
    body: ?[]const u8,
    timeout_ms: u32,
    retry_same_key_429: bool,
    attempt: usize,
};

pub const Stream = struct {
    headers: []const HeaderPair = &.{},
    upstream: Fetch,
};

pub const Action = union(enum) {
    respond: Respond,
    fetch: Fetch,
    stream: Stream,
    read_body,
    stream_pump,
    stream_emit: []const u8,
    stream_done: []const u8,
};

fn encodeFetchSpec(shared: *slot_mod.SharedState, f: Fetch) !void {
    shared.meta_out.clearRetainingCapacity();
    var w = util.BinWriter.init(&shared.meta_out, shared.gpa);
    try w.writeStr(f.url);
    try w.writeStr(f.method);
    try w.writeU32(f.timeout_ms);
    try w.writeU8(if (f.retry_same_key_429) 1 else 0);
    try w.writeU32(@intCast(f.attempt));
    try w.writeHeaders(f.headers);
    shared.meta_view = shared.meta_out.items;
    shared.body_view = f.body orelse "";
}

pub fn encodeAction(shared: *slot_mod.SharedState, a: Action) u32 {
    shared.meta_view = "";
    shared.body_view = "";
    shared.resp_preset = .custom;
    switch (a) {
        .respond => |r| {
            shared.resp_status = r.status;
            shared.resp_preset = r.preset;
            shared.body_view = r.body;
            if (r.preset == .custom) {
                if (r.prebuilt_headers_bin) |bin| {
                    shared.meta_view = bin;
                } else {
                    shared.meta_out.clearRetainingCapacity();
                    var w = util.BinWriter.init(&shared.meta_out, shared.gpa);
                    w.writeHeaders(r.headers) catch {
                        shared.resp_status = 500;
                        shared.resp_preset = .cors_json;
                        shared.body_view = "{\"error\":\"encode headers failed\"}";
                        return @backingInt(ActionTag.respond);
                    };
                    shared.meta_view = shared.meta_out.items;
                }
            }
            return @backingInt(ActionTag.respond);
        },
        .fetch => |f| {
            encodeFetchSpec(shared, f) catch {
                shared.resp_status = 500;
                shared.resp_preset = .cors_json;
                shared.body_view = "{\"error\":\"encode fetch failed\"}";
                return @backingInt(ActionTag.respond);
            };
            return @backingInt(ActionTag.fetch);
        },
        .stream => |s| {
            shared.resp_status = 200;
            shared.resp_preset = .sse_stream;
            encodeFetchSpec(shared, s.upstream) catch {
                shared.resp_status = 500;
                shared.resp_preset = .cors_json;
                shared.body_view = "{\"error\":\"encode stream failed\"}";
                return @backingInt(ActionTag.respond);
            };
            return @backingInt(ActionTag.stream);
        },
        .read_body => return @backingInt(ActionTag.read_body),
        .stream_pump => return @backingInt(ActionTag.stream_pump),
        .stream_emit => |text| {
            shared.body_view = text;
            return @backingInt(ActionTag.stream_emit);
        },
        .stream_done => |text| {
            shared.body_view = text;
            return @backingInt(ActionTag.stream_done);
        },
    }
}

fn isDefaultJsonOnly(extra: []const HeaderPair) bool {
    if (extra.len == 0) return true;
    return extra.len == 1 and
        util.equalsIgnoreCase(extra[0].k, "content-type") and
        util.equalsIgnoreCase(extra[0].v, "application/json");
}

pub fn jsonRespond(arena: std.mem.Allocator, status: u16, extra: []const HeaderPair, body: []const u8) !Respond {
    if (isDefaultJsonOnly(extra)) {
        return .{ .status = status, .preset = .cors_json, .headers = &.{}, .body = body };
    }
    const headers = try security.jsonHeaders(arena, extra);
    return .{ .status = status, .preset = .custom, .headers = headers, .body = body };
}

pub fn emptyRespond(status: u16) Respond {
    return .{ .status = status, .preset = .cors_empty, .headers = &.{}, .body = "" };
}

// 405 响应须带 allow: POST, OPTIONS（TS CORS_ALLOW_POST_HEADERS）。
pub fn allowRespond(status: u16) Respond {
    return .{ .status = status, .preset = .cors_allow_post, .headers = &.{}, .body = "" };
}
