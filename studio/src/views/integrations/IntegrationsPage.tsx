import { Redirect, useLocation, useSearch } from "wouter";

import { Tabs } from "@/components/ui/Tabs";
import { Select } from "@/components/ui/Select";
import { useActiveRepo } from "@/hooks/useActiveRepo";
import { forgeTeamRepoKey } from "@/api/forgeConnections";
import { FeatureUnavailableError } from "@/api/client";
import { InlineBanner } from "@/components/ui/InlineBanner";
import { useAuth } from "@/auth/AuthContext";
import { useCanManageTeam } from "@/hooks/useCanManageTeam";
import { CloudOnlyNotice } from "@/components/shared/CloudOnlyNotice";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { useServerInfoStore } from "@/store/serverInfo";

import WiringOverview from "@/views/botWiring/WiringOverview";

import IntegrationsTab from "@/views/teams/tabs/IntegrationsTab";
import WebhooksTab from "@/views/teams/tabs/WebhooksTab";
import SecretsTab from "@/views/teams/tabs/SecretsTab";
import BindingsTab from "@/views/teams/tabs/BindingsTab";
import ModelProvidersTab from "./ModelProvidersTab";
import ProjectBoardTab from "./ProjectBoardTab";
import ConnectionsTab from "./ConnectionsTab";
import { integrationsBotRedirect } from "@/views/addToRepo/model";

// FORGES_LABEL is the user-facing name of the forge-connection tab. The
// internal id stays `forges` so deep links keep working; the label
// matches the "Repositories" section heading and the wizard CTA so the
// operator navigates one vocabulary instead of three.
const FORGES_LABEL = "Repositories";

// Integrations is its own top-level destination (/integrations), distinct from
// "Team settings" (/teams/:id, reached from the account chip). Everything here
// is about connecting iterion to the outside world — git forges, the webhooks
// they fire, the secrets bots consume, and the LLM subscriptions they run on.
type Tab = "wiring" | "forges" | "connectors" | "webhooks" | "secrets" | "bindings" | "providers" | "project-board";

const TABS: Array<{ id: Tab; label: string }> = [
  { id: "wiring", label: "Bot wiring" },
  { id: "forges", label: FORGES_LABEL },
  { id: "connectors", label: "Connectors" },
  { id: "webhooks", label: "Webhooks" },
  { id: "secrets", label: "Secrets" },
  { id: "bindings", label: "Bot secrets" },
  { id: "providers", label: "Model providers" },
  { id: "project-board", label: "Project board" },
];

const TAB_ITEMS = TABS.map((t) => ({ value: t.id, label: t.label }));

