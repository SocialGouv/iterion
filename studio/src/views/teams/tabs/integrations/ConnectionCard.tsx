import { errorMessage } from "@/lib/errorHints";
import { useState } from "react";

import { ApiError } from "@/api/client";

import { Link } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import {
  type ForgeConnection,
  type ForgeHook,
  type ForgeIntegration,
  type ForgeSyncResult,
  applyForgeConnectionAvatar,
  deleteForgeConnection,
  disableForgeIntegration,
  forgeTeamRepoKey,
  listForgeIntegrationHooks,
  reauthorizeForgeConnection,
  replaceForgeConnectionToken,
  syncForgeIntegration,
  updateForgeIntegration,
} from "@/api/forgeConnections";
import { Badge } from "@/components/ui/Badge";
import { Button } from "@/components/ui/Button";
import { Checkbox } from "@/components/ui/Checkbox";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Input } from "@/components/ui/Input";
import { useAsyncAction } from "@/hooks/useAsyncAction";
import { formatDate } from "@/lib/format";
import { storedLabelFilter } from "@/lib/labelFilter";
import { addToRepoHref } from "@/views/addToRepo/model";
import { RepoBotsSettings } from "@/views/addToRepo/RepoBotsSettings";
import { repoDetailPath } from "@/views/RepoDetail/repoKey";

import { connectionKindLabel, connectionStatusLabel } from "./connectionLabels";
import { BRAND_LOGO_URL, type ConfirmFn, statusTone } from "./forgeShared";
import { WebhookBaseRow } from "./WebhookBaseRow";
import { SettingsDetails } from "@/components/shared/SettingsDetails";

