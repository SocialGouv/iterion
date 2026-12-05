import { useEffect, useMemo, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Link, useParams, useSearch } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import { invalidateBotSetup } from "@/api/botSetup";
import { botRunsKey } from "@/api/runs";
import TestRunPane from "@/components/Runs/TestRunPane";
import { useHeaderSlot } from "@/components/shared/useHeaderSlot";
import { Button, EmptyState, InlineBanner, Spinner } from "@/components/ui";
import { useAuth } from "@/auth/AuthContext";
import { useBotsStore } from "@/store/bots";
import { useServerInfoStore } from "@/store/serverInfo";
import { useAssistantPageContext } from "@/lib/chatDock/pageContext";

import { wiringHref } from "@/views/botWiring/model";
import { botWorkspaceHref, workspaceFromSearch } from "@/views/botWorkspace/context";

import { botLaunchFile } from "../botPaths";
import { useBotLaunch } from "../useBotLaunch";
import AddToRepoDrawer from "@/views/addToRepo/AddToRepoDrawer";

import UploadBotDialog from "../UploadBotDialog";
import ActionsRow from "./ActionsRow";
import RunPolicySection from "@/components/shared/RunPolicySection";
import { useCanManageTeam } from "@/hooks/useCanManageTeam";
import AutomationsCard from "./AutomationsCard";
import { ConfigSharesCard } from "./ConfigSharesCard";
import IdentityHeader from "./IdentityHeader";
import MetadataCard from "./MetadataCard";
import PresetsCard from "./PresetsCard";
import RecentRunsCard from "./RecentRunsCard";
import SecretBindingsCard from "./SecretBindingsCard";
import SetupChecklist from "./setup/SetupChecklist";
import { useBotSetup } from "./setup/useBotSetup";
import VarsCard from "./VarsCard";

/**
 * BotHomeView — /bots/:name — one bot's home page: identity + activation,
 * launch/edit/test actions, manifest metadata, automations (suggested
 * manifest invocations + active trigger subscriptions), vars, presets,
 * recent runs, and (cloud) secret bindings. Each section lives in its
 * own sibling component; this file resolves the bot entry and lays the
 * cards out.
 */
