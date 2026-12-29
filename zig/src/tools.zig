const std = @import("std");
const util = @import("util.zig");
const slot_mod = @import("slot.zig");
const Slot = slot_mod.Slot;
const keypool = @import("keypool.zig");
const netguard = @import("netguard.zig");

// 业务失败走 setFailure 后返回 error.Fail；其余错误向上传播，不被吞成业务失败。
pub const Fail = error{ Fail, OutOfMemory, UnexpectedJsonToken, NoSpaceLeft, UnbalancedJson };

const ANSWER_MODELS = [_][]const u8{ "exa", "exa-pro", "exa-research", "exa-fast" };
const MAX_FETCH_URLS_KEYED = 20;
const MAX_FETCH_URLS_KEYLESS = 10;
const MAX_FETCH_URL_LEN = 8192;
const DEFAULT_FETCH_MAX_CHARS = 20_000;
const MAX_FETCH_PROMPT_CHARS = 2000;
const MAX_FETCH_SCHEMA_CHARS = 20_000;

// Raw splice keeps tools/list byte-identical to the TS descriptor array.
const Obj = std.json.ObjectMap;

// Raw splice keeps tools/list byte-identical to the TS descriptor array.
pub const tools_json_raw = @embedFile("tools.json");

pub fn toolsDocument(slot: *Slot) util.J {
    if (slot.shared.tools_doc) |d| return d;
    if (slot.shared.tools_doc_arena == null) {
        slot.shared.tools_doc_arena = std.heap.ArenaAllocator.init(slot.shared.gpa);
    }
    const arena = slot.shared.tools_doc_arena.?.allocator();
    const null_val: util.J = .{ .null = {} };
    const parsed = std.json.parseFromSliceLeaky(util.J, arena, tools_json_raw, .{
        .allocate = .alloc_always,
    }) catch return null_val;
    slot.shared.tools_doc = parsed;
    return parsed;
}

fn bad(slot: *Slot, comptime fmt: []const u8, args: anytype) Fail {
    const msg = slot.arena.allocator().print(fmt, args) catch "invalid argument";
    slot.setFailure(msg, 0, "");
    return error.Fail;
}

fn objOf(v: *const util.J) ?*const Obj {
    return switch (v.*) {
        .object => |*o| o,
        else => null,
    };
}

fn getJ(m: *const Obj, key: []const u8) ?util.J {
    return m.get(key);
}

fn getStr(m: *const Obj, key: []const u8) ?[]const u8 {
    const v = m.get(key) orelse return null;
    return switch (v) {
        .string => |s| s,
        else => null,
    };
}

fn getInt(m: *const Obj, key: []const u8) ?i64 {
    const v = m.get(key) orelse return null;
    return switch (v) {
        .integer => |n| n,
        .float => |f| if (f == @trunc(f)) @intFromFloat(f) else null,
        else => null,
    };
}

fn getBool(m: *const Obj, key: []const u8) ?bool {
    const v = m.get(key) orelse return null;
    return switch (v) {
        .bool => |b| b,
        else => null,
    };
}

fn getArray(m: *const Obj, key: []const u8) ?[]const util.J {
    const v = m.get(key) orelse return null;
    return switch (v) {
        .array => |a| a.items,
        else => null,
    };
}

// Mirrors schemas.ts strictOptionalString: undefined/null are absent, but a
// present non-string value is rejected instead of silently ignored.
fn strictOptStr(slot: *Slot, m: *const Obj, key: []const u8) Fail!?[]const u8 {
    const v = m.get(key) orelse return null;
    if (v == .null) return null;
    return switch (v) {
        .string => |s| if (util.trim(s).len == 0) null else util.trim(s),
        else => bad(slot, "{s} 必须是字符串", .{key}),
    };
}

// Mirrors schemas.ts strictStringList: undefined/null are absent, but a
// present non-array or non-string item is rejected instead of silently dropped.
fn strictStrList(slot: *Slot, gpa: std.mem.Allocator, m: *const Obj, key: []const u8) Fail![][]const u8 {
    const v = m.get(key) orelse return &.{};
    if (v == .null) return &.{};
    const items = switch (v) {
        .array => |a| a.items,
        else => return bad(slot, "{s} 必须是字符串数组", .{key}),
    };
    var out = std.ArrayList([]const u8).empty;
    for (items) |it| {
        if (it != .string) return bad(slot, "{s} 的每一项都必须是字符串", .{key});
        const t = util.trim(it.string);
        if (t.len == 0) continue;
        try out.append(gpa, t);
    }
    return out.toOwnedSlice(gpa);
}

fn isPlain(v: util.J) bool {
    return v == .object;
}

fn asciiLowerByte(c: u8) u8 {
    return if (c >= 'A' and c <= 'Z') c + 32 else c;
}

fn asciiLower(gpa: std.mem.Allocator, s: []const u8) ![]u8 {
    const out = try gpa.alloc(u8, s.len);
    for (s, 0..) |c, i| out[i] = asciiLowerByte(c);
    return out;
}

fn isWordChar(c: u8) bool {
    return (c >= 'a' and c <= 'z') or (c >= '0' and c <= '9') or c == '_';
}

fn isSpaceChar(c: u8) bool {
    return c == ' ' or c == '\t' or c == '\n' or c == '\r' or c == 0x0c;
}

fn isLowerAscii(c: u8) bool {
    return c >= 'a' and c <= 'z';
}

fn indexOfFrom(hay: []const u8, needle: []const u8, start: usize) ?usize {
    if (needle.len == 0) return if (start <= hay.len) start else null;
    var i = start;
    while (i + needle.len <= hay.len) : (i += 1) {
        if (std.mem.eql(u8, hay[i .. i + needle.len], needle)) return i;
    }
    return null;
}

fn normalizeExaCategory(gpa: std.mem.Allocator, raw: []const u8) ![]const u8 {
    const replaced = try gpa.alloc(u8, raw.len);
    for (raw, 0..) |c, i| replaced[i] = if (c == '-') ' ' else asciiLowerByte(c);
    const collapsed = try util.collapseSpace(replaced, gpa);
    return util.trim(collapsed);
}

pub const InlineCategory = struct { query: []const u8, category: []const u8 };

