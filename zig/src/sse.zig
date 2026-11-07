const std = @import("std");
const util = @import("util.zig");
const clock = @import("clock.zig");

const SERVER_NAME = "worker-mcp-rs";
const SERVER_VERSION = "1.0.0";
const META_SERVER_INFO_KEY = "io.modelcontextprotocol/serverInfo";

pub const Feed = union(enum) {
    none,
    emit: []const u8,
    final: []const u8,
};

const V = util.J;

pub const StreamState = struct {
    arena: std.mem.Allocator,
    id: V,
    progress_token: ?V,
    has_progress: bool,
    modern: bool,
    tool_name: []const u8,
    output_schema: bool,
    start_ms: i64,
    answer: std.ArrayList(u8),
    citations: ?V,
    cost: ?V,
    last_citations_meta: ?[]const u8,
    last_cost_meta: ?[]const u8,
    seq: u64,
    buf: std.ArrayList(u8),
    consumed: usize,
    data: std.ArrayList(u8),
    data_bytes: usize,
    done: bool,
    finalized: bool,
    failed: bool,
    fail_message: []const u8,

    pub fn init(
        arena: std.mem.Allocator,
        id: V,
        progress_token: ?V,
        modern: bool,
        tool_name: []const u8,
        output_schema: bool,
        start_ms: i64,
    ) StreamState {
        return .{
            .arena = arena,
            .id = id,
            .progress_token = progress_token,
            .has_progress = progress_token != null,
            .modern = modern,
            .tool_name = tool_name,
            .output_schema = output_schema,
            .start_ms = start_ms,
            .answer = .empty,
            .citations = null,
            .cost = null,
            .last_citations_meta = null,
            .last_cost_meta = null,
            .seq = 0,
            .buf = .empty,
            .consumed = 0,
            .data = .empty,
            .data_bytes = 0,
            .done = false,
            .finalized = false,
            .failed = false,
            .fail_message = "",
        };
    }

    pub fn feed(self: *StreamState, bytes: []const u8) Feed {
        if (self.finalized) return .{ .none = {} };
        var out: std.ArrayList(u8) = .empty;
        self.feedBytes(bytes, &out) catch |err| {
            self.fail_message = errorMessage(err);
            self.done = true;
            self.failed = true;
            out.appendSlice(self.arena, self.buildFinal(self.fail_message) catch self.wrapEvent("{\"error\":\"internal error\",\"tool\":")) catch unreachable;
            return .{ .final = out.items };
        };
        if (self.done) return .{ .final = out.items };
        if (out.items.len == 0) return .{ .none = {} };
        return .{ .emit = out.items };
    }

    /// Produces the closing error event without waiting for more input.
    pub fn failFinal(self: *StreamState, msg: []const u8) []const u8 {
        if (self.finalized) return "";
        self.fail_message = msg;
        self.failed = true;
        self.done = true;
        var out: std.ArrayList(u8) = .empty;
        out.appendSlice(self.arena, self.buildFinal(msg) catch self.wrapEvent("{\"error\":\"internal error\",\"tool\":")) catch {};
        self.finalized = true;
        return out.items;
    }

    pub fn finalize(self: *StreamState) []const u8 {
        if (self.finalized) return "";
        var out: std.ArrayList(u8) = .empty;
        if (self.buf.items.len > self.consumed) {
            var line = self.buf.items[self.consumed..];
            self.consumed = self.buf.items.len;
            if (line.len > 0 and line[line.len - 1] == '\r') line = line[0 .. line.len - 1];
            if (line.len > 1024 * 1024) {
                self.fail_message = errorMessage(error.LineLimit);
                self.failed = true;
                self.done = true;
                out.appendSlice(self.arena, self.buildFinal(self.fail_message) catch self.wrapEvent("{\"error\":\"internal error\",\"tool\":")) catch {};
                self.finalized = true;
                return out.items;
            }
            if (line.len > 0 and line[0] != ':' and util.startsWith(line, "data:")) {
                var payload = line[5..];
                if (payload.len > 0 and payload[0] == ' ') payload = payload[1..];
                self.data.appendSlice(self.arena, payload) catch {};
                self.data.append(self.arena, '\n') catch {};
                self.data_bytes += payload.len + 1;
            }
        }
        self.flushEvent(&out) catch {};
        if (!self.done and !self.failed) {
            out.appendSlice(self.arena, self.buildFinal(null) catch "") catch {};
            self.done = true;
        }
        self.finalized = true;
        if (out.items.len == 0) return "";
        return out.items;
    }

    fn feedBytes(self: *StreamState, bytes: []const u8, out: *std.ArrayList(u8)) !void {
        try self.buf.appendSlice(self.arena, bytes);
        if (std.mem.indexOfScalar(u8, self.buf.items[self.consumed..], '\n') == null and
            self.buf.items.len - self.consumed > 1024 * 1024)
        {
            return error.LineLimit;
        }
        while (true) {
            const rel = std.mem.indexOfScalar(u8, self.buf.items[self.consumed..], '\n') orelse break;
            const nl = self.consumed + rel;
            var end = nl;
            if (end > self.consumed and self.buf.items[end - 1] == '\r') end -= 1;
            const line = self.buf.items[self.consumed..end];
            if (line.len > 1024 * 1024) return error.LineLimit;
            if (line.len == 0) {
                try self.flushEvent(out);
            } else if (line[0] != ':' and util.startsWith(line, "data:")) {
                var payload = line[5..];
                if (payload.len > 0 and payload[0] == ' ') payload = payload[1..];
                self.data.appendSlice(self.arena, payload) catch {};
                self.data.append(self.arena, '\n') catch {};
                self.data_bytes += payload.len + 1;
                if (self.data_bytes > 4 * 1024 * 1024) return error.EventLimit;
            }
            self.consumed = nl + 1;
        }
        if (self.consumed > 0) {
            const rest = self.buf.items.len - self.consumed;
            if (rest > 0) std.mem.copyForwards(u8, self.buf.items[0..rest], self.buf.items[self.consumed..]);
            self.buf.items.len = rest;
            self.consumed = 0;
        }
    }

    fn flushEvent(self: *StreamState, out: *std.ArrayList(u8)) !void {
        if (self.data.items.len == 0) return;
        const joined = self.data.items;
        self.data.items.len = 0;
        self.data_bytes = 0;
        const trimmed = util.trim(joined);
        if (trimmed.len == 0) return;

        if (std.mem.eql(u8, trimmed, "[DONE]")) {
            self.done = true;
            try out.appendSlice(self.arena, try self.buildFinal(null));
            return;
        }

        var scratch = std.heap.ArenaAllocator.init(self.arena);
        defer scratch.deinit();
        const parsed = std.json.parseFromSliceLeaky(V, scratch.allocator(), trimmed, .{
            .allocate = .alloc_always,
        }) catch |err| {
            self.fail_message = try self.arena.print(
                "SSE 帧解析失败: {s}",
                .{@errorName(err)},
            );
            self.failed = true;
            self.done = true;
            try out.appendSlice(self.arena, self.buildFinal(self.fail_message) catch self.wrapEvent("{\"error\":\"internal error\",\"tool\":"));
            return;
        };

        if (parsed != .object) {
            self.failMessage("SSE 帧必须是 JSON 对象");
            try out.appendSlice(self.arena, self.buildFinal(self.fail_message) catch self.wrapEvent("{\"error\":\"internal error\",\"tool\":"));
            return;
        }
        const obj = parsed.object;

        if (obj.get("tag")) |tag| {
            if (tag == .string and std.mem.eql(u8, tag.string, "ERROR")) {
                const msg = try exaErrorMessage(self.arena, parsed);
                self.failMessage(msg);
                try out.appendSlice(self.arena, self.buildFinal(self.fail_message) catch self.wrapEvent("{\"error\":\"internal error\",\"tool\":"));
                return;
            }
        }

        var delta: std.ArrayList(u8) = .empty;
        if (obj.get("choices")) |choices_v| {
            if (choices_v == .array) {
                for (choices_v.array.items) |c| {
                    if (c != .object) continue;
                    if (c.object.get("delta")) |d| {
                        if (d == .object) {
                            if (d.object.get("content")) |content| {
                                if (content == .string) try delta.appendSlice(self.arena, content.string);
                            }
                        }
                    }
                }
            }
        }
        const delta_str = delta.items;
        if (delta_str.len > 0) {
            self.answer.appendSlice(self.arena, delta_str) catch {};
            if (self.has_progress) {
                self.seq += 1;
                var pj = util.Json.init(self.arena);
                pj.beginObject() catch {};
                try pj.key("jsonrpc");
                try pj.string("2.0");
                try pj.key("method");
                try pj.string("notifications/progress");
                try pj.key("params");
                try pj.beginObject();
                try pj.key("progressToken");
                try pj.value(self.progress_token orelse .null);
                try pj.key("progress");
                try pj.integer(@intCast(self.seq));
                try pj.key("message");
                try pj.string(delta_str);
                try pj.endObject();
                try pj.endObject();
                try out.appendSlice(self.arena, "event: message\ndata: ");
                try out.appendSlice(self.arena, pj.out());
                try out.appendSlice(self.arena, "\n\n");
            }
        }

        if (obj.get("citations")) |c| {
            if (c == .array and c.array.items.len > 0) {
                self.last_citations_meta = try self.arena.dupe(u8, trimmed);
            }
        }
        if (obj.get("costDollars")) |c| {
            if (c != .null) self.last_cost_meta = try self.arena.dupe(u8, trimmed);
        }
    }

    fn failMessage(self: *StreamState, msg: []const u8) void {
        if (self.fail_message.len == 0) self.fail_message = msg;
        self.failed = true;
        self.done = true;
    }

    fn loadMeta(self: *StreamState) void {
        if (self.last_citations_meta) |meta| {
            if (parseTextValue(self.arena, meta)) |parsed| {
                if (parsed == .object) {
                    if (parsed.object.get("citations")) |c| {
                        if (c == .array and c.array.items.len > 0) self.citations = c;
                    }
                }
            }
        }
        if (self.last_cost_meta) |meta| {
            if (parseTextValue(self.arena, meta)) |parsed| {
                if (parsed == .object) {
                    if (parsed.object.get("costDollars")) |c| {
                        if (c != .null) self.cost = c;
                    }
                }
            }
        }
    }

    fn buildFinal(self: *StreamState, err: ?[]const u8) ![]const u8 {
        self.loadMeta();
        var text: std.ArrayList(u8) = .empty;
        buildText(self, &text, err) catch {
            return self.wrapEvent("{\"error\":\"internal error\",\"tool\":");
        };

        var j = util.Json.init(self.arena);
        j.beginObject() catch {};
        try j.key("jsonrpc");
        try j.string("2.0");
        try j.key("id");
        try j.value(self.id);
        try j.key("result");
        j.beginObject() catch {};
        try j.key("content");
        j.beginArray() catch {};
        j.beginObject() catch {};
        try j.key("type");
        try j.string("text");
        try j.key("text");
        try j.string(text.items);
        j.endObject() catch {};
        j.endArray() catch {};
        if (err != null) {
            try j.key("isError");
            try j.boolean(true);
        }
        if (self.modern) {
            try j.key("resultType");
            try j.string("complete");
            try j.key("_meta");
            j.beginObject() catch {};
            try j.key(META_SERVER_INFO_KEY);
            j.beginObject() catch {};
            try j.key("name");
            try j.string(SERVER_NAME);
            try j.key("version");
            try j.string(SERVER_VERSION);
            j.endObject() catch {};
            j.endObject() catch {};
        }
        j.endObject() catch {};
        j.endObject() catch {};
        return self.wrapEvent(j.out());
    }

    fn wrapEvent(self: *StreamState, payload: []const u8) []const u8 {
        var out: std.ArrayList(u8) = .empty;
        out.appendSlice(self.arena, "event: message\ndata: ") catch {};
        out.appendSlice(self.arena, payload) catch {};
        out.appendSlice(self.arena, "\n\n") catch {};
        return out.items;
    }
};

