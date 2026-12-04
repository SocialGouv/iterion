// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { useState } from "react";
import { listEditorShares, type EditorShare } from "@/api/configEditor";
import { Workspace } from "@/views/configEditorShell/Workspace";
import VigiePortal from "@/views/VigiePortal";

const state = vi.hoisted(() => ({ grants: null as Record<string, string> | null, role: "config_curator", team: "t1", selectTeam: vi.fn(), signOut: vi.fn() }));
vi.mock("@/api/configEditor", () => ({ listEditorShares: vi.fn() }));
vi.mock("@/auth/AuthContext", async importOriginal => ({ ...await importOriginal<typeof import("@/auth/AuthContext")>(), useAuth: () => ({
  activeTeamID: state.team, activeTeam: { team_name: state.team }, activeRole: state.role, activeOrgRole: "owner", user: {},
  orgs: [{ teams: ["t1", "t2"].map(team_id => ({ team_id, team_name: team_id, role: state.grants?.[team_id] ?? state.role })) }],
  selectTeam: state.selectTeam, signOut: state.signOut,
}) }));
vi.mock("@/components/ui/ThemeToggle", () => ({ ThemeToggle: () => null }));
vi.mock("@/views/Legal/LegalLinks", () => ({ LegalLinks: () => null }));
vi.mock("@/views/configEditorShell/ShareEditor", () => ({ ShareEditor: ({ share, teamID }: { share: EditorShare; teamID: string }) => {
  const [draft, setDraft] = useState("");
  return <label>Consigne {teamID}/{share.id}<input aria-label="Brouillon" value={draft} onChange={event => setDraft(event.target.value)} /></label>;
} }));
const share = (id: string, label: string, bot_id = "feed-watch"): EditorShare => ({ id, label, bot_id, category: id, config_path: "private/config.json", read_only: false });
beforeEach(() => {
  state.grants = null; state.role = "config_curator"; state.team = "t1"; vi.clearAllMocks();
  window.history.replaceState(null, "", "/veilles?team=t1");
  vi.mocked(listEditorShares).mockReset().mockResolvedValue([share("a", "Accessibilité"), share("b", "Design"), share("other", "Autre bot", "other")]);
});
afterEach(cleanup);
it("shows business choices and isolates drafts on share navigation without exposing Studio", async () => {
  render(<VigiePortal />);
  fireEvent.click(await screen.findByRole("link", { name: /Accessibilité/ }));
  const draft = await screen.findByRole("textbox", { name: "Brouillon" });
  fireEvent.change(draft, { target: { value: "Brouillon A" } });
  expect(window.location.search).toContain("share=a");
  expect(screen.queryByText("private/config.json")).toBeNull();
  expect(screen.queryByText("Autre bot")).toBeNull();
  expect(screen.queryByText("Ouvrir dans le Studio")).toBeNull();
  fireEvent.click(screen.getByRole("link", { name: "Changer de veille" }));
  fireEvent.click(await screen.findByRole("link", { name: /Design/ }));
  expect((await screen.findByRole("textbox", { name: "Brouillon" }) as HTMLInputElement).value).toBe("");
});
it("does not substitute another share for an unavailable deep link", async () => {
  window.history.replaceState(null, "", "/veilles?team=t1&share=missing");
  render(<VigiePortal />);
  await screen.findByText("Veille indisponible");
  expect(screen.queryByRole("textbox")).toBeNull();
});
it("requires explicit team switching before fetching the requested share", async () => {
  window.history.replaceState(null, "", "/veilles?team=t2&share=a");
  render(<VigiePortal />);
  expect(listEditorShares).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Ouvrir l’équipe de cette veille" }));
  await waitFor(() => expect(state.selectTeam).toHaveBeenCalledWith("t2"));
});
it("gives operators a return to the same share in Studio", async () => {
  state.role = "admin";
  window.history.replaceState(null, "", "/veilles?team=t1&share=b");
  render(<VigiePortal />);
  expect((await screen.findByRole("link", { name: "Ouvrir dans le Studio" })).getAttribute("href")).toBe("/config-editor?bot=feed-watch&share=b");
});
it("does not fetch configuration for a viewer", () => {
  state.role = "viewer";
  render(<VigiePortal />);
  expect(screen.getByText("Accès à demander")).toBeTruthy();
  expect(listEditorShares).not.toHaveBeenCalled();
});

it("opens the exact Studio share and keeps a subsequent selection in the URL", async () => {
  window.history.replaceState(null, "", "/config-editor?bot=feed-watch&share=a");
  const view = render(<Workspace teamID="t1" initialQuery="feed-watch" />);
  await screen.findByText("Consigne t1/a");
  fireEvent.click(screen.getByRole("button", { name: /Design/ }));
  await screen.findByText("Consigne t1/b");
  await waitFor(() => expect(window.location.search).toContain("share=b"));
  view.unmount();
  render(<Workspace teamID="t1" initialQuery="feed-watch" />);
  await screen.findByText("Consigne t1/b");
});

it("an old share-list response must not reverse the latest selection", async () => {
  window.history.replaceState(null, "", "/config-editor?bot=feed-watch&share=a");
  render(<Workspace teamID="t1" initialQuery="feed-watch" />);
  await screen.findByText("Consigne t1/a");
  let stale!: (value: EditorShare[]) => void;
  vi.mocked(listEditorShares).mockImplementationOnce(() => new Promise(resolve => { stale = resolve; }));
  fireEvent.click(screen.getByRole("button", { name: /Design/ }));

  await screen.findByText("Consigne t1/b");
  fireEvent.click(screen.getByRole("button", { name: /Accessibilité/ }));
  await screen.findByText("Consigne t1/a");

  fireEvent.change(screen.getByRole("textbox", { name: "Brouillon" }), { target: { value: "A draft" } });
  if (stale) await act(async () => stale([share("a", "Accessibilité"), share("b", "Design")]));
  expect(window.location.search).toContain("share=a");
  expect(screen.getByText("Consigne t1/a")).toBeTruthy();
  expect((screen.getByRole("textbox", { name: "Brouillon" }) as HTMLInputElement).value).toBe("A draft");
});

it("offers the sole eligible team when the active team cannot edit shares", () => {
  state.role = "viewer";
  state.grants = { t1: "viewer", t2: "config_curator" };
  window.history.replaceState(null, "", "/veilles");
  render(<VigiePortal />);
  expect(listEditorShares).not.toHaveBeenCalled();
  expect((screen.getByRole("combobox", { name: "Équipe" }) as HTMLSelectElement).value).toBe("t1");
  fireEvent.change(screen.getByRole("combobox", { name: "Équipe" }), { target: { value: "t2" } });
  expect(state.selectTeam).toHaveBeenCalledWith("t2");
});

it("browser navigation changes the selected share without waiting on network", async () => {
  window.history.replaceState(null, "", "/config-editor?bot=feed-watch&share=a");
  render(<Workspace teamID="t1" initialQuery="feed-watch" />);
  await screen.findByText("Consigne t1/a");
  vi.mocked(listEditorShares).mockImplementation(() => new Promise(() => {}));
  act(() => { window.history.pushState(null, "", "/config-editor?bot=feed-watch&share=b"); window.dispatchEvent(new PopStateEvent("popstate")); });
  expect(screen.getByText("Consigne t1/b")).toBeTruthy();
});
