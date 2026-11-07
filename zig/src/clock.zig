const builtin = @import("builtin");

const impl = if (builtin.target.cpu.arch == .wasm32) @import("clock_wasm.zig") else @import("clock_host.zig");

pub fn now() i64 {
    return impl.now();
}