pub fn parseInlineCategory(gpa: std.mem.Allocator, q: []const u8) !InlineCategory {
    const lower = try asciiLower(gpa, q);
    const marker = "category:";
    var search_from: usize = 0;
    while (true) {
        const idx = indexOfFrom(lower, marker, search_from) orelse
            return .{ .query = util.trim(q), .category = "" };
        if (idx > 0 and isWordChar(lower[idx - 1])) {
            search_from = idx + marker.len;
            continue;
        }
        var i = idx + marker.len;
        while (i < q.len and isSpaceChar(q[i])) i += 1;
        const w1_start = i;
        while (i < q.len and isLowerAscii(lower[i])) i += 1;
        if (i == w1_start) {
            search_from = idx + marker.len;
            continue;
        }
        var end = i;
        const w1 = lower[w1_start..i];
        var j = i;
        while (j < q.len and (isSpaceChar(q[j]) or q[j] == '-')) j += 1;
        if (j > i) {
            const w2_start = j;
            while (j < q.len and isLowerAscii(lower[j])) j += 1;
            const w2 = lower[w2_start..j];
            if ((std.mem.eql(u8, w1, "personal") and std.mem.eql(u8, w2, "site")) or
                (std.mem.eql(u8, w1, "financial") and std.mem.eql(u8, w2, "report")))
            {
                end = j;
            }
        }
        const category = try normalizeExaCategory(gpa, q[w1_start..end]);
        const joined = try gpa.print("{s} {s}", .{ q[0..idx], q[end..] });
        const cleaned = util.trim(try util.collapseSpace(joined, gpa));
        if (cleaned.len == 0) return .{ .query = util.trim(q), .category = "" };
        return .{ .query = cleaned, .category = category };
    }
}

fn validDecisionName(name: []const u8) bool {
    if (name.len < 1 or name.len > 64) return false;
    for (name) |c| {
        const ok = (c >= 'a' and c <= 'z') or (c >= 'A' and c <= 'Z') or
            (c >= '0' and c <= '9') or c == '_' or c == '-';
        if (!ok) return false;
    }
    return true;
}

pub fn parseExaDecisions(slot: *Slot, v: util.J, out: *util.Json) Fail!void {
    const gpa = slot.arena.allocator();
    if (!isPlain(v)) return bad(slot, "decisions 必须是对象", .{});
    const m = objOf(&v) orelse return bad(slot, "decisions 必须是对象", .{});
    if (m.count() == 0) return;

    var top_it = m.iterator();
    while (top_it.next()) |entry| {
        const k = entry.key_ptr.*;
        if (std.mem.eql(u8, k, "questions") or std.mem.eql(u8, k, "decisionPrompt")) continue;
        // 调用方常把单个问题对象直接放在 decisions 下；官方结构要求 questions 命名映射。
        if (std.mem.eql(u8, k, "type") or std.mem.eql(u8, k, "instructions") or std.mem.eql(u8, k, "criteria")) {
            return bad(slot, "decisions 顶层不能直接放问题字段 \"{s}\"：问题应放在 decisions.questions 映射下，每个问题带名字，如 decisions.questions.q1.type", .{k});
        }
        return bad(slot, "decisions 含未知字段 \"{s}\"", .{k});
    }

    const questions_v = m.get("questions") orelse return bad(slot, "decisions.questions 必须是 1–100 个问题的对象", .{});
    if (!isPlain(questions_v)) return bad(slot, "decisions.questions 必须是 1–100 个问题的对象", .{});
    const questions = objOf(&questions_v) orelse return bad(slot, "decisions.questions 必须是 1–100 个问题的对象", .{});
    if (questions.count() == 0) return bad(slot, "decisions.questions 必须是 1–100 个问题的对象", .{});
    if (questions.count() > 100) return bad(slot, "decisions.questions 超过 100 个问题", .{});

    var total_len: usize = 0;
    try out.beginObject();
    try out.key("questions");
    try out.beginObject();
    var qit = questions.iterator();
    while (qit.next()) |entry| {
        const name = entry.key_ptr.*;
        const qraw = entry.value_ptr.*;
        if (!isPlain(qraw)) return bad(slot, "问题 {s} 必须是对象", .{name});
        const qm = objOf(&qraw) orelse return bad(slot, "问题 {s} 必须是对象", .{name});
        if (!validDecisionName(name)) {
            return bad(slot, "问题名 \"{s}\" 不合法：只允许 1–64 个字母、数字、下划线或连字符", .{name});
        }
        var qfit = qm.iterator();
        while (qfit.next()) |fe| {
            const fk = fe.key_ptr.*;
            if (!std.mem.eql(u8, fk, "type") and !std.mem.eql(u8, fk, "instructions") and
                !std.mem.eql(u8, fk, "criteria"))
            {
                return bad(slot, "问题 {s} 含未知字段 \"{s}\"：只允许 type、instructions、criteria", .{ name, fk });
            }
        }
        const qType = getStr(qm, "type") orelse "";
        const instructions = getStr(qm, "instructions") orelse "";
        if (qType.len == 0) return bad(slot, "问题 {s} 缺 type", .{name});
        if (util.trim(instructions).len == 0) return bad(slot, "问题 {s} 缺 instructions", .{name});

        try out.key(name);
        try out.beginObject();
        try out.key("type");
        try out.string(qType);
        try out.key("instructions");
        try out.string(instructions);

        if (std.mem.eql(u8, qType, "noul")) {
            if (qm.get("criteria")) |crit| {
                if (!isPlain(crit)) return bad(slot, "问题 {s} 的 noul criteria 必须是对象", .{name});
                const cm = objOf(&crit) orelse return bad(slot, "问题 {s} 的 noul criteria 必须是对象", .{name});
                var cit = cm.iterator();
                while (cit.next()) |ce| {
                    const ck = ce.key_ptr.*;
                    if (!std.mem.eql(u8, ck, "true") and !std.mem.eql(u8, ck, "false")) {
                        return bad(slot, "问题 {s} 的 noul criteria 只允许 true 和 false 两个键，收到 \"{s}\"", .{ name, ck });
                    }
                    if (ce.value_ptr.* != .string) {
                        return bad(slot, "问题 {s} 的 noul criteria.{s} 必须是字符串", .{ name, ck });
                    }
                }
                if (cm.count() > 0) {
                    try out.key("criteria");
                    try out.value(crit);
                }
            }
        } else if (std.mem.eql(u8, qType, "choice")) {
            const crit = qraw.object.get("criteria") orelse return bad(slot, "问题 {s} 的 choice criteria 必须是 2–255 个选项的对象", .{name});
            if (!isPlain(crit)) return bad(slot, "问题 {s} 的 choice criteria 必须是 2–255 个选项的对象", .{name});
            const cm = objOf(&crit) orelse return bad(slot, "问题 {s} 的 choice criteria 必须是 2–255 个选项的对象", .{name});
            const len = cm.count();
            if (len < 2 or len > 255) return bad(slot, "问题 {s} 的 choice criteria 必须是 2–255 个选项的对象", .{name});
            var cit = cm.iterator();
            while (cit.next()) |ce| {
                if (ce.value_ptr.* != .string) {
                    return bad(slot, "问题 {s} 的 choice criteria 每个选项的适用条件必须是字符串", .{name});
                }
            }
            try out.key("criteria");
            try out.value(crit);
        } else if (std.mem.eql(u8, qType, "score")) {
            const crit = qraw.object.get("criteria") orelse return bad(slot, "问题 {s} 的 score criteria 必须是 2–10 个等级的数组", .{name});
            const items = switch (crit) {
                .array => |a| a.items,
                else => return bad(slot, "问题 {s} 的 score criteria 必须是 2–10 个等级的数组", .{name}),
            };
            if (items.len < 2 or items.len > 10) return bad(slot, "问题 {s} 的 score criteria 必须是 2–10 个等级的数组", .{name});
            for (items) |it| {
                if (it != .string) return bad(slot, "问题 {s} 的 score criteria 每一项等级必须是字符串", .{name});
            }
            try out.key("criteria");
            try out.value(crit);
        } else {
            return bad(slot, "问题 {s} 的 type=\"{s}\" 不是合法值：必须是 noul、choice 或 score", .{ name, qType });
        }

        var crit_len: usize = 0;
        if (qm.get("criteria")) |crit| {
            var cj = util.Json.init(gpa);
            try cj.value(crit);
            crit_len = util.runeCount(cj.out());
        }
        const one_len = util.runeCount(name) + util.runeCount(instructions) + crit_len;
        if (one_len > 5000) {
            return bad(slot, "问题 {s} 的名字、instructions 与 criteria 合计最多 5,000 字符，收到 {d}", .{ name, one_len });
        }
        total_len += one_len;
        try out.endObject();
    }
    if (total_len > 15000) {
        return bad(slot, "decisions 全部问题的名字、instructions 与 criteria 合计最多 15,000 字符，收到 {d}", .{total_len});
    }
    try out.endObject();

    if (m.get("decisionPrompt")) |dp_v| {
        if (dp_v != .null) {
            if (dp_v != .string) return bad(slot, "decisions.decisionPrompt 必须是字符串", .{});
            const dp = dp_v.string;
            const len = util.runeCount(dp);
            if (len > 5000) return bad(slot, "decisions.decisionPrompt 最多 5,000 字符，收到 {d}", .{len});
            if (util.trim(dp).len != 0) {
                try out.key("decisionPrompt");
                try out.string(dp);
            }
        }
    }
}

