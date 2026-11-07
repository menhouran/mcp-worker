const std = @import("std");
const builtin = @import("builtin");

pub const J = std.json.Value;
pub const Obj = std.json.ObjectMap;

pub const gpa: std.mem.Allocator = if (builtin.target.cpu.arch == .wasm32)
    std.heap.wasm_allocator
else
    std.heap.page_allocator;

pub fn parseJ(allocator: std.mem.Allocator, s: []const u8) !J {
    return std.json.parseFromSliceLeaky(J, allocator, s, .{
        .allocate = .alloc_always,
        .duplicate_field_behavior = .use_last,
    });
}

pub fn utf8Len(b: u8) usize {
    if (b < 0x80) return 1;
    if (b >> 5 == 0b110) return 2;
    if (b >> 4 == 0b1110) return 3;
    if (b >> 3 == 0b11110) return 4;
    return 1;
}

// JS String.length counts UTF-16 units, so surrogate pairs count as one rune.
// Zig strings are UTF-8; counting code points matches runeLength/truncateRunes.
pub fn runeCount(s: []const u8) usize {
    var n: usize = 0;
    var i: usize = 0;
    while (i < s.len) : (n += 1) i += utf8Len(s[i]);
    return n;
}

pub fn truncateRunes(s: []const u8, max: usize) []const u8 {
    if (max == 0) return "";
    var n: usize = 0;
    var i: usize = 0;
    while (i < s.len) {
        if (n == max) return s[0..i];
        i += utf8Len(s[i]);
        n += 1;
    }
    return s;
}

fn isAsciiWs(b: u8) bool {
    return b == ' ' or b == '\t' or b == '\n' or b == '\r' or b == 0x0b or b == 0x0c;
}

fn leadWsLen(s: []const u8, i: usize) usize {
    if (i + 1 < s.len and s[i] == 0xC2 and s[i + 1] == 0xA0) return 2;
    if (i + 2 < s.len and s[i] == 0xEF and s[i + 1] == 0xBB and s[i + 2] == 0xBF) return 3;
    return 0;
}

fn trailWsLen(s: []const u8, end: usize) usize {
    if (end >= 2 and s[end - 2] == 0xC2 and s[end - 1] == 0xA0) return 2;
    if (end >= 3 and s[end - 3] == 0xEF and s[end - 2] == 0xBB and s[end - 1] == 0xBF) return 3;
    return 0;
}

pub fn trim(s: []const u8) []const u8 {
    var start: usize = 0;
    var end: usize = s.len;
    while (start < end) {
        if (isAsciiWs(s[start])) {
            start += 1;
        } else {
            const n = leadWsLen(s, start);
            if (n == 0) break;
            start += n;
        }
    }
    while (end > start) {
        if (isAsciiWs(s[end - 1])) {
            end -= 1;
        } else {
            const n = trailWsLen(s, end);
            if (n == 0) break;
            end -= n;
        }
    }
    return s[start..end];
}

pub fn lowerAlloc(alloc: std.mem.Allocator, s: []const u8) ![]u8 {
    const out = try alloc.alloc(u8, s.len);
    for (s, 0..) |c, i| out[i] = if (c >= 'A' and c <= 'Z') c + 32 else c;
    return out;
}

pub fn equalsIgnoreCase(a: []const u8, b: []const u8) bool {
    if (a.len != b.len) return false;
    for (a, b) |x, y| {
        const xl: u8 = if (x >= 'A' and x <= 'Z') x + 32 else x;
        const yl: u8 = if (y >= 'A' and y <= 'Z') y + 32 else y;
        if (xl != yl) return false;
    }
    return true;
}

pub fn startsWith(hay: []const u8, needle: []const u8) bool {
    return hay.len >= needle.len and std.mem.eql(u8, hay[0..needle.len], needle);
}

pub fn endsWith(hay: []const u8, needle: []const u8) bool {
    return hay.len >= needle.len and std.mem.eql(u8, hay[hay.len - needle.len ..], needle);
}

