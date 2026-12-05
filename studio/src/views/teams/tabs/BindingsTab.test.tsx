// @vitest-environment jsdom
import { act, waitFor, cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { getBotSetup } from "@/api/botSetup";
import { FeatureUnavailableError, listBindings } from "@/api/botBindings";
import { listTeamSecrets } from "@/api/secrets";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import type { BotSecretBinding } from "@/api/botBindings";
import type { BotEntryWithSchema } from "@/api/bots";
import { useBotsStore } from "@/store/bots";

import BindingsTab from "./BindingsTab";

// The context binding the table must render as ITSELF — a pinned source and
// the engine's readout — not as a secret binding whose secret is missing.
const contextBinding: BotSecretBinding = {
  id: "b1",
  tenant_id: "t1",
  bot_id: "doki",
  kind: "context",
  secret_id: "",
  secret_name_for_workflow: "handbook",
  context: {
    git_url: "https://gitlab.example.com/org/doki-context.git",
    ref: "v1.4.2",
    path: "handbook/pricing.pdf",
  },
  degraded_reason: "fetch the pinned source: the remote refused the pin",
  degraded_at: "2026-11-03T08:00:00Z",
  created_by: "alice",
  created_at: "2026-11-01T10:00:00Z",
  updated_at: "2026-11-01T10:00:00Z",
};

const authState = vi.hoisted(() => ({ user: { id: "alice" } }));
vi.mock("@/auth/AuthContext", () => ({ useAuth: () => authState }));

vi.mock("@/api/botBindings", async (importActual) => {
  const actual = await importActual<typeof import("@/api/botBindings")>();
  return {
    ...actual,
    listBindings: vi.fn(async () => [contextBinding]),
    createBinding: vi.fn(),
    updateBinding: vi.fn(),
    deleteBinding: vi.fn(),
  };
});
vi.mock("@/api/secrets", () => ({
  listTeamSecrets: vi.fn(async () => []),
}));

vi.mock("@/api/botSetup", async (importActual) => ({
  ...await importActual<typeof import("@/api/botSetup")>(),
  getBotSetup: vi.fn(),
}));

beforeEach(() => {
  authState.user = { id: "alice" };
  vi.mocked(getBotSetup).mockResolvedValue({ secrets: {
    state: "ok", required: [], optional: [], sources: [], dangling_bindings: [],
  } } as unknown as Awaited<ReturnType<typeof getBotSetup>>);
  vi.mocked(listTeamSecrets).mockResolvedValue([]);
  vi.mocked(listBindings).mockResolvedValue([contextBinding]);
});
afterEach(cleanup);

function renderTab() {
  useBotsStore.setState({
    bots: [{ name: "doki" } as unknown as BotEntryWithSchema],
    loading: false,
    error: null,
  });
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <BindingsTab teamID="t1" canManage />
    </QueryClientProvider>,
  );
}

describe("BindingsTab on a context binding", () => {
  it("shows the kind, the pinned source, and the degraded readout", async () => {
    renderTab();
    // The workflow name is the row's anchor.
    await screen.findByText("handbook");
    // The kind badge — a context binding must not read as a secret one.
    expect(screen.getByText("context")).toBeTruthy();
    // The source cell names the pin, not a missing secret. The pin's text
    // is fragmented across JSX nodes, so it is matched on the cell's
    // textContent.
    const sourceCell = screen.getByText(/doki-context\.git/);
    expect(sourceCell.textContent).toContain("@");
    expect(sourceCell.textContent).toContain("v1.4.2");
    expect(screen.getByText("handbook/pricing.pdf")).toBeTruthy();
    expect(screen.queryByText("Bound secret was deleted")).toBeNull();
    // The engine's readout is visible: the badge and its reason.
    expect(screen.getByText("degraded")).toBeTruthy();
    expect(screen.getByText(/remote refused the pin/)).toBeTruthy();
  });

  it("locks the kind in the edit dialog", async () => {
    renderTab();
    await screen.findByText("handbook");
    fireEvent.click(screen.getByText(/Advanced settings · explicit bindings/));
    fireEvent.click(screen.getByRole("button", { name: "Edit" }));
    await screen.findByText("Edit binding");
    // The kind is immutable server-side (a PATCH never applies it), so the
    // dialog shows it — it must not offer the create-time kind picker.
    expect(
      screen.queryByText("secret — a team credential exposed to the workflow"),
    ).toBeNull();
    // And the context fields stay editable, pre-filled from the record.
    expect(screen.getByDisplayValue("v1.4.2")).toBeTruthy();
    expect(screen.getByDisplayValue("handbook/pricing.pdf")).toBeTruthy();
  });
});