fn walkAnswerSchema(slot: *Slot, v: util.J, depth: usize, count: *usize) Fail!void {
    if (!isPlain(v)) return bad(slot, "outputSchema 的每个属性必须是对象", .{});
    const m = objOf(&v) orelse return bad(slot, "outputSchema 的每个属性必须是对象", .{});
    if (getStr(m, "type")) |t| {
        if (std.mem.eql(u8, t, "array")) {
            const items = m.get("items") orelse return bad(slot, "outputSchema 的数组字段必须声明 items", .{});
            if (!isPlain(items)) return bad(slot, "outputSchema 的数组字段必须声明 items", .{});
            const next = depth + 1;
            if (next > 2) return bad(slot, "outputSchema 嵌套超过 2 层", .{});
            try walkAnswerSchema(slot, items, next, count);
            return;
        }
    }
    const props_v = m.get("properties") orelse return;
    if (!isPlain(props_v)) return;
    const props = objOf(&props_v) orelse return;
    if (props.count() == 0) return;
    var it = props.iterator();
    while (it.next()) |entry| {
        const raw = entry.value_ptr.*;
        if (!isPlain(raw)) return bad(slot, "outputSchema 的每个属性必须是对象", .{});
        count.* += 1;
        if (count.* > 10) return bad(slot, "outputSchema 属性总数超过 10（跨层计数）", .{});
        const raw_m = objOf(&raw) orelse return bad(slot, "outputSchema 的每个属性必须是对象", .{});
        const is_obj = raw_m.get("properties") != null or
            (if (getStr(raw_m, "type")) |t| std.mem.eql(u8, t, "object") else false);
        const next: usize = if (is_obj) depth + 1 else depth;
        if (next > 2) return bad(slot, "outputSchema 对象嵌套超过 2 层", .{});
        try walkAnswerSchema(slot, raw, next, count);
    }
}

pub fn validateAnswerOutputSchema(slot: *Slot, v: util.J, allow_text: bool) Fail!void {
    if (!isPlain(v)) return bad(slot, "outputSchema 必须是对象", .{});
    const m = objOf(&v) orelse return bad(slot, "outputSchema 必须是对象", .{});
    if (m.count() == 0) return bad(slot, "outputSchema 必须是对象", .{});
    if (m.get("type")) |t| {
        if (t == .string and std.mem.eql(u8, t.string, "text")) {
            if (allow_text) return;
            return bad(slot, "outputSchema.type 必须是 object（纯文本答案直接不传 outputSchema）", .{});
        }
        if (t != .string or !std.mem.eql(u8, t.string, "object")) {
            return bad(slot, "outputSchema.type 必须是 object 或 text", .{});
        }
    }
    const props_v = m.get("properties") orelse return bad(slot, "outputSchema 必须声明 properties", .{});
    if (!isPlain(props_v)) return bad(slot, "outputSchema 必须声明 properties", .{});
    const props = objOf(&props_v) orelse return bad(slot, "outputSchema 必须声明 properties", .{});
    if (props.count() == 0) return bad(slot, "outputSchema 必须声明 properties", .{});
    var count: usize = 0;
    try walkAnswerSchema(slot, v, 0, &count);
}

const UserLocation = union(enum) {
    code: []const u8,
    object: util.J,
};

fn asciiUpperByte(c: u8) u8 {
    return if (c >= 'a' and c <= 'z') c - 32 else c;
}

