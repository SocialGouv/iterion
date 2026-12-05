import type { ReactNode } from "react";
import type { SetupSecretsStep } from "@/api/botSetup";
import type { BotSecretBinding } from "@/api/botBindings";
import { Badge, Button, InlineBanner } from "@/components/ui";
import { Table, THead, Th, TBody, Tr, Td } from "@/components/ui/Table";

type Source = NonNullable<SetupSecretsStep["sources"]>[number];

function scope(source: Source): string {
  switch (source.origin) {
    case "binding": return "Explicit binding";
    case "team": return "Inherited from team";
    case "personal": return "Your personal secret · your launches only";
    case "repository": return `Repository · ${source.repo_full_name || source.repo_integration_id}`;
    case "webhook": return `Webhook · ${source.webhook_name || source.webhook_id}`;
    case "subscription": return `Subscription · ${source.subscription_id}`;
    default: return "Unknown origin";
  }
}

/** A configuration inventory, not a credential preview for an unspecified run. */
export default function BotSecretSources({ step, bindings, canManage, onBind, onEdit, renderActions }: {
  step: SetupSecretsStep;
  bindings: BotSecretBinding[];
  canManage: boolean;
  onBind: (name: string) => void;
  onEdit: (binding: BotSecretBinding) => void;
  renderActions?: (name: string) => ReactNode;
}) {
  if (step.state === "unknown" || step.sources == null) {
    return <InlineBanner tone="warning" layout="inline">
      Secret origins are unavailable. Explicit bindings are still listed below.
    </InlineBanner>;
  }
  const names = [...new Set([...step.required, ...step.optional])].sort();
  if (names.length === 0) return <p className="text-sm text-fg-muted">This bot needs no externally supplied secrets.</p>;
  return (
    <div className="space-y-2">
      <p className="text-xs text-fg-muted">
        Team defaults and launch-specific overrides. Only names are shown; the launch context determines which source is used.
      </p>
      <Table caption="Secrets to supply to this bot" className="block [&_tbody]:block sm:table sm:[&_tbody]:table-row-group">
        <THead className="sr-only sm:not-sr-only"><Th>Workflow name</Th><Th>Team source</Th><Th>Overrides &amp; fallback</Th>{(canManage || renderActions) && <Th align="right">Actions</Th>}</THead>
        <TBody>{names.map((name) => {
          const sources = (step.sources ?? []).filter((s) => s.name === name);
          const base = sources.find((s) => s.origin === "binding") ?? sources.find((s) => s.origin === "team");
          const alternatives = sources.filter((s) => s !== base);
          const binding = bindings.find((b) => b.secret_name_for_workflow === name);
          const contextCollision = binding?.kind === "context";
          const dangling = step.dangling_bindings.some((b) => b.name === name);
          return <Tr key={name} className="block py-2 sm:table-row sm:py-0">
            <Td className="block align-top break-words sm:table-cell">
              <span className="font-mono">{name}</span>
              <div className="text-caption text-fg-subtle">{step.optional.includes(name) ? "Optional" : "Required"}</div>
            </Td>
            <Td className="block align-top break-words sm:table-cell">
              {base ? <><div className="font-mono text-sm">{base.secret_name}</div><Badge variant="neutral">{scope(base)}</Badge></> :
                <span className="text-fg-muted">No team default</span>}
              {contextCollision && <div className="text-xs text-warning-fg">Name occupied by a context binding · edit it in advanced settings</div>}
              {dangling && <div className="text-xs text-warning-fg">Binding unavailable · check advanced settings</div>}
            </Td>
            <Td className="block align-top break-words sm:table-cell">
              {alternatives.length ? <details className="max-w-md">
                <summary className="cursor-pointer text-sm text-accent-text">{alternatives.length} {alternatives.length === 1 ? "alternative" : "alternatives"}</summary>
                <ul className="mt-2 space-y-2 text-xs">{alternatives.map((s, i) => <li key={i}>
                  <span className={s.unavailable ? "text-warning-fg" : "font-mono"}>{s.unavailable ? "Unavailable secret · check this override" : s.secret_name}</span>
                  <div className="text-fg-muted">{s.origin === "team" ? "Team fallback · when no higher-priority source applies" : scope(s)}</div>
                </li>)}</ul>
                <p className="mt-2 text-caption text-fg-muted">Launch overrides take priority over your personal secret, then the bot binding, then the same-name team secret. Each exception applies only to its own context.</p>
              </details> : <span className="text-fg-muted">None configured</span>}
            </Td>
            {(canManage || renderActions) && <Td align="right" className="block align-top sm:table-cell">{renderActions ? renderActions(name) : <Button size="sm" variant="secondary" onClick={() => binding ? onEdit(binding) : onBind(name)}>{contextCollision ? "Edit context binding" : binding ? "Edit binding" : "Set binding"}</Button>}</Td>}
          </Tr>;
        })}</TBody>
      </Table>
    </div>
  );
}