export function ConnectionCard({
  teamID,
  conn,
  integrations,
  repoBots,
  canManage,
  onChanged,
  onError,
  confirm,
  logoUploadURL,
  compact = false,
}: {
  compact?: boolean;
  teamID: string;
  conn: ForgeConnection;
  /** The connection's integrations, or undefined when the team's list is
   *  unknown (in flight, or a read that failed). What this card DISPLAYS, and
   *  nothing else: an unknown list states neither a count nor a repo. The
   *  Enable panel reads the team's list itself, because whether a list is
   *  fresh is a fact about the read. */
  integrations?: ForgeIntegration[];
  repoBots: BotEntryWithSchema[];
  canManage: boolean;
  onChanged: () => void;
  onError: (m: string) => void;
  confirm: ConfirmFn;
  /** github_app only: the App's settings page where its logo is uploaded
   *  by hand (GitHub has no API for it). */
  logoUploadURL?: string;
}) {
  const [enabling, setEnabling] = useState(false);
  // What this card can list. The count it states, and the repos it offers to
  // disable, are what it was handed; an unknown list states neither.
  const enabledRepos = integrations ?? [];

  const disconnect = async () => {
    const count = integrations
      ? ` (${integrations.length} repo${integrations.length === 1 ? "" : "s"})`
      : "";
    const ok = await confirm({
      title: "Disconnect forge?",
      message: `Disconnecting removes every webhook iterion created on ${conn.account_login ?? conn.provider}${count}.`,
      confirmLabel: "Disconnect",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      await deleteForgeConnection(teamID, conn.id);
      onChanged();
    } catch (e) {
      onError(errorMessage(e));
    }
  };

  const disable = async (i: ForgeIntegration) => {
    const ok = await confirm({
      title: "Disable on this repo?",
      message: `Remove the iterion webhook from ${i.repo_full_name}?`,
      confirmLabel: "Disable",
      confirmVariant: "danger",
    });
    if (!ok) return;
    try {
      await disableForgeIntegration(teamID, i.id);
      onChanged();
    } catch (e) {
      onError(errorMessage(e));
    }
  };

  const repoList = <div>
        {!compact && <div className="text-sm font-medium text-fg-muted mb-3">Enabled repos</div>}
        {!integrations ? <p className="text-sm text-fg-muted">Repositories not checked.</p> : enabledRepos.length === 0 ? (
          <div className="text-fg-muted text-sm">None yet.</div>
        ) : (
          <ul className="space-y-4">
            {enabledRepos.map((i) => (
              <RepoRow
                key={i.id}
                teamID={teamID}
                integration={i}
                canManage={canManage}
                onChanged={onChanged}
                onDisable={() => disable(i)}
                onError={onError}
              />
            ))}
          </ul>
        )}
  </div>;

  return (
    <section className="border-t border-border-subtle py-5 space-y-4">
      <div className="flex flex-wrap items-start justify-between gap-3">
        <div className="min-w-0 break-words">
          <div className="font-medium">
            {conn.provider} · @{conn.account_login ?? "—"}
            <InlineBanner tone={statusTone(conn.status)} layout="inline" className="ml-2 inline-flex">
              {connectionStatusLabel(conn.status)}
            </InlineBanner>
          </div>
          <div className="text-xs text-fg-muted">
            {conn.forge_base_url ?? conn.provider} · {connectionKindLabel(conn.kind)}
          </div>
          {conn.purpose === "security_read" && (
            // The one place the role must be VISIBLE rather than filtered out:
            // this connection is absent from every target picker, and without
            // saying why, that absence reads as a bug.
            <Badge variant="neutral" size="sm" className="mt-1">
              Watch-only · Dependabot alerts
            </Badge>
          )}
        </div>
        {canManage && (
          <span className="flex shrink-0 items-center gap-1.5">
            {conn.kind === "oauth_app" &&
              (conn.status === "needs_reauth" || conn.status === "degraded") && (
                <ReauthorizeButton teamID={teamID} connID={conn.id} onError={onError} />
              )}
            <Button
              variant="danger"
              size="sm"
              onClick={disconnect}
            >
              Disconnect
            </Button>
          </span>
        )}
      </div>

      {conn.avatar_error && <InlineBanner tone="warning" layout="inline">Account appearance needs attention: {conn.avatar_error}</InlineBanner>}
      <SettingsDetails title="Connection settings" description="Account appearance and webhook address">
      <p className="text-xs text-fg-muted break-all">Connection ID: {conn.id}</p>
      <AvatarRow
        teamID={teamID}
        conn={conn}
        canManage={canManage}
        logoUploadURL={logoUploadURL}
        onChanged={onChanged}
        onError={onError}
        confirm={confirm}
      />

      <WebhookBaseRow
        teamID={teamID}
        conn={conn}
        canManage={canManage}
        onChanged={onChanged}
        onError={onError}
      />
      </SettingsDetails>

      <ReplaceTokenRow
        teamID={teamID}
        conn={conn}
        canManage={canManage}
        onChanged={onChanged}
        onError={onError}
      />

      {compact ? <SettingsDetails title="Repositories on this connection" description={integrations ? `${enabledRepos.length} enabled` : "Not checked"}>{repoList}</SettingsDetails> : repoList}

      {canManage &&
        (enabling ? (
          <RepoBotsSettings
            teamID={teamID}
            conn={conn}
            repoBots={repoBots}
            onDone={() => {
              setEnabling(false);
              onChanged();
            }}
            onCancel={() => setEnabling(false)}
            onError={onError}
          />
        ) : (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setEnabling(true)}
          >
            + Enable a repo
          </Button>
        ))}
    </section>
  );
}