fn appendUserLocation(slot: *Slot, out: *util.Json, v: util.J) Fail!void {
    const gpa = slot.arena.allocator();
    if (v == .string) {
        const code = try gpa.dupe(u8, util.trim(v.string));
        for (0..code.len) |ci| code[ci] = asciiUpperByte(code[ci]);
        if (code.len != 2 or !isAsciiLetter(code[0]) or !isAsciiLetter(code[1])) {
            return bad(slot, "userLocation=\"{s}\" 不是合法值：必须是两字母 ISO 国家码或 {{country, latitude, longitude}} 对象", .{v.string});
        }
        try out.key("userLocation");
        try out.string(code);
        return;
    }
    if (!isPlain(v)) {
        return bad(slot, "userLocation 必须是两字母 ISO 国家码或 {{country, latitude, longitude}} 对象", .{});
    }
    const m = objOf(&v) orelse return bad(slot, "userLocation 必须是两字母 ISO 国家码或 {{country, latitude, longitude}} 对象", .{});
    var it = m.iterator();
    while (it.next()) |entry| {
        if (!std.mem.eql(u8, entry.key_ptr.*, "country") and
            !std.mem.eql(u8, entry.key_ptr.*, "latitude") and
            !std.mem.eql(u8, entry.key_ptr.*, "longitude"))
            return bad(slot, "userLocation 含未知字段 \"{s}\"", .{entry.key_ptr.*});
    }
    var code: ?[]const u8 = null;
    if (m.get("country")) |cv| {
        if (cv != .string) return bad(slot, "userLocation.country 必须是两字母 ISO 国家码", .{});
        const upper = try gpa.dupe(u8, util.trim(cv.string));
        for (0..upper.len) |ci| upper[ci] = asciiUpperByte(upper[ci]);
        if (upper.len != 2 or !isAsciiLetter(upper[0]) or !isAsciiLetter(upper[1])) {
            return bad(slot, "userLocation.country 必须是两字母 ISO 国家码", .{});
        }
        code = upper;
    }
    const has_lat = m.get("latitude") != null;
    const has_lng = m.get("longitude") != null;
    if (has_lat != has_lng) return bad(slot, "userLocation.latitude 与 longitude 必须成对出现", .{});
    var lat: f64 = 0;
    var lng: f64 = 0;
    var have_coords = false;
    if (has_lat) {
        const latv = m.get("latitude").?;
        const lngv = m.get("longitude").?;
        if (latv != .float and latv != .integer) return bad(slot, "userLocation.latitude 必须在 -90 到 90 之间", .{});
        if (lngv != .float and lngv != .integer) return bad(slot, "userLocation.longitude 必须在 -180 到 180 之间", .{});
        lat = switch (latv) {
            .float => |f| f,
            .integer => |n| @as(f64, @floatFromInt(n)),
            else => return bad(slot, "userLocation.latitude 必须在 -90 到 90 之间", .{}),
        };
        lng = switch (lngv) {
            .float => |f| f,
            .integer => |n| @as(f64, @floatFromInt(n)),
            else => return bad(slot, "userLocation.longitude 必须在 -180 到 180 之间", .{}),
        };
        if (!std.math.isFinite(lat) or lat < -90 or lat > 90) return bad(slot, "userLocation.latitude 必须在 -90 到 90 之间", .{});
        if (!std.math.isFinite(lng) or lng < -180 or lng > 180) return bad(slot, "userLocation.longitude 必须在 -180 到 180 之间", .{});
        have_coords = true;
    }
    if (code == null and !have_coords) {
        return bad(slot, "userLocation 对象至少需要 country 或 latitude、longitude", .{});
    }
    try out.key("userLocation");
    try out.beginObject();
    if (code) |c| {
        try out.key("country");
        try out.string(c);
    }
    if (have_coords) {
        try out.key("latitude");
        try out.float(lat);
        try out.key("longitude");
        try out.float(lng);
    }
    try out.endObject();
}

fn isAsciiLetter(c: u8) bool {
    return (c >= 'A' and c <= 'Z') or (c >= 'a' and c <= 'z');
}

pub fn buildAnswerBody(slot: *Slot, args: util.J, out: *util.Json, stream: bool) Fail!void {
    const m = objOf(&args) orelse return bad(slot, "query 是必填项", .{});
    const query = getStr(m, "query") orelse return bad(slot, "query 是必填项", .{});
    if (util.trim(query).len == 0) return bad(slot, "query 不能为空", .{});

    try out.beginObject();
    try out.key("query");
    try out.string(query);

    if (try strictOptStr(slot, m, "model")) |model| {
        var ok = false;
        for (ANSWER_MODELS) |candidate| {
            if (std.mem.eql(u8, model, candidate)) {
                ok = true;
                break;
            }
        }
        if (!ok) return bad(slot, "model=\"{s}\" 不是合法值：必须是 exa、exa-pro、exa-research 或 exa-fast", .{model});
        try out.key("model");
        try out.string(model);
    }
    if (try strictOptStr(slot, m, "systemPrompt")) |sp| {
        try out.key("systemPrompt");
        try out.string(sp);
    }
    if (m.get("userLocation")) |ul| {
        if (ul != .null) try appendUserLocation(slot, out, ul);
    }
    if (m.get("outputSchema")) |os| {
        if (os != .null) {
            try validateAnswerOutputSchema(slot, os, false);
            try out.key("outputSchema");
            try out.value(os);
        }
    }
    if (stream) {
        try out.key("stream");
        try out.boolean(true);
    }
    try out.endObject();
}

