/**
 * Bundles the app into public/, beside a main.wasm that is there already
 * (bun run wasm builds it). With --watch it bundles again on every change.
 */
import { watch } from "node:fs";
import { join } from "node:path";

const here = import.meta.dir;
const out = join(here, "public");
const dev = process.argv.includes("--watch");

async function bundle(): Promise<boolean> {
  const wasm = Bun.file(join(out, "main.wasm"));
  const there = await wasm.exists();
  if (!there) console.warn("public/main.wasm is not built yet; run 'bun run wasm', then this again");
  const hash = there ? new Bun.CryptoHasher("sha256").update(await wasm.bytes()).digest("hex").slice(0, 16) : "";

  const built = await Bun.build({
    entrypoints: [join(here, "src/main.tsx")],
    outdir: out,
    target: "browser",
    minify: !dev,
    sourcemap: dev ? "linked" : "none",
    define: {
      "process.env.NODE_ENV": JSON.stringify(dev ? "development" : "production"),
      // See src/wasm.ts for what these are for.
      WASM_HASH: JSON.stringify(hash),
      WASM_SIZE: String(there ? wasm.size : 0),
    },
    throw: false,
  });
  for (const m of built.logs) console.error(m);
  if (!built.success) return false;
  const js = built.outputs.find((o) => o.kind === "entry-point");
  console.log(`  main.js          ${((js?.size ?? 0) / 1000).toFixed(0)} kB${hash && `, for main.wasm ${hash}`}`);
  return true;
}

if (!(await bundle()) && !dev) process.exit(1);
if (dev) {
  let soon: ReturnType<typeof setTimeout> | undefined;
  watch(join(here, "src"), { recursive: true }, () => {
    clearTimeout(soon);
    soon = setTimeout(bundle, 50);
  });
}