// AvatarRow is the connection's face: whether the account behind it wears the
// iterion-bot avatar, and the action to give it one. Only a PAT connection on
// GitLab/Forgejo can be branded through iterion — a bot identity gets it at
// connect time; a dedicated account the forge does not flag as a bot needs the
// operator's word, hence the confirmation before `force`. An OAuth connection
// is a person's account and shows nothing; GitHub has no API, so a github_app
// connection links to the manual upload instead.
function AvatarRow({
  teamID,
  conn,
  canManage,
  logoUploadURL,
  onChanged,
  onError,
  confirm,
}: {
  teamID: string;
  conn: ForgeConnection;
  canManage: boolean;
  logoUploadURL?: string;
  onChanged: () => void;
  onError: (m: string) => void;
  confirm: ConfirmFn;
}) {
  const [busy, setBusy] = useState(false);
  if (conn.kind === "oauth_app") return null;
  if (conn.provider === "github") {
    if (conn.kind !== "github_app") return null;
    return (
      <div className="flex flex-wrap items-center gap-3 text-caption text-fg-muted">
        <span>App logo: a manual upload on GitHub (no API for it).</span>
        {logoUploadURL && (
          <a
            href={logoUploadURL}
            target="_blank"
            rel="noreferrer"
            className="text-accent-text hover:underline"
          >
            Upload the iterion-bot logo ↗
          </a>
        )}
        <a href={BRAND_LOGO_URL} download="iterion-bot.png" className="text-accent-text hover:underline">
          Download the logo
        </a>
      </div>
    );
  }

  const isBot = conn.account_kind === "bot";
  // The dialog opens on what iterion knows: the forge's own answer when a 409
  // brought one (it may not flag the account — or may have refused to describe
  // it), the connection's recorded kind otherwise.
  const vouch = (reason?: string) =>
    confirm({
      title: "Rebrand this account?",
      message: (
        <span>
          {reason ? (
            <>{reason}.</>
          ) : (
            <>
              {conn.forge_base_url ?? conn.provider} does not flag{" "}
              <span className="font-mono">@{conn.account_login}</span> as a bot.
            </>
          )}{" "}
          Apply the iterion-bot avatar only if this is a dedicated account for iterion — never a
          person&apos;s.
        </span>
      ),
      confirmLabel: "Apply the avatar",
    });
  // A 409 reads "<why iterion cannot vouch>; if it is a dedicated account …,
  // apply with force": the dialog shows the why and is the force itself.
  const refusalReason = (e: ApiError) =>
    (e.detail ?? e.message).replace(/;\s*if it is a dedicated account.*$/, "");
  // A refusal still taught the server something (the account's kind, a forge
  // error kept on the record): refetch, then show the reason. onChanged clears
  // the banner synchronously and onError re-sets it in the same batch — keep
  // this order.
  const fail = (e: unknown) => {
    onChanged();
    // The banner quotes the server's reason, not the transport's prefix.
    onError(e instanceof ApiError && e.detail ? e.detail : errorMessage(e));
  };
  const apply = async () => {
    // A known non-bot account needs the operator's word up front. An account
    // of UNKNOWN kind (a connection older than the field) is tried as-is: the
    // server learns the kind from the forge and only a 409 asks for the word.
    let force = false;
    if (conn.account_kind && !isBot) {
      if (!(await vouch())) return;
      force = true;
    }
    setBusy(true);
    try {
      await applyForgeConnectionAvatar(teamID, conn.id, { force });
      onChanged();
    } catch (e) {
      if (!force && e instanceof ApiError && e.status === 409) {
        if (!(await vouch(refusalReason(e)))) {
          onChanged(); // the server recorded the learned kind
          return;
        }
        try {
          await applyForgeConnectionAvatar(teamID, conn.id, { force: true });
          onChanged();
        } catch (e2) {
          fail(e2);
        }
        return;
      }
      fail(e);
    } finally {
      setBusy(false);
    }
  };

  const applied = conn.avatar_applied_at;
  return (
    <div className="space-y-1">
      {conn.avatar_error && (
        // A failed re-apply does not undo an earlier success: the account
        // still wears the avatar it got, and the badge below says so.
        <InlineBanner tone={applied ? "warning" : "danger"} layout="inline">
          {applied ? "Last avatar upload failed" : "iterion-bot avatar not applied"}:{" "}
          {conn.avatar_error}
        </InlineBanner>
      )}
      <div className="flex flex-wrap items-center gap-2 text-caption text-fg-muted">
        {applied ? (
          <Badge variant="success" size="sm">
            iterion-bot avatar · {formatDate(applied)}
          </Badge>
        ) : (
          <span>{isBot ? "Bot account" : "Account"} without the iterion-bot avatar.</span>
        )}
        {canManage && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => void apply()}
            loading={busy}
            disabled={busy}
            title="Upload the iterion-bot avatar onto this account"
          >
            {applied || conn.avatar_error ? "Re-apply the avatar" : "Apply iterion-bot avatar"}
          </Button>
        )}
      </div>
    </div>
  );
}

