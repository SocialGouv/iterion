// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { Veilles } from "@/views/VigiePortal";
import { ShareEditor } from "@/views/configEditorShell/ShareEditor";
import type { EditorialTurn, EditorShare } from "@/api/configEditor";

vi.mock("@/views/configEditorShell/CadenceCard", () => ({ CadenceCard: () => <div>Cadence existante</div> }));
vi.mock("@/views/configEditorShell/RecentRunsCard", () => ({ RecentRunsCard: () => <div>Activité existante</div> }));
const share: EditorShare = { id: "vigie", bot_id: "feed-watch", label: "Accessibilité", category: "a11y", config_path: "feed-watch.json", read_only: false };
const base = "/api/teams/t1/config-editor/shares/vigie";
let turns: EditorialTurn[], sha: string, editorial: string, readOnly: boolean;
let approve: ReturnType<typeof vi.fn<(init?: RequestInit) => Promise<Response>>>;
let start: ReturnType<typeof vi.fn<(init: RequestInit) => Promise<Response>>>;
const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
beforeEach(() => {
  turns = []; sha = "sha-1"; editorial = "Consigne actuelle"; readOnly = false;
  start = vi.fn(async (init: RequestInit) => {
    const input = JSON.parse(init.body as string);
    const turn: EditorialTurn = { id: `turn-${turns.length}`, created_at: "2026-12-04T14:00:00Z", status: "finished", context: { ...input, baseline: editorial }, result: { editorial: input.operation === "propose" ? "Une consigne concrète" : input.draft, explanation: "Davantage d’exemples utiles", before: "Résumé générique", after: "Exemple concret" } };
    turns.push(turn); return response({ id: turn.id });
  });
  approve = vi.fn(async () => { const turn = turns[turns.length - 1]!; editorial = turn.context.draft; sha = "sha-2"; turn.approved_sha = sha; return response({ sha, changed: ["categories.a11y.editorial"] }); });
  vi.stubGlobal("fetch", vi.fn(async (url: string, init?: RequestInit) => {
    if (url === "/api/teams/t1/config-editor/shares") return response({ shares: [share] });
    if (url === `${base}/config`) return response({ config: { categories: { a11y: { editorial, feeds: ["https://example.test/rss"] } } }, sha, read_only: readOnly, allowed_paths: ["categories.a11y.editorial", "categories.a11y.feeds"] });
    if (url === `${base}/editorial` && init?.method === "POST") return start(init);
    if (url === `${base}/editorial`) return response({ turns, window_limit: 50 });
    if (url.endsWith("/approve")) return approve(init);
    throw new Error(`unexpected ${url}`);
  }));
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });
async function open(portal = false) {
  const view = render(portal ? <Veilles teamID="t1" shareID="vigie" operator={false} /> : <ShareEditor teamID="t1" share={share} surface="conversation" />);
  await screen.findByRole("textbox", { name: "Proposition ajustable" });
  await waitFor(() => expect((screen.getByRole("textbox", { name: "Quel résultat souhaitez-vous améliorer ?" }) as HTMLTextAreaElement).disabled).toBe(readOnly));
  return view;
}
async function propose() {
  fireEvent.change(screen.getByRole("textbox", { name: "Quel résultat souhaitez-vous améliorer ?" }), { target: { value: "Plus concret" } });
  fireEvent.click(screen.getByRole("button", { name: "Proposer une amélioration" }));
  await waitFor(() => expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Une consigne concrète"));
}
async function preview() {
  fireEvent.change(screen.getByRole("textbox", { name: "Un extrait représentatif pour essayer" }), { target: { value: "Article de référence" } });
  fireEvent.click(screen.getByRole("button", { name: "Prévisualiser l’effet" }));
  await screen.findByText("Exemple concret");
}
it.each([false, true])("proposes, compares, previews, approves and restores the thread (portal=%s)", async (portal) => {
  const view = await open(portal); await propose();
  fireEvent.click(screen.getByText("Sources de cette veille"));
  expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Une consigne concrète");
  await preview();
  const button = screen.getByRole("button", { name: "Approuver cette consigne" });
  fireEvent.click(button); fireEvent.click(button);
  await screen.findByText("Consigne approuvée");
  expect(approve).toHaveBeenCalledTimes(1);
  expect(start.mock.calls[0]![0].credentials).toBe("include");
  expect(JSON.parse(start.mock.calls[1]![0].body as string).draft).toBe("Une consigne concrète");
  view.unmount(); await open(portal);
  expect(screen.getByText(/Approbation enregistrée/)).toBeTruthy();
  expect(screen.getByText("Cette consigne est déjà approuvée.")).toBeTruthy();
  expect(screen.getByText("Plus concret")).toBeTruthy();
});
it("invalidates an example when the draft or sample changes", async () => {
  await open(); await propose(); await preview();
  fireEvent.change(screen.getByRole("textbox", { name: "Proposition ajustable" }), { target: { value: "Autre texte" } });
  expect((screen.getByRole("button", { name: "Approuver cette consigne" }) as HTMLButtonElement).disabled).toBe(true);
  expect(approve).not.toHaveBeenCalled();
});
it("preserves a conflicting draft for comparison, requires a new preview and never silently overwrites", async () => {
  await open(); await propose(); await preview();
  approve.mockImplementationOnce(async () => { sha = "concurrent-sha"; editorial = "Consigne distante"; return response({ error: "conflict" }, 409); });
  fireEvent.click(screen.getByRole("button", { name: "Approuver cette consigne" }));
  await screen.findByText("Relire la configuration avant de continuer");
  fireEvent.click(screen.getByRole("button", { name: "Relire la configuration" }));
  await screen.findAllByText("Consigne distante");
  expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Une consigne concrète");
  expect((screen.getByRole("button", { name: "Approuver cette consigne" }) as HTMLButtonElement).disabled).toBe(true);
  expect(approve).toHaveBeenCalledTimes(1);
});
it("keeps read-only shares and revoked sessions from sending another action", async () => {
  readOnly = true; const view = await open();
  expect((screen.getByRole("button", { name: "Proposer une amélioration" }) as HTMLButtonElement).disabled).toBe(true);
  view.unmount(); readOnly = false; await open();
  start.mockResolvedValueOnce(response({ error: "forbidden" }, 403));
  fireEvent.change(screen.getByRole("textbox", { name: "Quel résultat souhaitez-vous améliorer ?" }), { target: { value: "Améliorer" } });
  fireEvent.click(screen.getByRole("button", { name: "Proposer une amélioration" }));
  await screen.findByText("L’action n’a pas pu être confirmée");
  expect((screen.getByRole("button", { name: "Proposer une amélioration" }) as HTMLButtonElement).disabled).toBe(true);
});

it("restores a running turn result after reopening", async () => {
  turns = [{ id: "pending-turn", created_at: "2026-12-04T14:00:00Z", status: "running", context: { operation: "propose", sha, baseline: editorial, draft: editorial, message: "Plus concret", sample: "", request_id: "old-request" } }];
  render(<ShareEditor teamID="t1" share={share} surface="conversation" />);
  await screen.findByText("Vigie prépare sa réponse…");
  turns[0] = { ...turns[0]!, status: "finished", result: { editorial: "Proposition terminée après reprise", explanation: "Réponse terminée", before: "", after: "" } };
  await screen.findByText(/Réponse terminée/);
  expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Proposition terminée après reprise");
});
it("preserves adjusted draft on native-conversation toggle", async () => {
  const view = await open(); await propose();
  fireEvent.change(screen.getByRole("textbox", { name: "Proposition ajustable" }), { target: { value: "Mon ajustement à préserver" } });
  view.rerender(<ShareEditor teamID="t1" share={share} surface="native" />);
  view.rerender(<ShareEditor teamID="t1" share={share} surface="conversation" />);
  await waitFor(() => expect((screen.getByRole("button", { name: "Proposer une amélioration" }) as HTMLButtonElement).disabled).toBe(true));
  await screen.findByText("Plus concret");
  expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Mon ajustement à préserver");
});
it("keeps the conflicting draft after a failed configuration reload", async () => {
  await open(); await propose(); await preview();
  approve.mockImplementationOnce(async () => { sha = "concurrent-sha"; editorial = "Consigne distante"; return response({ error: "conflict" }, 409); });
  fireEvent.click(screen.getByRole("button", { name: "Approuver cette consigne" }));
  await screen.findByText("Relire la configuration avant de continuer");
  vi.mocked(fetch).mockResolvedValueOnce(response({ error: "config backend down" }, 502));
  fireEvent.click(screen.getByRole("button", { name: "Relire la configuration" }));
  await screen.findByText(/config backend down/);
  expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Une consigne concrète");
  fireEvent.click(screen.getByRole("button", { name: "Relire la configuration" }));
  await screen.findByRole("textbox", { name: "Proposition ajustable" });
  await screen.findByText("Plus concret");
  expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Une consigne concrète");
});

it("polling makes progress when GET takes longer than its interval", async () => {
  turns = [{ id: "pending-turn", created_at: "2026-12-04T14:00:00Z", status: "running", context: { operation: "propose", sha, baseline: editorial, draft: editorial, message: "Plus concret", sample: "", request_id: "old-request" } }];
  vi.useFakeTimers();
  try {
    render(<ShareEditor teamID="t1" share={share} surface="conversation" />);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    expect(screen.getByText("Vigie prépare sa réponse…")).toBeTruthy();
    const original = vi.mocked(fetch).getMockImplementation()!;
    let replies = 0;
    vi.mocked(fetch).mockImplementation(async (url, init) => {
      if (url === `${base}/editorial` && !init?.method) {
        const snapshot = response({ turns, window_limit: 50 });
        await new Promise(resolve => setTimeout(resolve, 2000)); replies++;
        return snapshot;
      }
      return original(url, init);
    });
    turns[0] = { ...turns[0]!, status: "finished", result: { editorial: "Proposition lente", explanation: "Réponse lente terminée", before: "", after: "" } };
    for (let i=0; i<10; i++) await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    expect(replies).toBeGreaterThan(0);
    expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Proposition lente");
  } finally { cleanup(); vi.useRealTimers(); }
});
it("ignores a stale error after a newer successful refresh", async () => {
  turns = [{ id: "pending-turn", created_at: "2026-12-04T14:00:00Z", status: "running", context: { operation: "propose", sha, baseline: editorial, draft: editorial, message: "Plus concret", sample: "", request_id: "old-request" } }];
  vi.useFakeTimers();
  try {
    render(<ShareEditor teamID="t1" share={share} surface="conversation" />);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    const original = vi.mocked(fetch).getMockImplementation()!;
    let reads = 0;
    vi.mocked(fetch).mockImplementation(async (url, init) => {
      if (url === `${base}/editorial` && !init?.method) {
        if (++reads === 1) {
          await new Promise(resolve => setTimeout(resolve, 3000));
          return response({ error: "old forbidden response" }, 403);
        }
        return response({ turns, window_limit: 50 });
      }
      return original(url, init);
    });
    turns[0] = { ...turns[0]!, status: "finished", result: { editorial: "Nouvelle réponse", explanation: "Réponse récente", before: "", after: "" } };
    for (let i=0; i<6; i++) await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Nouvelle réponse");
    expect((screen.getByRole("textbox", { name: "Quel résultat souhaitez-vous améliorer ?" }) as HTMLTextAreaElement).disabled).toBe(false);
  } finally { cleanup(); vi.useRealTimers(); }
});

it("newer denial dominates an older successful snapshot", async () => {
  turns = [{ id: "pending-turn", created_at: "2026-12-04T14:00:00Z", status: "running", context: { operation: "propose", sha, baseline: editorial, draft: editorial, message: "Plus concret", sample: "", request_id: "old-request" } }];
  vi.useFakeTimers();
  try {
    render(<ShareEditor teamID="t1" share={share} surface="conversation" />);
    await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    const original = vi.mocked(fetch).getMockImplementation()!;
    let reads = 0;
    vi.mocked(fetch).mockImplementation(async (url, init) => {
      if (url === `${base}/editorial` && !init?.method) {
        if (++reads === 1) {
          const snapshot=response({ turns, window_limit: 50 });
          await new Promise(resolve => setTimeout(resolve, 3000));
          return snapshot;
        }
        return response({error:"current forbidden response"},403);
      }
      return original(url, init);
    });
    turns[0] = { ...turns[0]!, status: "finished", result: { editorial: "Obsolete success", explanation: "Obsolete content", before: "", after: "" } };
    for (let i=0; i<6; i++) await act(async () => { await vi.advanceTimersByTimeAsync(1000); });
    expect(screen.getByText(/current forbidden response/)).toBeTruthy();
    expect((screen.getByRole("textbox", { name: "Proposition ajustable" }) as HTMLTextAreaElement).value).toBe("Consigne actuelle");
    expect((screen.getByRole("textbox", { name: "Quel résultat souhaitez-vous améliorer ?" }) as HTMLTextAreaElement).disabled).toBe(true);
  } finally { cleanup(); vi.useRealTimers(); }
});
it("compact history keeps old proposals recoverable", async () => {
 turns=Array.from({length:6},(_,i)=>({id:`history-${i}`,created_at:"2026-12-04T14:00:00Z",status:"finished",context:{operation:"propose",sha,baseline:editorial,draft:`draft-${i}`,message:`Request ${i}`,sample:"",request_id:`request-${i}`},result:{editorial:`Proposal ${i}`,explanation:`Response ${i}`,before:"",after:""}}));
 await open();
 const summary=screen.getByText("3 échanges précédents");
 const archive=summary.closest("details")!;
 expect(archive.open).toBe(false);
 expect(screen.getByRole("list",{name:"Fil des échanges"}).children).toHaveLength(4);
 fireEvent.click(summary);
 expect(archive.open).toBe(true);
 fireEvent.click(within(screen.getByText("Request 0").closest("li")!).getByRole("button",{name:"Reprendre cette proposition"}));
 expect((screen.getByRole("textbox", {name:"Proposition ajustable"}) as HTMLTextAreaElement).value).toBe("Proposal 0");
 expect((screen.getByRole("button",{name:"Approuver cette consigne"}) as HTMLButtonElement).disabled).toBe(true);
});
