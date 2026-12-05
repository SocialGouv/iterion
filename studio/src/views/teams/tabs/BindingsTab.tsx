import { botSetupKey, getBotSetup } from "@/api/botSetup";
import { useAuth } from "@/auth/AuthContext";
import { SettingsDetails } from "@/components/shared/SettingsDetails";
import BotSecretSources from "@/components/shared/BotSecretSources";

import { errorMessage } from "@/lib/errorHints";
import { formatDateTime } from "@/lib/format";
import { useEffect, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { useLocation, useSearch } from "wouter";
import { InlineBanner } from "@/components/ui/InlineBanner";

import {
  FeatureUnavailableError,
  effectiveKind,
  type BindingKind,
  type BotSecretBinding,
  botSecretsHref,
  invalidateBotSecretViews,
  createBinding,
  deleteBinding,
  listBindings,
  updateBinding,
} from "@/api/botBindings";
import { type GenericSecretView, listTeamSecrets } from "@/api/secrets";

import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Dialog } from "@/components/ui/Dialog";
import { EmptyState } from "@/components/ui/EmptyState";
import { Input } from "@/components/ui/Input";
import { Select } from "@/components/ui/Select";
import { Table, THead, Th, TBody, Tr, Td, TableSkeleton } from "@/components/ui/Table";
import { TagInput } from "@/components/ui/TagInput";
import ConfirmDialog from "@/components/shared/ConfirmDialog";
import { useAsyncAction } from "@/hooks/useAsyncAction";
import { useBotsStore } from "@/store/bots";

interface Props {
  teamID: string;
  canManage: boolean;
}

export default function BindingsTab(props: Props) {
  const { user } = useAuth();
  const callerID = user?.id ?? "anonymous";
  const firstBot = useBotsStore((s) => s.bots?.[0]?.name ?? "");
  const selectedBot = new URLSearchParams(useSearch()).get("bot") ?? firstBot;
  return <TeamBindingsTab key={`${props.teamID}:${callerID}:${selectedBot}`} {...props} callerID={callerID} />;
}