// ReauthorizeButton is the in-place repair of a dead OAuth grant
// (#2698): the same OAuth flow with the connection pinned, so the fresh token
// pair is sealed INTO the existing row and the enabled repos, hooks and
// minted bots stay put — where re-running the connect wizard would mint a
// second connection next to the dead one. On success the browser leaves for
// the forge; busy stays on because the page is being replaced.
function ReauthorizeButton({
  teamID,
  connID,
  onError,
}: {
  teamID: string;
  connID: string;
  onError: (m: string) => void;
}) {
  const [busy, setBusy] = useState(false);
  const start = async () => {
    onError("");
    setBusy(true);
    try {
      const res = await reauthorizeForgeConnection(teamID, connID, window.location.pathname);
      window.location.href = res.authorize_url;
    } catch (e) {
      setBusy(false);
      onError(errorMessage(e));
    }
  };
  return (
    <Button
      variant="secondary"
      size="sm"
      onClick={() => void start()}
      loading={busy}
      disabled={busy}
      title="Re-run the OAuth grant for this exact connection — the enabled repos, hooks and bots stay put"
    >
      Re-authorise
    </Button>
  );
}

// ReplaceTokenRow is the in-place renewal of a PAT connection's token
// (#2488): a GitLab project/group access token must expire, and without this
// its expiry ended the connection. The operator rotates the token on the
// forge, then pastes the new value here; the server refuses a token of
// another account, so the hooks and enabled repos survive the swap. The value
// is write-only — it is never read back or shown.
function ReplaceTokenRow({
  teamID,
  conn,
  canManage,
  onChanged,
  onError,
}: {
  teamID: string;
  conn: ForgeConnection;
  canManage: boolean;
  onChanged: () => void;
  onError: (m: string) => void;
}) {
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState("");
  const [busy, setBusy] = useState(false);

  if (conn.kind !== "pat") return null;
  const inputID = `replace-token-${conn.id}`;

  const save = async () => {
    onError("");
    setBusy(true);
    try {
      await replaceForgeConnectionToken(teamID, conn.id, draft.trim());
      setDraft("");
      setEditing(false);
      onChanged();
    } catch (e) {
      onError(errorMessage(e));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-1">
      {!editing && canManage && (
        <div className="flex flex-wrap items-center gap-2 text-caption text-fg-muted">
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setEditing(true)}
            disabled={busy}
            title="Paste a replacement personal access token (rotate it on the forge first)"
          >
            Replace token
          </Button>
        </div>
      )}
      {canManage && editing && (
        <div className="flex flex-wrap items-end gap-2">
          <div className="min-w-0 flex-1 max-w-sm">
            <label htmlFor={inputID} className="block text-caption text-fg-muted">
              New personal access token
            </label>
            <Input
              id={inputID}
              type="password"
              value={draft}
              placeholder="glpat-…"
              // "new-password", not "off": a browser ignores "off" on a
              // password input and fills the saved login's password into it.
              autoComplete="new-password"
              onChange={(e) => setDraft(e.target.value)}
              disabled={busy}
            />
          </div>
          <Button
            variant="secondary"
            size="sm"
            onClick={() => void save()}
            loading={busy}
            disabled={busy || draft.trim() === ""}
          >
            Replace
          </Button>
          <Button variant="secondary" size="sm" onClick={() => setEditing(false)} disabled={busy}>
            Cancel
          </Button>
        </div>
      )}
      <div className="text-micro text-fg-subtle">
        The token must belong to @{conn.account_login ?? "the connected account"} — rotate it on the
        forge, then paste the new value here.
      </div>
    </div>
  );
}

