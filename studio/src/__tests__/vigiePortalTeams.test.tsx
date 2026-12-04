// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Router } from "wouter";
import { listEditorShares, type EditorShare } from "@/api/configEditor";
import VigiePortal from "@/views/VigiePortal";
const state = vi.hoisted(() => ({ role: "config_curator", team: "t2", grants: { t1: "viewer", t2: "config_curator" } as Record<string, string>, selectTeam: vi.fn(), signOut: vi.fn() }));
vi.mock("@/api/configEditor", () => ({ listEditorShares: vi.fn() }));
vi.mock("@/auth/AuthContext", async importOriginal => ({ ...await importOriginal<typeof import("@/auth/AuthContext")>(), useAuth: () => ({
  activeTeamID: state.team, activeTeam: { team_name: state.team }, activeRole: state.role, activeOrgRole: "member", user: {},
  orgs: [{ org_role: "member", teams: Object.entries(state.grants).map(([team_id, role]) => ({ team_id, team_name: team_id, role })) }],
  selectTeam: state.selectTeam, signOut: state.signOut,
}) }));
vi.mock("@/components/ui/ThemeToggle", () => ({ ThemeToggle: () => null }));
vi.mock("@/views/Legal/LegalLinks", () => ({ LegalLinks: () => null }));
vi.mock("@/views/configEditorShell/ShareEditor", () => ({ ShareEditor: ({ share, teamID }: { share: EditorShare; teamID: string }) => <span>Editor {teamID}/{share.id}</span> }));
beforeEach(() => {
  state.role = "config_curator"; state.team = "t2"; state.grants = { t1: "viewer", t2: "config_curator" }; vi.clearAllMocks();
  state.selectTeam.mockReset().mockImplementation(async (team: string) => { state.team = team; state.role = state.grants[team]!; });
  window.history.replaceState(null, "", "/studio/veilles?team=t2&share=a");
  vi.mocked(listEditorShares).mockReset().mockResolvedValue([{ id:"a",label:"Veille A",bot_id:"feed-watch",category:"a",config_path:"private",read_only:false }]);
});
afterEach(cleanup);
for (const role of ["viewer", "member"]) it(`curator can return to ${role} team without loading its configuration`, async () => {
  state.grants.t1 = role;
  render(<Router base="/studio"><VigiePortal /></Router>);
  await screen.findByText("Editor t2/a");
  expect(screen.getByRole("option", {name:"t1"})).toBeTruthy();
  fireEvent.change(screen.getByRole("combobox",{name:"Équipe"}),{target:{value:"t1"}});
  await waitFor(() => expect(window.location.pathname).toBe("/studio/"));
  expect(window.location.search).toBe("");
  expect(state.selectTeam).toHaveBeenCalledWith("t1");
  expect(vi.mocked(listEditorShares).mock.calls.every(([team]) => team === "t2")).toBe(true);
});
for (const role of ["config_editor", "config_curator", "admin", "owner"]) it(`switching to ${role} keeps the configuration journey and clears the old share`, async () => {
  state.grants.t1 = role;
  render(<Router base="/studio"><VigiePortal /></Router>);
  await screen.findByText("Editor t2/a");
  fireEvent.change(screen.getByRole("combobox",{name:"Équipe"}),{target:{value:"t1"}});
  await waitFor(() => expect(window.location.search).toBe("?team=t1"));
  expect(window.location.pathname).toBe("/studio/veilles");
  expect(state.selectTeam).toHaveBeenCalledWith("t1");
});
it("an explicit foreign veille link does not grant a viewer configuration access", async () => {
  window.history.replaceState(null,"","/studio/veilles?team=t1&share=other");
  render(<Router base="/studio"><VigiePortal /></Router>);
  expect(listEditorShares).not.toHaveBeenCalled();
  expect(screen.queryByRole("button",{name:"Ouvrir l’équipe de cette veille"})).toBeNull();
  expect(screen.getByRole("option",{name:"t1"})).toBeTruthy();
  fireEvent.change(screen.getByRole("combobox",{name:"Équipe"}),{target:{value:"t1"}});
  await waitFor(() => expect(window.location.pathname).toBe("/studio/"));
  expect(listEditorShares).not.toHaveBeenCalled();
  expect(window.location.search).toBe("");
});
it("a failed team switch stays in the original context", async () => {
  state.selectTeam.mockRejectedValueOnce(new Error("Switch refused"));
  render(<Router base="/studio"><VigiePortal /></Router>);
  await screen.findByText("Editor t2/a");
  fireEvent.change(screen.getByRole("combobox",{name:"Équipe"}),{target:{value:"t1"}});
  await screen.findByText("Switch refused");
  expect(window.location.pathname+window.location.search).toBe("/studio/veilles?team=t2&share=a");
  expect(vi.mocked(listEditorShares).mock.calls.every(([team])=>team==="t2")).toBe(true);
});
it("an explicitly opened eligible team retains the linked share after confirmation", async () => {
  state.team = "t1"; state.role = "viewer";
  window.history.replaceState(null,"","/studio/veilles?team=t2&share=a");
  render(<Router base="/studio"><VigiePortal /></Router>);
  expect(listEditorShares).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button",{name:"Ouvrir l’équipe de cette veille"}));
  await screen.findByText("Editor t2/a");
  expect(window.location.pathname+window.location.search).toBe("/studio/veilles?team=t2&share=a");
  expect(vi.mocked(listEditorShares).mock.calls.every(([team])=>team==="t2")).toBe(true);
});
