import { useQuery } from "@tanstack/react-query";
import { Link } from "wouter";
import { useAuth } from "@/auth/AuthContext";
import { botSetupKey, getBotSetup } from "@/api/botSetup";
import { botSecretsHref } from "@/api/botBindings";
import type { ForgeIntegration } from "@/api/forgeConnections";
import { InlineBanner } from "@/components/ui";
import { installationSecretSources } from "./model";

export default function InstallationSecrets({ teamID, integration, bot }: {
  teamID: string; integration: ForgeIntegration; bot: string;
}) {
  const { user } = useAuth();
  const query = useQuery({
    queryKey: [...botSetupKey(teamID, bot), user?.id ?? "anonymous"],
    queryFn: () => getBotSetup(teamID, bot),
  });
  if (query.isPending) return <p>Loading sources…</p>;
  if (query.isError || query.data.secrets.state === "unknown" || query.data.secrets.sources == null) {
    return <InlineBanner tone="warning" layout="inline">Secret sources unavailable.</InlineBanner>;
  }
  const step = installationSecretSources(query.data.secrets, integration);
  const names = [...new Set([...step.required, ...step.optional])].sort();
  return <div className="space-y-3 text-sm">
    <p className="text-fg-muted">Declared sources for launches from this installation. Webhook overrides take precedence over bot bindings, then same-name team secrets. Manual launches and subscriptions have their own context. Secret values are never displayed.</p>
    {names.length === 0 && <p>This bot declares no external secrets.</p>}
    <ul className="divide-y divide-border-subtle">{names.map((name) => <li key={name} className="py-3">
      <div className="font-mono font-medium">{name}</div>
      {(step.sources ?? []).filter((s) => s.name === name).map((s, n) => <div key={n} className="mt-1 flex flex-wrap gap-2">
        <span>{s.unavailable ? "Source unavailable" : s.secret_name}</span>
        <span className="text-fg-muted">{s.origin === "team" ? "Inherited from team" : s.origin === "binding" ? "Bot binding · all its repositories in this team" : "Installation override"}</span>
      </div>)}
      {!(step.sources ?? []).some((s) => s.name === name) && <p className="text-warning-fg">No source listed for this context.</p>}
    </li>)}</ul>
    <Link href={botSecretsHref(bot)} className="inline-block rounded border border-border-control px-3 py-2 text-accent-text underline underline-offset-2">Manage team bindings for {bot}</Link>
    <Link href={`/integrations?tab=webhooks&webhook=${encodeURIComponent(integration.webhook_id)}`} className="ml-2 inline-block rounded border border-border-control px-3 py-2 text-accent-text underline underline-offset-2">Manage webhook overrides</Link>
  </div>;
}
