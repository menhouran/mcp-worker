const std = @import("std");

const wasm_target = std.Target.Query{
    .cpu_arch = .wasm32,
    .os_tag = .freestanding,
    .cpu_features_add = std.Target.wasm.featureSet(&.{
        .simd128,
        .extended_const,
    }),
};

pub fn build(b: *std.Build) void {
    const optimize = b.option(
        std.lang.Optimize,
        "optimize",
        "Optimization mode (debug, safe, fast, small; default: fast)",
    ) orelse .fast;

    const mod = b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = b.resolveTargetQuery(wasm_target),
        .optimize = optimize,
        .strip = optimize != .debug,
        .single_threaded = true,
    });

    const exe = b.addExecutable(.{
        .name = "mcp-zig",
        .root_module = mod,
    });
    exe.entry = .disabled;
    exe.rdynamic = true;
    b.installArtifact(exe);

    const test_mod = b.createModule(.{
        .root_source_file = b.path("src/main.zig"),
        .target = b.graph.host,
        .optimize = .debug,
    });
    const tests = b.addTest(.{ .root_module = test_mod });
    const run_tests = b.addRunArtifact(tests);
    const test_step = b.step("test", "Run unit tests");
    test_step.dependOn(&run_tests.step);

    const fmt_check = b.addFmt(.{
        .paths = b.pathList(&.{ "build.zig", "build.zig.zon", "src" }),
        .check = true,
    });
    const fmt_step = b.step("fmt", "Check formatting");
    fmt_step.dependOn(&fmt_check.step);
}
