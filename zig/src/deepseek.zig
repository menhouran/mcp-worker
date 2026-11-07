const std = @import("std");
const util = @import("util.zig");
const slot_mod = @import("slot.zig");
const Slot = slot_mod.Slot;
const tools = @import("tools.zig");
const netguard = @import("netguard.zig");

const DS_DEFAULT_COUNT = 10;
const DS_MAX_COUNT = 50;
const DS_QUERY_RUNES = 128;
const DS_SNIPPET_RUNES = 200;
const DS_SUMMARY_RUNES = 800;
const DS_CONTENT_RUNES = 4000;
const DS_FETCH_URL_MAX = 8192;
const DS_MAX_RERANK = 3.0;

const Obj = std.json.ObjectMap;

// 业务失败走 setFailure 后返回 error.Fail；其余错误向上传播，不被吞成业务失败。
const Fail = tools.Fail || error{ OutOfMemory, UnexpectedJsonToken, NoSpaceLeft, UnbalancedJson, NoKeys };

fn badDs(s: *Slot, message: []const u8, status: u16, code: []const u8) Fail!void {
    s.setFailure(message, status, code);
}

fn getStr(m: *const Obj, key: []const u8) ?[]const u8 {
    const v = m.get(key) orelse return null;
    return switch (v) {
        .string => |s| s,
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

fn getNumber(m: *const Obj, key: []const u8) ?f64 {
    const v = m.get(key) orelse return null;
    return switch (v) {
        .integer => |n| @floatFromInt(n),
        .float => |f| f,
        else => null,
    };
}

pub const DSFilters = struct {
    include_domains: [][]const u8,
    exclude_domains: [][]const u8,
    start_published: []const u8,
    end_published: []const u8,
};

pub const ParsedQuery = struct {
    cleaned: []const u8,
    filters: DSFilters,
};

pub fn prepare(s: *Slot) Fail!void {
    if (s.ds_root != .object) {
        try badDs(s, "请求体必须是 JSON 对象", 400, "invalid_json");
        return error.Fail;
    }
    const m: *const Obj = &s.ds_root.object;
    if (s.route == .ds_fetch) {
        try prepareFetch(s, m);
    } else {
        try prepareSearch(s, m);
    }
}

fn prepareSearch(slot: *Slot, m: *const Obj) Fail!void {
    const query = getStr(m, "query") orelse {
        try badDs(slot, "query 不能为空", 400, "invalid_query");
        return error.Fail;
    };
    const trimmed_query = util.trim(query);
    if (trimmed_query.len == 0) {
        try badDs(slot, "query 不能为空", 400, "invalid_query");
        return error.Fail;
    }
    if (util.runeCount(trimmed_query) > DS_QUERY_RUNES) {
        try badDs(slot, "query 超过 128 个字符", 400, "invalid_query");
        return error.Fail;
    }
    var count: i64 = DS_DEFAULT_COUNT;
    if (m.get("count")) |cv| {
        if (cv == .integer) {
            count = cv.integer;
        } else if (cv == .float) {
            const f = cv.float;
            if (std.math.isFinite(f)) count = @intFromFloat(@trunc(f));
        }
    }
    if (count < 1) count = 1;
    if (count > DS_MAX_COUNT) count = DS_MAX_COUNT;
    const need_content_v = m.get("need_content") orelse .null;
    const need_content = need_content_v == .bool and need_content_v.bool;

    const parsed = dsParseQuery(slot.arena.allocator(), trimmed_query);
    if (util.trim(parsed.cleaned).len == 0) {
        try badDs(slot, "query 去掉站内过滤后为空", 400, "invalid_query");
        return error.Fail;
    }

    var body = util.Json.init(slot.arena.allocator());
    try body.beginObject();
    try body.key("query");
    try body.string(parsed.cleaned);
    try body.key("numResults");
    try body.integer(count);
    try body.key("type");
    try body.string("lite");
    try body.key("moderation");
    try body.boolean(false);
    try body.key("contents");
    try body.beginObject();
    try body.key("highlights");
    try body.boolean(true);
    if (need_content) {
        try body.key("text");
        try body.beginObject();
        try body.key("maxCharacters");
        try body.integer(DS_CONTENT_RUNES);
        try body.endObject();
    }
    try body.endObject();
    if (parsed.filters.include_domains.len > 0) {
        try body.key("includeDomains");
        try body.beginArray();
        for (parsed.filters.include_domains) |d| try body.string(d);
        try body.endArray();
    }
    if (parsed.filters.exclude_domains.len > 0) {
        try body.key("excludeDomains");
        try body.beginArray();
        for (parsed.filters.exclude_domains) |d| try body.string(d);
        try body.endArray();
    }
    if (parsed.filters.start_published.len != 0) {
        try body.key("startPublishedDate");
        try body.string(parsed.filters.start_published);
    }
    if (parsed.filters.end_published.len != 0) {
        try body.key("endPublishedDate");
        try body.string(parsed.filters.end_published);
    }
    try body.endObject();

    const keys = try util.envKeys(slot.env, "EXA_API_KEY", slot.arena.allocator());
    if (keys.len == 0) {
        try badDs(slot, "上游请求失败：未找到有效的密钥: EXA_API_KEY", 502, "upstream_error");
        return error.Fail;
    }
    slot.makePlan(.{
        .prefix = .exa,
        .url = "https://api.exa.ai/search",
        .body = body.out(),
        .timeout_ms = 30_000,
        .max_attempts = 3,
        .pre_exec_only = false,
        .retry_same_key_429 = keys.len <= 1,
    }) catch |err| switch (err) {
        error.BusyProbe => {
            if (slot.shared.pool.cachedCooldownErr(keys)) |ce| {
                const status: u16 = if (ce.status == 402) 402 else if (ce.status == 429) 429 else 502;
                const code = if (ce.status == 402) "insufficient_quota" else if (ce.status == 429) "rate_limit_exceeded" else if (ce.status == 401 or ce.status == 403) "upstream_auth" else "upstream_error";
                try badDs(slot, ce.message, status, code);
            } else {
                try badDs(slot, "上游密钥均在冷却中，请稍后重试: EXA_API_KEY", 429, "rate_limit_exceeded");
            }
            return error.Fail;
        },
        else => |e| return e,
    };
    slot.tool = .ds_search;
    slot.ds_need_content = need_content;
}

fn prepareFetch(slot: *Slot, m: *const Obj) Fail!void {
    const link_v = m.get("url") orelse {
        try badDs(slot, "url 不能为空", 400, "invalid_url");
        return error.Fail;
    };
    if (link_v != .string) {
        try badDs(slot, "url 不能为空", 400, "invalid_url");
        return error.Fail;
    }
    const link = util.trim(link_v.string);
    if (link.len == 0) {
        try badDs(slot, "url 不能为空", 400, "invalid_url");
        return error.Fail;
    }
    if (util.runeCount(link) > DS_FETCH_URL_MAX) {
        try badDs(slot, "url 超过 8192 个字符", 400, "invalid_url");
        return error.Fail;
    }
    netguard.parsePublicHTTPURL(link) catch |err| {
        try badDs(slot, netguard.urlErrorMessage(err), 400, "invalid_url");
        return error.Fail;
    };

    const keys = try util.envKeys(slot.env, "KN_API_KEY", slot.arena.allocator());
    const keyed = keys.len > 0;
    var args_obj: Obj = std.json.ObjectMap.empty;
    var urls_arr: std.json.Array = .init(slot.arena.allocator());
    try urls_arr.append(.{ .string = link });
    try args_obj.put(slot.arena.allocator(), "urls", .{ .array = urls_arr });
    const args_j: util.J = .{ .object = args_obj };

    var body = util.Json.init(slot.arena.allocator());
    const fb = try tools.buildKeenableFetchBody(slot, args_j, &body, keyed);

    const url = if (keyed)
        "https://api.keenable.ai/v1/fetch"
    else
        "https://api.keenable.ai/v1/fetch/public";
    const extra: []const util.HeaderPair = if (keyed)
        &.{}
    else
        &.{.{ .k = "X-Keenable-Title", .v = "mcp-worker" }};

    slot.makePlan(.{
        .prefix = .keen,
        .url = url,
        .extra_headers = extra,
        .body = body.out(),
        .timeout_ms = 90_000,
        .max_attempts = if (keyed) 3 else 1,
        .pre_exec_only = false,
        .keyless = !keyed,
        .retry_same_key_429 = !keyed or keys.len <= 1,
    }) catch |err| switch (err) {
        error.BusyProbe => {
            if (slot.shared.pool.cachedCooldownErr(keys)) |ce| {
                const status: u16 = if (ce.status == 402) 402 else if (ce.status == 429) 429 else 502;
                const code = if (ce.status == 402) "insufficient_quota" else if (ce.status == 429) "rate_limit_exceeded" else if (ce.status == 401 or ce.status == 403) "upstream_auth" else "upstream_error";
                try badDs(slot, ce.message, status, code);
            } else {
                try badDs(slot, "上游密钥均在冷却中，请稍后重试: KN_API_KEY", 429, "rate_limit_exceeded");
            }
            return error.Fail;
        },
        else => |e| return e,
    };
    slot.tool = .ds_fetch;
    slot.keen_urls = fb.urls;
    slot.ds_link = link;
}

pub fn onSuccess(slot: *Slot, upstream: []const u8) Fail!void {
    const parsed = std.json.parseFromSliceLeaky(util.J, slot.arena.allocator(), upstream, .{
        .allocate = .alloc_always,
    }) catch {
        try badDs(slot, "检索响应结构异常", 502, "upstream_error");
        return error.Fail;
    };
    if (slot.tool == .ds_search) {
        var out = util.Json.init(slot.arena.allocator());
        try out.beginObject();
        try out.key("results");
        try out.beginArray();
        try appendSearchResults(slot, parsed, slot.ds_need_content, &out);
        try out.endArray();
        try out.endObject();
        slot.ds_result = out.out();
    } else {
        const page = try tools.extractSingleFetchPage(slot, parsed, slot.ds_link);
        if (util.trim(page.markdown).len == 0) {
            const gpa = slot.arena.allocator();
            try badDs(slot, try gpa.print("未取到可用正文：{s}", .{slot.ds_link}), 404, "content_unavailable");
            return error.Fail;
        }
        var out = util.Json.init(slot.arena.allocator());
        try out.beginObject();
        try out.key("title");
        try out.string(page.title);
        try out.key("content");
        try out.string(page.markdown);
        try out.endObject();
        slot.ds_result = out.out();
    }
}

pub fn appendSearchResults(
    slot: *Slot,
    upstream: util.J,
    need_content: bool,
    out: *util.Json,
) Fail!void {
    const gpa = slot.arena.allocator();
    if (upstream != .object) {
        try badDs(slot, "检索响应结构异常", 502, "upstream_error");
        return error.Fail;
    }
    const results = getArray(&upstream.object, "results") orelse &[_]util.J{};
    for (results) |item| {
        if (item != .object) continue;
        const link = getStr(&item.object, "url") orelse "";
        const trimmed_link = util.trim(link);
        if (trimmed_link.len == 0) continue;
        const highlights_v = item.object.get("highlights") orelse continue;
        if (highlights_v != .array) continue;
        var highlights = std.ArrayList([]const u8).empty;
        for (highlights_v.array.items) |h| {
            if (h != .string) continue;
            if (util.trim(h.string).len == 0) continue;
            highlights.append(gpa, h.string) catch {};
        }
        if (highlights.items.len == 0) continue;

        const host = dsHostOf(gpa, trimmed_link);
        const raw_title = getStr(&item.object, "title") orelse "";
        const title = if (util.trim(raw_title).len != 0) raw_title else host;
        const snippet = truncateRunesAlloc(gpa, try util.collapseSpace(highlights.items[0], gpa), DS_SNIPPET_RUNES);
        const joined = try joinOwned(gpa, highlights.items, " ");
        const summary_full = try util.collapseSpace(joined, gpa);
        const summary_tr = truncateRunesAlloc(gpa, summary_full, DS_SUMMARY_RUNES);
        const summary = if (summary_tr.len != 0) summary_tr else snippet;

        const published_v = item.object.get("publishedDate") orelse .null;
        const published: ?[]const u8 = if (published_v == .string and util.trim(published_v.string).len != 0)
            published_v.string
        else
            null;

        const content_value: []const u8 = blk: {
            if (need_content) {
                if (item.object.get("text")) |tv| {
                    if (tv == .string and util.trim(tv.string).len != 0) {
                        break :blk truncateRunesAlloc(gpa, tv.string, DS_CONTENT_RUNES);
                    }
                }
            }
            break :blk "";
        };

        try out.beginObject();
        try out.key("title");
        try out.string(title);
        try out.key("url");
        try out.string(trimmed_link);
        try out.key("snippet");
        try out.string(snippet);
        try out.key("summary");
        try out.string(summary);
        try out.key("content");
        try out.string(content_value);
        try out.key("site_name");
        try out.string(host);
        try out.key("site_icon");
        try out.nullValue();
        try out.key("date");
        if (published) |p| try out.string(p) else try out.nullValue();
        try out.key("rerank_score");
        try out.float(dsRerank(getNumber(&item.object, "score")));
        try out.key("authority");
        try out.integer(-1);
        try out.endObject();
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

pub fn dsParseQuery(gpa: std.mem.Allocator, raw: []const u8) ParsedQuery {
    var include = std.ArrayList([]const u8).empty;
    var exclude = std.ArrayList([]const u8).empty;
    var kept = std.ArrayList([]const u8).empty;
    var start_pub: []const u8 = "";
    var end_pub: []const u8 = "";
    const toks = dsSplitQueryAlloc(gpa, raw);
    for (toks) |tok| {
        const lower = asciiLowerCopy(gpa, tok);
        if (std.mem.startsWith(u8, lower, "-site:")) {
            if (dsDomain(gpa, tok["-site:".len..])) |d| {
                exclude.append(gpa, d) catch {};
                continue;
            }
        } else if (std.mem.startsWith(u8, lower, "site:")) {
            if (dsDomain(gpa, tok["site:".len..])) |d| {
                include.append(gpa, d) catch {};
                continue;
            }
        } else if (std.mem.startsWith(u8, lower, "after:")) {
            if (dsDateBound(gpa, tok["after:".len..])) |d| {
                start_pub = d;
                continue;
            }
        } else if (std.mem.startsWith(u8, lower, "before:")) {
            if (dsDateBound(gpa, tok["before:".len..])) |d| {
                end_pub = d;
                continue;
            }
        }
        kept.append(gpa, tok) catch {};
    }
    return .{
        .cleaned = joinOwned(gpa, kept.items, " ") catch "",
        .filters = .{
            .include_domains = include.toOwnedSlice(gpa) catch &[0][]const u8{},
            .exclude_domains = exclude.toOwnedSlice(gpa) catch &[0][]const u8{},
            .start_published = start_pub,
            .end_published = end_pub,
        },
    };
}

pub fn dsSplitQueryAlloc(gpa: std.mem.Allocator, q: []const u8) [][]const u8 {
    var tokens = std.ArrayList([]const u8).empty;
    var start: usize = 0;
    var in_quote = false;
    var i: usize = 0;
    while (i < q.len) : (i += 1) {
        const c = q[i];
        if (c == '"') {
            in_quote = !in_quote;
            continue;
        }
        if (!in_quote and (c == ' ' or c == '\t' or c == '\n' or c == '\r' or c == 0x0c)) {
            if (i > start) {
                tokens.append(gpa, q[start..i]) catch {};
                start = i + 1;
            } else {
                start = i + 1;
            }
        }
    }
    if (start < q.len) tokens.append(gpa, q[start..]) catch {};
    return tokens.toOwnedSlice(gpa) catch &[0][]const u8{};
}

fn asciiLowerCopy(gpa: std.mem.Allocator, s: []const u8) []const u8 {
    const out = gpa.alloc(u8, s.len) catch return s;
    for (s, 0..) |c, i| out[i] = if (c >= 'A' and c <= 'Z') c + 32 else c;
    return out;
}

pub fn dsDomain(gpa: std.mem.Allocator, raw: []const u8) ?[]const u8 {
    var s = util.trim(raw);
    if (s.len == 0) return null;
    if (std.mem.indexOf(u8, s, "://")) |p| {
        const rest = s[p + 3 ..];
        var end = rest.len;
        for (rest, 0..) |c, i| {
            if (c == '/' or c == '?' or c == '#') {
                end = i;
                break;
            }
        }
        var auth = rest[0..end];
        if (std.mem.indexOfScalar(u8, auth, '@')) |at| auth = auth[at + 1 ..];
        s = auth;
    }
    if (std.mem.indexOfAny(u8, s, "/?#")) |i| s = s[0..i];
    const lowered = asciiLowerCopy(gpa, util.trim(s));
    const no_www = if (std.mem.startsWith(u8, lowered, "www.")) lowered[4..] else lowered;
    if (no_www.len == 0) return null;
    for (no_www) |c| {
        if (c == ' ' or c == '\t' or c == '\n' or c == '\r' or c == 0x0c) return null;
    }
    return no_www;
}

pub fn dsDateBound(gpa: std.mem.Allocator, raw: []const u8) ?[]const u8 {
    const s = util.trim(raw);
    if (s.len == 4) {
        if (isDigits(s)) {
            const written = gpa.print("{s}-01-01T00:00:00.000Z", .{s}) catch return null;
            return written;
        }
    }
    if (s.len == 7 and s[4] == '-') {
        if (isDigits(s[0..4]) and isDigits(s[5..7])) {
            const m = std.fmt.parseInt(u8, s[5..7], 10) catch return null;
            if (m < 1 or m > 12) return null;
            const written = gpa.print("{s}-01T00:00:00.000Z", .{s}) catch return null;
            return written;
        }
    }
    if (s.len == 10 and s[4] == '-' and s[7] == '-') {
        if (isDigits(s[0..4]) and isDigits(s[5..7]) and isDigits(s[8..10])) {
            const y = std.fmt.parseInt(u16, s[0..4], 10) catch return null;
            const m = std.fmt.parseInt(u8, s[5..7], 10) catch return null;
            const d = std.fmt.parseInt(u8, s[8..10], 10) catch return null;
            if (m < 1 or m > 12 or d < 1 or d > daysInMonth(y, m)) return null;
            const written = gpa.print("{s}T00:00:00.000Z", .{s}) catch return null;
            return written;
        }
    }
    return null;
}

fn isDigits(s: []const u8) bool {
    if (s.len == 0) return false;
    for (s) |c| if (c < '0' or c > '9') return false;
    return true;
}

fn daysInMonth(y: u16, m: u8) u8 {
    return switch (m) {
        1, 3, 5, 7, 8, 10, 12 => 31,
        4, 6, 9, 11 => 30,
        2 => if ((y % 4 == 0 and y % 100 != 0) or y % 400 == 0) @as(u8, 29) else 28,
        else => 0,
    };
}

pub fn dsHostOf(gpa: std.mem.Allocator, raw: []const u8) []const u8 {
    const scheme_end = std.mem.indexOf(u8, raw, "://") orelse return "";
    const rest = raw[scheme_end + 3 ..];
    var end = rest.len;
    for (rest, 0..) |c, i| {
        if (c == '/' or c == '?' or c == '#') {
            end = i;
            break;
        }
    }
    var auth = rest[0..end];
    if (std.mem.indexOfScalar(u8, auth, '@')) |at| auth = auth[at + 1 ..];
    if (std.mem.indexOfScalar(u8, auth, ']')) |close| {
        if (close + 1 < auth.len and auth[close + 1] == ':') auth = auth[0 .. close + 1];
    } else if (std.mem.lastIndexOfScalar(u8, auth, ':')) |colon| {
        auth = auth[0..colon];
    }
    // The caller passes an arena-owned string; lowercase it in place is not
    // possible, so build a copy into the same allocation size.
    const lowered = gpa.alloc(u8, auth.len) catch return "";
    for (auth, 0..) |c, i| lowered[i] = if (c >= 'A' and c <= 'Z') c + 32 else c;
    const no_www = if (std.mem.startsWith(u8, lowered, "www.")) lowered[4..] else lowered;
    return no_www;
}

pub fn dsRerank(v: ?f64) f64 {
    const n = v orelse return 0;
    if (!std.math.isFinite(n)) return 0;
    var score = n * DS_MAX_RERANK;
    if (score < 0) score = 0;
    if (score > DS_MAX_RERANK) score = DS_MAX_RERANK;
    return @round(score * 100) / 100;
}

pub fn truncateRunesAlloc(gpa: std.mem.Allocator, s: []const u8, max: usize) []const u8 {
    _ = gpa;
    if (max == 0) return "";
    if (util.runeCount(s) <= max) return s;
    var n: usize = 0;
    var i: usize = 0;
    while (i < s.len) {
        if (n == max) return s[0..i];
        i += utf8Len(s[i]);
        n += 1;
    }
    return s;
}

fn utf8Len(b: u8) usize {
    if (b < 0x80) return 1;
    if (b >> 5 == 0b110) return 2;
    if (b >> 4 == 0b1110) return 3;
    if (b >> 3 == 0b11110) return 4;
    return 1;
}