// RepoRow renders one enabled repo with its issue-sync toggle ("Sync issues
// to board", forge→board mirroring) and a "Sync now" button that fires
// a one-shot sync and surfaces the returned counts inline. Local optimistic
// state on the toggle keeps the checkbox responsive across the PATCH.
function RepoRow({
  teamID,
  integration,
  canManage,
  onChanged,
  onDisable,
  onError,
}: {
  teamID: string;
  integration: ForgeIntegration;
  canManage: boolean;
  onChanged: () => void;
  onDisable: () => void;
  onError: (m: string) => void;
}) {
  const [syncEnabled, setSyncEnabled] = useState(!!integration.sync_issues_enabled);
  const [lastSync, setLastSync] = useState<ForgeSyncResult | null>(null);
  const toggleAction = useAsyncAction();
  const syncAction = useAsyncAction();
  const labelFilter = storedLabelFilter(integration);

  const onToggle = async (next: boolean) => {
    // Optimistic: flip immediately, revert on error so the checkbox never
    // strands in a state the server didn't accept.
    setSyncEnabled(next);
    const updated = await toggleAction.run(
      () => updateForgeIntegration(teamID, integration.id, { sync_issues_enabled: next }),
      onError,
    );
    if (updated) {
      setSyncEnabled(!!updated.sync_issues_enabled);
      onChanged();
    } else {
      setSyncEnabled(!next);
    }
  };

  // A read the page budget or the forge cut short is refused whole (502) and
  // holds the integration's high-water mark, so this refusal is the only
  // statement anything makes about a window the board is missing: it goes to
  // the operator, and the counts of an earlier pass leave the screen with it.
  //
  // A sync changes no integration row, so this handler feeds the tab's banner
  // and never reaches onChanged — the only thing that clears it. So do
  // RepoBotsSettings.loadRepos and OAuthAppsSection.install: clearing the
  // channel where the attempt STARTS is what keeps the banner about the
  // current state, at all three sites. Without it the refusal of a pass a
  // later one replaced stays on screen, over that pass's green counts.
  const onSyncNow = async () => {
    onError("");
    setLastSync(null);
    const res = await syncAction.run(
      () => syncForgeIntegration(teamID, integration.id),
      onError,
    );
    if (res) {
      setLastSync(res);
    }
  };

  return (
    <li className="border-t border-border-subtle pt-1 space-y-1">
      <div className="flex flex-wrap items-center justify-between gap-3 text-sm">
        <span>
          <Link
            href={repoDetailPath(integration)}
            className="break-all font-mono underline underline-offset-2"
            title={`Repository details — ${integration.repo_full_name}`}
          >
            {integration.repo_full_name}
          </Link>{" "}
          <span className="text-fg-muted">· {integration.bot_ids.join(", ")}</span>
          {labelFilter.length > 0 && (
            // The filter narrows which issue label starts the bots named just
            // before it: a repo whose bots stay silent on a label is read
            // here, without opening the Enable panel.
            <span
              className="text-fg-muted"
              title="Only these freshly applied issue labels start this repo's bots — pull requests and commands are not filtered"
            >
              {" "}
              · starts only on issue labels:{" "}
              <span className="font-mono">{labelFilter.join(", ")}</span>
            </span>
          )}
          {integration.project_bot?.login && (
            <span
              className="text-fg-muted"
              title="This repository's reviews are posted by a bot iterion created on it"
            >
              {" "}
              · posts as <span className="font-mono">@{integration.project_bot.login}</span>
              {integration.project_bot.expires_at && (
                <> · token expires {formatDate(integration.project_bot.expires_at)}</>
              )}
              {integration.project_bot.rotation_error && (
                <span className="text-warning-fg">
                  {" "}
                  — token rotation failed: {integration.project_bot.rotation_error}
                </span>
              )}
            </span>
          )}
        </span>
        {canManage && (
          <span className="flex shrink-0 items-center gap-1.5">
            <Link
              href={addToRepoHref({ repoKey: forgeTeamRepoKey(integration) })}
            >
              <Button variant="secondary" size="sm" title="Add more bots to this repo">
                Add bots…
              </Button>
            </Link>
            <Button variant="danger" size="sm" onClick={onDisable}>
              Disable
            </Button>
          </span>
        )}
      </div>
      {canManage && (
        <div className="flex items-center justify-between gap-2">
          <Checkbox
            label="Sync issues to board"
            checked={syncEnabled}
            disabled={toggleAction.busy}
            onChange={(e) => void onToggle(e.target.checked)}
          />
          <Button
            variant="secondary"
            size="sm"
            onClick={() => void onSyncNow()}
            loading={syncAction.busy}
            disabled={syncAction.busy}
            title="Pull the forge's issues onto the board now"
          >
            Sync now
          </Button>
        </div>
      )}
      {lastSync && (
        <InlineBanner tone="success" layout="inline">
          Synced {lastSync.synced} issue{lastSync.synced === 1 ? "" : "s"} ·{" "}
          {lastSync.created} created · {lastSync.updated} updated
        </InlineBanner>
      )}
      <WebhooksPanel teamID={teamID} integrationID={integration.id} />
    </li>
  );
}