pub fn indexOf(hay: []const u8, needle: []const u8) ?usize {
    if (needle.len == 0) return 0;
    if (needle.len > hay.len) return null;
    var i: usize = 0;
    while (i + needle.len <= hay.len) : (i += 1) {
        if (std.mem.eql(u8, hay[i .. i + needle.len], needle)) return i;
    }
    return null;
}

pub fn contains(hay: []const u8, needle: []const u8) bool {
    return indexOf(hay, needle) != null;
}

fn isSpace(b: u8) bool {
    return b == ' ' or b == '\t' or b == '\n' or b == '\r' or b == 0x0b or b == 0x0c;
}

pub fn collapseSpace(s: []const u8, alloc: std.mem.Allocator) ![]u8 {
    const out = try alloc.alloc(u8, s.len);
    var w: usize = 0;
    var i: usize = 0;
    var pending: bool = false;
    while (i < s.len) : (i += 1) {
        if (isSpace(s[i])) {
            pending = true;
        } else {
            if (pending and w > 0) {
                out[w] = ' ';
                w += 1;
            }
            pending = false;
            out[w] = s[i];
            w += 1;
        }
    }
    if (w > 0 and out[w - 1] == ' ') w -= 1;
    return out[0..w];
}

const Frame = struct { kind: u8, sep: bool, expect_key: bool };

// Minimal JSON writer. Kept dependency-free so responses are built without
// dynamic-value allocation churn; object frames track key/value positions.
pub const Json = struct {
    buf: std.ArrayList(u8),
    stack: std.ArrayList(Frame),
    gpa: std.mem.Allocator,

    pub fn init(alloc: std.mem.Allocator) Json {
        return .{ .buf = .empty, .stack = .empty, .gpa = alloc };
    }

    pub fn deinit(self: *Json) void {
        self.buf.deinit(self.gpa);
        self.stack.deinit(self.gpa);
    }

    pub fn out(self: *const Json) []const u8 {
        return self.buf.items;
    }

    pub fn reset(self: *Json) void {
        self.buf.clearRetainingCapacity();
        self.stack.clearRetainingCapacity();
    }

    fn top(self: *Json) *Frame {
        return &self.stack.items[self.stack.items.len - 1];
    }

    fn write(self: *Json, s: []const u8) !void {
        try self.buf.appendSlice(self.gpa, s);
    }

    fn beginFrame(self: *Json, kind: u8) !void {
        try self.stack.append(self.gpa, .{ .kind = kind, .sep = false, .expect_key = kind == 'o' });
    }

    pub fn beginObject(self: *Json) !void {
        try self.openContainer('{', 'o');
    }

    pub fn endObject(self: *Json) !void {
        const f = self.stack.pop() orelse return error.UnbalancedJson;
        if (f.kind != 'o') return error.UnexpectedJsonToken;
        try self.write("}");
    }

    pub fn beginArray(self: *Json) !void {
        try self.openContainer('[', 'a');
    }

    pub fn endArray(self: *Json) !void {
        const f = self.stack.pop() orelse return error.UnbalancedJson;
        if (f.kind != 'a') return error.UnexpectedJsonToken;
        try self.write("]");
    }

    fn openContainer(self: *Json, ch: u8, kind: u8) !void {
        if (self.stack.items.len > 0) {
            const parent = self.top();
            if (parent.kind == 'o' and parent.expect_key) return error.UnexpectedJsonToken;
            try self.needSep();
            parent.sep = true;
            if (parent.kind == 'o') parent.expect_key = true;
        }
        try self.write(&[_]u8{ch});
        try self.beginFrame(kind);
    }

    fn needSep(self: *Json) !void {
        const f = self.top();
        if (f.sep) try self.write(",");
    }

    fn valueCheck(self: *Json) !void {
        const f = self.top();
        if (f.kind == 'o' and f.expect_key) return error.UnexpectedJsonToken;
        try self.needSep();
    }

    fn valueDone(self: *Json) void {
        const f = self.top();
        f.sep = true;
        if (f.kind == 'o') f.expect_key = true;
    }

    pub fn key(self: *Json, k: []const u8) !void {
        const f = self.top();
        if (f.kind != 'o' or !f.expect_key) return error.UnexpectedJsonToken;
        try self.needSep();
        try writeJsonString(self, k);
        try self.write(":");
        f.sep = false;
        f.expect_key = false;
    }

    pub fn raw(self: *Json, v: []const u8) !void {
        try self.valueCheck();
        try self.write(v);
        self.valueDone();
    }

    pub fn string(self: *Json, s: []const u8) !void {
        try self.valueCheck();
        try writeJsonString(self, s);
        self.valueDone();
    }

    pub fn integer(self: *Json, v: i64) !void {
        try self.valueCheck();
        var buf: [32]u8 = undefined;
        const s = try std.fmt.bufPrint(&buf, "{d}", .{v});
        try self.write(s);
        self.valueDone();
    }

    pub fn float(self: *Json, v: f64) !void {
        try self.valueCheck();
        var buf: [512]u8 = undefined;
        const s = std.fmt.bufPrint(&buf, "{d}", .{v}) catch {
            try self.write("null");
            self.valueDone();
            return;
        };
        try self.write(s);
        self.valueDone();
    }

    pub fn boolean(self: *Json, v: bool) !void {
        try self.valueCheck();
        try self.write(if (v) "true" else "false");
        self.valueDone();
    }

    pub fn nullValue(self: *Json) !void {
        try self.valueCheck();
        try self.write("null");
        self.valueDone();
    }

    pub fn value(self: *Json, v: J) !void {
        switch (v) {
            .null => try self.nullValue(),
            .bool => |b| try self.boolean(b),
            .integer => |n| try self.integer(n),
            .float => |f| try self.float(f),
            .string => |s| try self.string(s),
            .number_string => |s| try self.raw(s),
            .array => |a| {
                try self.beginArray();
                for (a.items) |item| try self.value(item);
                try self.endArray();
            },
            .object => |o| {
                try self.beginObject();
                var it = o.iterator();
                while (it.next()) |e| {
                    try self.key(e.key_ptr.*);
                    try self.value(e.value_ptr.*);
                }
                try self.endObject();
            },
        }
    }
};

