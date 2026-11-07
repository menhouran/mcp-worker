import { execFileSync } from "node:child_process";
import {
  copyFileSync,
  mkdirSync,
  readFileSync,
  rmSync,
  writeFileSync,
} from "node:fs";
import { join, relative, resolve } from "node:path";
import { pathToFileURL } from "node:url";

const VALID_OPTIMIZE = new Set(["small", "fast", "safe", "debug"]);

const root = process.cwd();
let outRoot = join(root, ".cloudflare", "output", "v1");
let optimize = process.env.ZIG_OPTIMIZE || "fast";

for (let i = 2; i < process.argv.length; i++) {
  const arg = process.argv[i];
  if (arg === "--outdir" && i + 1 < process.argv.length) {
    outRoot = resolve(root, process.argv[++i]);
  } else if (arg.startsWith("--outdir=")) {
    outRoot = resolve(root, arg.slice("--outdir=".length));
  } else if (arg === "--optimize" && i + 1 < process.argv.length) {
    optimize = process.argv[++i];
  } else if (arg.startsWith("--optimize=")) {
    optimize = arg.slice("--optimize=".length);
  }
}

if (!VALID_OPTIMIZE.has(optimize)) {
  console.error(
    `invalid optimize mode "${optimize}" (expected: small, fast, safe, debug)`,
  );
  process.exit(1);
}

const zigDir = join(root, "zig");
execFileSync("zig", ["build", `-Doptimize=${optimize}`], {
  cwd: zigDir,
  stdio: "inherit",
});
execFileSync(process.execPath, [join(zigDir, "bundle.mjs")], {
  cwd: root,
  stdio: "inherit",
});

const cfgMod = await import(
  pathToFileURL(join(root, "cloudflare.config.ts")).href
);
const workerCfg = cfgMod.default?.worker;
if (!workerCfg || !workerCfg.name || !workerCfg.entrypoint) {
  console.error("cloudflare.config.ts missing worker.name or worker.entrypoint");
  process.exit(1);
}

const workerDir = join(outRoot, "workers", "default");
const bundleDir = join(workerDir, "bundle");

rmSync(outRoot, { recursive: true, force: true });
mkdirSync(bundleDir, { recursive: true });

const build = await Bun.build({
  entrypoints: [join(root, workerCfg.entrypoint)],
  outdir: bundleDir,
  naming: "index.js",
  target: "browser",
  format: "esm",
  minify: true,
  external: ["*.wasm"],
});

if (!build.success) {
  for (const log of build.logs) console.error(log);
  process.exit(1);
}

const wasmSrc = join(zigDir, "zig-out", "bin", "mcp-zig.wasm");
const wasmDst = join(bundleDir, "mcp-zig.wasm");
copyFileSync(wasmSrc, wasmDst);

const configJson = {
  producer: {
    name: "zig-bun-build",
    version: Bun.version,
  },
  buildContext: {
    isPreview: false,
    mode: "production",
  },
};

const { entrypoint: _entrypoint, ...workerSpec } = workerCfg;
const workerConfigJson = {
  ...workerSpec,
  manifest: {
    type: "partial",
    mainModule: "index.js",
    modules: {
      "mcp-zig.wasm": { type: "wasm" },
    },
  },
};

writeFileSync(
  join(outRoot, "config.json"),
  `${JSON.stringify(configJson, null, 2)}\n`,
);
writeFileSync(
  join(workerDir, "worker.config.json"),
  `${JSON.stringify(workerConfigJson, null, 2)}\n`,
);

const bundlePath = join(bundleDir, "index.js");
const bundleBuf = readFileSync(bundlePath);
const wasmBuf = readFileSync(wasmDst);
const bundleGz = Bun.gzipSync(bundleBuf, { level: 9 }).byteLength;
const wasmGz = Bun.gzipSync(wasmBuf, { level: 9 }).byteLength;
const displayJs = (relative(root, bundlePath) || bundlePath).replaceAll(
  "\\",
  "/",
);
const displayWasm = (relative(root, wasmDst) || wasmDst).replaceAll("\\", "/");
console.log(
  `built ${displayJs} (${bundleBuf.byteLength} bytes, gzip ${bundleGz} bytes)`,
);
console.log(
  `built ${displayWasm} (${wasmBuf.byteLength} bytes, gzip ${wasmGz} bytes)`,
);
console.log(
  `total (${optimize}): ${bundleBuf.byteLength + wasmBuf.byteLength} bytes (gzip ${bundleGz + wasmGz} bytes)`,
);
