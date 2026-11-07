const std = @import("std");
const util = @import("util.zig");

const CIDR = struct { net: u32, mask: u32 };

// RFC 1918, loopback, link-local, benchmarking, documentation and NAT64 ranges.
const PRIVATE_V4 = [_]CIDR{
    .{ .net = 0x00000000, .mask = 0xff000000 }, // 0.0.0.0/8
    .{ .net = 0x0a000000, .mask = 0xff000000 }, // 10.0.0.0/8
    .{ .net = 0x64400000, .mask = 0xffc00000 }, // 100.64.0.0/10
    .{ .net = 0x7f000000, .mask = 0xff000000 }, // 127.0.0.0/8
    .{ .net = 0xa9fe0000, .mask = 0xffff0000 }, // 169.254.0.0/16
    .{ .net = 0xac100000, .mask = 0xfff00000 }, // 172.16.0.0/12
    .{ .net = 0xc0000000, .mask = 0xffffff00 }, // 192.0.0.0/24
    .{ .net = 0xc0000200, .mask = 0xffffff00 }, // 192.0.2.0/24
    .{ .net = 0xc0586300, .mask = 0xffffff00 }, // 192.88.99.0/24
    .{ .net = 0xc0a80000, .mask = 0xffff0000 }, // 192.168.0.0/16
    .{ .net = 0xc6120000, .mask = 0xfffe0000 }, // 198.18.0.0/15
    .{ .net = 0xc6336400, .mask = 0xffffff00 }, // 198.51.100.0/24
    .{ .net = 0xcb007100, .mask = 0xffffff00 }, // 203.0.113.0/24
    .{ .net = 0xe0000000, .mask = 0xf0000000 }, // 224.0.0.0/4
    .{ .net = 0xf0000000, .mask = 0xf0000000 }, // 240.0.0.0/4
};

pub const URLError = error{
    Unparseable,
    UnsupportedScheme,
    UserInfo,
    MissingHost,
    PrivateAddress,
};

pub fn urlErrorMessage(err: URLError) []const u8 {
    return switch (err) {
        error.Unparseable => "URL 无法解析",
        error.UnsupportedScheme => "URL 只支持 http/https",
        error.UserInfo => "URL 不能带用户名密码",
        error.MissingHost => "URL 缺少主机名",
        error.PrivateAddress => "URL 必须是公网地址",
    };
}