// WebhooksPanel is a collapsible audit panel that lazy-loads the forge-side
// registered hooks for an integration's repo on first expand, so the operator
// can confirm iterion's webhook is still live on the forge.
function WebhooksPanel({
  teamID,
  integrationID,
}: {
  teamID: string;
  integrationID: string;
}) {
  const [expanded, setExpanded] = useState(false);
  const [hooks, setHooks] = useState<ForgeHook[] | null>(null);
  const action = useAsyncAction();

  const load = async () => {
    const res = await action.run(() => listForgeIntegrationHooks(teamID, integrationID));
    if (res) setHooks(res);
  };

  const toggle = () => {
    const next = !expanded;
    setExpanded(next);
    if (next && hooks === null && !action.busy) void load();
  };

  return (
    <div>
      <button
        type="button"
        onClick={toggle}
        className="text-micro text-accent-text hover:underline"
        aria-expanded={expanded}
      >
        {expanded ? "Hide webhooks" : "Webhooks"}
      </button>
      {expanded && (
        <div className="mt-1 space-y-1">
          {action.busy && (
            <p className="text-micro text-fg-subtle italic">Loading webhooks…</p>
          )}
          {action.error && (
            <InlineBanner tone="danger" layout="inline">
              {action.error}
            </InlineBanner>
          )}
          {hooks && hooks.length === 0 && !action.busy && !action.error && (
            <p className="text-micro text-fg-subtle">
              No webhooks registered on the forge for this repo.
            </p>
          )}
          {(hooks ?? []).map((h) => (
            <div
              key={h.id}
              className="rounded border border-border-subtle bg-surface-2 p-1.5 space-y-0.5"
            >
              <div className="flex items-center gap-2">
                <Badge variant={h.active ? "success" : "neutral"} size="sm">
                  {h.active ? "active" : "inactive"}
                </Badge>
                <span className="font-mono text-micro text-fg-default truncate" title={h.url}>
                  {h.url}
                </span>
              </div>
              {h.events.length > 0 && (
                <div className="text-micro text-fg-muted truncate">
                  {h.events.join(", ")}
                </div>
              )}
            </div>
          ))}
        </div>
      )}
    </div>
  );
}
