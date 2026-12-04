import { defineConfig } from "@playwright/test";
import { fileURLToPath } from "node:url";
export default defineConfig({
  testDir: ".", testMatch: "*.spec.ts", fullyParallel: true, workers: 4,
  timeout: 30_000,
  outputDir: "../../../.iterion/portal-p0/test-results",
  reporter: [["list"], ["json", { outputFile: fileURLToPath(new URL("../../../.iterion/portal-p0/results.json", import.meta.url)) }]],
  use: { baseURL: "http://127.0.0.1:5193", headless: true, trace: "retain-on-failure" },
  webServer: {
    command: "corepack pnpm exec vite --config prototypes/portal/vite.config.ts",
    cwd: "../..", url: "http://127.0.0.1:5193", reuseExistingServer: !process.env.CI,
  },
});