export default function BotHomeView() {
  const params = useParams<{ name: string }>();
  const name = decodeURIComponent(params.name ?? "");
  const bots = useBotsStore((s) => s.bots);
  const loading = useBotsStore((s) => s.loading);
  const botsError = useBotsStore((s) => s.error);
  const fetchBots = useBotsStore((s) => s.fetch);

  useEffect(() => {
    if (bots === null) void fetchBots();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const entry = useMemo(() => (bots ?? []).find((b) => b.name === name), [bots, name]);
  const label = entry?.display_name?.trim() || name;

  useHeaderSlot({
    left: (
      <span className="flex items-center gap-1.5 text-xs font-medium text-fg-default">
        <Link href="/bots" className="text-fg-muted hover:text-fg-default hover:underline">
          Bots
        </Link>
        <span className="text-fg-subtle">/</span>
        <span>{label}</span>
      </span>
    ),
  });

  if (botsError) {
    return (
      <div className="p-4">
        <InlineBanner tone="danger" title="Couldn't load bots">
          {botsError}
        </InlineBanner>
      </div>
    );
  }
  if (!entry) {
    if (bots === null || loading) {
      return (
        <div className="flex items-center gap-2 p-6 text-sm text-fg-muted">
          <Spinner /> Loading bot…
        </div>
      );
    }
    return (
      <div className="p-6">
        <EmptyState
          title="Bot not found"
          message={`No bot named “${name}” is discovered in this workspace.`}
          action={
            <Link href="/bots">
              <Button variant="secondary" size="sm">
                Back to Bots
              </Button>
            </Link>
          }
        />
      </div>
    );
  }
  return <BotHome entry={entry} />;
}

function BotHome({ entry }: { entry: BotEntryWithSchema }) {
  const workspace = workspaceFromSearch(useSearch());
  const serverInfo = useServerInfoStore((s) => s.info);
  const launchFile = botLaunchFile(entry);
  const { launch, formRefusal } = useBotLaunch(entry);
  const [testOpen, setTestOpen] = useState(false);
  const [replaceSlug, setReplaceSlug] = useState<string | null>(null);
  const { activeTeamID } = useAuth();
  const teamID = activeTeamID ?? "";
  // In cloud with a team, the bot is the hub: the setup checklist absorbs
  // where it is wired (repositories, triggers, secrets). Local mode keeps
  // the page as it is.
  const hub = serverInfo?.mode === "cloud" && !!teamID;
  const canManageTeam = useCanManageTeam(teamID);
  const setupQuery = useBotSetup(hub ? teamID : "", entry.name);
  const queryClient = useQueryClient();
  // A test run starting or settling changes what the page reads from the
  // bot's runs: the recent runs and the checklist's first-run step.
  const onTestRunChange = () => {
    void queryClient.invalidateQueries({ queryKey: botRunsKey(entry.name) });
    if (hub) invalidateBotSetup(queryClient, teamID, entry.name);
  };
  const assistantContext = useMemo(
    () => ({
      title: entry.display_name?.trim() || entry.name,
      section: testOpen ? "bot-test" : "bot-overview",
      entity: {
        type: "bot",
        id: entry.name,
        label: entry.display_name?.trim() || entry.name,
      },
      state: {
        enabled: entry.enabled !== false,
        testOpen,
        ...(launchFile ? { file: launchFile } : {}),
        ...(entry.description ? { description: entry.description } : {}),
        ...(entry.when_to_use ? { whenToUse: entry.when_to_use } : {}),
        ...(entry.capabilities ? { capabilities: entry.capabilities } : {}),
        ...(entry.triggers ? { triggers: entry.triggers } : {}),
        variableNames: (entry.vars?.fields ?? []).map((field) => field.name),
      },
    }),
    [entry, launchFile, testOpen],
  );
  useAssistantPageContext(assistantContext);

  const main = (
    <>
      <IdentityHeader
        entry={entry}
        teamBot={hub && entry.origin === "tenant"}
        attentionCount={hub && setupQuery.data ? setupQuery.data.attention_count : 0}
      />
      {hub && !workspace && <Link href={botWorkspaceHref({ team: teamID, bot: entry.name, target: "all", tab: "activity" })} className="rounded border border-border-control px-4 py-3 text-accent-text underline underline-offset-2">Open workspace · activity, runs and configuration →</Link>}
      <ActionsRow
        entry={entry}
        launch={launch}
        formRefusal={formRefusal}
        launchFile={launchFile}
        testOpen={testOpen}
        onToggleTest={() => setTestOpen((v) => !v)}
      />
      {entry.schema_error && (
        <InlineBanner tone="warning" title="Workflow failed to parse">
          {entry.schema_error}
        </InlineBanner>
      )}
      {hub && (
        <SetupChecklist
          entry={entry}
          teamID={teamID}
          launchFile={launchFile}
          canTest={!!launch}
          testOpen={testOpen}
          onToggleTest={() => setTestOpen((v) => !v)}
          onReplace={setReplaceSlug}
        />
      )}
      {hub && <Link href={wiringHref(entry.name)} className="rounded border border-border-control bg-surface-1 px-4 py-3 text-accent-text underline underline-offset-2">Bot wiring · repositories, overrides and automations →</Link>}
      {serverInfo?.config_shares_enabled && <ConfigSharesCard entry={entry} />}
      <RecentRunsCard botName={entry.name} />
      <MetadataCard key={`${teamID}:${entry.name}`} entry={entry} />
      {!hub && <AutomationsCard entry={entry} />}
      <VarsCard entry={entry} />
      {entry.presets && (entry.presets.entries?.length ?? 0) > 0 && (
        <PresetsCard entry={entry} />
      )}
      {serverInfo?.mode === "cloud" && !hub && <SecretBindingsCard botName={entry.name} />}
      {hub && <RunPolicySection level={{ scope: "bot", teamID, bot: entry.name }} canManage={canManageTeam} />}
      {hub && <AddToRepoDrawer mode="bot-first" teamID={teamID} bot={entry} />}
      {hub && (
        <UploadBotDialog
          open={replaceSlug !== null}
          onOpenChange={(o) => {
            if (!o) setReplaceSlug(null);
          }}
          teamID={teamID}
          fixedSlug={replaceSlug ?? undefined}
        />
      )}
    </>
  );

  // <main> is overflow-hidden (each view owns its scroll, like Secrets/Skills):
  // a full-height overflow-y-auto wrapper keeps a tall bot home (metadata +
  // automations + vars + config-shares) reachable, scrollbar at the edge.
  if (!testOpen || !launch) {
    return (
      <div className="h-full overflow-y-auto">
        <div className="mx-auto flex w-full max-w-3xl flex-col gap-6 p-4 sm:p-6">{main}</div>
      </div>
    );
  }

  // Test pane open: on xl the pane docks as a sticky right column next
  // to the existing sections; below xl it stacks as a bottom section.
  return (
    <div className="h-full overflow-y-auto">
      <div className="mx-auto flex w-full max-w-7xl flex-col gap-4 p-4 xl:flex-row xl:items-start">
        <div className="mx-auto flex w-full max-w-3xl flex-col gap-6 xl:mx-0 xl:min-w-0 xl:flex-1">
          {main}
        </div>
        <div className="w-full xl:sticky xl:top-4 xl:w-[460px] xl:shrink-0">
          <TestRunPane
            launch={launch}
            vars={entry.vars?.fields ?? []}
            onClose={() => setTestOpen(false)}
            onRunChange={onTestRunChange}
          />
        </div>
      </div>
    </div>
  );
}