fn appendJsonEscapeByte(buf: *std.ArrayList(u8), alloc: std.mem.Allocator, c: u8) !void {
    switch (c) {
        '"' => try buf.appendSlice(alloc, "\\\""),
        '\\' => try buf.appendSlice(alloc, "\\\\"),
        '\n' => try buf.appendSlice(alloc, "\\n"),
        '\r' => try buf.appendSlice(alloc, "\\r"),
        '\t' => try buf.appendSlice(alloc, "\\t"),
        0x08 => try buf.appendSlice(alloc, "\\b"),
        0x0c => try buf.appendSlice(alloc, "\\f"),
        else => {
            const hex = "0123456789abcdef";
            const esc = [_]u8{ '\\', 'u', '0', '0', hex[c >> 4], hex[c & 0xf] };
            try buf.appendSlice(alloc, &esc);
        },
    }
}

pub fn appendJsonEscaped(buf: *std.ArrayList(u8), alloc: std.mem.Allocator, s: []const u8) !void {
    if (s.len == 0) return;
    try buf.ensureUnusedCapacity(alloc, s.len);
    const V = @Vector(16, u8);
    const v_ctrl: V = @splat(0x20);
    const v_quote: V = @splat('"');
    const v_bs: V = @splat('\\');
    var run_start: usize = 0;
    var i: usize = 0;
    while (i + 16 <= s.len) {
        const chunk: V = s[i..][0..16].*;
        const needs = (chunk < v_ctrl) | (chunk == v_quote) | (chunk == v_bs);
        var bits: u16 = @bitCast(needs);
        if (bits == 0) {
            i += 16;
            continue;
        }
        while (bits != 0) {
            const off = @ctz(bits);
            const pos = i + off;
            if (pos > run_start) try buf.appendSlice(alloc, s[run_start..pos]);
            try appendJsonEscapeByte(buf, alloc, s[pos]);
            run_start = pos + 1;
            bits &= bits - 1;
        }
        i += 16;
    }
    while (i < s.len) : (i += 1) {
        const c = s[i];
        if (c < 0x20 or c == '"' or c == '\\') {
            if (i > run_start) try buf.appendSlice(alloc, s[run_start..i]);
            try appendJsonEscapeByte(buf, alloc, c);
            run_start = i + 1;
        }
    }
    if (s.len > run_start) try buf.appendSlice(alloc, s[run_start..]);
}

