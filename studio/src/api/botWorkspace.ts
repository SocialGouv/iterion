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

export interface WorkspaceSetting {
  name: string; value?: string; inherited?: string; override?: string; source: string;
}
export interface WorkspaceRouting {
  sources?: Record<string, string>; [field: string]: unknown;
}
export interface WorkspaceConfiguration {
  team_id: string; bot: string; target: string; source: string; observed_at: string;
  webhook_enabled?: boolean; source_version?: number; can_manage: boolean; defaults_visible: boolean; settings: WorkspaceSetting[];
  routing?: WorkspaceRouting; inherited_routing?: WorkspaceRouting;
  pool?: { pool_id: string; scope_id?: string };
  funding?: import("./credentialPreview").CredentialPreview;
  funding_notice?: string; notices: string[];
}
export async function getWorkspaceConfiguration(team: string, bot: string, target: string, source: string): Promise<WorkspaceConfiguration> {
  const result = await request<WorkspaceConfiguration>(`/teams/${encodeURIComponent(team)}/bots/${encodeURIComponent(bot)}/workspace/configuration?${new URLSearchParams({ target, source })}`);
  if (result.team_id !== team || result.bot !== bot || result.target !== target || result.source !== source) throw new Error("Configuration response does not match this workspace.");
  return result;
}
