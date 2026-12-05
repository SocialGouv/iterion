import { useAuth } from "@/auth/AuthContext";
import { invalidateBotSecretViews, botSecretsHref } from "@/api/botBindings";
import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";
import { useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useLocation, useSearch } from "wouter";
import { InlineBanner } from "@/components/ui/InlineBanner";

import {
  FeatureUnavailableError,
  type GenericSecretView,
  createMySecret,
  createTeamSecret,
  deleteMySecret,
  deleteTeamSecret,
  isValidSecretName,
  listMySecrets,
  listTeamSecrets,
  updateMySecret,
  updateTeamSecret,
} from "@/api/secrets";

import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { EmptyState } from "@/components/ui/EmptyState";
import { Input } from "@/components/ui/Input";
import { Table, THead, Th, TBody, Tr, Td, TableSkeleton } from "@/components/ui/Table";
import { SecretNameField } from "@/components/shared/SecretNameField";
import { useAsyncAction } from "@/hooks/useAsyncAction";
import { useConfirm } from "@/hooks/useConfirm";

interface Props {
  teamID: string;
  canManage: boolean;
}

export default function SecretsTab(props: Props) {
  const { user } = useAuth();
  const callerID = user?.id ?? "anonymous";
  return <ScopedSecretsTab key={`${props.teamID}:${callerID}`} {...props} callerID={callerID} />;
}

function ScopedSecretsTab({ teamID, canManage, callerID }: Props & { callerID: string }) {
  const bot = new URLSearchParams(useSearch()).get("bot");
  const [, navigate] = useLocation();
  const queryClient = useQueryClient();
  // Mutation failures report through setActionErr; load failures surface
  // from the team-secrets query. One banner shows whichever is current.
  const [actionErr, setActionErr] = useState<string | null>(null);
  const [creating, setCreating] = useState<null | "team" | "me">(null);
  const [rotating, setRotating] = useState<{ scope: "team" | "me"; rec: GenericSecretView } | null>(
    null,
  );
  const { confirm, dialog } = useConfirm();

  const teamSecretsQuery = useQuery({
    queryKey: ["team-secrets", teamID, callerID],
    queryFn: () => listTeamSecrets(teamID),
  });
  // Personal inventory failures must not look like an empty inventory.
  const mySecretsQuery = useQuery({
    queryKey: ["my-secrets", teamID, callerID],
    queryFn: () => listMySecrets(),
  });
  const teamSecrets = (teamSecretsQuery.data ?? []).filter((secret) => !secret.scope_user_id);
  const mySecrets = mySecretsQuery.data ?? [];
  const unavailable = teamSecretsQuery.error instanceof FeatureUnavailableError;
  const err =
    actionErr ??
    (teamSecretsQuery.error && !unavailable && !teamSecretsQuery.isFetching
      ? errorMessage(teamSecretsQuery.error)
      : null);

  const reload = () => {
    setActionErr(null);
    void queryClient.invalidateQueries({ queryKey: ["team-secrets", teamID] });
    void queryClient.invalidateQueries({ queryKey: ["my-secrets"] });
    invalidateBotSecretViews(queryClient);
  };

  const doDelete = async (scope: "team" | "me", rec: GenericSecretView) => {
    const ok = await confirm({
      title: `Delete ${rec.name}?`,
      message:
        "This removes the stored secret. Future launches may use another configured source or fail if a required secret has no fallback. Existing runs may keep the secret already supplied to them.",
      confirmLabel: "Delete",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      if (scope === "team") await deleteTeamSecret(teamID, rec.id);
      else await deleteMySecret(rec.id);
      reload();
    } catch (e) {
      setActionErr(errorMessage(e));
    }
  };

  if (unavailable) {
    return (
      <EmptyState
        title="Secrets not enabled on this server"
        message="Generic secrets require a multi-tenant deployment."
      />
    );
  }

  return (
    <div className="space-y-6">
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}

      {mySecretsQuery.isError && <InlineBanner tone="warning" layout="inline">
        Personal secrets could not be loaded.
        <Button size="sm" variant="secondary" onClick={() => void mySecretsQuery.refetch()}>Retry personal secrets</Button>
      </InlineBanner>}

      {/* No margin utility on this caption: under space-y the gap below a child
          IS its bottom margin, so a margin class here replaces that gap
          instead of trimming it — a negative one pulls the section heading
          up over the text. */}
      <p className="text-caption text-fg-subtle">
        Values injected into bots via{" "}
        <button
          type="button"
          className="text-accent-text hover:underline"
          onClick={() => navigate(bot ? botSecretsHref(bot) : "/integrations?tab=bindings")}
        >
          Bot secrets
        </button>
        .
      </p>

      <section>
        <SecretsSectionHeader
          title="Team secrets"
          description="Shared within this team. Bots receive them by matching name or through an explicit binding. Admin-managed."
          onCreate={canManage ? () => setCreating("team") : undefined}
        />
        <SecretsTable
          caption="Team secrets"
          scopeLabel="team"
          secrets={teamSecrets}
          loading={teamSecretsQuery.isFetching}
          emptyText={
            teamSecretsQuery.isError ? "Team inventory unavailable." : canManage
              ? "No team secrets yet. Use them in bot bindings to expose them to a workflow under a chosen name."
              : "No team secrets yet. Ask an admin to add them."
          }
          canManage={canManage}
          onRotate={(rec) => setRotating({ scope: "team", rec })}
          onDelete={(rec) => void doDelete("team", rec)}
        />
      </section>

      <section>
        <SecretsSectionHeader
          title="My secrets"
          description="For your launches in this team. A same-name personal secret overrides the bot binding and team default; launch-specific overrides take priority."
          onCreate={() => setCreating("me")}
        />
        <SecretsTable
          caption="My secrets"
          scopeLabel="personal"
          secrets={mySecrets}
          loading={mySecretsQuery.isFetching}
          emptyText={mySecretsQuery.isError ? "Personal inventory unavailable." : "No personal secrets yet."}
          canManage
          onRotate={(rec) => setRotating({ scope: "me", rec })}
          onDelete={(rec) => void doDelete("me", rec)}
        />
      </section>

      {creating && (
        <CreateSecretDialog
          scope={creating}
          teamID={teamID}
          onClose={() => setCreating(null)}
          onCreated={() => {
            setCreating(null);
            reload();
          }}
        />
      )}

      {rotating && (
        <RotateSecretDialog
          scope={rotating.scope}
          teamID={teamID}
          rec={rotating.rec}
          onClose={() => setRotating(null)}
          onRotated={() => {
            setRotating(null);
            reload();
          }}
        />
      )}

      {dialog}
    </div>
  );
}