/// Mirrors the TS URL/SSRF check: rejects non-http(s), userinfo, empty or
/// single-label hosts, ambiguous IPv4 spellings, and every non-public IP.
pub fn parsePublicHTTPURL(raw: []const u8) URLError!void {
    const s = util.trim(raw);
    const scheme_end = std.mem.indexOf(u8, s, "://") orelse return error.Unparseable;
    const scheme = s[0..scheme_end];
    if (!util.equalsIgnoreCase(scheme, "http") and !util.equalsIgnoreCase(scheme, "https")) {
        return error.UnsupportedScheme;
    }

    const rest = s[scheme_end + 3 ..];
    var auth_end: usize = rest.len;
    for (rest, 0..) |c, i| {
        if (c == '/' or c == '?' or c == '#') {
            auth_end = i;
            break;
        }
    }
    const authority = rest[0..auth_end];
    if (authority.len == 0) return error.MissingHost;
    if (std.mem.indexOfScalar(u8, authority, '@') != null) return error.UserInfo;

    var host: []const u8 = authority;
    var port: []const u8 = "";
    if (authority[0] == '[') {
        const close = std.mem.indexOfScalar(u8, authority, ']') orelse return error.Unparseable;
        host = authority[1..close];
        if (close + 1 < authority.len) {
            if (authority[close + 1] != ':') return error.Unparseable;
            port = authority[close + 2 ..];
        }
    } else if (std.mem.lastIndexOfScalar(u8, authority, ':')) |colon| {
        if (colon == 0) return error.MissingHost;
        host = authority[0..colon];
        port = authority[colon + 1 ..];
    }

    var host_end = host.len;
    while (host_end > 0 and host[host_end - 1] == '.') host_end -= 1;
    if (host_end == 0) return error.MissingHost;
    host = host[0..host_end];
    if (port.len > 0 and !validPort(port)) return error.Unparseable;
    for (host) |c| {
        if (c < 0x20 or c == 0x7f) return error.Unparseable;
        if (c == '/' or c == '?' or c == '#' or c == '@' or c == '\\' or c == '"' or c == '<' or c == '>' or c == '^' or c == '`' or c == '{' or c == '|' or c == '}') {
            return error.Unparseable;
        }
    }

    if (isPrivateHost(host)) return error.PrivateAddress;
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

pub fn isPrivateHost(raw_host: []const u8) bool {
    var host = raw_host;
    var end = host.len;
    while (end > 0 and host[end - 1] == '.') end -= 1;
    host = host[0..end];
    if (host.len == 0 or host[0] == '.' or std.mem.indexOf(u8, host, "..") != null) return true;

    const has_dot = std.mem.indexOfScalar(u8, host, '.') != null;
    const has_colon = std.mem.indexOfScalar(u8, host, ':') != null;
    if (!has_dot and !has_colon) return true;

    if (util.equalsIgnoreCase(host, "localhost") or hasSuffixIgnoreCase(host, ".localhost") or
        hasSuffixIgnoreCase(host, ".local") or hasSuffixIgnoreCase(host, ".internal") or
        util.equalsIgnoreCase(host, "home.arpa") or hasSuffixIgnoreCase(host, ".home.arpa"))
    {
        return true;
    }

    if (isAmbiguousIPv4(host)) return true;

    if (parseStrictIPv4(host)) |ip| return isPrivateV4(ip);

    if (parseIPv6(host)) |w| return isPrivateV6(w);

    return false;
}

fn hasSuffixIgnoreCase(hay: []const u8, needle: []const u8) bool {
    if (hay.len < needle.len) return false;
    return equalsIgnoreCaseAscii(hay[hay.len - needle.len ..], needle);
}

pub fn equalsIgnoreCaseAscii(a: []const u8, b: []const u8) bool {
    if (a.len != b.len) return false;
    for (a, b) |x, y| {
        const xl: u8 = if (x >= 'A' and x <= 'Z') x + 32 else x;
        const yl: u8 = if (y >= 'A' and y <= 'Z') y + 32 else y;
        if (xl != yl) return false;
    }
    return true;
}

fn isDecimal(s: []const u8) bool {
    if (s.len == 0) return false;
    for (s) |c| {
        if (c < '0' or c > '9') return false;
    }
    return true;
}

fn isZeroXHex(s: []const u8) bool {
    if (s.len < 3) return false;
    if (!((s[0] == '0' and (s[1] == 'x' or s[1] == 'X')))) return false;
    for (s[2..]) |c| {
        const ok = (c >= '0' and c <= '9') or (c >= 'a' and c <= 'f') or (c >= 'A' and c <= 'F');
        if (!ok) return false;
    }
    return true;
}

fn isNumericLikeToken(s: []const u8) bool {
    return isDecimal(s) or isZeroXHex(s);
}

/// Same rule as the TS check: bare 0x-hex or decimal hosts, and 2–4 numeric
/// labels, are ambiguous IPv4 spellings. Four clean decimal labels are not.
fn isAmbiguousIPv4(host: []const u8) bool {
    if (isNumericLikeToken(host)) return true;
    var count: usize = 0;
    var all: bool = true;
    var suspicious: bool = false;
    var it = std.mem.splitScalar(u8, host, '.');
    while (it.next()) |p| : (count += 1) {
        if (!isNumericLikeToken(p)) all = false;
        if (p.len > 1 and p[0] == '0') suspicious = true;
    }
    if (count < 2 or count > 4 or !all) return false;
    if (count != 4) return true;
    return suspicious;
}

fn parseStrictIPv4(host: []const u8) ?u32 {
    var parts: [4][]const u8 = undefined;
    var count: usize = 0;
    var it = std.mem.splitScalar(u8, host, '.');
    while (it.next()) |p| : (count += 1) {
        if (count >= 4) return null;
        if (p.len == 0) return null;
        if (p.len > 1 and p[0] == '0') return null;
        for (p) |c| {
            if (c < '0' or c > '9') return null;
        }
        parts[count] = p;
    }
    if (count != 4) return null;
    var acc: u32 = 0;
    for (parts) |p| {
        const n = std.fmt.parseInt(u32, p, 10) catch return null;
        if (n > 255) return null;
        acc = (acc * 256 + n) & 0xffff_ffff;
    }
    return acc;
}

fn isPrivateV4(ip: u32) bool {
    for (PRIVATE_V4) |c| {
        if ((ip & c.mask) == c.net) return true;
    }
    return false;
}

const V6 = [8]u16;

fn parseIPv6(raw: []const u8) ?V6 {
    if (std.mem.indexOfScalar(u8, raw, ':') == null) return null;
    var s = raw;
    if (std.mem.indexOfScalar(u8, s, '%')) |zone| s = s[0..zone];

    // Expand a trailing dotted-quad IPv4 into two hex groups in place.
    var buf: [160]u8 = undefined;
    var work = s;
    if (std.mem.lastIndexOfScalar(u8, s, ':')) |last| {
        if (std.mem.indexOfScalar(u8, s[last + 1 ..], '.') != null) {
            const v4 = parseStrictIPv4(s[last + 1 ..]) orelse return null;
            const head = s[0 .. last + 1];
            const hi: [4]u8 = hex16(@truncate(v4 >> 16));
            const lo: [4]u8 = hex16(@truncate(v4 & 0xffff));
            if (head.len + 10 > buf.len) return null;
            @memcpy(buf[0..head.len], head);
            buf[head.len] = ':';
            @memcpy(buf[head.len + 1 ..][0..4], hi[0..]);
            buf[head.len + 5] = ':';
            @memcpy(buf[head.len + 6 ..][0..4], lo[0..]);
            work = buf[0 .. head.len + 10];
        }
    }

    const dbl = std.mem.indexOf(u8, work, "::") orelse {
        var groups: [8][]const u8 = undefined;
        const n = splitGroups(work, &groups) orelse return null;
        if (n != 8) return null;
        return groupsToV6(&groups);
    };
    if (std.mem.indexOf(u8, work[dbl + 2 ..], "::") != null) return null;

    var left: [8][]const u8 = undefined;
    var right: [8][]const u8 = undefined;
    const left_n = splitGroups(work[0..dbl], &left) orelse return null;
    const right_str = work[dbl + 2 ..];
    const right_n = if (right_str.len == 0) 0 else (splitGroups(right_str, &right) orelse return null);
    if (left_n + right_n >= 8) return null;

    var groups: [8][]const u8 = undefined;
    @memcpy(groups[0..left_n], left[0..left_n]);
    const zero = "0";
    for (groups[left_n .. 8 - right_n]) |*g| g.* = zero;
    @memcpy(groups[8 - right_n ..], right[0..right_n]);
    return groupsToV6(&groups);
}

fn splitGroups(s: []const u8, out: *[8][]const u8) ?usize {
    if (s.len == 0) return 0;
    var n: usize = 0;
    var it = std.mem.splitScalar(u8, s, ':');
    while (it.next()) |g| {
        if (n >= 8) return null;
        if (g.len == 0 or g.len > 4) return null;
        out[n] = g;
        n += 1;
    }
    return n;
}

fn groupsToV6(groups: *[8][]const u8) ?V6 {
    var w: V6 = undefined;
    for (groups, 0..) |g, i| w[i] = parseHex16(g) orelse return null;
    return w;
}

fn parseHex16(s: []const u8) ?u16 {
    if (s.len == 0 or s.len > 4) return null;
    var v: u16 = 0;
    for (s) |c| {
        const d: u16 = switch (c) {
            '0'...'9' => c - '0',
            'a'...'f' => c - 'a' + 10,
            'A'...'F' => c - 'A' + 10,
            else => return null,
        };
        v = v * 16 + d;
    }
    return v;
}

fn hex16(v: u16) [4]u8 {
    var out: [4]u8 = undefined;
    for (0..4) |i| {
        const shift: u4 = @intCast(12 - i * 4);
        const b: u4 = @truncate(v >> shift);
        out[i] = if (b < 10) '0' + @as(u8, b) else 'a' + (@as(u8, b) - 10);
    }
    return out;
}

fn isPrivateV6(w: V6) bool {
    // IPv4-mapped IPv6 (::ffff:a.b.c.d) delegates to the IPv4 range check.
    if (w[0] == 0 and w[1] == 0 and w[2] == 0 and w[3] == 0 and
        w[4] == 0 and w[5] == 0xffff)
    {
        const v4: u32 = (@as(u32, w[6]) << 16) | w[7];
        return isPrivateV4(v4);
    }
    // Only IANA global unicast (2000::/3) is publicly routable.
    if ((w[0] & 0xe000) != 0x2000) return true;
    // Exclude non-routable allocations inside 2000::/3: 2001::/23 (Teredo,
    // benchmarking, ORCHID/ORCHIDv2, DRIP), 2001:db8::/32, 2002::/16, 3fff::/20.
    if (w[0] == 0x2001 and (w[1] < 0x0200 or w[1] == 0x0db8)) return true;
    if (w[0] == 0x2002) return true;
    if (w[0] == 0x3fff and (w[1] & 0xf000) == 0x0000) return true;
    return false;
}

// ---- URL comparison for dedupe/wrong-page detection ----

const ComparableURL = struct {
    host: []const u8,
    path: []const u8,
};

fn parseComparable(raw: []const u8) ?ComparableURL {
    const s = util.trim(raw);
    const scheme_end = std.mem.indexOf(u8, s, "://") orelse return null;
    const rest = s[scheme_end + 3 ..];
    var auth_end: usize = rest.len;
    for (rest, 0..) |c, i| {
        if (c == '/' or c == '?' or c == '#') {
            auth_end = i;
            break;
        }
    }
    const authority = rest[0..auth_end];
    if (authority.len == 0) return null;
    if (std.mem.indexOfScalar(u8, authority, '@') != null) return null;

    var host: []const u8 = authority;
    if (authority[0] == '[') {
        const close = std.mem.indexOfScalar(u8, authority, ']') orelse return null;
        host = authority[1..close];
    } else if (std.mem.lastIndexOfScalar(u8, authority, ':')) |colon| {
        host = authority[0..colon];
    }
    const path_start = auth_end;
    const path = if (path_start < rest.len) rest[path_start..] else "/";
    return .{ .host = host, .path = path };
}

fn normalizePath(p: []const u8) []const u8 {
    if (p.len > 1 and p[p.len - 1] == '/') return p[0 .. p.len - 1];
    return if (p.len == 0) "/" else p;
}

fn lastSegment(p: []const u8) []const u8 {
    const slash = std.mem.lastIndexOfScalar(u8, p, '/') orelse return p;
    return p[slash + 1 ..];
}

pub fn samePage(req_url: []const u8, final_url: []const u8) bool {
    const ru = parseComparable(req_url) orelse return true;
    const fu = parseComparable(final_url) orelse return true;
    if (!util.equalsIgnoreCase(ru.host, fu.host)) return false;
    const rp = normalizePath(ru.path);
    const fp = normalizePath(fu.path);
    if (util.equalsIgnoreCase(rp, fp)) return true;
    const r = lastSegment(rp);
    const f = lastSegment(fp);
    return r.len > 0 and util.equalsIgnoreCase(r, f);
}
