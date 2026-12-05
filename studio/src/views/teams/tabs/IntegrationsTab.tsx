import { errorMessage } from "@/lib/errorHints";
import { useEffect, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Link, useLocation, useSearch } from "wouter";
import { ChevronRight } from "lucide-react";

import { FeatureUnavailableError } from "@/api/client";
import {
  forgeTeamRepoKey,
  listForgeConnections,
  listForgeIntegrations,
  listForgeOAuthApps,
} from "@/api/forgeConnections";
import { listTeamProvisionApprovals } from "@/api/orgGovernance";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { Button } from "@/components/ui/Button";
import { SettingsDetails } from "@/components/shared/SettingsDetails";
import { installationHref } from "@/views/botWiring/model";
import { EmptyState } from "@/components/ui/EmptyState";
import { useConfirm } from "@/hooks/useConfirm";
import { isRepoCapable } from "@/lib/triggers";
import { useBotsStore } from "@/store/bots";

import { ConnectForm } from "./integrations/ConnectForm";
import { connectionStatusLabel } from "./integrations/connectionLabels";
import { ConnectionCard } from "./integrations/ConnectionCard";
import { OAuthAppsSection } from "./integrations/OAuthAppsSection";
import SchedulesSection from "./integrations/SchedulesSection";

export default function IntegrationsTab({
  teamID,
  canManage,
  repoKey,
  repositoryScopeAvailable = true,
}: {
  teamID: string;
  canManage: boolean;
  repoKey?: string;
  repositoryScopeAvailable?: boolean;
}) {
  const queryClient = useQueryClient();
  // Mutations in the child sections report through setActionErr; load
  // failures surface from the queries. One banner shows whichever is
  // current.
  const [actionErr, setActionErr] = useState<string | null>(null);
  const { confirm, dialog } = useConfirm();

  // The connections + OAuth-apps keys are shared with the connect wizard
  // and RepoTargetSection, so a connection added there is fresh here
  // without a manual bridge.
  const connectionsQuery = useQuery({
    queryKey: ["forge-connections", teamID],
    queryFn: () => listForgeConnections(teamID),
  });
  const integrationsQuery = useQuery({
    queryKey: ["forge-integrations", teamID],
    queryFn: () => listForgeIntegrations(teamID),
  });
  const oauthAppsQuery = useQuery({
    queryKey: ["forge-oauth-apps", teamID],
    queryFn: () => listForgeOAuthApps(teamID),
  });
  // Provisioning requests parked for the org admin's approval (resolves []
  // on servers without the feature or orgs without the flag).
  const pendingApprovalsQuery = useQuery({
    queryKey: ["team-provision-approvals", teamID],
    queryFn: () => listTeamProvisionApprovals(teamID),
  });
  const pendingApprovals = pendingApprovalsQuery.data ?? [];
  const connections = connectionsQuery.data ?? [];
  const integrations = integrationsQuery.data ?? [];
  const visibleIntegrations = integrations.filter((i) => !repoKey || forgeTeamRepoKey(i) === repoKey);
  const oauthApps = oauthAppsQuery.data ?? [];
  const fetching =
    connectionsQuery.isFetching || integrationsQuery.isFetching || oauthAppsQuery.isFetching;
  const fetchError =
    connectionsQuery.error ?? integrationsQuery.error ?? oauthAppsQuery.error;
  const unavailable =
    connectionsQuery.error instanceof FeatureUnavailableError ||
    integrationsQuery.error instanceof FeatureUnavailableError ||
    oauthAppsQuery.error instanceof FeatureUnavailableError;
  // `||`, not `??`: a child clearing the channel at the start of a new
  // attempt reports the empty string, which has to HIDE the banner and let a
  // load failure through again — `??` would render it as a message.
  const err =
    actionErr ||
    (fetchError && !unavailable && !fetching ? errorMessage(fetchError) : null);
  // Bots come from the shared catalog cache so a metadata edit (e.g. in
  // the Bot panel) re-renders the connection cards immediately. We surface
  // every repo-capable bot — one that declares an invocations: block (forge
  // event / slash-command / schedule / board) or a legacy forge: block — not
  // just the two Revi bots. See lib/triggers.isRepoCapable.
  const allBots = useBotsStore((s) => s.bots);
  const botsWarning = useBotsStore((s) => s.error);
  const fetchBots = useBotsStore((s) => s.fetch);
  const repoCapableBots = useMemo(
    () => (allBots ?? []).filter(isRepoCapable),
    [allBots],
  );
  const search = useSearch();
  const [, navigate] = useLocation();

  // "Manual setup (advanced)" folds the legacy Connect-a-forge form + the
  // OAuth-apps registry away — the /integrations/connect wizard is the
  // recommended path. Closed by default, but auto-opened when the URL says
  // the operator is mid-manual-flow: an OAuth / GitHub-App return lands here
  // with ?connected= / ?installed= (the manual forms are where the result
  // shows), and a #connect-forge-form anchor deep-links straight to it.
  const oauthReturn = useMemo(() => {
    const q = new URLSearchParams(search);
    return q.has("connected") || q.has("installed");
  }, [search]);
  const installedAppID = useMemo(
    () => new URLSearchParams(search).get("installed") ?? "",
    [search],
  );
  const [manualOpen, setManualOpen] = useState(
    () => oauthReturn || window.location.hash === "#connect-forge-form",
  );
  useEffect(() => {
    if (oauthReturn) setManualOpen(true);
  }, [oauthReturn]);
  useEffect(() => {
    if (window.location.hash === "#connect-forge-form") {
      setManualOpen(true);
      document
        .getElementById("connect-forge-form")
        ?.scrollIntoView({ behavior: "smooth", block: "center" });
    }
  }, []);

  const reload = () => {
    setActionErr(null);
    void queryClient.invalidateQueries({ queryKey: ["forge-connections", teamID] });
    void queryClient.invalidateQueries({ queryKey: ["forge-integrations", teamID] });
    void queryClient.invalidateQueries({ queryKey: ["team-forge-repos", teamID] });
    void queryClient.invalidateQueries({ queryKey: ["forge-oauth-apps", teamID] });
    void queryClient.invalidateQueries({ queryKey: ["team-provision-approvals", teamID] });
  };

  useEffect(() => {
    void fetchBots();
  }, [fetchBots]);

  // Re-fetch when the tab/window regains focus. The GitHub App-Manifest flow
  // (and any OAuth-app registration done in another tab) navigates away and
  // returns here WITHOUT a teamID change, and the app-wide query client has
  // refetchOnWindowFocus off — without this the Connect form keeps showing a
  // stale "OAuth (no app)" for an app that was just registered, until a hard
  // reload.
  useEffect(() => {
    const refetch = () => {
      if (document.visibilityState === "visible") reload();
    };
    window.addEventListener("focus", refetch);
    document.addEventListener("visibilitychange", refetch);
    return () => {
      window.removeEventListener("focus", refetch);
      document.removeEventListener("visibilitychange", refetch);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [teamID]);

  if (unavailable) {
    return (
      <InlineBanner tone="info" layout="inline">
        Forge integrations are not enabled on this server. They require the cloud control
        plane (Mongo-backed connection + webhook stores).
      </InlineBanner>
    );
  }

  return (
    <div className="space-y-8">
      {dialog}
      {err && (
        <InlineBanner tone="danger" layout="inline">
          {err}
        </InlineBanner>
      )}
      {botsWarning && (
        <InlineBanner tone="warning" layout="inline">
          {botsWarning}
        </InlineBanner>
      )}

      {pendingApprovals.length > 0 && (
        <InlineBanner tone="warning" layout="inline">
          <div className="space-y-1">
            <div className="font-medium">Awaiting org approval</div>
            {pendingApprovals.map((a) => (
              <div key={a.id} className="text-xs">
                <span className="font-mono">{a.repo_full_name}</span> — bots:{" "}
                {a.bot_ids.join(", ")}. Nothing is provisioned on the forge until an
                org admin approves this request.
              </div>
            ))}
          </div>
        </InlineBanner>
      )}

      {/* Repo-centric summary first: repositories are the operator's
          mental model; connections are plumbing one section below. */}
      {repositoryScopeAvailable && <div>
        <div className="mb-2 flex flex-wrap items-center justify-between gap-3">
          <h3 className="font-medium">Repositories</h3>
          {canManage && (
            <Button variant="primary" size="sm" onClick={() => navigate("/integrations/connect")}>
              + Connect a repository
            </Button>
          )}
        </div>
        <p className="text-xs text-fg-muted mb-3">
          Each connected repo carries its enabled bots — webhook, token and schedules are
          provisioned automatically.
        </p>
        {integrationsQuery.isPending ? <p className="text-sm text-fg-muted">Loading repositories…</p> : integrationsQuery.isError ? null : visibleIntegrations.length === 0 ? (
          <EmptyState
            title={repoKey ? "No installation for this repository" : "No repository connected yet"}
            message="The guided flow connects your forge account and enables bots on a repo in one pass."
            action={
              canManage ? (
                <Button variant="primary" size="sm" onClick={() => navigate("/integrations/connect")}>
                  Connect a repository
                </Button>
              ) : undefined
            }
          />
        ) : (
          <ul className="divide-y divide-border-subtle border-y border-border-subtle">
            {visibleIntegrations.map((i) => {
              const conn = connections.find((c) => c.id === i.connection_id);
              return (
                <li key={i.id} className="flex flex-wrap items-center gap-3 px-1 py-4">
                  <Link href={installationHref(i)} aria-label={`Settings for ${i.repo_full_name}`} className="min-w-0 flex-1 break-all text-sm font-medium text-accent-text underline">
                    {i.repo_full_name}
                  </Link>
                  <span className="text-caption text-fg-muted">
                    {(i.bot_ids ?? []).length > 0
                      ? (i.bot_ids ?? []).map((id) => allBots?.find((b) => b.name === id)?.display_name || id).join(", ")
                      : "no bots"}
                  </span>
                  <span className="rounded bg-surface-2 px-1.5 py-0.5 text-caption text-fg-muted">
                    {i.provider}
                    {conn?.status && conn.status !== "active"
                      ? ` · ${connectionStatusLabel(conn.status)}`
                      : ""}
                  </span>
                </li>
              );
            })}
          </ul>
        )}
      </div>}

      {repositoryScopeAvailable && <SchedulesSection teamID={teamID} canManage={canManage} installationIDs={repoKey ? visibleIntegrations.map((i) => i.id) : undefined} />}

      <SettingsDetails title="Connected accounts" description={`${connections.length} connections · team-wide settings`} defaultOpen={oauthReturn}>
        <p className="text-xs text-fg-muted mb-3">
          These accounts can serve several repositories. Account actions affect the whole connection, regardless of the repository selected above.
        </p>
        {connections.length === 0 ? (
          <EmptyState
            title="No forge connected yet"
            message="Connect a GitLab, GitHub or Forgejo account to let bots act on your repositories."
            action={
              canManage ? (
                <Button variant="primary" size="sm" onClick={() => navigate("/integrations/connect")}>
                  Connect a forge
                </Button>
              ) : undefined
            }
          />
        ) : (
          <div className="space-y-3">
            {connections.map((c) => (
              <ConnectionCard
                key={c.id}
                compact
                teamID={teamID}
                conn={c}
                // The RAW answer, not `?? []`: undefined means the team's
                // integrations are unknown here (in flight, or a read that
                // failed), and the card states neither a count nor a repo list
                // it does not hold. What the card's Enable panel decides on,
                // it reads itself.
                integrations={integrationsQuery.data?.filter((i) => i.connection_id === c.id)}
                repoBots={repoCapableBots}
                canManage={canManage}
                onChanged={reload}
                onError={setActionErr}
                confirm={confirm}
                logoUploadURL={
                  c.kind === "github_app"
                    ? oauthApps.find((a) => a.id === c.oauth_app_id)?.logo_upload_url
                    : undefined
                }
              />
            ))}
          </div>
        )}
      </SettingsDetails>

      <div id="connect-forge-form">
        <button
          type="button"
          onClick={() => setManualOpen((o) => !o)}
          aria-expanded={manualOpen}
          className="inline-flex items-center gap-1.5 text-sm font-medium text-fg-default hover:text-accent-text"
        >
          <ChevronRight
            size={14}
            className={`shrink-0 text-fg-subtle transition-transform duration-[var(--motion-fast)] ${
              manualOpen ? "rotate-90" : ""
            }`}
            aria-hidden
          />
          Manual setup (advanced)
        </button>
        <p className="mt-0.5 text-xs text-fg-muted">
          The guided “Connect a repository” flow above is the recommended path. Use these
          forms to register a forge OAuth app or connect an account by hand.
        </p>
        {manualOpen && (
          <div className="mt-3 space-y-6">
            <OAuthAppsSection
              teamID={teamID}
              apps={oauthApps}
              connections={connections}
              canManage={canManage}
              onChanged={reload}
              onError={setActionErr}
              confirm={confirm}
              justCreatedAppID={installedAppID}
            />
            {canManage && (
              <ConnectForm
                teamID={teamID}
                oauthApps={oauthApps}
                onConnected={reload}
                onError={setActionErr}
              />
            )}
          </div>
        )}
      </div>
    </div>
  );
}
