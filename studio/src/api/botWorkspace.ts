import { request } from "./client";
import type { RunSummary } from "./runs";
import { beginRowRequest } from "@/lib/lostRuns";
import { noteRunBirths } from "./runs/rowBirths";

export interface WorkspaceInstallation {
  id: string;
  connection_id: string;
  repository: string;
  provider: string;
}
export interface BotWorkspace {
  team_id: string;
  bot: string;
  target: string;
  installations: WorkspaceInstallation[];
  runs: RunSummary[];
  has_more: boolean;
  history_notice: string;
}

export async function getBotWorkspace(team: string, bot: string, target: string, limit: number): Promise<BotWorkspace> {
  const seq = beginRowRequest();
  const q = new URLSearchParams({ target, limit: String(limit) });
  const result = await request<BotWorkspace>(`/teams/${encodeURIComponent(team)}/bots/${encodeURIComponent(bot)}/workspace?${q}`);
  noteRunBirths("", result.runs, seq);
  return result;
}
