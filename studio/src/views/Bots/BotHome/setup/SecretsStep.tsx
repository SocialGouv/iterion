import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";

import { createBinding, deleteBinding } from "@/api/botBindings";
import { type BotSetup, invalidateBotSetup } from "@/api/botSetup";
import { createTeamSecret, isValidSecretName, listTeamSecrets } from "@/api/secrets";
import { Badge, Button, Dialog, InlineBanner, Input } from "@/components/ui";
import { Combobox } from "@/components/ui/Combobox";
import { useConfirm } from "@/hooks/useConfirm";
import { errorMessage } from "@/lib/errorHints";
import { useUIStore } from "@/store/ui";

/** Secrets: each name the workflow needs, bound to a team secret here —
 *  pick an existing one, or create it and bind it in one go. */
export default function SecretsStep({
  setup,
  teamID,
  botName,
  canManage,
}: {
  setup: BotSetup;
  teamID: string;
  botName: string;
  canManage: boolean;
}) {
  const s = setup.secrets;
  const queryClient = useQueryClient();
  const addToast = useUIStore((st) => st.addToast);
  const { confirm, dialog } = useConfirm();
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const secretsQuery = useQuery({
    queryKey: ["team-secrets", teamID],
    queryFn: () => listTeamSecrets(teamID),
    enabled:
      canManage &&
      (s.unbound.length > 0 || s.unbound_optional.length > 0 || s.dangling.length > 0),
  });

  const refresh = () => {
    invalidateBotSetup(queryClient, teamID, botName);
    void queryClient.invalidateQueries({ queryKey: ["bot-secret-bindings", teamID, botName] });
  };

  const bind = async (name: string, secretID: string) => {
    setBusy(true);
    setErr(null);
    try {
      await createBinding(teamID, botName, {
        kind: "secret",
        secret_id: secretID,
        secret_name_for_workflow: name,
      });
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
      message: `${botName} stops receiving this secret on its next run. The team secret itself is kept.`,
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

  if (s.required.length === 0 && s.optional.length === 0 && s.bound.length === 0) {
    return <p className="text-xs text-fg-muted">This bot declares no secret.</p>;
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
      <ul className="space-y-1.5">
        {[
          ...s.unbound.map((name) => ({ name, optional: false })),
          ...s.unbound_optional.map((name) => ({ name, optional: true })),
        ].map(({ name, optional }) => (
          <UnboundRow
            key={name}
            name={name}
            optional={optional}
            teamID={teamID}
            canManage={canManage}
            busy={busy}
            secrets={secretsQuery.data ?? []}
            onBind={(id) => void bind(name, id)}
            onCreated={(id) => {
              void queryClient.invalidateQueries({ queryKey: ["team-secrets", teamID] });
              void bind(name, id);
            }}
          />
        ))}
        {s.bound.map(({ name, secret_name: secretName, binding_id: bindingID }) => (
          <li key={bindingID ?? `resolved:${name}`} className="flex flex-wrap items-center gap-2 text-xs">
            <Badge variant="success" size="sm">
              {bindingID ? "bound" : "resolved"}
            </Badge>
            <span className="font-mono text-fg-default">{name}</span>
            <span className="text-fg-muted">← {secretName}</span>
            {canManage && bindingID && (
              <Button
                variant="ghost"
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
        {s.dangling.map((name) => (
          <li key={`dangling:${name}`} className="flex flex-wrap items-center gap-2 text-xs">
            <Badge variant="warning" size="sm">
              dangling
            </Badge>
            <span className="font-mono text-fg-default">{name}</span>
            <span className="text-fg-muted">
              bound to a team secret that no longer exists — bind it again.
            </span>
          </li>
        ))}
      </ul>
      {!canManage && s.unbound.length > 0 && (
        <p className="text-caption text-fg-muted">Ask a team admin to bind the missing secrets.</p>
      )}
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
  const sameName = secrets.find((x) => x.name === name);
  const [picked, setPicked] = useState<string>("");
  const [creating, setCreating] = useState(false);
  const pickID = `bind-secret-${name}`;
  const chosen = picked || sameName?.id || "";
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
          <label htmlFor={pickID} className="sr-only">
            Team secret for {name}
          </label>
          <div className="w-56">
            <Combobox
              id={pickID}
              size="sm"
              value={chosen}
              placeholder="Pick a team secret…"
              options={secrets.map((x) => ({
                value: x.id,
                label: x.name,
                description: x.last4 ? `…${x.last4}` : undefined,
              }))}
              onChange={(v) => setPicked(v)}
              disabled={busy}
            />
          </div>
          <Button
            variant="primary"
            size="sm"
            disabled={busy || !chosen}
            onClick={() => onBind(chosen)}
          >
            Bind
          </Button>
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
          <Button variant="ghost" onClick={onClose}>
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
