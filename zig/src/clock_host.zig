pub fn now() i64 {
    // 宿主测试目标没有 env.now_ms 导入；单元测试不依赖真实时钟。
    return 0;
}
