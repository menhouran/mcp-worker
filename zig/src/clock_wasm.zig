const std = @import("std");

extern "env" fn now_ms() f64;

pub fn now() i64 {
    return @intFromFloat(now_ms());
}
