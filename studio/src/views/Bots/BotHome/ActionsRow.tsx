// Extracted from BotHome/index.tsx to keep that file focused.
// Actions row — Launch / Open in editor / Duplicate / Pipeline board / Test.
// In cloud, where the bot is wired lives in the setup checklist below it.

import { useLocation } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import HeldControl from "@/components/shared/HeldControl";
import { Button } from "@/components/ui";
import { useServerInfoStore } from "@/store/serverInfo";

import type { BotLaunch } from "../botPaths";
import { useBotSourceActions } from "./useBotSourceActions";

export default function ActionsRow({
  entry,
  launch,
  formRefusal,
  launchFile,
  testOpen,
  onToggleTest,
}: {
  entry: BotEntryWithSchema;
  /** How this bot is launched (botLaunch), null when it cannot be: the
   *  Launch and Test affordances follow it. */
  launch: BotLaunch | null;
  /** Why the launch FORM cannot open for this caller although the bot can be
   *  launched (botLaunchFormRefusal), null otherwise. It holds Launch, which
   *  opens the form — never Test, which launches by id and shows no program. */
  formRefusal: string | null;
  /** The bot's workspace file, for the editor (local mode). */
  launchFile: string | null;
  testOpen: boolean;
  onToggleTest: () => void;
}) {
  const [, setLocation] = useLocation();
  const pipelineBoardsEnabled = useServerInfoStore(
    (state) => !!state.info?.native_tracker_enabled,
  );
  const { isCloud, isTenantBot, canEdit, canFork, onEdit, onFork, promptDialog } =
    useBotSourceActions(entry, launchFile);

  const noPathTitle =
    "The server couldn't relativise this bot's path to the workspace — launch it from its own directory instead.";

  const onLaunch = () => {
    if (!launch || formRefusal) return;
    // The clean, shareable slug URL (/runs/new?bot=feed-watch) in both modes:
    // LaunchView launches the slug by name in cloud and resolves it back to
    // the workflow file locally (botLaunch). The entry name is the catalog
    // slug and is always set.
    setLocation(`/runs/new?bot=${encodeURIComponent(entry.name)}`);
  };

  return (
    <div className="flex flex-col gap-1.5">
      <div className="flex flex-wrap items-center gap-2">
        {/* Held by the form's refusal, the reason is reachable by keyboard
            (HeldControl); a bot that cannot be launched at all is disabled. */}
        <HeldControl reason={launch ? formRefusal : null}>
          <Button
            variant="primary"
            size="sm"
            onClick={onLaunch}
            disabled={!launch}
            title={
              formRefusal ? undefined : launch ? `Configure and launch ${entry.name}` : noPathTitle
            }
          >
            Launch
          </Button>
        </HeldControl>
        {/* A team-authored bot (or any bot in local mode) opens directly in the
            editor. A read-only baked catalog bot in cloud offers "Duplicate &
            edit" instead — forking it into the team store makes it editable. */}
        {canEdit && (isTenantBot || !isCloud) && (
          <Button
            variant="secondary"
            size="sm"
            onClick={onEdit}
            disabled={!isCloud && !launchFile}
            title={
              isCloud || launchFile ? "Open the workflow in the editor" : noPathTitle
            }
          >
            Open in editor
          </Button>
        )}
        {canFork && (
          <Button
            variant="secondary"
            size="sm"
            onClick={onFork}
            title="Copy this catalog bot into an editable team bot"
          >
            Duplicate & edit
          </Button>
        )}
        {pipelineBoardsEnabled && (
          <Button
            variant="secondary"
            size="sm"
            onClick={() => setLocation("/pipelines")}
            title="Open the global pipeline board"
          >
            Pipeline board
          </Button>
        )}
        {/* Test opens the embedded TestRunPane (contained run: commits land
            on a storage branch only) instead of navigating away. */}
        <Button
          variant={testOpen ? "primary" : "secondary"}
          size="sm"
          onClick={onToggleTest}
          disabled={!launch}
          aria-expanded={testOpen}
          title={
            launch
              ? testOpen
                ? "Close the test pane"
                : "Open an embedded test pane (contained run — commits stay on a storage branch, no merge)"
              : noPathTitle
          }
        >
          {testOpen ? "Close test" : "Test"}
        </Button>
      </div>
      {promptDialog}
    </div>
  );
}