pub fn buildExaSearchBody(slot: *Slot, args: util.J, out: *util.Json) Fail!void {
    const gpa = slot.arena.allocator();
    const m = objOf(&args) orelse return bad(slot, "query 是必填项", .{});
    const parsed = try parseInlineCategory(gpa, getStr(m, "query") orelse return bad(slot, "query 是必填项", .{}));
    if (util.trim(parsed.query).len == 0) return bad(slot, "query 不能为空", .{});

    var search_type: []const u8 = "auto";
    if (try strictOptStr(slot, m, "type")) |t| {
        if (!std.mem.eql(u8, t, "auto") and !std.mem.eql(u8, t, "lite")) {
            return bad(slot, "type=\"{s}\" 不是合法值：必须是 auto 或 lite", .{t});
        }
        search_type = t;
    }

    try out.beginObject();
    try out.key("query");
    try out.string(parsed.query);
    try out.key("type");
    try out.string(search_type);
    try out.key("moderation");
    try out.boolean(false);
    try out.key("contents");
    try out.beginObject();
    try out.key("highlights");
    try out.boolean(true);
    try out.endObject();
    // numResults：args 提供时覆盖默认 10，避免重复 key。
    if (m.get("numResults")) |nv| {
        if (nv != .null) {
            const n = getInt(m, "numResults") orelse return bad(slot, "numResults 超出范围：必须在 1 到 10 之间", .{});
            if (n < 1 or n > 10) return bad(slot, "numResults 超出范围：必须在 1 到 10 之间", .{});
            try out.key("numResults");
            try out.integer(n);
        } else {
            try out.key("numResults");
            try out.integer(10);
        }
    } else {
        try out.key("numResults");
        try out.integer(10);
    }
    if (parsed.category.len != 0) {
        try out.key("category");
        try out.string(parsed.category);
    }
    if (try strictOptStr(slot, m, "objective")) |objective| {
        const olen = util.runeCount(objective);
        if (olen > 4096) return bad(slot, "objective 最多 4,096 字符，收到 {d}", .{olen});
        try out.key("objective");
        try out.string(objective);
    }
    const exclude_domains = try strictStrList(slot, gpa, m, "excludeDomains");
    if (exclude_domains.len > 1200) return bad(slot, "excludeDomains 最多 1,200 项，收到 {d} 项", .{exclude_domains.len});
    if (exclude_domains.len > 0) {
        try out.key("excludeDomains");
        try out.beginArray();
        for (exclude_domains) |d| try out.string(d);
        try out.endArray();
    }
    const include_domains = try strictStrList(slot, gpa, m, "includeDomains");
    if (include_domains.len > 1200) return bad(slot, "includeDomains 最多 1,200 项，收到 {d} 项", .{include_domains.len});
    if (include_domains.len > 0) {
        try out.key("includeDomains");
        try out.beginArray();
        for (include_domains) |d| try out.string(d);
        try out.endArray();
    }
    if (m.get("decisions")) |dv| {
        if (dv != .null) {
            if ((dv == .object) and (objOf(&dv) orelse return error.Fail).count() == 0) {
                // empty object: omitted, matching the TS null return
            } else {
                var d = util.Json.init(gpa);
                try parseExaDecisions(slot, dv, &d);
                try out.key("decisions");
                try out.raw(d.out());
            }
        }
    }
    if (try strictOptStr(slot, m, "systemPrompt")) |sp| {
        if (std.mem.eql(u8, search_type, "lite")) {
            return bad(slot, "systemPrompt 不支持在 type=lite 下使用：请改用 type=auto", .{});
        }
        try out.key("systemPrompt");
        try out.string(sp);
    }
    if (m.get("outputSchema")) |os| {
        if (os != .null) {
            if (std.mem.eql(u8, search_type, "lite")) {
                return bad(slot, "outputSchema 不支持在 type=lite 下使用：请改用 type=auto", .{});
            }
            try validateAnswerOutputSchema(slot, os, true);
            try out.key("outputSchema");
            try out.value(os);
        }
    }
    try out.endObject();
}

const FetchBody = struct { body: []const u8, urls: [][]const u8 };

pub fn buildKeenableSearchBody(slot: *Slot, args: util.J, out: *util.Json) Fail!void {
    const gpa = slot.arena.allocator();
    const m = objOf(&args) orelse return bad(slot, "query 是必填项", .{});
    const query = getStr(m, "query") orelse return bad(slot, "query 是必填项", .{});
    if (util.trim(query).len == 0) return bad(slot, "query 不能为空", .{});

    try out.beginObject();
    try out.key("query");
    try out.string(query);
    // max_results：args 提供时覆盖默认 10，避免重复 key。
    if (m.get("max_results")) |nv| {
        if (nv != .null) {
            const n = getInt(m, "max_results") orelse return bad(slot, "max_results 必须在 1 到 50 之间", .{});
            if (n < 1 or n > 50) return bad(slot, "max_results 必须在 1 到 50 之间", .{});
            try out.key("max_results");
            try out.integer(n);
        } else {
            try out.key("max_results");
            try out.integer(10);
        }
    } else {
        try out.key("max_results");
        try out.integer(10);
    }
    try out.key("snippet_max_length");
    try out.integer(1000);
    try out.key("disable_cards");
    try out.boolean(true);
    const exclude_domains = try strictStrList(slot, gpa, m, "exclude_domains");
    if (exclude_domains.len > 2000) {
        return bad(slot, "exclude_domains 最多 2,000 项，收到 {d} 项", .{exclude_domains.len});
    }
    var distinct = std.StringHashMap(void).init(gpa);
    defer distinct.deinit();
    for (exclude_domains) |d| {
        if (d.len > 2048) {
            return bad(slot, "exclude_domains 单项超过 2,048 字节: {s}...", .{d[0..@min(80, d.len)]});
        }
        var host = d;
        if (std.mem.indexOf(u8, host, "://")) |p| host = host[p + 3 ..];
        if (host.len > 0 and host[host.len - 1] == '/') host = host[0 .. host.len - 1];
        if (std.mem.indexOfScalar(u8, host, '/') != null or std.mem.indexOfScalar(u8, host, '*') != null) {
            return bad(slot, "exclude_domains 只能是主机名或 .公共后缀（如 .gov），不能带路径或通配符: {s}", .{d});
        }
        const lowered = try asciiLower(gpa, host);
        const norm = if (std.mem.startsWith(u8, lowered, "www.")) lowered[4..] else lowered;
        try distinct.put(norm, {});
    }
    if (distinct.count() > 1000) {
        return bad(slot, "exclude_domains 去重后最多 1,000 项，收到 {d} 项", .{distinct.count()});
    }
    if (exclude_domains.len > 0) {
        try out.key("exclude_domains");
        try out.beginArray();
        for (exclude_domains) |d| try out.string(d);
        try out.endArray();
    }
    if (m.get("objective")) |ov| {
        if (ov != .null) {
            const obj = (try strictOptStr(slot, m, "objective")) orelse return bad(slot, "objective 必须是非空字符串（最多 1,000 字符）", .{});
            const len = util.runeCount(obj);
            if (len > 1000) return bad(slot, "objective 最多 1,000 字符，收到 {d}", .{len});
            try out.key("objective");
            try out.string(obj);
        }
    }
    if (try strictOptStr(slot, m, "site")) |site| {
        try out.key("site");
        try out.string(site);
    }
    if (try strictOptStr(slot, m, "published_after")) |pa| {
        try out.key("published_after");
        try out.string(pa);
    }
    try out.endObject();
}

