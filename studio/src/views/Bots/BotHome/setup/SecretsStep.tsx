import { useAuth } from "@/auth/AuthContext";
import BotSecretSources from "@/components/shared/BotSecretSources";
import { useState } from "react";
import { Link } from "wouter";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { botSecretsHref, invalidateBotSecretViews, listBindings, createBinding, deleteBinding, updateBinding } from "@/api/botBindings";
import { type BotSetup } from "@/api/botSetup";
import { createTeamSecret, isValidSecretName, listTeamSecrets } from "@/api/secrets";
import { Badge, Button, Dialog, InlineBanner, Input } from "@/components/ui";
import { Combobox } from "@/components/ui/Combobox";
import { useConfirm } from "@/hooks/useConfirm";
import { errorMessage } from "@/lib/errorHints";
import { useUIStore } from "@/store/ui";

/** Secrets: each name the workflow needs, bound to a team secret here —
 *  pick an existing one, or create it and bind it in one go. A binding whose
 *  secret the launch drops is rebound or unbound here; context bindings and
 *  allowed hosts live in the Bot secrets tab. */
interface SecretsStepProps {
  setup: BotSetup;
  teamID: string;
  botName: string;
  canManage: boolean;
}

export default function SecretsStep(props: SecretsStepProps) {
  const { user } = useAuth();
  const callerID = user?.id ?? "anonymous";
  return <ScopedSecretsStep key={`${props.teamID}:${props.botName}:${callerID}`} {...props} callerID={callerID} />;
}

