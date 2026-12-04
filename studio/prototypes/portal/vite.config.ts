import { defineConfig } from "vite";
import react from "@vitejs/plugin-react";
import tailwindcss from "@tailwindcss/vite";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL(".", import.meta.url));
const variant = process.env.PORTAL_VARIANT ?? "all";
const surface = process.env.PORTAL_SURFACE ?? "all";
if (!["simple", "rich", "all"].includes(surface)) throw new Error(`Unknown PORTAL_SURFACE: ${surface}`);
if (!["all", "native", "assistant", "json", "combined"].includes(variant)) {
  throw new Error(`Unknown PORTAL_VARIANT: ${variant}`);
}
export default defineConfig({
  root,
  plugins: [react(), tailwindcss(), {
    name: "prototype-module-evidence",
    generateBundle(_options, bundle) {
      const modules = Object.values(bundle).flatMap(output => output.type === "chunk" ? Object.keys(output.modules) : []);
      this.emitFile({ type: "asset", fileName: "modules.json", source: JSON.stringify(modules, null, 2) });
    },
  }],
  resolve: { alias: { "@": fileURLToPath(new URL("../../src", import.meta.url)) } },
  define: { __PORTAL_VARIANT__: JSON.stringify(variant), __PORTAL_SURFACE__: JSON.stringify(surface) },
  // Deliberately no /api proxy: this is a deterministic UI bench, not a live run.
  server: { host: "127.0.0.1", port: 5193, strictPort: true },
  preview: { host: "127.0.0.1", port: 5193, strictPort: true },
  build: {
    outDir: fileURLToPath(new URL(`../../../.iterion/portal-p0/${surface === "rich" ? "rich-" : ""}${variant}`, import.meta.url)),
    emptyOutDir: true,
    sourcemap: false,
  },
});