pub fn buildKeenableFetchBody(slot: *Slot, args: util.J, out: *util.Json, keyed: bool) Fail!FetchBody {
    const gpa = slot.arena.allocator();
    const m = objOf(&args) orelse return bad(slot, "urls 是必填项：传 1 到 20 个 http/https 地址", .{});
    const raw_urls = try strictStrList(slot, gpa, m, "urls");
    if (raw_urls.len == 0) return bad(slot, "urls 是必填项：传 1 到 20 个 http/https 地址", .{});

    var urls = std.ArrayList([]const u8).empty;
    errdefer urls.deinit(gpa);
    var seen = std.StringHashMap(void).init(gpa);
    defer seen.deinit();
    for (raw_urls) |trimmed| {
        if (seen.contains(trimmed)) continue;
        try seen.put(trimmed, {});
        if (util.runeCount(trimmed) > MAX_FETCH_URL_LEN) {
            const slice = trimmed[0..@min(80, trimmed.len)];
            return bad(slot, "URL 超过 {d} 个字符: {s}...", .{ MAX_FETCH_URL_LEN, slice });
        }
        urls.append(gpa, trimmed) catch {};
    }
    const out_urls = try urls.toOwnedSlice(gpa);
    if (out_urls.len == 0) return bad(slot, "urls 是必填项：传 1 到 20 个 http/https 地址", .{});
    for (out_urls) |u| {
        netguard.parsePublicHTTPURL(u) catch |err| {
            return bad(slot, "{s}: {s}", .{ u, netguard.urlErrorMessage(err) });
        };
    }
    const limit: usize = if (keyed) MAX_FETCH_URLS_KEYED else MAX_FETCH_URLS_KEYLESS;
    if (out_urls.len > limit) {
        return bad(slot, "urls 最多 {d} 个（本轮配置下），收到 {d} 个", .{ limit, out_urls.len });
    }

    var budget: usize = DEFAULT_FETCH_MAX_CHARS;
    if (m.get("maxChars")) |mv| {
        if (mv != .null) {
            const n = getInt(m, "maxChars") orelse return bad(slot, "maxChars 必须是 ≥1 的整数", .{});
            if (n < 1) return bad(slot, "maxChars 必须是 ≥1 的整数", .{});
            budget = @intCast(n);
        }
    }
    const per = @max(1, budget / out_urls.len);

    var prompt: ?[]const u8 = null;
    if (m.get("prompt")) |pv| {
        if (pv != .null) {
            const s = (try strictOptStr(slot, m, "prompt")) orelse return bad(slot, "prompt 必须是非空字符串（最多 {d} 字符）", .{MAX_FETCH_PROMPT_CHARS});
            const len = util.runeCount(s);
            if (len > MAX_FETCH_PROMPT_CHARS) return bad(slot, "prompt 最多 {d} 字符，收到 {d}", .{ MAX_FETCH_PROMPT_CHARS, len });
            prompt = s;
        }
    }
    if (m.get("schema")) |sv| {
        if (sv != .null) {
            if (prompt != null) {
                return bad(slot, "prompt 与 schema 不能同时使用：需要纯文本答案用 prompt，需要 JSON 对象用 schema", .{});
            }
            try validateFetchSchema(slot, sv);
        }
    }

    try out.beginObject();
    try out.key("urls");
    try out.beginArray();
    for (out_urls) |u| try out.string(u);
    try out.endArray();
    try out.key("content");
    try out.beginObject();
    try out.key("max_chars");
    try out.integer(@intCast(per));
    if (prompt) |p| {
        try out.key("prompt");
        try out.string(p);
    }
    if (m.get("schema")) |sv| {
        if (sv != .null) {
            try out.key("schema");
            try out.value(sv);
        }
    }
    try out.endObject();
    try out.key("retrieval");
    try out.beginObject();
    try out.key("max_age_hours");
    try out.integer(0);
    try out.endObject();
    try out.endObject();

    return .{ .body = out.out(), .urls = out_urls };
}

pub fn validateFetchSchema(slot: *Slot, v: util.J) Fail!void {
    if (!isPlain(v)) return bad(slot, "schema 必须是 JSON Schema 对象", .{});
    const m = objOf(&v) orelse return bad(slot, "schema 必须是 JSON Schema 对象", .{});
    if (getStr(m, "type")) |t| {
        if (!std.mem.eql(u8, t, "object")) return bad(slot, "schema 根必须是 {{\"type\":\"object\"}}", .{});
    } else {
        return bad(slot, "schema 根必须是 {{\"type\":\"object\"}}", .{});
    }
    var scratch = util.Json.init(slot.arena.allocator());
    scratch.value(v) catch return bad(slot, "schema 必须是 JSON Schema 对象", .{});
    if (util.runeCount(scratch.out()) > MAX_FETCH_SCHEMA_CHARS) {
        return bad(slot, "schema 紧凑 JSON 超过 {d} 字符", .{MAX_FETCH_SCHEMA_CHARS});
    }
    if (findExternalRef(v).len != 0) {
        return bad(slot, "schema 不允许引用外部 $ref: {s}", .{findExternalRef(v)});
    }
}

pub fn findExternalRef(v: util.J) []const u8 {
    return findExternalRefInner(v);
}

fn findExternalRefInner(v: util.J) []const u8 {
    return switch (v) {
        .array => |a| blk: {
            for (a.items) |item| {
                const r = findExternalRefInner(item);
                if (r.len != 0) break :blk r;
            }
            break :blk "";
        },
        .object => |o| blk: {
            if (o.get("$ref")) |ref| {
                if (ref == .string and ref.string.len != 0 and !std.mem.startsWith(u8, ref.string, "#")) {
                    break :blk ref.string;
                }
            }
            var it = o.iterator();
            while (it.next()) |entry| {
                const r = findExternalRefInner(entry.value_ptr.*);
                if (r.len != 0) break :blk r;
            }
            break :blk "";
        },
        else => "",
    };
}

const ToolSpec = struct {
    allowed: []const []const u8,
    allowed_joined: []const u8,
};

fn toolSpecOf(tool: []const u8) ?ToolSpec {
    if (std.mem.eql(u8, tool, "exa_web_answer")) {
        return .{
            .allowed = &.{ "model", "outputSchema", "query", "systemPrompt", "userLocation" },
            .allowed_joined = "model, outputSchema, query, systemPrompt, userLocation",
        };
    }
    if (std.mem.eql(u8, tool, "exa_web_search")) {
        return .{
            .allowed = &.{ "decisions", "excludeDomains", "includeDomains", "numResults", "objective", "outputSchema", "query", "systemPrompt", "type" },
            .allowed_joined = "decisions, excludeDomains, includeDomains, numResults, objective, outputSchema, query, systemPrompt, type",
        };
    }
    if (std.mem.eql(u8, tool, "keenable_web_fetch")) {
        return .{
            .allowed = &.{ "maxChars", "prompt", "schema", "urls" },
            .allowed_joined = "maxChars, prompt, schema, urls",
        };
    }
    if (std.mem.eql(u8, tool, "keenable_web_search")) {
        return .{
            .allowed = &.{ "exclude_domains", "max_results", "objective", "published_after", "query", "site" },
            .allowed_joined = "exclude_domains, max_results, objective, published_after, query, site",
        };
    }
    return null;
}

