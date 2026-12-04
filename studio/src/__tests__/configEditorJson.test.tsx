// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ShareEditor } from "@/views/configEditorShell/ShareEditor";
import type { EditorShare } from "@/api/configEditor";

vi.mock("@/views/configEditorShell/CadenceCard", () => ({ CadenceCard: () => null }));
vi.mock("@/views/configEditorShell/RecentRunsCard", () => ({ RecentRunsCard: () => null }));

const share: EditorShare = { id: "vigie", bot_id: "feed-watch", label: "Veille accessibilité", category: "a11y", config_path: "feed-watch.json", read_only: false };
const config = (feed = "https://source.example/rss", editorial = "Consigne initiale") => ({ categories: { a11y: { feeds: [feed], editorial } } });
const endpoint = "/api/teams/t1/config-editor/shares/vigie/config";
const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
let serverConfig = config();
let revision = "revision-1";
let readOnly = false;
let patch = vi.fn<(init: RequestInit) => Promise<Response>>();
let fetchMock: ReturnType<typeof vi.fn>;

beforeEach(() => {
  serverConfig = config(); revision = "revision-1"; readOnly = false;
  patch = vi.fn(async () => response({ sha: "revision-2", changed: ["categories.a11y.editorial"] }));
  fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url !== endpoint) throw new Error(`Unexpected request: ${url}`);
    if (init?.method === "PATCH") return patch(init);
    return response({ config: serverConfig, sha: revision, read_only: readOnly, allowed_paths: ["categories.a11y.feeds", "categories.a11y.editorial"], bot_id: "feed-watch", config_path: "feed-watch.json" });
  });
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => { cleanup(); vi.unstubAllGlobals(); });

async function open(surface: "native" | "json" = "json") {
  const view = render(<ShareEditor teamID="t1" share={share} surface={surface} />);
  const input = await screen.findByRole("textbox", { name: "categories › a11y › editorial" });
  return { ...view, input };
}
const save = () => fireEvent.click(screen.getByRole("button", { name: "Save changes" }));
const edit = (input: HTMLElement, value = "Nouvelle consigne") => fireEvent.change(input, { target: { value } });

for (const surface of ["native", "json"] as const) {
  describe(surface, () => {
    it("uses the existing cookie API, sparse patch and successive server revisions", async () => {
      const { input } = await open(surface);
      edit(input); save();
      await screen.findByText("Saved · 1 field updated");
      const first = patch.mock.calls[0]![0] as RequestInit;
      expect(first.credentials).toBe("include");
      expect(JSON.parse(first.body as string)).toEqual({ sha: "revision-1", patch: { categories: { a11y: { editorial: "Nouvelle consigne" } } } });
      expect(new Headers(first.headers).has("Authorization")).toBe(false);
      edit(input, "Autre consigne"); save();
      await waitFor(() => expect(patch).toHaveBeenCalledTimes(2));
      expect(JSON.parse(patch.mock.calls[1]![0].body as string).sha).toBe("revision-2");
    });

    it("preserves a concurrent untouched field when explicitly resolving a conflict", async () => {
      patch.mockImplementationOnce(async () => {
        serverConfig = config("https://remote.example/rss"); revision = "revision-remote";
        return response({ error: "conflict" }, 409);
      });
      const { input } = await open(surface);
      edit(input); save();
      await screen.findByRole("dialog");
      expect(patch).toHaveBeenCalledTimes(1);
      fireEvent.click(screen.getByRole("button", { name: "Overwrite with mine" }));
      await screen.findByText("Saved · 1 field updated");
      expect(JSON.parse(patch.mock.calls[1]![0].body as string).sha).toBe("revision-remote");
      expect((screen.getByRole("textbox", { name: "feeds 1" }) as HTMLInputElement).value).toBe("https://remote.example/rss");
      expect((input as HTMLTextAreaElement).value).toBe("Nouvelle consigne");
    });

    it("locks fields and conflict actions during an overwrite and sends only once", async () => {
      patch.mockResolvedValueOnce(response({ error: "conflict" }, 409));
      const { input } = await open(surface);
      edit(input); save();
      await screen.findByRole("dialog");
      let finish!: (value: Response) => void;
      patch.mockImplementationOnce(() => new Promise<Response>(resolve => { finish = resolve; }));
      const overwrite = screen.getByRole("button", { name: "Overwrite with mine" });
      fireEvent.click(overwrite); fireEvent.click(overwrite);
      expect((screen.getByRole("button", { name: "Use the server version" }) as HTMLButtonElement).disabled).toBe(true);
      expect((screen.getByRole("button", { name: "Keep editing" }) as HTMLButtonElement).disabled).toBe(true);
      expect((input as HTMLTextAreaElement).disabled).toBe(true);
      expect(patch).toHaveBeenCalledTimes(2);
      finish(response({ sha: "accepted", changed: ["categories.a11y.editorial"] }));
      await screen.findByText("Saved · 1 field updated");
    });
  });
}

