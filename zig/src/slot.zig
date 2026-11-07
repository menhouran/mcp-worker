const std = @import("std");
const util = @import("util.zig");
const keypool = @import("keypool.zig");
const sse = @import("sse.zig");
const clock = @import("clock.zig");

pub const Failure = struct {
    message: []const u8,
    status: u16 = 0,
    code: []const u8 = "",
};

pub const Route = enum { mcp, ds_search, ds_fetch, not_found };

pub const HeaderPreset = enum(u32) {
    custom = 0,
    cors_json = 1,
    cors_empty = 2,
    cors_allow_post = 3,
    sse_stream = 4,
};

pub const StaticKind = enum(u8) {
    tools_legacy = 0,
    tools_modern = 1,
    resources_legacy = 2,
    resources_modern = 3,
    prompts_legacy = 4,
    prompts_modern = 5,
    discover = 6,
};

pub const StaticCacheEntry = struct {
    result_json: []u8,
    etag: [34]u8,
    headers_200_bin: []u8,
    headers_304_bin: []u8,
};

pub const Tool = enum {
    none,
    exa_answer,
    exa_search,
    keen_fetch,
    keen_search,
    ds_search,
    ds_fetch,
};

pub const MAX_RETAINED_IN_CAP = 256 * 1024;
pub const MAX_RETAINED_BODY_OUT_CAP = 256 * 1024;
pub const MAX_RETAINED_META_OUT_CAP = 64 * 1024;
pub const MAX_RETAINED_ARENA_CAP = 256 * 1024;

pub const SharedState = struct {
    gpa: std.mem.Allocator,
    pool: keypool.Pool,

    // Persistent isolate-wide buffers reused synchronously across every call.
    in_buf: std.ArrayList(u8) = .empty,
    meta_out: std.ArrayList(u8) = .empty,
    body_out: std.ArrayList(u8) = .empty,
    static_cache: [7]?StaticCacheEntry = @splat(null),
    auth_key_cache: []u8 = &.{},
    auth_key_digest: [32]u8 = @splat(0),
    tools_doc_arena: ?std.heap.ArenaAllocator = null,
    tools_doc: ?util.J = null,

    // Current action output views read by JS getters immediately after return.
    resp_status: u16 = 200,
    resp_preset: HeaderPreset = .custom,
    meta_view: []const u8 = "",
    body_view: []const u8 = "",

    // Reusable per-request slots supporting concurrent async requests inside one instance.
    slots: std.ArrayList(?*Slot) = .empty,
    free_ids: std.ArrayList(u32) = .empty,

    pub fn init(gpa: std.mem.Allocator) SharedState {
        return .{
            .gpa = gpa,
            .pool = keypool.Pool.init(gpa),
        };
    }

    pub fn deinit(self: *SharedState) void {
        for (self.slots.items) |slot_opt| {
            if (slot_opt) |s| {
                if (s.probe_prefix) |pref| {
                    self.pool.releaseProbe(pref);
                    s.probe_prefix = null;
                }
                s.arena.deinit();
                self.gpa.destroy(s);
            }
        }
        self.slots.deinit(self.gpa);
        self.free_ids.deinit(self.gpa);
        self.in_buf.deinit(self.gpa);
        self.meta_out.deinit(self.gpa);
        self.body_out.deinit(self.gpa);
        if (self.auth_key_cache.len != 0) self.gpa.free(self.auth_key_cache);
        for (&self.static_cache) |*entry_opt| {
            if (entry_opt.*) |entry| {
                self.gpa.free(entry.result_json);
                self.gpa.free(entry.headers_200_bin);
                self.gpa.free(entry.headers_304_bin);
                entry_opt.* = null;
            }
        }
        if (self.tools_doc_arena) |*a| a.deinit();
        self.pool.deinit();
    }

    pub fn acquireSlot(self: *SharedState) !u32 {
        if (self.free_ids.pop()) |id| {
            if (self.slots.items[id]) |s| {
                s.resetState();
                return id;
            }
        }
        const s = try self.gpa.create(Slot);
        errdefer self.gpa.destroy(s);
        s.* = Slot.init(self);
        s.stream = sse.StreamState.init(s.arena.allocator(), .{ .null = {} }, null, false, "", false, 0);
        const id: u32 = @intCast(self.slots.items.len);
        try self.slots.append(self.gpa, s);
        return id;
    }

    pub fn releaseSlot(self: *SharedState, id: u32) void {
        if (id >= self.slots.items.len) return;
        const s = self.slots.items[id] orelse return;
        if (s.probe_prefix) |pref| {
            self.pool.releaseProbe(pref);
            s.probe_prefix = null;
        }
        s.resetState();
        if (s.arena.queryCapacity() > MAX_RETAINED_ARENA_CAP) {
            _ = s.arena.reset(.free_all);
        } else {
            _ = s.arena.reset(.retain_capacity);
        }
        s.stream = sse.StreamState.init(s.arena.allocator(), .{ .null = {} }, null, false, "", false, 0);
        self.free_ids.append(self.gpa, id) catch {
            s.arena.deinit();
            self.gpa.destroy(s);
            self.slots.items[id] = null;
        };
    }

    pub fn getSlot(self: *SharedState, id: u32) ?*Slot {
        if (id >= self.slots.items.len) return null;
        return self.slots.items[id];
    }

    pub fn resetOutputs(self: *SharedState) void {
        if (self.body_out.capacity > MAX_RETAINED_BODY_OUT_CAP) {
            self.body_out.shrinkAndFree(self.gpa, 0);
        } else {
            self.body_out.clearRetainingCapacity();
        }
        if (self.meta_out.capacity > MAX_RETAINED_META_OUT_CAP) {
            self.meta_out.shrinkAndFree(self.gpa, 0);
        } else {
            self.meta_out.clearRetainingCapacity();
        }
        self.resp_status = 200;
        self.resp_preset = .custom;
        self.meta_view = "";
        self.body_view = "";
    }
};

