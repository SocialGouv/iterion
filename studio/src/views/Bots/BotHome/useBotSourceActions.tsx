// The bot's source actions — open it in the editor, or duplicate a read-only
// catalog bot into an editable team bot. Shared by the actions row and the
// setup checklist's Source step.

import { useLocation } from "wouter";

import type { BotEntryWithSchema } from "@/api/bots";
import { botSourceEditorPath } from "@/api/client";
import { forkBotSource } from "@/api/botSources";
import { useAuth } from "@/auth/AuthContext";
import { usePromptText } from "@/hooks/usePromptText";
import { toastError } from "@/lib/errorHints";
import { useBotsStore } from "@/store/bots";
import { useServerInfoStore } from "@/store/serverInfo";
import { useTabsStore } from "@/store/tabs";
import { useUIStore } from "@/store/ui";

export function useBotSourceActions(entry: BotEntryWithSchema, launchFile: string | null) {
  const [, setLocation] = useLocation();
  const isCloud = useServerInfoStore((s) => s.info?.mode === "cloud");
  const botEditingEnabled = useServerInfoStore((s) => !!s.info?.bot_editing_enabled);
  const { activeTeamID } = useAuth();
  const addToast = useUIStore((s) => s.addToast);
  const refetchBots = useBotsStore((s) => s.refetch);
  const { prompt: promptText, dialog: promptDialog } = usePromptText();

  // A team-authored bot edits directly; a baked catalog bot is read-only and
  // must be forked first. Local mode edits the real filesystem path.
  const isTenantBot = !!entry.editable;
  // Cloud editing is available when the store is wired; local editing always is.
  const canEdit = isCloud ? botEditingEnabled : true;
  const canFork = isCloud && botEditingEnabled && !isTenantBot;

  // openEditorAt opens the editor tab on a file path (a real workspace path in
  // local mode, a botsource:// virtual path for a cloud tenant bot).
  const openEditorAt = (file: string) => {
    useTabsStore.getState().openTab("editor", { file });
    setLocation(`/editor?file=${encodeURIComponent(file)}`);
  };

  const onEdit = () => {
    if (isCloud && isTenantBot) {
      openEditorAt(botSourceEditorPath(activeTeamID, entry.name));
      return;
    }
    if (!launchFile) return;
    openEditorAt(launchFile);
  };

  const onFork = async () => {
    const slug = await promptText({
      title: `Duplicate ${entry.display_name || entry.name}`,
      message: "Copies this catalog bot into an editable team bot.",
      label: "New bot id (lowercase, digits, - or _)",
      defaultValue: `${entry.name}-copy`,
      confirmLabel: "Duplicate",
      validate: (v) =>
        /^[a-z0-9_-]+$/.test(v) ? null : "Use lowercase letters, digits, '-' or '_'",
    });
    if (!slug) return;
    try {
      const forked = await forkBotSource(activeTeamID, slug, entry.name);
      await refetchBots();
      openEditorAt(botSourceEditorPath(activeTeamID, forked.slug));
    } catch (err) {
      toastError(addToast, err, "Duplicate bot failed");
    }
  };

  return { isCloud, isTenantBot, canEdit, canFork, onEdit, onFork, promptDialog };
}
