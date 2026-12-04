import { spawnSync } from "node:child_process";
import { readFileSync, readdirSync, writeFileSync, mkdirSync } from "node:fs";
import { gzipSync } from "node:zlib";
import { fileURLToPath } from "node:url";
import path from "node:path";

const studio = fileURLToPath(new URL("../..", import.meta.url));
const output = path.join(studio, "../.iterion/portal-p0");
mkdirSync(output, { recursive: true });
const results = [];
const rich = process.argv.includes("--rich");
for (const variant of rich ? ["native", "json"] : ["native", "assistant", "json", "combined"]) {
  const key = `${rich ? "rich-" : ""}${variant}`;
  const built = spawnSync("corepack", ["pnpm", "exec", "vite", "build", "--config", "prototypes/portal/vite.config.ts"], {
    cwd: studio, env: { ...process.env, PORTAL_VARIANT: variant, PORTAL_SURFACE: rich ? "rich" : "simple" }, encoding: "utf8",
  });
  writeFileSync(path.join(output, `${key}-build.log`), `${built.stdout ?? ""}\n${built.stderr ?? ""}`);
  if (built.status !== 0) throw new Error(`${variant} build failed: ${built.error ?? built.stderr}`);
  const assets = path.join(output, key, "assets");
  const row = { variant, jsBytes: 0, jsGzipBytes: 0, cssBytes: 0, cssGzipBytes: 0, assistantModules: 0, jsonModules: 0 };
  for (const name of readdirSync(assets)) {
    const type = name.endsWith(".js") ? "js" : name.endsWith(".css") ? "css" : null;
    if (!type) continue;
    const bytes = readFileSync(path.join(assets, name));
    row[`${type}Bytes`] += bytes.length;
    row[`${type}GzipBytes`] += gzipSync(bytes, { level: 9 }).length;
  }
  const modules = JSON.parse(readFileSync(path.join(output, key, "modules.json"), "utf8"));
  row.assistantModules = modules.filter(id => id.includes("@assistant-ui/")).length;
  row.jsonModules = modules.filter(id => id.includes("@json-render/")).length;
  if (row.assistantModules > 0 !== (!rich && ["assistant", "combined"].includes(variant))) throw new Error(`${variant}: assistant module isolation failed`);
  if (row.jsonModules > 0 !== ["json", "combined"].includes(variant)) throw new Error(`${variant}: json module isolation failed`);
  results.push(row);
}
const files = rich ? ["rich-native.tsx", "rich-json.tsx", "rich-spec.ts", "rich-model.ts", "rich-controls.tsx"] : ["native-chat.tsx", "assistant-chat.tsx", "native-surface.tsx", "json-surface.tsx"];
const adaptations = Object.fromEntries(files.map(name => [name, readFileSync(new URL(name, import.meta.url), "utf8").split("\n").filter(line => line.trim()).length]));
const report = { method: "Separate Vite production builds. Sum JS/CSS files, each gzip level 9. Includes shared runtime/Studio components; no network or CPU timing claim. Adaptation lines are non-empty, comments included.", results, adaptations };
writeFileSync(path.join(output, `${rich ? "rich-" : ""}measurements.json`), `${JSON.stringify(report, null, 2)}\n`);
console.log(JSON.stringify(report, null, 2));