export default function IntegrationsPage() {
  const { activeTeam } = useAuth();
  const canManage = useCanManageTeam(activeTeam?.team_id ?? "");
  // Integrations are team-scoped cloud resources (forge/webhook/secret
  // stores are wired only in cloud mode). Local mode has no team selector,
  // so "select a team" would be an instruction that can't be followed —
  // show the standard cloud-only state instead.
  const serverInfo = useServerInfoStore((s) => s.info);
  const isCloud = serverInfo?.mode === "cloud";
  const search = useSearch();
  const [, navigate] = useLocation();
  const repoContext = useActiveRepo();
  const repoKey = repoContext.activeRepo ? forgeTeamRepoKey(repoContext.activeRepo) : undefined;

  // tab is derived straight from ?tab= (the URL is the source of truth), so a
  // deep link selects the right tab with no state to keep in sync. selectTab just
  // rewrites the URL; the re-render picks up the new tab.
  const params = new URLSearchParams(search);
  const tabParam = params.get("tab");
  // Account callbacks predate tab links and return to the bare pathname.
  // Keep their destination; ordinary visits start with the repository journey.
  const accountReturn = params.has("connected") || params.has("installed") || window.location.hash === "#connect-forge-form";
  const tab: Tab = TABS.some((x) => x.id === tabParam) ? (tabParam as Tab) : accountReturn ? "forges" : "wiring";
  const selectTab = (t: Tab) => {
    const query = new URLSearchParams(search);
    query.set("tab", t);
    if (t === "forges") query.delete("bot"); // do not turn a tab switch into the legacy add flow
    navigate(`/integrations?${query.toString()}`, { replace: true });
  };

  const teamID = activeTeam?.team_id;

  useHeaderSlot({
    left: <span className="text-sm font-semibold">Integrations</span>,
    right: activeTeam ? (
      <span className="text-xs text-fg-muted">{activeTeam.team_name}</span>
    ) : null,
  });

  // A bot is added to repositories from its own page: the old "connect this
  // bot to a repo" link (?bot=) opens that flow there.
  const botRedirect = integrationsBotRedirect(search);
  if (botRedirect) return <Redirect to={botRedirect} replace />;

  if (serverInfo && !isCloud) {
    return (
      <div className="h-full overflow-auto">
        <div className="max-w-6xl mx-auto p-3 sm:p-6">
          <CloudOnlyNotice
            title="Integrations"
            feature="Team integration management (repositories, webhooks, secrets, model providers)"
          />
        </div>
      </div>
    );
  }

  if (!teamID) {
    return (
      <div className="h-full overflow-auto">
        <div className="max-w-6xl mx-auto p-3 sm:p-6">
          <InlineBanner tone="info" layout="inline">
            Select a team to manage its integrations. Integrations (repositories, webhooks,
            secrets, model providers) are team-scoped.
          </InlineBanner>
        </div>
      </div>
    );
  }

  return (
    <div className="h-full overflow-auto">
      <div className="max-w-6xl mx-auto p-3 sm:p-6 grid grid-cols-1 sm:grid-cols-[200px_1fr] gap-6 sm:gap-10">
        <Tabs
          variant="pill"
          value={tab}
          onValueChange={(v) => selectTab(v as Tab)}
          items={TAB_ITEMS}
          listClassName="flex sm:flex-col gap-1 flex-wrap"
          triggerClassName="sm:w-full sm:text-left"
        />

        <main className="min-w-0 space-y-6">
          {(tab === "wiring" || tab === "forges") && <div className="space-y-2 border-b border-border-subtle pb-5">
            <label className="block text-sm font-medium" htmlFor="integration-repository">Repository</label>
            <Select id="integration-repository" value={repoKey ?? ""} disabled={repoContext.loading || !!repoContext.error}
              onChange={(e) => repoContext.choose(e.target.value || null)}>
              <option value="">All repositories</option>
              {repoContext.repos.map((repo) => <option key={forgeTeamRepoKey(repo)} value={forgeTeamRepoKey(repo)}>
                {repo.repo_full_name} · {repo.provider}
              </option>)}
            </Select>
            <p className="text-xs text-fg-muted">{repoContext.loading ? "Loading repositories…" : "Shared with the sidebar selection. Team secrets, providers and accounts keep their team-wide scope."}</p>
          </div>}
          {(tab === "wiring" || tab === "forges") && repoContext.error && <InlineBanner tone="warning" layout="inline">
            {repoContext.error instanceof FeatureUnavailableError ? "Repository filtering is unavailable on this server." : "Repository scope unavailable."}{" "}
            {repoContext.hasData ? "Showing the last loaded repository scope; your open forms are preserved." : "Repository lists are hidden. Team accounts and connection setup remain available under Repositories."}
          </InlineBanner>}
          {tab === "wiring" && repoContext.hasData && <WiringOverview key={teamID} teamID={teamID} canManage={canManage} repoKey={repoKey} onShowAll={() => repoContext.choose(null)} />}
          {tab === "forges" && <IntegrationsTab key={teamID} teamID={teamID} canManage={canManage} repoKey={repoKey} repositoryScopeAvailable={repoContext.hasData} />}
          {tab === "connectors" && <ConnectionsTab teamID={teamID} canManage={canManage} />}
          {tab === "webhooks" && <WebhooksTab key={`${teamID}:${new URLSearchParams(search).get("webhook") ?? ""}`} teamID={teamID} canManage={canManage} />}
          {tab === "secrets" && <SecretsTab teamID={teamID} canManage={canManage} />}
          {tab === "bindings" && <BindingsTab teamID={teamID} canManage={canManage} />}
          {tab === "providers" && <ModelProvidersTab teamID={teamID} />}
          {tab === "project-board" && (
            <ProjectBoardTab teamID={teamID} canManage={canManage} />
          )}
        </main>
      </div>
    </div>
  );
}
