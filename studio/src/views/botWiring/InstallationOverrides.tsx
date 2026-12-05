import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { type ForgeIntegration, type ForgeBotTrigger, type LaunchVarsRefusal, updateForgeRepoBots, updateForgeBotTrigger, launchVarsRefusalOf } from "@/api/forgeConnections";
import { RoutingPolicyEditor } from "@/components/shared/RoutingPolicyEditor";
import { SettingsDetails } from "@/components/shared/SettingsDetails";
import { InlineBanner } from "@/components/ui";
import { errorMessage } from "@/lib/errorHints";
import LaunchVarsRefusalBanner from "@/views/RepoDetail/LaunchVarsRefusalBanner";
import RepoRoutingSection from "@/views/RepoDetail/RepoRoutingSection";

function stringMap(v: unknown): v is Record<string, string> {
  return !!v && typeof v === "object" && !Array.isArray(v) && Object.values(v).every((x) => typeof x === "string");
}

export default function InstallationOverrides({ teamID, integration, bot, canManage, onSaved }: {
  teamID: string; integration: ForgeIntegration; bot: string; canManage: boolean; onSaved: () => Promise<void>;
}) {
  const [routingFeedback, setRoutingFeedback] = useState<string | null>(null);
  return <div>
    <OverrideEditor key={`vars:${teamID}:${integration.id}`} teamID={teamID} integration={integration} canManage={canManage} onSaved={onSaved} />
    {bot && <OverrideEditor key={`bot:${teamID}:${integration.id}:${bot}`} teamID={teamID} integration={integration} bot={bot} canManage={canManage} onSaved={onSaved} />}
    <SettingsDetails title="Routage des modèles" description={integration.routing == null ? "Aucune surcharge à ce niveau" : "Bloc déclaré sur cette installation"} feedback={routingFeedback}>
      <RepoRoutingSection teamID={teamID} integration={integration} canManage={canManage} onSaved={onSaved} onFeedback={setRoutingFeedback} />
    </SettingsDetails>
    <SettingsDetails title="Autres réglages partagés" description="Déclarations de l’installation">
      <dl className="space-y-2 text-sm">
        <div><dt className="font-medium">Labels qui suspendent les automatismes</dt><dd>{integration.hold_labels?.join(", ") || "Aucun déclaré"}</dd></div>
        <div><dt className="font-medium">Filtre des labels d’issues</dt><dd>{integration.label_allowlist?.join(", ") || "Aucune restriction déclarée"}</dd></div>
        <div><dt className="font-medium">Concurrence</dt><dd>{integration.overlap || "Aucune surcharge déclarée"}</dd></div>
        <div><dt className="font-medium">Correction automatique après échec de revue</dt><dd>{integration.auto_fix_on_gate_failure ? "Activée" : "Désactivée"}</dd></div>
        <div><dt className="font-medium">Pool de financement</dt><dd>{integration.pool ? "Bloc déclaré sur cette installation" : "Aucun bloc déclaré à ce niveau"}</dd></div>
      </dl>
      <p className="text-xs text-fg-muted">Cet inventaire décrit ce qui est enregistré ici ; le routage final dépend aussi des politiques parentes, du bot et du contexte de lancement.</p>
    </SettingsDetails>
  </div>;
}

function OverrideEditor({ teamID, integration, bot, canManage, onSaved }: {
  teamID: string; integration: ForgeIntegration; bot?: string; canManage: boolean; onSaved: () => Promise<void>;
}) {
  const [busy, setBusy] = useState(false);
  const [feedback, setFeedback] = useState<string | null>(null);
  const [replacement, setReplacement] = useState<{ vars: Record<string, string>; refusal: LaunchVarsRefusal } | null>(null);
  const qc = useQueryClient();
  const saved = bot ? integration.bot_triggers?.[bot] ?? { labels: null } : integration.launch_vars ?? {};
  const save = async (value: unknown, replace = false) => {
    if (!canManage) return;
    if (bot ? !value || typeof value !== "object" || Array.isArray(value) : !stringMap(value)) {
      setFeedback(bot ? "Un objet est requis ; labels: null rétablit les labels du manifeste." : "Un objet de chaînes est requis. {} retire toutes les surcharges de variables de cette installation."); return;
    }
    setBusy(true); setFeedback(null); setReplacement(null);
    try {
      const result = bot
        ? await updateForgeBotTrigger(teamID, integration.id, bot, value as ForgeBotTrigger)
        : await updateForgeRepoBots(teamID, integration.id, undefined, undefined, value as Record<string, string>, undefined, replace || undefined);
      setFeedback(result.pending_approval ? "Modification en attente d’approbation de l’organisation ; elle n’est pas encore appliquée." : `Modification appliquée.${result.warnings?.length ? ` ${result.warnings.join(" · ")}` : ""}`);
      await onSaved();
      void qc.invalidateQueries({ queryKey: ["bot-wiring", teamID] });
      void qc.invalidateQueries({ queryKey: ["wiring-audit", teamID] });
    } catch (e) {
      const refusal = launchVarsRefusalOf(e);
      if (!bot && refusal) {
        setFeedback(refusal.kind === "retry" ? "Échec temporaire : réessayez la même demande." : `Remplacement refusé : ${refusal.keys.join(", ") || "les valeurs enregistrées ont changé"}. Vérifiez les surcharges avant de réessayer.`);
        setReplacement({ vars: value as Record<string, string>, refusal });
      } else setFeedback(errorMessage(e));
    } finally { setBusy(false); }
  };
  return <SettingsDetails title={bot ? `Déclenchement des issues · ${bot}` : "Variables de lancement partagées"} description={bot ? "Surcharges propres à ce bot sur ce dépôt" : `${Object.keys(integration.launch_vars ?? {}).length} surcharge(s) · tous les bots de cette installation`} feedback={feedback}>
    {feedback && <InlineBanner tone="info" layout="inline"><span role="status">{feedback}</span></InlineBanner>}
    <RoutingPolicyEditor heading={bot ? "Surcharges du déclenchement d’issues" : "Variables partagées"}
      scopeLabel={bot ? `${bot} · ${integration.repo_full_name}` : `${integration.repo_full_name} · ${integration.bot_ids.length} bots`}
      description={bot ? "Ces réglages concernent uniquement la voie issues de ce bot sur cette installation, pas ses revues de pull requests. labels: null hérite du manifeste ; [] accepte tout label. launch_vars surcharge les variables partagées pour cette voie. L’objet remplace uniquement l’entrée de ce bot." : "Cet objet remplace toutes les variables déclarées sur cette installation, pour ses webhooks et planifications. Les autres dépôts ne sont pas modifiés. Retirer une clé retire sa surcharge à ce niveau ; cela ne fixe pas une valeur par défaut."}
      storedPolicy={saved} canManage={canManage} busy={busy} saveError={null} onSave={(v) => void save(v)} />
    {replacement && <LaunchVarsRefusalBanner
      refusal={replacement.refusal} pins={integration.launch_vars ?? {}} busy={busy}
      onEcho={() => {
        const echoed = { ...replacement.vars };
        const pins = integration.launch_vars ?? {};
        const keys = replacement.refusal.kind === "drop" ? replacement.refusal.keys : Object.keys(pins);
        for (const key of keys) if (pins[key] !== undefined) echoed[key] = pins[key];
        void save(echoed);
      }}
      onReplace={() => void save(replacement.vars, true)}
      onRetry={() => void save(replacement.vars)}
      onDismiss={() => setReplacement(null)}
    />}
  </SettingsDetails>;
}