pub const Slot = struct {
    shared: *SharedState,
    arena: std.heap.ArenaAllocator,
    probe_prefix: ?keypool.Prefix = null,

    root: util.J = .{ .null = {} },
    ds_root: util.J = .{ .null = {} },
    env: []const util.HeaderPair = &.{},
    headers: []const util.HeaderPair = &.{},
    body: []const u8 = "",
    method: []const u8 = "",
    url: []const u8 = "",
    inflight_full: bool = false,
    too_large: bool = false,
    rate_limited: bool = false,
    start_ms: i64 = 0,
    proto_version: []const u8 = "",

    route: Route = .not_found,
    tool: Tool = .none,
    args: ?util.J = null,
    ds_need_content: bool = false,
    ds_link: []const u8 = "",
    ds_result: ?[]const u8 = null,
    ds_urls: [][]const u8 = &.{},
    keen_urls: [][]const u8 = &.{},

    plan: ?keypool.Plan = null,
    pending: usize = 0,
    stream: sse.StreamState,
    stream_mode: bool = false,
    stream_plan: ?keypool.Plan = null,
    stream_pending: usize = 0,

    id: util.J = .{ .null = {} },
    params: ?util.J = null,
    modern: bool = false,
    rpc_method: []const u8 = "",
    mcp_tool: []const u8 = "",
    mcp_args: util.J = .{ .null = {} },
    progress_token: ?util.J = null,
    output_schema: bool = false,
    body_ok: bool = false,

    failure: ?Failure = null,

    pub fn init(shared: *SharedState) Slot {
        return .{
            .shared = shared,
            .arena = std.heap.ArenaAllocator.init(shared.gpa),
            .stream = undefined,
        };
    }

    pub fn now(_: *const Slot) i64 {
        return clock.now();
    }

    fn resetState(self: *Slot) void {
        self.root = .{ .null = {} };
        self.ds_root = .{ .null = {} };
        self.env = &.{};
        self.headers = &.{};
        self.body = "";
        self.method = "";
        self.url = "";
        self.inflight_full = false;
        self.too_large = false;
        self.rate_limited = false;
        self.start_ms = 0;
        self.proto_version = "";
        self.route = .not_found;
        self.tool = .none;
        self.args = null;
        self.ds_need_content = false;
        self.ds_link = "";
        self.ds_result = null;
        self.ds_urls = &.{};
        self.keen_urls = &.{};
        self.plan = null;
        self.pending = 0;
        self.stream_mode = false;
        self.stream_plan = null;
        self.stream_pending = 0;
        self.failure = null;
        self.id = .{ .null = {} };
        self.params = null;
        self.modern = false;
        self.rpc_method = "";
        self.mcp_tool = "";
        self.mcp_args = .{ .null = {} };
        self.progress_token = null;
        self.output_schema = false;
        self.body_ok = false;
    }

    /// Called once per request from z_start. Leaves shared.in_buf untouched so the
    /// caller can copy out the current request metadata before parsing.
    pub fn beginRequest(self: *Slot, start_ms: i64) void {
        if (self.probe_prefix) |pref| {
            self.shared.pool.releaseProbe(pref);
            self.probe_prefix = null;
        }
        _ = self.arena.reset(.retain_capacity);
        self.shared.resetOutputs();
        self.resetState();
        self.start_ms = start_ms;
        self.stream = sse.StreamState.init(
            self.arena.allocator(),
            .{ .null = {} },
            null,
            false,
            "",
            false,
            start_ms,
        );
    }

    pub fn makePlan(self: *Slot, opts: keypool.PlanOpts) !void {
        const plan = try keypool.Pool.buildPlan(
            self.arena.allocator(),
            self.env,
            &self.shared.pool,
            opts,
            self.now(),
        );
        if (plan.used_probe) self.probe_prefix = opts.prefix;
        self.plan = plan;
        self.pending = 0;
    }

    pub fn setFailure(self: *Slot, message: []const u8, status: u16, code: []const u8) void {
        self.failure = .{ .message = message, .status = status, .code = code };
    }

    pub fn parseHeadersBin(arena: std.mem.Allocator, headers_bin: []const u8) []const util.HeaderPair {
        if (headers_bin.len == 0) return &.{};
        var r = util.BinReader.init(headers_bin);
        return r.readPairs(arena) catch &.{};
    }

    /// Store the result of the attempt at index `pending` in the current plan.
    /// Successful bodies borrow shared.in_buf directly and are consumed synchronously
    /// within the current z_fetch_done call; failure bodies are copied into arena.
    pub fn storeResult(
        self: *Slot,
        status: u32,
        retry_after_ms_hint: u32,
        headers_bin: []const u8,
        body: []const u8,
        err: ?[]const u8,
    ) void {
        const arena = self.arena.allocator();
        const headers = parseHeadersBin(arena, headers_bin);
        const ok = err == null and status >= 200 and status < 300;
        const stored_body = if (ok) body else (arena.dupe(u8, body) catch "");
        const err_copy: ?[]const u8 = if (err) |e| arena.dupe(u8, e) catch null else null;
        const retry_after: u64 = if (status == 429)
            (if (retry_after_ms_hint > 0)
                @as(u64, retry_after_ms_hint)
            else
                keypool.parseRetryAfterMs(headers, stored_body, arena))
        else
            0;
        const result = keypool.FetchResult{
            .ok = ok,
            .status = status,
            .headers = headers,
            .body = stored_body,
            .err = err_copy,
            .retry_after_ms = retry_after,
        };
        if (self.plan) |p| {
            if (self.pending < p.results.len) p.results[self.pending] = result;
        }
        if (self.stream_plan) |p| {
            if (self.stream_pending < p.results.len) p.results[self.stream_pending] = result;
        }
    }

    pub fn initStream(
        self: *Slot,
        id: util.J,
        progress_token: ?util.J,
        modern: bool,
        tool_name: []const u8,
        output_schema: bool,
    ) void {
        self.stream = sse.StreamState.init(
            self.arena.allocator(),
            id,
            progress_token,
            modern,
            tool_name,
            output_schema,
            self.start_ms,
        );
        self.stream_mode = true;
    }
};
