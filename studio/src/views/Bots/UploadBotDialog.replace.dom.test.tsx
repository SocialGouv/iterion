// @vitest-environment jsdom
// Uploading over an existing team bot replaces it: the dialog says so before
// the upload, and replaces only once the operator confirms.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

vi.mock("@/api/botSources", async () => {
  const actual = await vi.importActual<typeof import("@/api/botSources")>("@/api/botSources");
  return {
    ...actual,
    listBotSources: vi.fn(),
    importBotSource: vi.fn(),
    getBotSource: vi.fn(),
    putBotSource: vi.fn(),
  };
});

import { importBotSource, listBotSources } from "@/api/botSources";
import { useBotsStore } from "@/store/bots";

import UploadBotDialog from "./UploadBotDialog";
import { fileInput, last, mountUpload } from "./__fixtures__/uploadDialog";

const listMock = vi.mocked(listBotSources);
const importMock = vi.mocked(importBotSource);

beforeEach(() => {
  vi.clearAllMocks();
  useBotsStore.setState({ refetch: vi.fn(async () => {}) } as never);
  listMock.mockResolvedValue([{ id: "b1", slug: "triage-bot", version: 3 }]);
  importMock.mockResolvedValue({ id: "b1", slug: "triage-bot", version: 4, files: {} });
});
afterEach(cleanup);

async function pickExisting() {
  mountUpload();
  fireEvent.change(fileInput(), {
    target: { files: [new File(["zip"], "triage-bot.botz")] },
  });
  await screen.findByText(/“triage-bot” exists — uploading replaces it/);
}

describe("UploadBotDialog — an existing bot id", () => {
  it("asks before replacing, and replaces on yes", async () => {
    await pickExisting();
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    await screen.findByText("Replace triage-bot?");
    expect(importMock).not.toHaveBeenCalled();
    fireEvent.click(screen.getByRole("button", { name: "Replace" }));
    await waitFor(() =>
      expect(importMock).toHaveBeenCalledWith("t1", "triage-bot", { kind: "archive", file: expect.any(File) }, {
        replace: true,
        version: 3,
        id: "b1",
      }),
    );
  });

  it("uploads nothing when the operator declines", async () => {
    await pickExisting();
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    await screen.findByText("Replace triage-bot?");
    const cancels = screen.getAllByRole("button", { name: "Cancel" });
    fireEvent.click(cancels[cancels.length - 1] as HTMLElement);
    await waitFor(() => expect(screen.queryByText("Replace triage-bot?")).toBeNull());
    expect(importMock).not.toHaveBeenCalled();
  });

  it("creates a new id without asking, and opens its page", async () => {
    listMock.mockResolvedValue([]);
    importMock.mockResolvedValue({ id: "b2", slug: "fresh-bot", version: 1, files: {} });
    const loc = mountUpload();
    fireEvent.change(fileInput(), { target: { files: [new File(["zip"], "Fresh Bot.botz")] } });
    await waitFor(() =>
      expect((screen.getByLabelText("Bot id") as HTMLInputElement).value).toBe("fresh-bot"),
    );
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    await waitFor(() =>
      expect(importMock).toHaveBeenCalledWith("t1", "fresh-bot", { kind: "archive", file: expect.any(File) }, {
        replace: false,
      }),
    );
    expect(screen.queryByText(/Replace fresh-bot\?/)).toBeNull();
    await waitFor(() => expect(last(loc.history)).toBe("/bots/fresh-bot"));
  });
});

// The bot page mounts the dialog once, closed and with no bot, and names the
// bot to replace only when Replace is clicked — and keeps it mounted from one
// bot's replace to the next. The id is read from that prop on every render.
describe("UploadBotDialog — Replace from the bot page", () => {
  function Host({ target }: { target: string | null }) {
    return (
      <UploadBotDialog
        open={target !== null}
        onOpenChange={() => {}}
        teamID="t1"
        fixedSlug={target ?? undefined}
      />
    );
  }

  async function replaceThrough(target: string, id: string) {
    fireEvent.change(fileInput(), { target: { files: [new File(["zip"], "whatever.botz")] } });
    const upload = await screen.findByRole("button", { name: "Upload" });
    await waitFor(() => expect(upload.hasAttribute("disabled")).toBe(false));
    fireEvent.click(upload);
    fireEvent.click(await screen.findByRole("button", { name: "Replace" }));
    await waitFor(() => expect(importMock).toHaveBeenCalled());
    const lastCall = importMock.mock.calls[importMock.mock.calls.length - 1];
    expect(lastCall?.slice(0, 2)).toEqual(["t1", target]);
    expect(lastCall?.[3]).toEqual({ replace: true, version: 1, id });
  }

  it("replaces the bot it was opened for, first time and after another bot's replace", async () => {
    listMock.mockResolvedValue([
      { id: "a", slug: "bot-a", version: 1 },
      { id: "b", slug: "bot-b", version: 1 },
    ]);
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const loc = memoryLocation({ path: "/bots/bot-a", record: true });
    const tree = (target: string | null) => (
      <QueryClientProvider client={qc}>
        <Router hook={loc.hook} searchHook={loc.searchHook}>
          <Host target={target} />
        </Router>
      </QueryClientProvider>
    );
    const { rerender } = render(tree(null));
    rerender(tree("bot-a"));
    screen.getByText("Replace bot-a");
    await replaceThrough("bot-a", "a");

    rerender(tree(null));
    rerender(tree("bot-b"));
    screen.getByText("Replace bot-b");
    expect((screen.getByLabelText("Bot id") as HTMLInputElement).value).toBe("bot-b");
    await replaceThrough("bot-b", "b");
  });
});
