const std = @import("std");
const util = @import("util.zig");

pub const Prefix = enum { exa, keen };

pub fn prefixName(prefix: Prefix) []const u8 {
    return switch (prefix) {
        .exa => "EXA_API_KEY",
        .keen => "KN_API_KEY",
    };
}

pub const FetchResult = struct {
    ok: bool,
    status: u32,
    headers: []const util.HeaderPair,
    body: []const u8,
    err: ?[]const u8,
    retry_after_ms: u64,
};

pub const CooldownErr = struct {
    status: u16,
    message: []u8,
};

pub fn isAuth(res: FetchResult) bool {
    return res.status == 401 or res.status == 402 or res.status == 403;
}

// These statuses are rejected before upstream execution, so rotating keys
// cannot cause double billing.
pub fn isPreExec(res: FetchResult) bool {
    return isAuth(res) or res.status == 429;
}

pub fn isRetryable(res: FetchResult) bool {
    if (res.err != null) return true;
    return isAuth(res) or res.status == 408 or res.status == 429 or res.status >= 500;
}

pub fn parseRetryAfterMs(headers: []const util.HeaderPair, body: []const u8, gpa: std.mem.Allocator) u64 {
    if (headerSeconds(headers, "retry-after")) |secs| {
        if (secs > 0) return secs * 1000;
    }
    const parsed = std.json.parseFromSliceLeaky(std.json.Value, gpa, body, .{
        .allocate = .alloc_always,
    }) catch return 0;
    if (parsed != .object) return 0;
    if (parsed.object.get("retry_after_seconds")) |v| {
        return switch (v) {
            .integer => |n| if (n > 0) @intCast(n * 1000) else 0,
            .float => |f| if (f > 0 and std.math.isFinite(f)) @intFromFloat(f * 1000) else 0,
            else => 0,
        };
    }
    return 0;
}

fn headerSeconds(headers: []const util.HeaderPair, name: []const u8) ?u64 {
    const raw = util.header(headers, name) orelse return null;
    const trimmed = util.trim(raw);
    if (trimmed.len == 0) return null;
    var n: u64 = 0;
    for (trimmed) |c| {
        if (c < '0' or c > '9') return null;
        n = n * 10 + (c - '0');
        if (n > 10_000_000) return null;
    }
    if (n == 0) return null;
    return n;
}

pub const KeyRef = struct {
    key: []const u8,
    idx: usize,
    probe: bool,
};

pub const PlanOpts = struct {
    prefix: Prefix,
    url: []const u8,
    extra_headers: []const util.HeaderPair = &.{},
    body: []const u8 = "",
    timeout_ms: u32 = 30_000,
    max_attempts: usize = 3,
    pre_exec_only: bool = false,
    keyless: bool = false,
    retry_same_key_429: bool = false,
};

pub const Plan = struct {
    prefix: Prefix,
    keys: [][]const u8,
    order: []KeyRef,
    max_attempts: usize,
    pre_exec_only: bool,
    keyless: bool,
    retry_same_key_429: bool,
    used_probe: bool = false,
    results: []?FetchResult,
    retry_slot: usize = std.math.maxInt(usize),
    retry_emitted: []bool,
    url: []const u8,
    extra_headers: []const util.HeaderPair,
    body: []const u8,
    timeout_ms: u32,

    pub fn attemptCount(self: *const Plan) usize {
        return self.max_attempts;
    }
};