function TeamBindingsTab({ teamID, canManage: canManageTeam, callerID }: Props & { callerID: string }) {
  // Bots come from the shared catalog cache so a manifest edit elsewhere
  // re-renders the picker. Without a deep link the first entry is selected;
  // the wrapper remounts if that default changes, closing any stale dialog.
  const bots = useBotsStore((s) => s.bots) ?? [];
  const botsLoading = useBotsStore((s) => s.loading);
  const botsError = useBotsStore((s) => s.error);
  const fetchBots = useBotsStore((s) => s.fetch);
  const queryClient = useQueryClient();
  const search = useSearch();
  const selectedBot = new URLSearchParams(search).get("bot");
  // URL selection wins, including an unknown name: never silently switch a
  // deep link to the first bot and then mutate the wrong one.
  const activeBot = selectedBot === null ? (bots[0]?.name ?? "") : selectedBot;
  const canManage = canManageTeam && bots.some((bot) => bot.name === activeBot);
  // Mutation failures report through setActionErr; load failures surface
  // from the bindings query. One banner shows whichever is current.
  const [actionErr, setActionErr] = useState<string | null>(null);
  const [creating, setCreating] = useState(false);
  const [newName, setNewName] = useState("");
  const [editing, setEditing] = useState<BotSecretBinding | null>(null);
  const [deleting, setDeleting] = useState<BotSecretBinding | null>(null);
  const [, navigate] = useLocation();

  useEffect(() => {
    void fetchBots();
  }, [fetchBots]);

  // Personal secrets are shown by the setup view, never offered as a team binding.
  const secretsQuery = useQuery({
    queryKey: ["team-secrets", teamID, callerID],
    queryFn: () => listTeamSecrets(teamID),
  });
  const secrets = (secretsQuery.data ?? []).filter((s) => !s.scope_user_id);
  const secretsLoading = secretsQuery.isLoading;

  const bindingsQuery = useQuery({
    queryKey: ["bot-bindings", teamID, activeBot],
    queryFn: () => listBindings(teamID, activeBot),
    enabled: activeBot !== "",
  });
  const bindings = bindingsQuery.data ?? [];
  const setupQuery = useQuery({
    queryKey: [...botSetupKey(teamID, activeBot), callerID],
    queryFn: () => getBotSetup(teamID, activeBot),
    enabled: activeBot !== "",
  });
  // isFetching (not isLoading): the pre-query code skeletoned the table
  // on every reload, including post-mutation refreshes.
  const loading = bindingsQuery.isFetching;
  const unavailable = bindingsQuery.error instanceof FeatureUnavailableError;
  const err =
    actionErr ??
    (bindingsQuery.error && !unavailable && !loading
      ? errorMessage(bindingsQuery.error)
      : null);

  const reload = () => {
    setActionErr(null);
    invalidateBotSecretViews(queryClient, teamID, activeBot);
  };

  const doDelete = async () => {
    if (!deleting) return;
    try {
      await deleteBinding(teamID, deleting.bot_id, deleting.id);
      setDeleting(null);
      reload();
    } catch (e) {
      setActionErr(errorMessage(e));
    }
  };

  const noBots = !botsLoading && !botsError && bots.length === 0;
  const noSecrets = !secretsLoading && secrets.length === 0;

  return (
    <div className="space-y-6">
      {selectedBot && !botsLoading && !bots.some((bot) => bot.name === selectedBot) && <InlineBanner tone="warning" layout="inline">This bot is not in the current catalog. Pick a bot to manage its bindings.</InlineBanner>}
      {unavailable && <InlineBanner tone="warning" layout="inline">Explicit bindings are not enabled on this server. Inherited sources can still be inspected.</InlineBanner>}
      {botsError && <InlineBanner tone="warning" layout="inline">The bot catalog could not be loaded.</InlineBanner>}
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}

      <div className="flex flex-wrap items-end justify-between gap-2">
        <div>
          <div className="font-medium">Bot secrets</div>
          <p className="text-xs text-fg-subtle">
            See the secrets this bot needs, their team sources and launch-specific overrides.
            Manage explicit bindings and pinned context documents in advanced settings.
          </p>
          <p className="text-caption text-fg-subtle mt-0.5">
            Values come from{" "}
            <button
              type="button"
              className="text-accent-text hover:underline"
              onClick={() => navigate(`/integrations?tab=secrets&bot=${encodeURIComponent(activeBot)}`)}
            >
              Secrets
            </button>
            .
          </p>
        </div>
        <div className="flex flex-wrap items-center gap-3">
          <label className="text-xs text-fg-muted">Bot:</label>
          <Select
            value={activeBot}
            onChange={(e) => {
              // A stale mutation error doesn't apply to the newly-picked bot.
              setActionErr(null);
              navigate(botSecretsHref(e.target.value));
              setCreating(false);
              setEditing(null);
              setDeleting(null);
            }}
            disabled={noBots}
          >
            <option value="" disabled>
              — select a bot —
            </option>
            {selectedBot && !bots.some((b) => b.name === selectedBot) && <option value={selectedBot}>{selectedBot} (not in catalog)</option>}
            {bots.map((b) => (
              <option key={b.name} value={b.name}>
                {b.display_name ? `${b.display_name} (${b.name})` : b.name}
              </option>
            ))}
          </Select>
          {canManage && activeBot && (
            <Button
              size="sm"
              disabled={!secretsQuery.isSuccess || !bindingsQuery.isSuccess}
              variant="primary"
              // The bot picker beside it takes the row's full width: without
              // shrink-0 the button gives up width and its label wraps.
              className="shrink-0"
              onClick={() => { setNewName(""); setCreating(true); }}
              title={noSecrets ? "A secret binding needs a team secret first — a context binding does not" : undefined}
            >
              Add binding
            </Button>
          )}
        </div>
      </div>

      {secretsQuery.isError && <InlineBanner tone="warning" layout="inline">
        Team secrets could not be loaded. Binding sources cannot be checked.
        <Button size="sm" variant="secondary" onClick={() => void secretsQuery.refetch()}>Retry</Button>
      </InlineBanner>}
      {activeBot && (setupQuery.isError ? <InlineBanner tone="warning" layout="inline">
        Secret origins could not be loaded.
        <Button size="sm" variant="secondary" onClick={() => void setupQuery.refetch()}>Retry</Button>
      </InlineBanner> : setupQuery.isPending ? <TableSkeleton rows={2} cols={4} /> : setupQuery.data &&
        <BotSecretSources step={setupQuery.data.secrets} bindings={bindings}
          canManage={canManage && !bindingsQuery.isError && !bindingsQuery.isPending && !secretsQuery.isError && !secretsQuery.isPending}
          onEdit={setEditing} onBind={(name) => { setNewName(name); setCreating(true); }} />)}

      <SettingsDetails title={`Advanced settings · explicit bindings (${bindings.length})`}>
      {(noBots ? (
          <EmptyState
            title="No bots in your catalog yet"
            message="Bot secrets target bots discovered from your workspace or the marketplace. Once a bot exists on this server, pick it above to manage its secrets."
            action={
              <Button size="sm" variant="secondary" onClick={() => navigate("/bots")}>
                Open the Bots catalog
              </Button>
            }
          />
        ) : !activeBot ? (
          <EmptyState message="Pick a bot to view its secrets." />
        ) : loading ? (
          <TableSkeleton rows={4} cols={6} />
        ) : bindingsQuery.isError ? (
          <p className="text-sm text-fg-muted">Explicit bindings could not be loaded.</p>
        ) : bindings.length === 0 ? (
          <EmptyState
            message={
              canManage
                ? "No bindings for this bot. Add one to expose a team secret or a pinned context document to the workflow."
                : "No bindings for this bot. Ask an admin to add one."
            }
          />
        ) : (
          <Table caption={`Bindings for ${activeBot}`}>
            <THead>
              <Th>Workflow name</Th>
              <Th>Kind</Th>
              <Th>Source</Th>
              <Th>Allowed hosts</Th>
              <Th>Updated</Th>
              <Th align="right">Actions</Th>
            </THead>
            <TBody>
              {bindings.map((b) => {
                const kind = effectiveKind(b);
                const sec = secrets.find((s) => s.id === b.secret_id);
                const secretMissing = kind === "secret" && !sec && secretsQuery.isSuccess;
                return (
                  <Tr key={b.id}>
                    <Td className="font-mono">
                      {b.secret_name_for_workflow}
                      {b.degraded_reason && (
                        <div className="mt-1">
                          <Badge variant="warning" title={b.degraded_reason}>
                            degraded
                          </Badge>
                          <div className="text-caption text-fg-subtle mt-0.5 max-w-md break-words">
                            {b.degraded_reason}
                          </div>
                        </div>
                      )}
                    </Td>
                    <Td>
                      <Badge variant={kind === "context" ? "info" : "neutral"}>{kind}</Badge>
                    </Td>
                    <Td>
                      {kind === "context" ? (
                        b.context ? (
                          <div className="text-xs">
                            <div className="font-mono break-all">
                              {b.context.git_url} <span className="text-fg-muted">@</span>{" "}
                              {b.context.ref}
                            </div>
                            <div className="text-caption text-fg-subtle font-mono break-all">
                              {b.context.path}
                            </div>
                          </div>
                        ) : (
                          <span className="text-danger text-xs">No pinned source</span>
                        )
                      ) : !secretsQuery.isSuccess ? (
                        <span className="text-fg-muted">Source not checked</span>
                      ) : sec ? (
                        <span>
                          {sec.name}
                        </span>
                      ) : (
                        <div className="space-y-1">
                          <div className="text-danger text-xs">
                            Bound secret was deleted
                          </div>
                          <div className="text-caption text-fg-subtle font-mono break-all">
                            id: {b.secret_id}
                          </div>
                          {canManage && (
                            <div className="text-caption">
                              <button
                                type="button"
                                className="text-accent-text hover:underline"
                                onClick={() => setEditing(b)}
                              >
                                Pick a replacement
                              </button>
                              <span className="text-fg-subtle"> · </span>
                              <button
                                type="button"
                                className="text-danger hover:underline"
                                onClick={() => setDeleting(b)}
                              >
                                Remove binding
                              </button>
                            </div>
                          )}
                        </div>
                      )}
                    </Td>
                    <Td className="text-xs">
                      {(b.allowed_hosts ?? []).length === 0 ? (
                        <span className="text-fg-muted">workflow default</span>
                      ) : (
                        (b.allowed_hosts ?? []).map((h) => (
                          <span
                            key={h}
                            className="inline-block bg-surface-2 rounded px-1 mr-1"
                          >
                            {h}
                          </span>
                        ))
                      )}
                    </Td>
                    <Td className="text-fg-muted text-xs">
                      {formatDateTime(b.updated_at)}
                    </Td>
                    <Td align="right" className="space-x-1 whitespace-nowrap">
                      {canManage && (
                        <>
                          <Button
                            size="sm"
                            disabled={!secretsQuery.isSuccess}
                            variant={secretMissing ? "primary" : "secondary"}
                            onClick={() => setEditing(b)}
                          >
                            Edit
                          </Button>
                          <Button
                            size="sm"
                            variant="secondary"
                            className="text-danger"
                            onClick={() => setDeleting(b)}
                          >
                            Delete
                          </Button>
                        </>
                      )}
                    </Td>
                  </Tr>
                );
              })}
            </TBody>
          </Table>
        ))}

      </SettingsDetails>

      {(creating || editing) && activeBot && (
        <BindingDialog
          teamID={teamID}
          botID={activeBot}
          secrets={secrets}
          initial={editing}
          initialName={newName}
          onClose={() => {
            setCreating(false);
            setEditing(null);
          }}
          onSaved={() => {
            setCreating(false);
            setEditing(null);
            reload();
          }}
        />
      )}

      <ConfirmDialog
        open={deleting !== null}
        title="Delete binding?"
        message="This removes the explicit binding, not the stored secret. A same-name team secret or a launch override may still supply it. Context documents will no longer be attached by this binding."
        confirmLabel="Delete"
        confirmVariant="danger"
        onConfirm={() => void doDelete()}
        onCancel={() => setDeleting(null)}
      />
    </div>
  );
}

