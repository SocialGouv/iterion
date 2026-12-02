// @vitest-environment jsdom
// A bundle that does not compile is refused by the server: its diagnostics
// are shown whole in the dialog, which stays open on the same pick.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";

vi.mock("@/api/botSources", async () => {
  const actual = await vi.importActual<typeof import("@/api/botSources")>("@/api/botSources");
  return { ...actual, listBotSources: vi.fn(async () => []), importBotSource: vi.fn() };
});

import { importBotSource } from "@/api/botSources";
import { ApiError } from "@/api/client";
import { useBotsStore } from "@/store/bots";

import { fileInput, last, mountUpload } from "./__fixtures__/uploadDialog";

const importMock = vi.mocked(importBotSource);

beforeEach(() => {
  vi.clearAllMocks();
  useBotsStore.setState({ refetch: vi.fn(async () => {}) } as never);
});
afterEach(cleanup);

describe("UploadBotDialog — compile diagnostics", () => {
  it("shows the server's diagnostics and stays on the dialog", async () => {
    importMock.mockRejectedValue(
      new ApiError(
        400,
        'API error 400: compile: main.bot:12 unknown node "revew"',
        undefined,
        'compile: main.bot:12 unknown node "revew"',
      ),
    );
    const loc = mountUpload();
    fireEvent.change(fileInput(), { target: { files: [new File(["zip"], "triage-bot.botz")] } });
    await waitFor(() =>
      expect((screen.getByRole("button", { name: "Upload" }) as HTMLButtonElement).disabled).toBe(false),
    );
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    await screen.findByText('compile: main.bot:12 unknown node "revew"');
    screen.getByText("Upload failed");
    expect(last(loc.history)).toBe("/bots");
    screen.getByText("triage-bot.botz");
  });
});
