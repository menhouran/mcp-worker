const std = @import("std");
const util = @import("util.zig");

pub const MAX_BODY_BYTES = 10 * 1024 * 1024;
pub const MAX_CONCURRENT = 50;

pub const HeaderPair = util.HeaderPair;

pub const PREFLIGHT_HEADERS = [_]HeaderPair{
    .{ .k = "access-control-allow-origin", .v = "*" },
    .{ .k = "access-control-allow-methods", .v = "POST, GET, DELETE, OPTIONS" },
    .{ .k = "access-control-allow-headers", .v = "Authorization, Content-Type, Mcp-Method, Mcp-Name, MCP-Protocol-Version, If-None-Match" },
    .{ .k = "access-control-max-age", .v = "86400" },
};

fn hasKey(headers: []const HeaderPair, name: []const u8) bool {
    for (headers) |h| {
        if (util.equalsIgnoreCase(h.k, name)) return true;
    }
    return false;
}

fn appendCors(list: *std.ArrayList(HeaderPair), gpa: std.mem.Allocator) !void {
    try list.append(gpa, .{ .k = "access-control-allow-origin", .v = "*" });
    try list.append(gpa, .{ .k = "access-control-expose-headers", .v = "ETag, WWW-Authenticate" });
}

pub fn jsonHeaders(gpa: std.mem.Allocator, extra: []const HeaderPair) ![]const HeaderPair {
    var list = std.ArrayList(HeaderPair).empty;
    errdefer list.deinit(gpa);
    for (extra) |h| try list.append(gpa, h);
    if (!hasKey(extra, "content-type")) {
        try list.append(gpa, .{ .k = "content-type", .v = "application/json" });
    }
    try appendCors(&list, gpa);
    return list.toOwnedSlice(gpa);
}

pub fn emptyHeaders(gpa: std.mem.Allocator) ![]const HeaderPair {
    var list = std.ArrayList(HeaderPair).empty;
    try appendCors(&list, gpa);
    return list.toOwnedSlice(gpa);
}

// RFC 6454 origin gate: same shape as the TS implementation, including
// rejecting opaque origins, credentials, paths, queries and fragments.
pub fn originAllowed(origin: ?[]const u8) bool {
    const o = origin orelse return true;
    if (o.len == 0) return true;
    if (util.equalsIgnoreCase(o, "null")) return false;

    const is_https = util.startsWith(o, "https://");
    const is_http = util.startsWith(o, "http://");
    if (!is_https and !is_http) return false;

    const scheme_len: usize = if (is_https) 8 else 7;
    const rest = o[scheme_len..];
    for (rest) |c| {
        if (c == '/' or c == '?' or c == '#') return false;
        if (c == '@') return false;
    }
    if (rest.len == 0) return false;

    // Validate an optional port the way URL would: digits only, 0-65535.
    if (rest[0] == '[') {
        const close = util.indexOf(rest, "]") orelse return false;
        if (close + 1 < rest.len and rest[close + 1] != ':') return false;
        if (close + 1 < rest.len) {
            const p = rest[close + 2 ..];
            if (!validPort(p)) return false;
        }
        return true;
    }
    if (std.mem.indexOfScalar(u8, rest, ':')) |colon| {
        if (std.mem.indexOfScalar(u8, rest[colon + 1 ..], ':') != null) return false;
        const host = rest[0..colon];
        if (host.len == 0) return false;
        const p = rest[colon + 1 ..];
        if (p.len > 0 and !validPort(p)) return false;
        return true;
    }
    return true;
}

fn validPort(p: []const u8) bool {
    if (p.len == 0) return true;
    if (p.len > 5) return false;
    var n: u32 = 0;
    for (p) |c| {
        if (c < '0' or c > '9') return false;
        n = n * 10 + (c - '0');
        if (n > 65535) return false;
    }
    return true;
}

const Digest = [32]u8;