function SecretsSectionHeader({
  title,
  description,
  onCreate,
}: {
  title: string;
  description: string;
  onCreate?: () => void;
}) {
  return (
    <div className="flex items-start justify-between mb-2">
      <div>
        <h3 className="font-medium">{title}</h3>
        <p className="text-xs text-fg-subtle mt-0.5">{description}</p>
      </div>
      {onCreate && (
        // The tab renders this header twice — team secrets and personal
        // secrets — so both buttons read "Add secret" and announce the same
        // thing. The accessible name carries the section it adds to; the
        // visible word stays first, so the name contains the label
        // (SC 2.5.3) and the visible text is untouched.
        <Button
          size="sm"
          variant="primary"
          aria-label={`Add secret (${title})`}
          onClick={onCreate}
        >
          Add secret
        </Button>
      )}
    </div>
  );
}

function SecretsTable({
  caption,
  scopeLabel,
  secrets,
  loading,
  emptyText,
  canManage,
  onRotate,
  onDelete,
}: {
  caption: string;
  /**
   * The scope this table's rows belong to, for their actions' accessible
   * names. The tab renders TWO of these tables and one secret name can
   * exist in both, so the name alone leaves two rows announcing "Rotate".
   */
  scopeLabel: string;
  secrets: GenericSecretView[];
  loading: boolean;
  emptyText: string;
  canManage: boolean;
  onRotate: (rec: GenericSecretView) => void;
  onDelete: (rec: GenericSecretView) => void;
}) {
  if (loading) return <TableSkeleton rows={4} cols={4} />;
  if (secrets.length === 0) return <EmptyState message={emptyText} />;
  return (
    <Table caption={caption} className="block [&_tbody]:block sm:table sm:[&_tbody]:table-row-group">
      <THead className="sr-only sm:not-sr-only">
        <Th>Name</Th>
        <Th>Created</Th>
        <Th>Last used</Th>
        {canManage && <Th align="right">Actions</Th>}
      </THead>
      <TBody>
        {secrets.map((s) => (
          <Tr key={s.id} className="block py-2 sm:table-row sm:py-0">
            <Td className="block break-all font-mono sm:table-cell">{s.name}</Td>
            <Td className="block text-fg-muted text-xs sm:table-cell">
              <span className="sm:hidden">Created · </span>{formatDateTime(s.created_at)}
            </Td>
            <Td className="block text-fg-muted text-xs sm:table-cell">
              <span className="sm:hidden">Last used · </span>{formatDateTime(s.last_used_at)}
            </Td>
            {canManage && <Td align="right" className="block space-x-1 whitespace-nowrap sm:table-cell">
              {(
                <>
                  {/* Visible word first, so the name contains the label
                      (SC 2.5.3); the visible text is untouched. */}
                  <Button
                    size="sm"
                    variant="secondary"
                    aria-label={`Rotate ${s.name} (${scopeLabel})`}
                    onClick={() => onRotate(s)}
                  >
                    Rotate
                  </Button>
                  <Button
                    size="sm"
                    variant="secondary"
                    className="text-danger"
                    aria-label={`Delete ${s.name} (${scopeLabel})`}
                    onClick={() => onDelete(s)}
                  >
                    Delete
                  </Button>
                </>
              )}
            </Td>}
          </Tr>
        ))}
      </TBody>
    </Table>
  );
}