pub const Pool = struct {
    gpa: std.mem.Allocator,
    exa_cursor: usize = 0,
    kn_cursor: usize = 0,
    dead: std.StringHashMap(i64),
    last_err: std.StringHashMap(CooldownErr),
    probing: [2]bool = @splat(false),

    pub fn init(gpa: std.mem.Allocator) Pool {
        return .{
            .gpa = gpa,
            .dead = std.StringHashMap(i64).init(gpa),
            .last_err = std.StringHashMap(CooldownErr).init(gpa),
            .probing = @splat(false),
        };
    }

    pub fn deinit(self: *Pool) void {
        var dit = self.dead.keyIterator();
        while (dit.next()) |k| self.gpa.free(k.*);
        self.dead.deinit();
        var eit = self.last_err.iterator();
        while (eit.next()) |entry| {
            self.gpa.free(entry.key_ptr.*);
            if (entry.value_ptr.message.len != 0) self.gpa.free(entry.value_ptr.message);
        }
        self.last_err.deinit();
    }

    pub fn releaseProbe(self: *Pool, prefix: Prefix) void {
        self.probing[@backingInt(prefix)] = false;
    }

    fn cursor(self: *const Pool, prefix: Prefix) usize {
        return switch (prefix) {
            .exa => self.exa_cursor,
            .keen => self.kn_cursor,
        };
    }

    fn nearestExpiryIdx(self: *const Pool, keys: []const []const u8) usize {
        var best_idx: usize = 0;
        var best_until: i64 = self.deadUntil(keys[0]) orelse 0;
        for (1..keys.len) |k| {
            const until = self.deadUntil(keys[k]) orelse 0;
            if (until < best_until) {
                best_until = until;
                best_idx = k;
            }
        }
        return best_idx;
    }

    pub fn cachedCooldownErr(self: *const Pool, keys: []const []const u8) ?CooldownErr {
        if (keys.len == 0) return null;
        const idx = self.nearestExpiryIdx(keys);
        return self.last_err.get(keys[idx]);
    }

    pub fn buildPlan(
        gpa: std.mem.Allocator,
        env: []const util.HeaderPair,
        pool: *Pool,
        opts: PlanOpts,
        now_ms: i64,
    ) !Plan {
        const keys = try util.envKeys(env, prefixName(opts.prefix), gpa);
        var order = std.ArrayList(KeyRef).empty;
        errdefer order.deinit(gpa);
        var used_probe = false;

        if (opts.keyless) {
            try order.append(gpa, .{ .key = "", .idx = 0, .probe = false });
        } else if (keys.len == 0) {
            return error.NoKeys;
        } else {
            const start = pool.cursor(opts.prefix) % keys.len;
            var alive: usize = 0;
            for (0..keys.len) |k| {
                const idx = (start + k) % keys.len;
                const until = pool.deadUntil(keys[idx]);
                if (until == null or until.? <= now_ms) alive += 1;
            }
            if (alive == 0) {
                // Single-flight probe guard: only one concurrent caller probes the
                // nearest-expiry key while all keys are cooling down.
                const p_idx = @backingInt(opts.prefix);
                if (pool.probing[p_idx]) return error.BusyProbe;
                pool.probing[p_idx] = true;
                used_probe = true;
                const best_idx = pool.nearestExpiryIdx(keys);
                try order.append(gpa, .{ .key = keys[best_idx], .idx = best_idx, .probe = true });
            } else {
                var i: usize = 0;
                while (i < keys.len) : (i += 1) {
                    const idx = (start + i) % keys.len;
                    const key = keys[idx];
                    const until = pool.deadUntil(key);
                    if (until != null and until.? > now_ms) continue;
                    try order.append(gpa, .{ .key = key, .idx = idx, .probe = false });
                }
            }
        }

        const max_attempts: usize = if (opts.keyless)
            1
        else if (opts.max_attempts == 0 or opts.max_attempts > keys.len)
            keys.len
        else
            opts.max_attempts;

        const results = gpa.alloc(?FetchResult, order.items.len) catch |err| {
            if (used_probe) pool.releaseProbe(opts.prefix);
            return err;
        };
        @memset(results, null);
        const emitted = gpa.alloc(bool, order.items.len) catch |err| {
            if (used_probe) pool.releaseProbe(opts.prefix);
            return err;
        };
        @memset(emitted, false);

        const order_slice = order.toOwnedSlice(gpa) catch |err| {
            if (used_probe) pool.releaseProbe(opts.prefix);
            return err;
        };

        return .{
            .prefix = opts.prefix,
            .keys = keys,
            .order = order_slice,
            .max_attempts = max_attempts,
            .pre_exec_only = opts.pre_exec_only,
            .keyless = opts.keyless,
            .retry_same_key_429 = opts.retry_same_key_429,
            .used_probe = used_probe,
            .results = results,
            .retry_slot = std.math.maxInt(usize),
            .retry_emitted = emitted,
            .url = opts.url,
            .extra_headers = opts.extra_headers,
            .body = opts.body,
            .timeout_ms = opts.timeout_ms,
        };
    }

    fn deadUntil(self: *const Pool, key: []const u8) ?i64 {
        return self.dead.get(key);
    }

    fn putDead(self: *Pool, key: []const u8, until: i64) void {
        if (key.len == 0) return;
        if (self.dead.getPtr(key)) |p| {
            p.* = until;
            return;
        }
        const dup = self.gpa.dupe(u8, key) catch return;
        self.dead.put(dup, until) catch {
            self.gpa.free(dup);
        };
    }

    fn putCooldownErr(self: *Pool, key: []const u8, status: u16, msg: []const u8) void {
        if (key.len == 0) return;
        if (self.last_err.getPtr(key)) |existing| {
            const next_msg: []u8 = if (msg.len != 0) self.gpa.dupe(u8, msg) catch return else &.{};
            if (existing.message.len != 0) self.gpa.free(existing.message);
            existing.* = .{ .status = status, .message = next_msg };
            return;
        }
        const dup_key = self.gpa.dupe(u8, key) catch return;
        const dup_msg: []u8 = if (msg.len != 0) self.gpa.dupe(u8, msg) catch {
            self.gpa.free(dup_key);
            return;
        } else &.{};
        self.last_err.put(dup_key, .{ .status = status, .message = dup_msg }) catch {
            self.gpa.free(dup_key);
            if (dup_msg.len != 0) self.gpa.free(dup_msg);
        };
    }

    fn removeKey(self: *Pool, key: []const u8) void {
        if (self.dead.fetchRemove(key)) |kv| self.gpa.free(kv.key);
        if (self.last_err.fetchRemove(key)) |kv| {
            self.gpa.free(kv.key);
            if (kv.value.message.len != 0) self.gpa.free(kv.value.message);
        }
    }

    pub fn commit(self: *Pool, plan: *const Plan, i: usize, res: FetchResult, now_ms: i64, err_msg: []const u8) void {
        if (i >= plan.order.len) return;
        if (plan.order[i].probe) self.releaseProbe(plan.prefix);
        const key = plan.order[i].key;
        if (res.ok) {
            self.removeKey(key);
        } else if (isAuth(res)) {
            self.putDead(key, now_ms + 30 * 60 * 1000);
            self.putCooldownErr(key, @intCast(res.status), err_msg);
        } else if (res.status == 429) {
            const ms = @max(5000, @min(300_000, res.retry_after_ms));
            self.putDead(key, now_ms + @as(i64, @intCast(ms)));
            self.putCooldownErr(key, 429, err_msg);
        }
        if (!plan.keyless) {
            const next = (plan.order[i].idx + 1) % plan.keys.len;
            switch (plan.prefix) {
                .exa => self.exa_cursor = next,
                .keen => self.kn_cursor = next,
            }
        }
    }
};