function ScopedSecretsStep({ setup, teamID, botName, canManage, callerID }: SecretsStepProps & { callerID: string }) {
  const s = setup.secrets;
  const queryClient = useQueryClient();
  const addToast = useUIStore((st) => st.addToast);
  const { confirm, dialog } = useConfirm();
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const secretsQuery = useQuery({
    queryKey: ["team-secrets", teamID, callerID],
    queryFn: () => listTeamSecrets(teamID),
    enabled:
      canManage &&
      (s.unbound.length > 0 || s.unbound_optional.length > 0 || s.dangling.length > 0),
  });

  const bindingsQuery = useQuery({
    queryKey: ["bot-secret-bindings", teamID, botName],
    queryFn: () => listBindings(teamID, botName),
    enabled: canManage,
  });
  const contexts = new Set((bindingsQuery.data ?? []).filter((b) => b.kind === "context").map((b) => b.secret_name_for_workflow));
  const teamSecrets = (secretsQuery.data ?? []).filter((secret) => !secret.scope_user_id);
  const refresh = () => invalidateBotSecretViews(queryClient, teamID, botName);

  // A name that already has a dangling binding is rebound in place: a second
  // binding on the same name is refused by the server.
  const danglingByName = new Map(s.dangling_bindings.map((d) => [d.name, d.binding_id]));
  const bind = async (name: string, secretID: string) => {
    setBusy(true);
    setErr(null);
    try {
      const danglingID = danglingByName.get(name);
      if (danglingID) {
        await updateBinding(teamID, botName, danglingID, { secret_id: secretID });
      } else {
        await createBinding(teamID, botName, {
          kind: "secret",
          secret_id: secretID,
          secret_name_for_workflow: name,
        });
      }
      addToast(`${name} bound`, "success");
      refresh();
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const unbind = async (name: string, bindingID: string) => {
    const ok = await confirm({
      title: `Unbind ${name}?`,
      message: `Remove the explicit binding for ${name}? The stored secret is kept. A same-name team secret or a launch override may still supply future runs.`,
      confirmLabel: "Unbind",
      confirmVariant: "danger",
    });
    if (!ok) return;
    setBusy(true);
    setErr(null);
    try {
      await deleteBinding(teamID, botName, bindingID);
      addToast(`${name} unbound`, "info");
      refresh();
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  const tabLink = (
    <p className="text-caption text-fg-muted">
      Context bindings and allowed hosts are set in{" "}
      <Link href={botSecretsHref(botName)} className="text-accent underline">
        Bot secrets
      </Link>
      .
    </p>
  );
  const repairCount = new Set([...s.unbound, ...s.unbound_optional, ...s.dangling]).size;
  const controls = (
      <ul className="space-y-1.5">
        {[
          ...s.unbound.map((name) => ({ name, optional: false })),
          ...s.unbound_optional.map((name) => ({ name, optional: true })),
        ].map(({ name, optional }) => contexts.has(name) ? (
          <li key={name} className="text-xs"><span className="font-mono">{name}</span> is occupied by a context binding. <Link href={botSecretsHref(botName)} className="text-accent underline">Manage context binding</Link></li>
        ) : (
          <UnboundRow
            key={name}
            name={name}
            optional={optional}
            teamID={teamID}
            canManage={canManage}
            busy={busy || !bindingsQuery.isSuccess}
            secrets={teamSecrets}
            onBind={(id) => void bind(name, id)}
            onCreated={(id) => {
              void queryClient.invalidateQueries({ queryKey: ["team-secrets", teamID] });
              invalidateBotSecretViews(queryClient, teamID);
              void bind(name, id);
            }}
          />
        ))}
        {(s.sources == null ? s.bound : []).map(({ name, secret_name: secretName, binding_id: bindingID, webhook_name: webhookName, subscription_id: subscriptionID, repo_full_name: repoFullName }) => (
          <li key={bindingID ?? `resolved:${name}`} className="flex flex-wrap items-center gap-2 text-xs">
            <Badge variant="success" size="sm">
              {bindingID ? "Explicit binding" : "Configured · origin unavailable"}
            </Badge>
            <span className="font-mono text-fg-default">{name}</span>
            <span className="text-fg-muted">← {secretName}</span>
            {webhookName && (
              <span className="text-fg-muted">for deliveries of webhook {webhookName} only</span>
            )}
            {subscriptionID && (
              <span className="text-fg-muted">for launches of subscription {subscriptionID} only</span>
            )}
            {repoFullName && (
              <span className="text-fg-muted">pinned by every launch on {repoFullName}</span>
            )}
            {canManage && bindingID && (
              <Button
                variant="secondary"
                size="sm"
                disabled={busy}
                aria-label={`Unbind ${name}`}
                onClick={() => void unbind(name, bindingID)}
              >
                Unbind
              </Button>
            )}
          </li>
        ))}
        {s.dangling_bindings.map(({ name, binding_id: bindingID }) => (
          <li key={`dangling:${bindingID}`} className="space-y-1">
            <div className="flex flex-wrap items-center gap-2 text-xs">
              <Badge variant="warning" size="sm">
                dangling
              </Badge>
              <span className="font-mono text-fg-default">{name}</span>
              <span className="text-fg-muted">
                bound to a secret a run cannot use (deleted, or not a team secret) — rebind or unbind it.
              </span>
            </div>
            {canManage && (
              <div className="flex flex-wrap items-center gap-2">
                <SecretPicker
                  id={`rebind-secret-${bindingID}`}
                  label={`Team secret to rebind ${name} to`}
                  name={name}
                  busy={busy}
                  secrets={teamSecrets}
                  action="Rebind"
                  onPick={(id) => void bind(name, id)}
                />
                <Button
                  variant="secondary"
                  size="sm"
                  disabled={busy}
                  aria-label={`Unbind ${name}`}
                  onClick={() => void unbind(name, bindingID)}
                >
                  Unbind
                </Button>
              </div>
            )}
          </li>
        ))}
      </ul>
  );
  if (
    s.state !== "unknown" &&
    s.required.length === 0 &&
    s.optional.length === 0 &&
    s.bound.length === 0 &&
    s.dangling_bindings.length === 0
  ) {
    return (
      <>
        <p className="text-xs text-fg-muted">This bot declares no secret.</p>
        {tabLink}
      </>
    );
  }

  return (
    <>
      {dialog}
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}
      {secretsQuery.isError && (
        <InlineBanner
          tone="danger"
          layout="inline"
          title="Couldn't load the team's secrets"
          action={
            <Button variant="secondary" size="sm" onClick={() => void secretsQuery.refetch()}>
              Retry
            </Button>
          }
        >
          {errorMessage(secretsQuery.error)}
        </InlineBanner>
      )}
      {bindingsQuery.isError && <InlineBanner tone="warning" layout="inline">Bindings could not be checked. Open Bot secrets to manage this configuration.</InlineBanner>}
      {s.sources != null && <BotSecretSources
        step={s}
        bindings={bindingsQuery.data ?? []} canManage={false} onBind={() => {}} onEdit={() => {}}
        renderActions={canManage && s.bound.some((binding) => binding.binding_id) ? (name) => {
          const bindingID = s.bound.find((b) => b.name === name)?.binding_id;
          return bindingID ? <Button size="sm" variant="secondary" disabled={busy} aria-label={`Unbind ${name}`} onClick={() => void unbind(name, bindingID)}>Unbind</Button> : null;
        } : undefined}
      />}
      {s.state === "unknown" && <InlineBanner tone="warning" layout="inline">Secret configuration could not be checked.</InlineBanner>}
      {s.sources == null ? controls : repairCount > 0 ? (
        <details>
          <summary className="cursor-pointer text-xs text-accent-text">Configure missing or unavailable bindings ({repairCount})</summary>
          <div className="mt-3">{controls}</div>
        </details>
      ) : null}
      {tabLink}
      {!canManage && s.unbound.length > 0 && (
        <p className="text-caption text-fg-muted">Ask a team admin to bind the missing secrets.</p>
      )}
    </>
  );
}

/** A team-secret combobox and its action button; the same-named secret is
 *  offered first. */
function SecretPicker({
  id,
  label,
  name,
  busy,
  secrets,
  action,
  onPick,
}: {
  id: string;
  label: string;
  name: string;
  busy: boolean;
  secrets: { id: string; name: string; last4?: string }[];
  action: string;
  onPick: (secretID: string) => void;
}) {
  const sameName = secrets.find((x) => x.name === name);
  const [picked, setPicked] = useState<string>("");
  const chosen = picked || sameName?.id || "";
  return (
    <>
      <label htmlFor={id} className="sr-only">
        {label}
      </label>
      <div className="w-56">
        <Combobox
          id={id}
          size="sm"
          value={chosen}
          placeholder="Pick a team secret…"
          options={secrets.map((x) => ({
            value: x.id,
            label: x.name,

          }))}
          onChange={(v) => setPicked(v)}
          disabled={busy}
        />
      </div>
      <Button variant="primary" size="sm" disabled={busy || !chosen} onClick={() => onPick(chosen)}>
        {action}
      </Button>
    </>
  );
}

function UnboundRow({
  name,
  optional,
  teamID,
  canManage,
  busy,
  secrets,
  onBind,
  onCreated,
}: {
  name: string;
  /** Declared `optional: true`: a run starts without it, and the steps
   *  reading it skip. */
  optional: boolean;
  teamID: string;
  canManage: boolean;
  busy: boolean;
  secrets: { id: string; name: string; last4?: string }[];
  onBind: (secretID: string) => void;
  onCreated: (secretID: string) => void;
}) {
  // Same-named team secret first: the name the workflow declares is the
  // usual name of the secret that feeds it.
  const [creating, setCreating] = useState(false);
  return (
    <li className="space-y-1">
      <div className="flex flex-wrap items-center gap-2 text-xs">
        <Badge variant={optional ? "warning" : "danger"} size="sm">
          {optional ? "optional, unbound" : "unbound"}
        </Badge>
        <span className="font-mono text-fg-default">{name}</span>
        {optional && <span className="text-fg-muted">the steps reading it skip</span>}
      </div>
      {canManage && (
        <div className="flex flex-wrap items-center gap-2">
          <SecretPicker
            id={`bind-secret-${name}`}
            label={`Team secret for ${name}`}
            name={name}
            busy={busy}
            secrets={secrets}
            action="Bind"
            onPick={onBind}
          />
          <Button variant="secondary" size="sm" disabled={busy} onClick={() => setCreating(true)}>
            Create secret…
          </Button>
        </div>
      )}
      {creating && (
        <CreateSecretDialog
          teamID={teamID}
          defaultName={name}
          onClose={() => setCreating(false)}
          onCreated={(id) => {
            setCreating(false);
            onCreated(id);
          }}
        />
      )}
    </li>
  );
}

function CreateSecretDialog({
  teamID,
  defaultName,
  onClose,
  onCreated,
}: {
  teamID: string;
  defaultName: string;
  onClose: () => void;
  onCreated: (secretID: string) => void;
}) {
  const [name, setName] = useState(defaultName);
  const [value, setValue] = useState("");
  const [busy, setBusy] = useState(false);
  const [err, setErr] = useState<string | null>(null);
  const nameCheck = isValidSecretName(name);
  const submit = async () => {
    setBusy(true);
    setErr(null);
    try {
      const created = await createTeamSecret(teamID, { name, secret: value });
      onCreated(created.id);
    } catch (e) {
      setErr(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };
  return (
    <Dialog
      open
      onOpenChange={(o) => {
        if (!o) onClose();
      }}
      title="Create a team secret"
      description="The secret is stored for the team and bound to this bot."
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            disabled={busy || !nameCheck.ok || !value}
            loading={busy}
            onClick={() => void submit()}
          >
            Create and bind
          </Button>
        </>
      }
    >
      <div className="space-y-3">
        {err && (
          <InlineBanner tone="danger" layout="inline">
            {err}
          </InlineBanner>
        )}
        <label className="block text-xs text-fg-muted">
          Name
          <Input value={name} onChange={(e) => setName(e.target.value)} className="font-mono" />
        </label>
        {!nameCheck.ok && name && <p className="text-caption text-danger">{nameCheck.error}</p>}
        <label className="block text-xs text-fg-muted">
          Value
          <Input
            type="password"
            autoComplete="new-password"
            value={value}
            onChange={(e) => setValue(e.target.value)}
          />
        </label>
      </div>
    </Dialog>
  );
}
