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
  if (query.isPending) return <p>Chargement des origines…</p>;
  if (query.isError || query.data.secrets.state === "unknown" || query.data.secrets.sources == null) {
    return <InlineBanner tone="warning" layout="inline">Origines des secrets indisponibles.</InlineBanner>;
  }
  const step = installationSecretSources(query.data.secrets, integration);
  const names = [...new Set([...step.required, ...step.optional])].sort();
  return <div className="space-y-3 text-sm">
    <p className="text-fg-muted">Sources déclarées pour les lancements de cette installation. Un webhook peut surcharger la liaison du bot, qui précède le secret d’équipe de même nom. Les lancements manuels et les abonnements ont leur propre contexte. Aucune valeur secrète n’est affichée.</p>
    {names.length === 0 && <p>Aucun secret externe déclaré par ce bot.</p>}
    <ul className="divide-y divide-border-subtle">{names.map((name) => <li key={name} className="py-3">
      <div className="font-mono font-medium">{name}</div>
      {(step.sources ?? []).filter((s) => s.name === name).map((s, n) => <div key={n} className="mt-1 flex flex-wrap gap-2">
        <span>{s.unavailable ? "Source indisponible" : s.secret_name}</span>
        <span className="text-fg-muted">{s.origin === "team" ? "Hérité de l’équipe" : s.origin === "binding" ? "Liaison du bot · tous ses dépôts dans l’équipe" : "Surcharge de cette installation"}</span>
      </div>)}
      {!(step.sources ?? []).some((s) => s.name === name) && <p className="text-warning-fg">Aucune source inventoriée pour ce contexte.</p>}
    </li>)}</ul>
    <Link href={botSecretsHref(bot)} className="inline-block rounded border border-border-control px-3 py-2 text-accent-text underline underline-offset-2">Gérer les liaisons de {bot} dans l’équipe</Link>
    <Link href={`/integrations?tab=webhooks&webhook=${encodeURIComponent(integration.webhook_id)}`} className="ml-2 inline-block rounded border border-border-control px-3 py-2 text-accent-text underline underline-offset-2">Gérer les surcharges du webhook</Link>
  </div>;
}
