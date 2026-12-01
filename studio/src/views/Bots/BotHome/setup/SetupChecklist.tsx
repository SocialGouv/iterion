import { useState } from "react";
import { useLocation, useSearch } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import { SETUP_STEP_ORDER } from "@/api/botSetup";
import { Button, Card, InlineBanner, Skeleton } from "@/components/ui";
import { useCanManageTeam } from "@/hooks/useCanManageTeam";
import { errorMessage } from "@/lib/errorHints";
import { addQueryString } from "@/views/addToRepo/model";

import FirstRunStep from "./FirstRunStep";
import FundingStep from "./FundingStep";
import ReposStep from "./ReposStep";
import SecretsStep from "./SecretsStep";
import SetupStepRow from "./SetupStepRow";
import SourceStep from "./SourceStep";
import TriggersStep from "./TriggersStep";
import { useBotSetup } from "./useBotSetup";
import { NO_STEP, openStepFor, setupComplete } from "./setupModel";

/**
 * SetupChecklist — the bot page's hub (cloud): source → repositories →
 * triggers → secrets → funding → first run. One step is open at a time
 * (?step=); the first step that needs the operator opens by itself, and a
 * bot with nothing left to do collapses to "Setup complete".
 */
export default function SetupChecklist({
  entry,
  teamID,
  launchFile,
  canTest,
  testOpen,
  onToggleTest,
  onReplace,
}: {
  entry: BotEntryWithSchema;
  teamID: string;
  launchFile: string | null;
  canTest: boolean;
  testOpen: boolean;
  onToggleTest: () => void;
  onReplace: (slug: string) => void;
}) {
  const search = useSearch();
  const [location, navigate] = useLocation();
  const canManage = useCanManageTeam(teamID);
  const query = useBotSetup(teamID, entry.name);
  const [expanded, setExpanded] = useState(false);

  const explicit = new URLSearchParams(search).get("step");
  const setStep = (id: string | null) => {
    const q = new URLSearchParams(search);
    if (id) q.set("step", id);
    else q.delete("step");
    const qs = q.toString();
    navigate(qs ? `${location}?${qs}` : location, { replace: true });
  };

  const addHref = `${location}?${addQueryString(search, {})}`;
  const connectHref = `/integrations/connect?returnTo=${encodeURIComponent(
    `${location}?${addQueryString("", {})}`,
  )}`;

  if (query.isPending) {
    return (
      <Card flush id="setup" aria-label="Setup" aria-busy="true">
        <div className="space-y-2 p-4">
          {SETUP_STEP_ORDER.map((id) => (
            <Skeleton key={id} className="h-5 w-full" />
          ))}
        </div>
      </Card>
    );
  }
  if (query.isError) {
    return (
      <div id="setup">
        <InlineBanner
          tone="danger"
          title="Couldn't load this bot's setup"
          action={
            <Button variant="secondary" size="sm" onClick={() => void query.refetch()}>
              Retry
            </Button>
          }
        >
          {errorMessage(query.error)}
        </InlineBanner>
      </div>
    );
  }
  const setup = query.data;
  const complete = setupComplete(setup);
  // A complete setup stays folded unless the operator opens it, or a link
  // names a step.
  const folded = complete && !expanded && explicit === null;
  const open = folded ? null : openStepFor(setup, explicit);

  return (
    <Card flush id="setup" aria-label="Setup">
      <header className="flex items-center justify-between border-b border-border-subtle px-4 py-2.5">
        <h2 className="text-xs font-semibold uppercase tracking-wider text-fg-muted">Setup</h2>
        {complete && (
          <span className="flex items-center gap-2">
            <span className="text-xs text-success-fg">Setup complete ✓</span>
            <Button
              variant="ghost"
              size="sm"
              aria-expanded={!folded}
              onClick={() => {
                if (folded) setExpanded(true);
                else {
                  setExpanded(false);
                  setStep(null);
                }
              }}
            >
              {folded ? "Show" : "Hide"}
            </Button>
          </span>
        )}
      </header>
      {!folded && (
        <ol>
          {SETUP_STEP_ORDER.map((id, i) => (
            <SetupStepRow
              key={id}
              id={id}
              index={i + 1}
              step={setup[id]}
              open={open === id}
              onToggle={() => setStep(open === id ? NO_STEP : id)}
              onRetry={() => void query.refetch()}
            >
              {id === "source" && (
                <SourceStep setup={setup} entry={entry} launchFile={launchFile} onReplace={onReplace} />
              )}
              {id === "repositories" && (
                <ReposStep setup={setup} addHref={addHref} connectHref={connectHref} />
              )}
              {id === "triggers" && (
                <TriggersStep setup={setup} teamID={teamID} botName={entry.name} addHref={addHref} />
              )}
              {id === "secrets" && (
                <SecretsStep
                  setup={setup}
                  teamID={teamID}
                  botName={entry.name}
                  canManage={canManage || setup.viewer.can_manage}
                />
              )}
              {id === "funding" && <FundingStep setup={setup} teamID={teamID} />}
              {id === "first_run" && (
                <FirstRunStep
                  setup={setup}
                  teamID={teamID}
                  canTest={canTest}
                  testOpen={testOpen}
                  onToggleTest={onToggleTest}
                />
              )}
            </SetupStepRow>
          ))}
        </ol>
      )}
    </Card>
  );
}
