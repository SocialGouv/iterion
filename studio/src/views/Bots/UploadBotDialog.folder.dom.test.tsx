// @vitest-environment jsdom
// A folder upload goes through the import endpoint like a .botz: one
// `files` part per file, bytes untouched (the server's bundle reader refuses
// a binary file by name instead of storing it decoded), the bot id from the
// manifest, and the trees that reader drops left out of the request.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";

vi.mock("@/api/botSources", async () => {
  const actual = await vi.importActual<typeof import("@/api/botSources")>("@/api/botSources");
  return {
    ...actual,
    listBotSources: vi.fn(),
    getBotSource: vi.fn(),
    putBotSource: vi.fn(),
    importBotSource: vi.fn(),
  };
});

import { importBotSource, listBotSources, putBotSource } from "@/api/botSources";
import { useBotsStore } from "@/store/bots";

import { folderFile, folderInput, mountUpload } from "./__fixtures__/uploadDialog";

const listMock = vi.mocked(listBotSources);
const importMock = vi.mocked(importBotSource);

// A PNG signature: not UTF-8, so File.text() would turn it into U+FFFD text.
const PNG = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);

const FILES = () => [
  folderFile("triage/manifest.yaml", "name: triage-bot\nversion: 1\n"),
  folderFile("triage/main.bot", "workflow main {}\n"),
  folderFile("triage/assets/icon.png", PNG),
  folderFile("triage/.git/config", "[core]\n"),
  folderFile("triage/node_modules/x/index.js", "module.exports = 1\n"),
];

type Sent = { kind: string; entries?: Array<{ path: string; file: File }> };
const sent = (): Sent => importMock.mock.calls[0]?.[2] as Sent;

beforeEach(() => {
  vi.clearAllMocks();
  useBotsStore.setState({ refetch: vi.fn(async () => {}) } as never);
  importMock.mockResolvedValue({ id: "b1", slug: "triage-bot", version: 1, files: {} });
});
afterEach(cleanup);

describe("UploadBotDialog — a folder", () => {
  it("names the bot from its manifest and sends its files through the import", async () => {
    listMock.mockResolvedValue([]);
    mountUpload();
    fireEvent.change(folderInput(), { target: { files: FILES() } });
    await waitFor(() =>
      expect((screen.getByLabelText("Bot id") as HTMLInputElement).value).toBe("triage-bot"),
    );
    screen.getByText("triage/ — 3 files");
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    await waitFor(() => expect(importMock).toHaveBeenCalledTimes(1));
    expect(importMock.mock.calls[0]?.slice(0, 2)).toEqual(["t1", "triage-bot"]);
    expect(importMock.mock.calls[0]?.[3]).toEqual({ replace: false });
    expect(sent().kind).toBe("folder");
    expect(sent().entries?.map((e) => e.path)).toEqual([
      "manifest.yaml",
      "main.bot",
      "assets/icon.png",
    ]);
    expect(vi.mocked(putBotSource)).not.toHaveBeenCalled();
  });

  it("sends a binary file's bytes as picked, never decoded", async () => {
    listMock.mockResolvedValue([]);
    mountUpload();
    fireEvent.change(folderInput(), { target: { files: FILES() } });
    await screen.findByText("triage/ — 3 files");
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    await waitFor(() => expect(importMock).toHaveBeenCalledTimes(1));
    const icon = sent().entries?.find((e) => e.path === "assets/icon.png");
    expect(icon).toBeDefined();
    expect(new Uint8Array(await icon!.file.arrayBuffer())).toEqual(PNG);
  });

  it("replaces an existing bot only once confirmed, through the import's replace", async () => {
    listMock.mockResolvedValue([{ id: "b1", slug: "triage-bot", version: 3 }]);
    mountUpload();
    fireEvent.change(folderInput(), { target: { files: FILES() } });
    await screen.findByText(/“triage-bot” exists/);
    fireEvent.click(screen.getByRole("button", { name: "Upload" }));
    expect(importMock).not.toHaveBeenCalled();
    fireEvent.click(await screen.findByRole("button", { name: "Replace" }));
    await waitFor(() => expect(importMock).toHaveBeenCalledTimes(1));
    expect(importMock.mock.calls[0]?.[3]).toEqual({ replace: true, version: 3, id: "b1" });
  });
});
