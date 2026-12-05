import { describe, expect, it } from "vitest";
import type { ForgeIntegration } from "@/api/forgeConnections";
import type { SetupSecretsStep } from "@/api/botSetup";
import { installationHref, installationSecretSources } from "./model";

const integration = { id: "a", connection_id: "c1", repo_full_name: "org/repo", webhook_id: "wa" } as ForgeIntegration;
describe("installation identity", () => {
  it("keeps connection, installation and bot in both entry paths", () => {
    expect(installationHref(integration, "review-pr")).toBe("/repos/c1%3A%3Aorg%2Frepo?installation=a&bot=review-pr");
    expect(installationHref({ ...integration, id: "b", connection_id: "c2" }, "review-pr")).toContain("/repos/c2%3A%3Aorg%2Frepo?installation=b");
  });
  it("never blends same-name repositories or personal/subscription launches into installation sources", () => {
    const sources = [
      { name: "token", secret_name: "base", origin: "team" },
      { name: "token", secret_name: "bot", origin: "binding" },
      { name: "token", secret_name: "a", origin: "repository", repo_integration_id: "a" },
      { name: "token", secret_name: "b", origin: "repository", repo_integration_id: "b", repo_full_name: "org/repo" },
      { name: "token", secret_name: "web-a", origin: "webhook", webhook_id: "wa" },
      { name: "token", secret_name: "web-b", origin: "webhook", webhook_id: "wb" },
      { name: "token", secret_name: "personal", origin: "personal" },
      { name: "token", secret_name: "sub", origin: "subscription" },
    ];
    const step = { sources } as SetupSecretsStep;
    expect(installationSecretSources(step, integration).sources?.map((s) => s.secret_name)).toEqual(["base", "bot", "a", "web-a"]);
    expect(installationSecretSources({} as SetupSecretsStep, integration).sources).toBeUndefined();
  });
});