function BindingDialog({
  teamID,
  botID,
  secrets,
  initial,
  initialName,
  onClose,
  onSaved,
}: {
  teamID: string;
  botID: string;
  secrets: GenericSecretView[];
  initial: BotSecretBinding | null;
  initialName: string;
  onClose: () => void;
  onSaved: () => void;
}) {
  const [kind, setKind] = useState<BindingKind>(initial ? effectiveKind(initial) : "secret");
  const [secretID, setSecretID] = useState(initial?.secret_id ?? "");
  const [name, setName] = useState(initial?.secret_name_for_workflow ?? initialName);
  const [hosts, setHosts] = useState<string[]>(initial?.allowed_hosts ?? []);
  const [gitURL, setGitURL] = useState(initial?.context?.git_url ?? "");
  const [ref, setRef] = useState(initial?.context?.ref ?? "");
  const [path, setPath] = useState(initial?.context?.path ?? "");
  const [readCredID, setReadCredID] = useState(initial?.context?.secret_id ?? "");
  const { busy, error: err, run } = useAsyncAction();

  const submit = () =>
    run(async () => {
      if (kind === "context") {
        const context = {
          git_url: gitURL.trim(),
          ref: ref.trim(),
          path: path.trim(),
          secret_id: readCredID || undefined,
        };
        if (initial) {
          await updateBinding(teamID, botID, initial.id, {
            secret_name_for_workflow: name,
            context,
          });
        } else {
          await createBinding(teamID, botID, {
            kind: "context",
            secret_name_for_workflow: name,
            context,
          });
        }
      } else if (initial) {
        await updateBinding(teamID, botID, initial.id, {
          secret_id: secretID,
          secret_name_for_workflow: name,
          allowed_hosts: hosts,
        });
      } else {
        await createBinding(teamID, botID, {
          kind: "secret",
          secret_id: secretID,
          secret_name_for_workflow: name,
          allowed_hosts: hosts.length ? hosts : undefined,
        });
      }
      onSaved();
    });

  const valid =
    name.trim() !== "" &&
    (kind === "secret"
      ? secretID !== ""
      : gitURL.trim() !== "" && ref.trim() !== "" && path.trim() !== "");

  return (
    <Dialog
      open
      onOpenChange={(v) => {
        if (!v) onClose();
      }}
      title={initial ? "Edit binding" : "New binding"}
      widthClass="max-w-lg"
      footer={
        <>
          <Button variant="secondary" onClick={onClose}>
            Cancel
          </Button>
          <Button variant="primary" disabled={!valid} loading={busy} onClick={() => void submit()}>
            {initial ? "Save" : "Create"}
          </Button>
        </>
      }
    >
      {err && (
        <InlineBanner tone="danger" layout="inline" className="mb-3">
          {err}
        </InlineBanner>
      )}
      {initial && kind === "secret" && !secrets.some((s) => s.id === initial.secret_id) && (
        <InlineBanner tone="warning" layout="inline" className="mb-3">
          The secret behind this binding was deleted. Pick a replacement below (previous id:{" "}
          <span className="font-mono break-all">{initial.secret_id}</span>) or cancel and remove
          the binding.
        </InlineBanner>
      )}
      <div className="space-y-3 text-sm">
        <label className="block">
          <div className="text-xs text-fg-muted mb-1">Kind</div>
          {initial ? (
            // The kind is immutable: the update route never applies a kind
            // change, so the edit form shows it rather than offering one.
            <div>
              <Badge variant={kind === "context" ? "info" : "neutral"}>{kind}</Badge>
            </div>
          ) : (
            <Select value={kind} onChange={(e) => setKind(e.target.value as BindingKind)}>
              <option value="secret">secret — a team credential exposed to the workflow</option>
              <option value="context">context — a pinned document delivered to every run</option>
            </Select>
          )}
        </label>
        {kind === "secret" ? (
          <label className="block">
            <div className="text-xs text-fg-muted mb-1">Team secret</div>
            <Select value={secretID} onChange={(e) => setSecretID(e.target.value)}>
              <option value="">— pick a secret —</option>
              {secrets.map((s) => (
                <option key={s.id} value={s.id}>
                  {s.name}
                </option>
              ))}
            </Select>
          </label>
        ) : (
          <>
            <label className="block">
              <div className="text-xs text-fg-muted mb-1">Source repository</div>
              <Input
                value={gitURL}
                onChange={(e) => setGitURL(e.target.value)}
                placeholder="https://gitlab.example.com/org/bot-context.git"
              />
            </label>
            <label className="block">
              <div className="text-xs text-fg-muted mb-1">Ref (pin a tag or sha)</div>
              <Input value={ref} onChange={(e) => setRef(e.target.value)} placeholder="v1.4.2" />
              <div className="text-caption text-fg-subtle mt-1">
                A moving branch makes the document change under the operator's feet.
              </div>
            </label>
            <label className="block">
              <div className="text-xs text-fg-muted mb-1">Path in the source</div>
              <Input
                value={path}
                onChange={(e) => setPath(e.target.value)}
                placeholder="handbook/pricing.pdf"
              />
            </label>
            <label className="block">
              <div className="text-xs text-fg-muted mb-1">Read credential (optional)</div>
              <Select value={readCredID} onChange={(e) => setReadCredID(e.target.value)}>
                <option value="">— public repository —</option>
                {secrets.map((s) => (
                  <option key={s.id} value={s.id}>
                    {s.name}
                  </option>
                ))}
              </Select>
              <div className="text-caption text-fg-subtle mt-1">
                A team secret (PAT or deploy key) used only to READ the source; it is never
                exposed to the workflow.
              </div>
            </label>
          </>
        )}
        <label className="block">
          <div className="text-xs text-fg-muted mb-1">Workflow name</div>
          <Input
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder={kind === "secret" ? "forge_token" : "handbook"}
          />
          <div className="text-caption text-fg-subtle mt-1">
            {kind === "secret" ? (
              <>
                The name the bot's workflow declares in its <code>secrets:</code> block. Must
                match exactly.
              </>
            ) : (
              <>
                The name the bot's workflow declares in its <code>attachments:</code> block — the
                document arrives as the run attachment of that name. Must match exactly.
              </>
            )}
          </div>
        </label>
        {kind === "secret" && (
          <label className="block">
            <div className="text-xs text-fg-muted mb-1">Allowed egress hosts (optional)</div>
            <TagInput value={hosts} onChange={setHosts} placeholder="gitlab.example.com" />
            <div className="text-caption text-fg-subtle mt-1">
              If set, these hosts intersect (never broaden) the workflow's declared{" "}
              <code>hosts:</code>. Leave empty to keep the workflow default.
            </div>
          </label>
        )}
      </div>
    </Dialog>
  );
}
