# mcp-worker Go 版构建（workers-go）
# 产物布局与 wrangler.jsonc 的 main 一致：
#   build/pkg/worker.mjs   ← workers-go 的 worker.mjs（默认导出 fetch）
#   build/pkg/wasm_exec.js ← workers-go 适配的 wasm_exec
#   build/pkg/runtime.mjs  ← CF runtime 胶水
#   build/pkg/app.wasm     ← Go 编译产物
#
# 体积策略：Cloudflare 的包体上限为未压缩 64 MiB（旧的 gzip 3 MB/10 MB 门槛
# 已取消），本产物约 11.3 MB，占 17.6%，体积不是约束；实际约束为冷启动 1s
# 与 isolate 内存 128 MB。据此：
#   -ldflags="-s -w"：剥符号表与 DWARF，冷启动略快 → 保留。
#   wasm-opt -Oz：压一档并剥 name section，冷启动略快 → 保留。
#   GOEXPERIMENT=nojsonv2：仅为减少体积（约 0.91 MB），且是官方将移除的开关，
#   已移除；改用 Go 1.27 默认的 encoding/json v2（重复键、大小写、非法 UTF-8、
#   null、类型错误等 6 项解析语义与 v1 一致）。

$ErrorActionPreference = "Stop"
$root = $PSScriptRoot
$pkg = Join-Path $root "build\pkg"

# 代理探测
# 本机网络需要走本地代理才能直连外网；但 pwsh -NoProfile 不加载 profile，
# Git Bash 也不带代理变量，于是 `go run ...@latest` 拉模块会卡在
# "dial tcp 142.250.77.209:443: connectex: A connection attempt failed"。
# 策略同 deploy.ps1：**代理优先**，本机无代理监听时回退直连。
$proxyUrl = $env:HTTPS_PROXY
if (-not $proxyUrl) {
    $candidate = "http://127.0.0.1:7890"
    $listening = $false
    try {
        $client = [System.Net.Sockets.TcpClient]::new()
        $ar = $client.BeginConnect("127.0.0.1", 7890, $null, $null)
        $listening = $ar.AsyncWaitHandle.WaitOne(800) -and $client.Connected
        $client.Close()
    } catch { $listening = $false }
    if ($listening) { $proxyUrl = $candidate }
}
$oldHTTPProxy = $env:HTTP_PROXY
$oldHTTPSProxy = $env:HTTPS_PROXY
if ($proxyUrl) {
    $env:HTTP_PROXY = $proxyUrl
    $env:HTTPS_PROXY = $proxyUrl
    Write-Host "  代理：$proxyUrl"
} else {
    Write-Host "  代理：未探测到本地代理，走直连"
}

Write-Host "[1/5] workers-assets-gen（生成 wasm_exec.js / runtime.mjs / worker.mjs）"
# 注意顺序：assets-gen 内部会 RemoveAll 输出目录再重建（main.go:50），
# 所以必须先跑它，再把 app.wasm 编译进去，否则 wasm 会被删掉。
if (Test-Path $pkg) { Remove-Item -Recurse -Force $pkg }
New-Item -ItemType Directory -Path $pkg -Force | Out-Null
Push-Location $root
try {
    # 路径用正斜杠：PowerShell 传 -o=D:\... 给 Go 的 flag 解析时反斜杠会被吃掉，
    # 结果是 assets-gen 静默不落盘。
    $pkgSlash = $pkg -replace '\\', '/'
    # GOPROXY 候选链：官方源优先，国内镜像兜底。
    # proxy.golang.org 在本机网络下会间歇返回 EOF，导致部署失败；
    # goproxy.cn / goproxy.io / aliyun 均可解析 workers-go@v0.36.0。
    # 逐个尝试，首个成功即停止，避免单一源不可用时整个构建阻塞。
    $oldProxy = $env:GOPROXY
    $candidates = @(
        "https://proxy.golang.org,direct",
        "https://goproxy.cn,direct",
        "https://goproxy.io,direct",
        "https://mirrors.aliyun.com/goproxy/,direct"
    )
    $genOK = $false
    foreach ($gp in $candidates) {
        $env:GOPROXY = $gp
        Write-Host "  GOPROXY=$gp"
        & go run github.com/syumai/workers-go/cmd/workers-assets-gen@latest -mode=go -runtime=cloudflare "-o=$pkgSlash" 2>&1 | Out-Host
        if ($LASTEXITCODE -eq 0) { $genOK = $true; break }
        Write-Host "  失败，换下一个源"
    }
    $env:GOPROXY = $oldProxy
    if (-not $genOK) { throw "workers-assets-gen 失败（所有 GOPROXY 候选均不可用）" }
} finally { Pop-Location }