fn parseTextValue(arena: std.mem.Allocator, text: []const u8) ?util.J {
    return std.json.parseFromSliceLeaky(util.J, arena, text, .{ .allocate = .alloc_always }) catch null;
}

fn buildText(state: *StreamState, out: *std.ArrayList(u8), err: ?[]const u8) !void {
    var j = util.Json.init(state.arena);
    if (err) |msg| {
        try j.beginObject();
        try j.key("error");
        try j.string(msg);
        try j.key("tool");
        try j.string(state.tool_name);
        try j.key("elapsed_ms");
        try j.integer(@intCast(clock.now() - state.start_ms));
        try j.endObject();
    } else {
        const answer_value: util.J = if (state.output_schema)
            parseTextValue(state.arena, state.answer.items) orelse util.J{ .string = state.answer.items }
        else
            util.J{ .string = state.answer.items };

        try j.beginObject();
        try j.key("tool");
        try j.string(state.tool_name);
        try j.key("elapsed_ms");
        try j.integer(@intCast(clock.now() - state.start_ms));
        try j.key("data");
        try j.beginObject();
        try j.key("answer");
        try j.value(answer_value);
        if (state.citations) |c| {
            try j.key("citations");
            try j.value(c);
        }
        if (state.cost) |c| {
            try j.key("costDollars");
            try j.value(c);
        }
        try j.endObject();
        try j.endObject();
    }
    out.appendSlice(state.arena, j.out()) catch {};
}