pub fn rejectUnknownArgs(slot: *Slot, tool: []const u8, args: util.J) Fail!void {
    const spec = toolSpecOf(tool) orelse return bad(slot, "未知工具: {s}", .{tool});
    if (args != .object) return;
    const is_answer = std.mem.eql(u8, tool, "exa_web_answer");
    var it = args.object.iterator();
    while (it.next()) |entry| {
        const key = entry.key_ptr.*;
        if (is_answer and std.mem.eql(u8, key, "stream")) continue;
        var known = false;
        for (spec.allowed) |a| {
            if (std.mem.eql(u8, a, key)) {
                known = true;
                break;
            }
        }
        if (known) continue;
        if (getHint(tool, key)) |hint| {
            return bad(slot, "{s} 不是 {s} 的参数：{s}", .{ key, tool, hint });
        }
        return bad(slot, "参数 \"{s}\" 不是 {s} 的参数；可用参数: {s}", .{ key, tool, spec.allowed_joined });
    }
}

fn joinOwned(gpa: std.mem.Allocator, items: []const []const u8, sep: []const u8) ![]const u8 {
    var out = std.ArrayList(u8).empty;
    for (items, 0..) |it, i| {
        if (i != 0) try out.appendSlice(gpa, sep);
        try out.appendSlice(gpa, it);
    }
    return out.toOwnedSlice(gpa);
}

fn getHint(tool: []const u8, key: []const u8) ?[]const u8 {
    if (std.mem.eql(u8, tool, "exa_web_search")) {
        if (std.mem.eql(u8, key, "userLocation")) return "exa_web_search 不接收 userLocation：检索本地化请把城市或地区写进 query，或改在 exa_web_answer 上用 userLocation";
        if (std.mem.eql(u8, key, "contents")) return "检索正文选项已由后台固定为 highlights：需要逐字全文请用 keenable_web_fetch";
        if (std.mem.eql(u8, key, "category")) return "category 已标记为 legacy：推荐用自然语言描述页面类型（如「官方博客」「研究论文」「新闻」）。若仍需用 category: 语法，支持 company、publication、news、personal site、financial report、people";
        if (std.mem.eql(u8, key, "startPublishedDate")) return "不支持发布日期过滤：会漏掉没有发布时间的页面。取近期请用 keenable_web_search 的 published_after（支持 7d 这类相对区间），或把时间范围写进 query";
        if (std.mem.eql(u8, key, "endPublishedDate")) return "不支持发布日期过滤：会漏掉没有发布时间的页面。取近期请用 keenable_web_search 的 published_after（支持 7d 这类相对区间），或把时间范围写进 query";
        if (std.mem.eql(u8, key, "moderation")) return "内容过滤已固定关闭";
        if (std.mem.eql(u8, key, "additionalQueries")) return "additionalQueries 只用于 deep 系列检索，本层只开放 auto 与 lite";
    }
    if (std.mem.eql(u8, tool, "keenable_web_search")) {
        if (std.mem.eql(u8, key, "snippet_max_length")) return "摘要长度已固定，无需设置";
        if (std.mem.eql(u8, key, "published_before")) return "只支持取近期（published_after），不支持发布时间上界";
        if (std.mem.eql(u8, key, "mode")) return "检索模式未开放：始终按 pro 检索（realtime 是独立计费 SKU）";
        if (std.mem.eql(u8, key, "moderation")) return "内容审核未开放：默认不审核";
        if (std.mem.eql(u8, key, "query_time")) return "索引快照时间未开放：只支持 published_after 取近期";
        if (std.mem.eql(u8, key, "acquired_after") or std.mem.eql(u8, key, "acquired_before")) return "索引收录时间过滤未开放：只支持 published_after";
    }
    if (std.mem.eql(u8, tool, "keenable_web_fetch")) {
        if (std.mem.eql(u8, key, "links")) return "不提供页面链接与图片列表；要发现链接请用检索工具";
        if (std.mem.eql(u8, key, "images")) return "不提供页面链接与图片列表；要发现链接请用检索工具";
        if (std.mem.eql(u8, key, "maxAgeHours")) return "始终实时读取源站，不接受缓存时效设置";
    }
    return null;
}

// ---- keenable fetch result mapping ----

pub const SingleFetchPage = struct {
    title: []const u8,
    markdown: []const u8,
};

pub fn extractSingleFetchPage(slot: *Slot, v: util.J, link: []const u8) Fail!SingleFetchPage {
    const gpa = slot.arena.allocator();
    if (!isPlain(v)) return bad(slot, "读取服务响应结构异常", .{});
    const results = getArray(&v.object, "results") orelse &[_]util.J{};
    const errs = getArray(&v.object, "errors") orelse &[_]util.J{};
    if (results.len == 0) {
        if (errs.len > 0) {
            return bad(slot, "没有读到内容: {s}", .{formatTopLevelError(gpa, errs[0])});
        }
        return bad(slot, "没有读到内容: {s}", .{link});
    }
    const urls = [_][]const u8{link};
    var norm_map = std.StringHashMap([]const u8).init(gpa);
    defer norm_map.deinit();
    const key = try gpa.dupe(u8, util.trim(try asciiLower(gpa, link)));
    try norm_map.put(key, link);
    const want = matchWantURL(gpa, results[0], 0, &urls, &norm_map);
    const page = try fetchPage(slot, results[0], want);
    const title = if (page.meta == .object) (getStr(&page.meta.object, "title") orelse "") else "";
    return .{ .title = title, .markdown = page.markdown };
}