Write-Host "[2/5] 生成入口 worker.mjs（常驻实例 + 内联 wasm_exec.js）"
# 两个动作：
#  1) 用常驻实例入口覆盖 assets-gen 生成的默认 worker.mjs（默认版每请求
#     执行 new Go() 与 new Instance，约 23 ms CPU/请求）。
#  2) 把 wasm_exec.js 的内容**内联**进 worker.mjs：wrangler 的 esbuild 会把
#     `import "./wasm_exec.js"` 这种无 export 的裸 import 判为无副作用直接丢弃
#     （ignored-bare-import），产出的 bundle 不含 Go 运行时胶水，
#     线上执行 `new Go()` 会抛出 ReferenceError。采用拼接。
$wasmExec = Get-Content (Join-Path $pkg "wasm_exec.js") -Raw
$entry = Get-Content (Join-Path $root "worker.persistent.mjs") -Raw
$entry = $entry -replace '(?m)^import "\./wasm_exec\.js";\r?\n', ''
$utf8NoBom = [System.Text.UTF8Encoding]::new($false)
$entryPath = Join-Path $pkg "worker.mjs"
[System.IO.File]::WriteAllText($entryPath, $wasmExec + "`n" + $entry, $utf8NoBom)
Write-Host "  worker.mjs = wasm_exec.js + worker.persistent.mjs ($([math]::Round((Get-Item $entryPath).Length / 1KB, 1)) KB)"

Write-Host "[3/5] go build js/wasm (-s -w)"
$oldOS = $env:GOOS
$oldArch = $env:GOARCH
$env:GOOS = "js"
$env:GOARCH = "wasm"
try {
    Push-Location $root
    try {
        # 直接用默认 encoding/json v2（Go 1.27 起为默认后端）。
        & go build -trimpath -ldflags="-s -w" -o (Join-Path $pkg "app.wasm") .
        if ($LASTEXITCODE -ne 0) { throw "go build (js/wasm) 失败" }
    } finally { Pop-Location }
} finally {
    $env:GOOS = $oldOS
    $env:GOARCH = $oldArch
}

Write-Host "[4/5] wasm-opt -Oz"
$wasmOpt = Get-Command "wasm-opt" -ErrorAction SilentlyContinue
if ($wasmOpt) {
    & $wasmOpt.Source -Oz `
        --enable-mutable-globals --enable-sign-ext --enable-nontrapping-float-to-int `
        --enable-bulk-memory --enable-reference-types --enable-simd `
        (Join-Path $pkg "app.wasm") -o (Join-Path $pkg "app.wasm") 2>&1 | Out-Host
    if ($LASTEXITCODE -ne 0) { throw "wasm-opt 失败 (exit $LASTEXITCODE)" }
} else {
    Write-Warning "wasm-opt 未找到，产物未做 -Oz 优化（体积会明显变大）。装回：scoop install binaryen"
}

Write-Host "[5/5] 产物统计"
$wasm = Join-Path $pkg "app.wasm"
$size = (Get-Item $wasm).Length
$ms = [System.IO.MemoryStream]::new()
# leaveOpen=$true：否则 GZipStream.Dispose 会连带关掉 $ms，$ms.Length 变 0
$gz = [System.IO.Compression.GZipStream]::new($ms, [System.IO.Compression.CompressionLevel]::Optimal, $true)
$inStream = [System.IO.File]::OpenRead($wasm)
$inStream.CopyTo($gz)
$gz.Dispose()
$inStream.Dispose()
$gzipSize = $ms.Length
$ms.Dispose()
$pct = [math]::Round($size / 64MB * 100, 1)
Write-Host ("完成: {0}  ({1} MB 未压缩，占 64 MiB 的 {2}%；gzip {3} MB 仅供传输参考)" -f $wasm, [math]::Round($size / 1MB, 2), $pct, [math]::Round($gzipSize / 1MB, 2))
Write-Host "CF 限额：包体 64 MiB 未压缩（唯一体积门槛）/ 启动 1s / 单请求 CPU 10ms（Free）/ isolate 内存 128 MB"

# 还原代理环境变量，别污染调用方的会话
$env:HTTP_PROXY = $oldHTTPProxy
$env:HTTPS_PROXY = $oldHTTPSProxy