describe("BindingsTab inherited secrets", () => {
  function vigie() {
    vi.mocked(listBindings).mockResolvedValue([]);
    vi.mocked(listTeamSecrets).mockResolvedValue([{ id: "sec", name: "webhooks", last4: "HIDE_LAST4", fingerprint: "HIDE_FP", created_at: "2026-01-01" }]);
    vi.mocked(getBotSetup).mockResolvedValue({ secrets: {
      state: "ok", required: [], optional: ["webhooks"], dangling_bindings: [],
      sources: [{ name: "webhooks", secret_name: "webhooks", origin: "team" }],
    } } as unknown as Awaited<ReturnType<typeof getBotSetup>>);
  }
  it("shows inheritance without a binding and never renders secret fragments in the dialog", async () => {
    vigie(); renderTab();
    await screen.findByText("Inherited from team");
    fireEvent.click(screen.getByRole("button", { name: "Set binding" }));
    await screen.findByText("New binding");
    expect(screen.getByDisplayValue("webhooks")).toBeTruthy();
    expect(document.body.textContent).not.toContain("HIDE_LAST4");
    expect(document.body.textContent).not.toContain("HIDE_FP");
  });
  it("keeps inherited sources visible when explicit bindings are not enabled", async () => {
    vigie();
    vi.mocked(listBindings).mockRejectedValue(new FeatureUnavailableError("bindings"));
    renderTab();
    await screen.findByText("Inherited from team");
    await screen.findByText(/Explicit bindings are not enabled/);
    expect(screen.queryByRole("button", { name: "Set binding" })).toBeNull();
  });
  it("does not turn a read failure into an empty secret inventory", async () => {
    vi.mocked(getBotSetup).mockRejectedValue(new Error("unavailable"));
    vi.mocked(listTeamSecrets).mockRejectedValue(new Error("unavailable"));
    renderTab();
    await screen.findByText(/Secret origins could not be loaded/);
    await screen.findByText(/Team secrets could not be loaded/);
    expect(screen.queryByText("Bound secret was deleted")).toBeNull();
    expect(screen.queryByText("This bot needs no externally supplied secrets.")).toBeNull();
  });
});


it("does not reuse another caller's personal origins while the new request is pending", async () => {
  vi.mocked(listBindings).mockResolvedValue([]);
  vi.mocked(getBotSetup).mockResolvedValue({ secrets: {
    state: "ok", required: ["webhooks"], optional: [], dangling_bindings: [],
    sources: [{ name: "webhooks", secret_name: "webhooks", origin: "personal" }],
  } } as unknown as Awaited<ReturnType<typeof getBotSetup>>);
  useBotsStore.setState({ bots: [{ name: "doki" } as unknown as BotEntryWithSchema], loading: false, error: null });
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const ui = () => <QueryClientProvider client={qc}><BindingsTab teamID="t1" canManage /></QueryClientProvider>;
  const view = render(ui());
  await screen.findByText(/your launches only/);
  authState.user = { id: "bob" };
  vi.mocked(getBotSetup).mockImplementation(() => new Promise(() => {}));
  view.rerender(ui());
  expect(screen.queryByText(/your launches only/)).toBeNull();
});


it("uses the URL bot, updates it on selection and follows history without carrying a dialog", async () => {
  useBotsStore.setState({ bots: [{ name: "doki" }, { name: "feed-watch" }] as unknown as BotEntryWithSchema[], loading: false, error: null });
  const loc=memoryLocation({path:"/integrations?tab=bindings&bot=feed-watch",record:true});
  const client=new QueryClient({defaultOptions:{queries:{retry:false}}});
  render(<QueryClientProvider client={client}><Router hook={loc.hook} searchHook={loc.searchHook}><BindingsTab teamID="t1" canManage /></Router></QueryClientProvider>);
  await screen.findByDisplayValue("feed-watch");
  expect(listBindings).toHaveBeenCalledWith("t1","feed-watch");
  fireEvent.change(screen.getByRole("combobox"),{target:{value:"doki"}});
  await screen.findByDisplayValue("doki");
  expect(loc.history?.slice(-1)[0]).toBe("/integrations?tab=bindings&bot=doki");
  const add=await screen.findByRole("button",{name:"Add binding"});
  await waitFor(()=>expect((add as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(add);
  await screen.findByRole("dialog");
  act(()=>loc.navigate("/integrations?tab=bindings&bot=feed-watch"));
  await screen.findByDisplayValue("feed-watch");
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("keeps an unknown URL bot explicit and disables mutation instead of picking another bot", async () => {
  useBotsStore.setState({ bots: [{ name: "doki" }] as unknown as BotEntryWithSchema[], loading:false,error:null });
  const loc=memoryLocation({path:"/integrations?tab=bindings&bot=missing"});
  render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><Router hook={loc.hook} searchHook={loc.searchHook}><BindingsTab teamID="t1" canManage /></Router></QueryClientProvider>);
  await screen.findByText(/This bot is not in the current catalog/);
  expect(screen.queryByRole("button",{name:"Add binding"})).toBeNull();
  expect((screen.getByRole("combobox") as HTMLSelectElement).value).toBe("missing");
});


it("closes a dialog if a catalog refresh changes the implicit default bot", async () => {
  useBotsStore.setState({ bots: [{ name: "doki" }, { name: "feed-watch" }] as unknown as BotEntryWithSchema[], loading: false, error: null });
  const loc=memoryLocation({path:"/integrations?tab=bindings"});
  render(<QueryClientProvider client={new QueryClient({defaultOptions:{queries:{retry:false}}})}><Router hook={loc.hook} searchHook={loc.searchHook}><BindingsTab teamID="t1" canManage /></Router></QueryClientProvider>);
  const add=await screen.findByRole("button",{name:"Add binding"});
  await waitFor(()=>expect((add as HTMLButtonElement).disabled).toBe(false));
  fireEvent.click(add);
  await screen.findByRole("dialog");
  act(()=>useBotsStore.setState({bots:[{name:"feed-watch"},{name:"doki"}] as unknown as BotEntryWithSchema[]}));
  expect(screen.queryByRole("dialog")).toBeNull();
  expect((screen.getByRole("combobox") as HTMLSelectElement).value).toBe("feed-watch");
});