it("retains the unsaved draft on a rejected write and freezes edits after rights are revoked", async () => {
  patch.mockResolvedValueOnce(response({ error: "forbidden" }, 403));
  const { input } = await open();
  edit(input); save();
  await screen.findByText("Read-only share");
  expect((input as HTMLTextAreaElement).value).toBe("Nouvelle consigne");
  expect((input as HTMLTextAreaElement).disabled).toBe(true);
  save(); expect(patch).toHaveBeenCalledTimes(1);
});

it("a read-only response overrides an editable share list", async () => {
  readOnly = true;
  const { input } = await open();
  expect((input as HTMLTextAreaElement).disabled).toBe(true);
  save(); expect(patch).not.toHaveBeenCalled();
});

it("renders only the projected fields and keeps a draft across renderer changes", async () => {
  serverConfig = { categories: { a11y: { feeds: ["https://source.example/rss"] } } } as typeof serverConfig;
  Object.assign(serverConfig.categories.a11y, { digest_title: "Visible context only" });
  const view = render(<ShareEditor teamID="t1" share={share} surface="json" />);
  const input = await screen.findByRole("textbox", { name: "feeds 1" });
  expect(screen.queryByRole("textbox", { name: /editorial/ })).toBeNull();
  expect(screen.queryByRole("textbox", { name: /digest_title/ })).toBeNull();
  edit(input, "https://new.example/rss");
  view.rerender(<ShareEditor teamID="t1" share={share} surface="native" />);
  expect((screen.getByRole("textbox", { name: "feeds 1" }) as HTMLInputElement).value).toBe("https://new.example/rss");
  save(); await screen.findByText("Saved · 1 field updated");
  expect(JSON.parse(patch.mock.calls[0]![0].body as string).patch).toEqual({ categories: { a11y: { feeds: ["https://new.example/rss"] } } });
});

it("retains the draft after network failure and retries through the same command", async () => {
  patch.mockRejectedValueOnce(new Error("Offline"));
  const { input } = await open();
  edit(input); save(); await screen.findByText("Offline");
  expect((input as HTMLTextAreaElement).value).toBe("Nouvelle consigne");
  save(); await screen.findByText("Saved · 1 field updated");
  expect(JSON.parse(patch.mock.calls[1]![0].body as string).sha).toBe("revision-1");
});

it("uses fresh read-only permissions after a conflict without losing the draft", async () => {
  patch.mockImplementationOnce(async () => { readOnly = true; return response({ error: "conflict" }, 409); });
  const { input } = await open();
  edit(input); save(); await screen.findByRole("dialog");
  expect((screen.getByRole("button", { name: "Overwrite with mine" }) as HTMLButtonElement).disabled).toBe(true);
  expect((input as HTMLTextAreaElement).value).toBe("Nouvelle consigne");
  expect((input as HTMLTextAreaElement).disabled).toBe(true);
  expect(patch).toHaveBeenCalledTimes(1);
});

it("distinguishes exact leaf grants from ancestors and a missing permission contract", async () => {
  const { grantedFields } = await import("@/views/configEditorShell/fieldModel");
  expect(grantedFields(config(), ["categories.a11y"])).toEqual([]);
  expect(grantedFields(config())).toEqual([]);
  expect(grantedFields(config(), ["categories.a11y.editorial"]).map(field => field.leaf)).toEqual(["editorial"]);
});

it("does not offer an overwrite after the last edited field is revoked", async () => {
  const { input } = await open();
  patch.mockResolvedValueOnce(response({ error: "conflict" }, 409));
  fetchMock.mockImplementation(async (url: string, init?: RequestInit) => {
    if (url !== endpoint) throw new Error(`Unexpected request: ${url}`);
    if (init?.method === "PATCH") return patch(init);
    return response({ config: serverConfig, sha: "narrowed", read_only: false, allowed_paths: ["categories.a11y.feeds"] });
  });
  edit(input); save(); await screen.findByRole("dialog");
  expect(screen.queryByLabelText("categories › a11y › editorial")).toBeNull();
  expect((screen.getByRole("button", { name: "Overwrite with mine" }) as HTMLButtonElement).disabled).toBe(true);
  expect(patch).toHaveBeenCalledTimes(1);
});