pub fn keenableFetchResultJson(
    slot: *Slot,
    v: util.J,
    urls: []const []const u8,
    out: *util.Json,
) Fail!void {
    const gpa = slot.arena.allocator();
    if (!isPlain(v)) return bad(slot, "读取服务响应结构异常", .{});
    const results = getArray(&v.object, "results") orelse &[_]util.J{};
    const errs = getArray(&v.object, "errors") orelse &[_]util.J{};

    if (results.len == 0) {
        if (errs.len > 0) {
            return bad(slot, "没有读到内容: {s}", .{formatTopLevelError(gpa, errs[0])});
        }
        const joined = try joinUrls(gpa, urls);
        return bad(slot, "没有读到内容: {s}", .{joined});
    }

    var norm_map = std.StringHashMap([]const u8).init(gpa);
    defer norm_map.deinit();
    for (urls) |want| {
        const key = try gpa.dupe(u8, util.trim(try asciiLower(gpa, want)));
        if (!norm_map.contains(key)) try norm_map.put(key, want);
    }

    if (urls.len == 1 and results.len == 1 and errs.len == 0) {
        const want = matchWantURL(gpa, results[0], 0, urls, &norm_map);
        const p = try fetchPage(slot, results[0], want);
        try out.beginObject();
        try out.key("success");
        try out.boolean(true);
        try out.key("data");
        try out.beginObject();
        try out.key("markdown");
        try out.string(p.markdown);
        try out.key("metadata");
        try out.value(p.meta);
        try out.endObject();
        try out.endObject();
        return;
    }

    var pages = std.ArrayList([]const u8).empty;
    var err_msgs = std.ArrayList([]const u8).empty;
    var ok_count: usize = 0;
    var last_err: ?[]const u8 = null;

    for (results, 0..) |raw, i| {
        const want = matchWantURL(gpa, raw, i, urls, &norm_map);
        const page = fetchPage(slot, raw, want) catch null;
        if (page) |p| {
            ok_count += 1;
            var page_j = util.Json.init(gpa);
            try page_j.beginObject();
            try page_j.key("url");
            try page_j.string(p.url);
            try page_j.key("markdown");
            try page_j.string(p.markdown);
            try page_j.key("metadata");
            try page_j.value(p.meta);
            try page_j.endObject();
            try pages.append(gpa, try gpa.dupe(u8, page_j.out()));
        } else {
            const msg = if (slot.failure) |f| f.message else "读取结果结构异常";
            last_err = msg;
            try err_msgs.append(gpa, msg);
            var entry_obj = std.json.ObjectMap.empty;
            try entry_obj.put(gpa, "url", .{ .string = want });
            try entry_obj.put(gpa, "error", .{ .string = msg });
            if (isPlain(raw)) {
                if (getStr(&raw.object, "status")) |st| {
                    if (st.len != 0) try entry_obj.put(gpa, "status", .{ .string = st });
                }
                if (raw.object.get("error")) |re| {
                    if (re != .null) try entry_obj.put(gpa, "error", re);
                }
            }
            var entry = util.Json.init(gpa);
            try entry.value(.{ .object = entry_obj });
            try pages.append(gpa, try gpa.dupe(u8, entry.out()));
        }
    }

    if (urls.len == 1 and pages.items.len == 1 and ok_count == 0) {
        if (last_err) |msg| return bad(slot, "{s}", .{msg});
    }
    for (errs) |e| try err_msgs.append(gpa, formatTopLevelError(gpa, e));
    if (ok_count == 0) {
        if (err_msgs.items.len > 0) {
            return bad(slot, "{s}", .{try joinOwned(gpa, err_msgs.items, "; ")});
        }
        const joined = try joinUrls(gpa, urls);
        return bad(slot, "没有读到内容: {s}", .{joined});
    }

    try out.beginObject();
    try out.key("success");
    try out.boolean(true);
    try out.key("data");
    try out.beginObject();
    try out.key("pages");
    try out.beginArray();
    for (pages.items) |p| try out.raw(p);
    try out.endArray();
    if (errs.len > 0) {
        try out.key("errors");
        try out.beginArray();
        for (errs) |e| try out.value(e);
        try out.endArray();
    }
    try out.endObject();
    try out.endObject();
}

const Page = struct {
    url: []const u8,
    markdown: []const u8,
    meta: util.J,
};

fn upstreamPageError(gpa: std.mem.Allocator, r: util.J) []const u8 {
    if (r != .object) return "";
    const e = r.object.get("error") orelse return "";
    if (e == .string) return util.trim(e.string);
    if (e != .object) return "";
    const code = getStr(&e.object, "code") orelse "";
    const msg = getStr(&e.object, "message") orelse "";
    if (code.len != 0 and msg.len != 0)
        return gpa.print("{s}: {s}", .{ code, msg }) catch code;
    return if (msg.len != 0) msg else code;
}

fn fetchPage(slot: *Slot, raw: util.J, want: []const u8) Fail!Page {
    const gpa = slot.arena.allocator();
    if (!isPlain(raw)) return bad(slot, "读取结果结构异常: {s}", .{want});
    const text = getStr(&raw.object, "content") orelse "";
    if (util.trim(text).len == 0) {
        const msg = upstreamPageError(gpa, raw);
        const full = if (msg.len != 0)
            try gpa.print("{s}: {s}", .{ msg, want })
        else
            try gpa.print("页面没有正文: {s}", .{want});
        return bad(slot, "{s}", .{full});
    }
    var meta = std.json.ObjectMap.empty;
    try meta.put(gpa, "sourceURL", .{ .string = want });
    try meta.put(gpa, "backend", .{ .string = "keenable" });
    for ([_][]const u8{ "title", "author", "published_at", "favicon" }) |k| {
        if (getStr(&raw.object, k)) |v| {
            if (v.len != 0) try meta.put(gpa, k, .{ .string = v });
        }
    }
    if (getStr(&raw.object, "url")) |u| {
        if (u.len != 0) {
            try meta.put(gpa, "finalUrl", .{ .string = u });
            if (!netguard.samePage(want, u)) try meta.put(gpa, "wrongPage", .{ .bool = true });
        }
    }
    for ([_][]const u8{ "truncated", "total_chars", "stale", "structured", "answer_error" }) |k| {
        if (raw.object.get(k)) |v| try meta.put(gpa, k, v);
    }
    return .{ .url = want, .markdown = text, .meta = .{ .object = meta } };
}

pub fn formatTopLevelError(gpa: std.mem.Allocator, v: util.J) []const u8 {
    switch (v) {
        .string => |s| return s,
        .object => |o| {
            const code = getStr(&o, "code") orelse "";
            const msg = getStr(&o, "message") orelse "";
            const err_s = getStr(&o, "error") orelse "";
            if (code.len != 0 and msg.len != 0) {
                return gpa.print("{s}: {s}", .{ code, msg }) catch code;
            }
            if (msg.len != 0) return msg;
            if (err_s.len != 0) return err_s;
            if (code.len != 0) return code;
            var j = util.Json.init(gpa);
            j.value(v) catch return "[object Object]";
            return j.out();
        },
        else => {
            var j = util.Json.init(gpa);
            j.value(v) catch return "";
            return j.out();
        },
    }
}

fn joinUrls(gpa: std.mem.Allocator, urls: []const []const u8) ![]const u8 {
    var out = std.ArrayList(u8).empty;
    for (urls, 0..) |u, i| {
        if (i != 0) try out.appendSlice(gpa, ", ");
        try out.appendSlice(gpa, u);
    }
    return out.toOwnedSlice(gpa);
}

fn matchWantURL(gpa: std.mem.Allocator, raw: util.J, idx: usize, urls: []const []const u8, norm_map: *std.StringHashMap([]const u8)) []const u8 {
    if (isPlain(raw)) {
        if (getStr(&raw.object, "url")) |u| {
            if (u.len != 0) {
                const key = util.trim(asciiLower(gpa, u) catch u);
                if (norm_map.get(key)) |want| return want;
                for (urls) |want| {
                    if (netguard.samePage(want, u)) return want;
                }
            }
        }
    }
    return if (idx < urls.len) urls[idx] else "";
}