function CreateSecretDialog({
  scope,
  teamID,
  onClose,
  onCreated,
}: {
  scope: "team" | "me";
  teamID: string;
  onClose: () => void;
  onCreated: () => void;
}) {
  const [name, setName] = useState("");
  const [secret, setSecret] = useState("");
  const { busy, error: err, run } = useAsyncAction();

  const v = isValidSecretName(name);

  const submit = () => {
    if (!v.ok || !secret) return;
    return run(async () => {
      if (scope === "team") await createTeamSecret(teamID, { name, secret });
      else await createMySecret({ name, secret });
      onCreated();
    });
  };

  return (
    <Dialog
      open
      onOpenChange={(v) => {
        if (!v) onClose();
      }}
      title={scope === "team" ? "Add team secret" : "Add personal secret"}
      description="The secret value is stored sealed; only the last4 + fingerprint are returned by the API."
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            Cancel
          </Button>
          <Button
            variant="primary"
            loading={busy}
            disabled={!v.ok || !secret}
            onClick={() => void submit()}
          >
            Create
          </Button>
        </>
      }
    >
      {err && (
        <InlineBanner tone="danger" layout="inline" className="mb-3">
          {err}
        </InlineBanner>
      )}
      <div className="space-y-3 text-sm">
        <SecretNameField value={name} onChange={setName} placeholder="GITLAB_TOKEN" />
        <label className="block">
          <div className="text-xs text-fg-muted mb-1">Secret value</div>
          <Input
            type="password"
            value={secret}
            onChange={(e) => setSecret(e.target.value)}
            placeholder="paste here — never shown again"
            // "new-password", not "off": a browser ignores "off" on a password
            // input and fills the saved login's password into it.
            autoComplete="new-password"
          />
        </label>
      </div>
    </Dialog>
  );
}

function RotateSecretDialog({
  scope,
  teamID,
  rec,
  onClose,
  onRotated,
}: {
  scope: "team" | "me";
  teamID: string;
  rec: GenericSecretView;
  onClose: () => void;
  onRotated: () => void;
}) {
  const [secret, setSecret] = useState("");
  const { busy, error: err, run } = useAsyncAction();

  const submit = () => {
    if (!secret) return;
    return run(async () => {
      if (scope === "team") await updateTeamSecret(teamID, rec.id, { secret });
      else await updateMySecret(rec.id, { secret });
      onRotated();
    });
  };

  return (
    <Dialog
      open
      onOpenChange={(v) => {
        if (!v) onClose();
      }}
      title={`Rotate ${rec.name}`}
      description="The previous value is replaced atomically. Workflows currently running continue with the old value until they finish."
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" loading={busy} disabled={!secret} onClick={() => void submit()}>
            Rotate
          </Button>
        </>
      }
    >
      {err && (
        <InlineBanner tone="danger" layout="inline" className="mb-3">
          {err}
        </InlineBanner>
      )}
      <label className="block text-sm">
        <div className="text-xs text-fg-muted mb-1">New value</div>
        <Input
          type="password"
          value={secret}
          onChange={(e) => setSecret(e.target.value)}
          placeholder="paste new value"
          // "new-password", not "off": a browser ignores "off" on a password
          // input and fills the saved login's password into it.
          autoComplete="new-password"
          autoFocus
        />
      </label>
    </Dialog>
  );
}