pub fn appendJsonString(buf: *std.ArrayList(u8), alloc: std.mem.Allocator, s: []const u8) !void {
    try buf.ensureUnusedCapacity(alloc, s.len + 2);
    try buf.append(alloc, '"');
    try appendJsonEscaped(buf, alloc, s);
    try buf.append(alloc, '"');
}

fn writeJsonString(self: *Json, s: []const u8) !void {
    try appendJsonString(&self.buf, self.gpa, s);
}

// ---- parsed JSON accessors (read-only; mutation uses fieldMut) ----

pub fn objectField(v: *const J, key: []const u8) ?*const J {
    return switch (v.*) {
        .object => |o| o.get(key),
        else => null,
    };
}

pub fn objectFields(v: *const J) ?*const std.json.ObjectMap {
    return switch (v.*) {
        .object => |o| o,
        else => null,
    };
}

pub fn arrayField(v: *const J, key: []const u8) ?*const std.json.Array {
    const o = objectField(v, key) orelse return null;
    return switch (o.*) {
        .array => |a| a,
        else => null,
    };
}

pub fn stringField(v: *const J, key: []const u8) ?[]const u8 {
    const f = objectField(v, key) orelse return null;
    return switch (f.*) {
        .string => |s| s,
        else => null,
    };
}

pub fn integerField(v: *const J, key: []const u8) ?i64 {
    const f = objectField(v, key) orelse return null;
    return switch (f.*) {
        .integer => |n| n,
        .float => |x| if (x == @trunc(x) and x >= -9.22e18 and x <= 9.22e18) @intFromFloat(x) else null,
        else => null,
    };
}

pub fn boolField(v: *const J, key: []const u8) ?bool {
    const f = objectField(v, key) orelse return null;
    return switch (f.*) {
        .bool => |b| b,
        else => null,
    };
}

pub fn numberField(v: *const J, key: []const u8) ?f64 {
    const f = objectField(v, key) orelse return null;
    return switch (f.*) {
        .integer => |n| @floatFromInt(n),
        .float => |x| x,
        else => null,
    };
}

pub fn arrayLen(v: *const J, key: []const u8) usize {
    const a = arrayField(v, key) orelse return 0;
    return a.items.len;
}

pub fn arrayAt(v: *const J, key: []const u8, idx: usize) ?*const J {
    const a = arrayField(v, key) orelse return null;
    if (idx >= a.items.len) return null;
    return &a.items[idx];
}

pub fn isObject(v: *const J) bool {
    return switch (v.*) {
        .object => true,
        else => false,
    };
}

pub fn isString(v: *const J) bool {
    return switch (v.*) {
        .string => true,
        else => false,
    };
}

pub const HeaderPair = struct { k: []const u8, v: []const u8 };

pub const Meta = struct {
    method: []const u8,
    url: []const u8,
    headers: []const HeaderPair,
    env: *const std.json.ObjectMap,
    body: []const u8,
    too_large: bool,
    rate_limited: bool,
};

