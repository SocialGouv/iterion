// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import MetadataCard from "@/views/Bots/BotHome/MetadataCard";
import { ShareEditor } from "@/views/configEditorShell/ShareEditor";
import type { BotEntryWithSchema } from "@/api/bots";
import { useBotsStore } from "@/store/bots";

const entry = { name: "fixture", is_bundle: true, path: "/workspace/fixture", description: "Original", manifest_enabled: true, enabled: true } as BotEntryWithSchema;
const original = useBotsStore.getState();
afterEach(() => { cleanup(); vi.unstubAllGlobals(); useBotsStore.setState(original); });

for (const installed of [false, true]) {
  it(`keeps a failed ${installed ? "overlay" : "metadata"} save visible after collapse`, async () => {
    let reject!: (e: Error) => void;
    const save = vi.fn(() => new Promise<BotEntryWithSchema>((_, r) => { reject = r; }));
    useBotsStore.setState({ saveBot: save, setOverlay: save });
    render(<MetadataCard entry={{ ...entry, installed }} />);
    const summary = screen.getByText("Metadata").closest("summary")!;
    fireEvent.click(summary);
    if (installed) fireEvent.click(screen.getByLabelText(/Active in this workspace/));
    else fireEvent.change(screen.getByLabelText(/Persona name/), { target: { value: "Changed" } });
    await waitFor(() => expect(save).toHaveBeenCalledTimes(1), { timeout: 2000 });
    fireEvent.click(summary);
    reject(new Error("Fixture permission denied"));
    await within(summary as HTMLElement).findByText(/Save failed/);
    expect(summary.closest("details")!.open).toBe(false);
    expect(save).toHaveBeenCalledTimes(1);
    fireEvent.click(summary);
    if (!installed) expect((screen.getByLabelText(/Persona name/) as HTMLInputElement).value).toBe("Changed");
  });
}

it("reports a failed cadence save in the closed summary while retaining the main config draft", async () => {
  let finish!: (r: Response) => void;
  const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
  const fetcher = vi.fn(async (url: string, init?: RequestInit) => {
    if (url.endsWith("/schedule")) return init?.method === "PATCH"
      ? new Promise<Response>(r => { finish = r; })
      : response({ exists: true, cron: "0 8 * * *" });
    if (url.endsWith("/config")) return response({ config: { note: "Original" }, sha: "rev-1", allowed_paths: ["note"], read_only: false });
    if (url.endsWith("/runs")) return response({ runs: [] });
    throw new Error(`Unexpected request ${url}`);
  });
  vi.stubGlobal("fetch", fetcher);
  render(<QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}><ShareEditor teamID="fixture-team" share={{ id: "fixture-share", bot_id: "fixture", label: "Fixture", category: "demo", read_only: false, config_path: "fixture.json" }} /></QueryClientProvider>);
  const note = await screen.findByRole("textbox", { name: "note" });
  fireEvent.change(note, { target: { value: "Unsaved config" } });
  const summary = screen.getAllByText("Cadence").find(el => el.tagName === "SUMMARY")!;
  fireEvent.click(summary);
  fireEvent.change(await screen.findByLabelText("Cron expression"), { target: { value: "0 9 * * *" } });
  fireEvent.click(screen.getByRole("button", { name: "Save cadence" }));
  await waitFor(() => expect(finish).toBeDefined());
  fireEvent.click(summary);
  finish(response({ error: "Fixture save denied" }, 403));
  await within(summary).findByText(/Save failed/);
  expect(summary.closest("details")!.open).toBe(false);
  expect((note as HTMLTextAreaElement).value).toBe("Unsaved config");
  expect(fetcher.mock.calls.filter(([, init]) => init?.method === "PATCH")).toHaveLength(1);
});
