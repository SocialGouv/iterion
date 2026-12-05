import type { ForgeIntegration } from "@/api/forgeConnections";
import type { SetupSecretsStep } from "@/api/botSetup";
import { repoDetailPath } from "@/views/RepoDetail/repoKey";

export function wiringHref(bot?: string) {
  const q = new URLSearchParams({ tab: "wiring" });
  if (bot) q.set("bot", bot);
  return `/integrations?${q}`;
}

export function installationHref(integration: Pick<ForgeIntegration, "id" | "connection_id" | "repo_full_name">, bot?: string) {
  const q = new URLSearchParams({ installation: integration.id });
  if (bot) q.set("bot", bot);
  return `${repoDetailPath(integration)}?${q}`;
}

/** Count declarations, not effective differences: equal-to-inherited pins still count. */
export function declaredOverrides(i: ForgeIntegration) {
  return Object.keys(i.launch_vars ?? {}).length + Object.keys(i.routing ?? {}).length + Object.keys(i.bot_triggers ?? {}).length;
}

/** Exact identities only. Same repository names on different forges are not interchangeable. */
export function installationSecretSources(step: SetupSecretsStep, i: ForgeIntegration): SetupSecretsStep {
  return { ...step, sources: step.sources?.filter((s) =>
    s.origin === "team" || s.origin === "binding" ||
    (s.origin === "repository" && s.repo_integration_id === i.id) ||
    (s.origin === "webhook" && !!i.webhook_id && s.webhook_id === i.webhook_id)),
  };
}