fn errorMessage(err: anyerror) []const u8 {
    return switch (err) {
        error.LineLimit => "SSE 单行超过 1 MiB 上限",
        error.EventLimit => "SSE 单事件超过 4 MiB 上限",
        else => "SSE 流解析失败",
    };
}

fn exaErrorMessage(arena: std.mem.Allocator, frame: V) ![]const u8 {
    const code = try errorCode(arena, frame);
    const msg = try errorMsg(arena, frame);
    return arena.print("上游错误帧（{s}: {s}）", .{ code, msg });
}

fn errorCode(arena: std.mem.Allocator, frame: V) ![]const u8 {
    var source: ?*const std.json.ObjectMap = null;
    if (frame == .object) {
        if (frame.object.get("payload")) |p| {
            if (p == .object) {
                if (p.object.get("error")) |e| {
                    if (e == .object) source = &e.object;
                }
            }
        }
    }
    const code_val = if (source) |s|
        (s.get("code") orelse (if (frame == .object) frame.object.get("code") else null))
    else
        (if (frame == .object) frame.object.get("code") else null);
    return switch (code_val orelse util.J{ .integer = 0 }) {
        .string => |s| s,
        .integer => |n| try arena.print("{d}", .{n}),
        .float => |f| try arena.print("{d}", .{f}),
        else => "0",
    };
}

fn errorMsg(arena: std.mem.Allocator, frame: V) ![]const u8 {
    var source: ?*const std.json.ObjectMap = null;
    if (frame == .object) {
        if (frame.object.get("payload")) |p| {
            if (p == .object) {
                if (p.object.get("error")) |e| {
                    if (e == .object) source = &e.object;
                }
            }
        }
    }
    const msg_val = if (source) |s|
        (s.get("message") orelse (if (frame == .object) frame.object.get("message") else null))
    else
        (if (frame == .object) frame.object.get("message") else null);
    return switch (msg_val orelse util.J{ .string = "上游流式错误" }) {
        .string => |s| s,
        .integer => |n| try arena.print("{d}", .{n}),
        .float => |f| try arena.print("{d}", .{f}),
        .bool => |b| if (b) "true" else "false",
        else => "上游流式错误",
    };
}
