// 把 zig-out/bin/mcp-zig.wasm 打包进两个入口：
// 1. zig-out/worker.mjs    内嵌 base64（供 Bun / smoke 单文件运行）
// 2. zig-out/worker-cf.mjs 原生 import .wasm（供 Cloudflare Workers 部署）
import { readFileSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";

const here = dirname(fileURLToPath(import.meta.url));
const wasmPath = join(here, "zig-out/bin/mcp-zig.wasm");
const tplPath = join(here, "worker.mjs");
const b64OutPath = join(here, "zig-out/worker.mjs");
const cfOutPath = join(here, "zig-out/worker-cf.mjs");

const wasm = readFileSync(wasmPath);
const tpl = readFileSync(tplPath, "utf8");
if (!tpl.includes("__WASM_SOURCE__")) throw new Error("worker.mjs 缺少 __WASM_SOURCE__ 占位符");

const b64 = Buffer.from(wasm).toString("base64");
const b64Js = tpl.replace("__WASM_SOURCE__", JSON.stringify(b64));
const cfJs = 'import wasmMod from "./mcp-zig.wasm";\n' + tpl.replace("__WASM_SOURCE__", "wasmMod");

writeFileSync(b64OutPath, b64Js);
writeFileSync(cfOutPath, cfJs);

const wasmGz = Bun.gzipSync(wasm, { level: 9 }).length;
const b64Gz = Bun.gzipSync(Buffer.from(b64Js), { level: 9 }).length;
const cfGz = Bun.gzipSync(Buffer.from(cfJs), { level: 9 }).length;

console.log(`wasm         : ${wasm.length} B (gzip: ${wasmGz} B)`);
console.log(`worker.mjs   : ${b64Js.length} B (gzip: ${b64Gz} B) -> ${b64OutPath}`);
console.log(`worker-cf.mjs: ${cfJs.length} B (gzip: ${cfGz} B) -> ${cfOutPath}`);
