import { defineConfig } from "@playwright/test";

// Playwright cleans webServer process groups on SIGINT, including startup.
// In 1.62.1 SIGTERM is not wired until a browser launches: use its existing
// cancellation path when CI or the caller terminates an early startup.
process.once("SIGTERM", () => process.kill(process.pid, "SIGINT"));

const portal = process.env.ITERION_VIGIE_PORTAL === "1";
const editorial = portal || process.env.ITERION_EDITORIAL_PILOT === "1";
export default defineConfig({
  testDir: ".", testMatch: portal ? "portal.spec.ts" : editorial ? "editorial.spec.ts" : "pilot.spec.ts", workers: 1,
  timeout: 45_000,
  outputDir: "../../../.iterion/config-pilot/browser",
  use: { baseURL: "http://127.0.0.1:5194", headless: true, trace: "retain-on-failure" },
  webServer: [{
    command: `go test ./pkg/server -run '^${portal ? "TestCuratorEditorialConversationHTTP" : editorial ? "TestEditorialConversationHTTP" : "TestConfigEditorPilotHTTP"}$' -count=1 -timeout 12m`,
    cwd: "../../..", env: { ITERION_CONFIG_PILOT_SERVE: editorial ? "0" : "1", ITERION_EDITORIAL_PILOT_SERVE: editorial ? "1" : "0" },
    url: "http://127.0.0.1:5195/healthz", timeout: 180_000, reuseExistingServer: false,
  }, {
    command: "corepack pnpm exec vite --host 127.0.0.1 --port 5194 --strictPort",
    cwd: "../..", url: "http://127.0.0.1:5194", reuseExistingServer: false,
    env: { ITERION_STUDIO_BACKEND: "http://127.0.0.1:5195" },
  }],
});