fn sha256Hex16(hex_out: []u8, data: []const u8) void {
    var sha: std.crypto.hash.sha2.Sha256 = .init(.{});
    sha.update(data);
    var digest: Digest = undefined;
    sha.final(&digest);
    for (digest[0..16], 0..) |b, i| {
        hex_out[i * 2] = hexDigits(b >> 4);
        hex_out[i * 2 + 1] = hexDigits(b & 0xf);
    }
}

fn hexDigits(b: u8) u8 {
    return if (b < 10) '0' + b else 'a' + (b - 10);
}

pub fn computeJSONETag(json: []const u8) [34]u8 {
    var buf: [34]u8 = undefined;
    buf[0] = '"';
    sha256Hex16(buf[1 .. 1 + 32], json);
    buf[33] = '"';
    return buf;
}

pub fn etagMatches(header: ?[]const u8, etag: []const u8) bool {
    const h = header orelse return false;
    var it = std.mem.splitScalar(u8, h, ',');
    while (it.next()) |raw| {
        const token = util.trim(raw);
        if (token.len == 0) continue;
        if (token.len > 2 and util.startsWith(token, "W/")) {
            if (std.mem.eql(u8, token[2..], etag)) return true;
        } else if (std.mem.eql(u8, token, etag)) {
            return true;
        }
        if (std.mem.eql(u8, token, "*")) return true;
    }
    return false;
}

pub const AuthStatus = enum { ok, missing, malformed, denied };

// Constant-time digest comparison with cached owner key hash.
pub fn authorizedCached(
    auth_header: ?[]const u8,
    owner_key: []const u8,
    cached_key: *[]u8,
    cached_digest: *[32]u8,
    gpa: std.mem.Allocator,
) AuthStatus {
    if (owner_key.len == 0) return .denied;
    const h = auth_header orelse return .missing;
    if (h.len < 7) return .malformed;
    if (!util.equalsIgnoreCase(h[0..7], "bearer ")) return .malformed;
    const token = h[7..];
    if (token.len == 0) return .malformed;

    if (!std.mem.eql(u8, cached_key.*, owner_key)) {
        var ksha: std.crypto.hash.sha2.Sha256 = .init(.{});
        ksha.update(owner_key);
        ksha.final(cached_digest);
        if (cached_key.*.len != 0) gpa.free(cached_key.*);
        cached_key.* = gpa.dupe(u8, owner_key) catch &.{};
    }

    var token_digest: Digest = undefined;
    var tsha: std.crypto.hash.sha2.Sha256 = .init(.{});
    tsha.update(token);
    tsha.final(&token_digest);

    var diff: u8 = 0;
    for (cached_digest.*, token_digest) |a, b| diff |= a ^ b;
    if (diff != 0) return .denied;
    return .ok;
}

// Constant-time digest comparison: neither the key bytes nor their length leak.
pub fn authorized(auth_header: ?[]const u8, owner_key: []const u8) AuthStatus {
    if (owner_key.len == 0) return .denied;
    const h = auth_header orelse return .missing;
    if (h.len < 7) return .malformed;
    if (!util.equalsIgnoreCase(h[0..7], "bearer ")) return .malformed;
    const token = h[7..];
    if (token.len == 0) return .malformed;

    var key_digest: Digest = undefined;
    var token_digest: Digest = undefined;
    var ksha: std.crypto.hash.sha2.Sha256 = .init(.{});
    ksha.update(owner_key);
    ksha.final(&key_digest);
    var tsha: std.crypto.hash.sha2.Sha256 = .init(.{});
    tsha.update(token);
    tsha.final(&token_digest);

    var diff: u8 = 0;
    for (key_digest, token_digest) |a, b| diff |= a ^ b;
    if (diff != 0) return .denied;
    return .ok;
}

pub fn declaredContentLengthTooLarge(headers: []const HeaderPair, max: usize) bool {
    const raw = util.header(headers, "content-length") orelse return false;
    const trimmed = util.trim(raw);
    if (trimmed.len == 0 or trimmed.len > 20) return false;
    var n: u64 = 0;
    for (trimmed) |c| {
        if (c < '0' or c > '9') return false;
        n = n * 10 + (c - '0');
        if (n > max) return true;
    }
    return n > max;
}