pub fn header(headers: []const HeaderPair, name: []const u8) ?[]const u8 {
    for (headers) |h| {
        if (equalsIgnoreCase(h.k, name)) return h.v;
    }
    return null;
}

pub const BinWriter = struct {
    buf: *std.ArrayList(u8),
    gpa: std.mem.Allocator,

    pub fn init(buf: *std.ArrayList(u8), alloc: std.mem.Allocator) BinWriter {
        return .{ .buf = buf, .gpa = alloc };
    }

    pub fn writeU8(self: *BinWriter, v: u8) !void {
        try self.buf.append(self.gpa, v);
    }

    pub fn writeU32(self: *BinWriter, v: u32) !void {
        var bytes: [4]u8 = undefined;
        std.mem.writeInt(u32, &bytes, v, .little);
        try self.buf.appendSlice(self.gpa, &bytes);
    }

    pub fn writeStr(self: *BinWriter, s: []const u8) !void {
        try self.writeU32(@intCast(s.len));
        if (s.len != 0) try self.buf.appendSlice(self.gpa, s);
    }

    pub fn writeHeaders(self: *BinWriter, headers: []const HeaderPair) !void {
        try self.writeU32(@intCast(headers.len));
        for (headers) |h| {
            try self.writeStr(h.k);
            try self.writeStr(h.v);
        }
    }
};

pub const BinReader = struct {
    data: []const u8,
    pos: usize = 0,

    pub fn init(data: []const u8) BinReader {
        return .{ .data = data, .pos = 0 };
    }

    pub fn readU8(self: *BinReader) error{Truncated}!u8 {
        if (self.pos >= self.data.len) return error.Truncated;
        const b = self.data[self.pos];
        self.pos += 1;
        return b;
    }

    pub fn readU32(self: *BinReader) error{Truncated}!u32 {
        if (self.data.len - self.pos < 4) return error.Truncated;
        const v = std.mem.readInt(u32, self.data[self.pos..][0..4], .little);
        self.pos += 4;
        return v;
    }

    pub fn readStr(self: *BinReader) error{Truncated}![]const u8 {
        const len: usize = try self.readU32();
        if (self.data.len - self.pos < len) return error.Truncated;
        const s = self.data[self.pos .. self.pos + len];
        self.pos += len;
        return s;
    }

    pub fn readPairs(self: *BinReader, arena: std.mem.Allocator) (error{Truncated} || std.mem.Allocator.Error)![]const HeaderPair {
        const count: usize = try self.readU32();
        if (count == 0) return &.{};
        if (count > (self.data.len - self.pos) / 8) return error.Truncated;
        const out = try arena.alloc(HeaderPair, count);
        for (out) |*pair| {
            const k = try self.readStr();
            const v = try self.readStr();
            pair.* = .{ .k = k, .v = v };
        }
        return out;
    }
};

pub fn envString(env: []const HeaderPair, key: []const u8) ?[]const u8 {
    for (env) |entry| {
        if (std.mem.eql(u8, entry.k, key)) return entry.v;
    }
    return null;
}

// The list lives in the supplied (per-request) arena; lookup keys stay on the stack.
pub fn envKeys(env: []const HeaderPair, prefix: []const u8, alloc: std.mem.Allocator) ![][]const u8 {
    var list = std.ArrayList([]const u8).empty;
    errdefer list.deinit(alloc);
    var key_buf: [64]u8 = undefined;
    var missing: usize = 0;
    var i: usize = 1;
    while (i <= 20) : (i += 1) {
        const key = std.fmt.bufPrint(&key_buf, "{s}_{d}", .{ prefix, i }) catch continue;
        const raw = envString(env, key) orelse "";
        const val = trim(raw);
        if (val.len == 0) {
            missing += 1;
            if (missing >= 3) break;
            continue;
        }
        missing = 0;
        try list.append(alloc, val);
    }
    return list.toOwnedSlice(alloc);
}
