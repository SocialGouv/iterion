import { describe, expect, it } from "vitest";

import type { ForgeEnablePreview } from "@/api/forgeConnections";

import {
  addQueryString,
  addToRepoHref,
  appendRepoToReturn,
  bindRedirectTarget,
  botOfReturnTo,
  buildEnablePreviewModel,
  integrationsBotRedirect,
  parseAddQuery,
  prevAddStep,
  resolveAddStep,
  sanitizeReturnTo,
} from "./model";

describe("resolveAddStep", () => {
  it("starts on the picker with nothing selected", () => {
    expect(resolveAddStep(null, false)).toBe("target");
  });

  it("skips the picker when the selection arrived prefilled", () => {
    expect(resolveAddStep(null, true)).toBe("settings");
  });

  it("honours an explicit valid ?addStep=", () => {
    expect(resolveAddStep("target", true)).toBe("target");
    expect(resolveAddStep("review", true)).toBe("review");
    expect(resolveAddStep("done", true)).toBe("done");
  });

  it("ignores a garbage ?addStep=", () => {
    expect(resolveAddStep("nope", true)).toBe("settings");
    expect(resolveAddStep("nope", false)).toBe("target");
  });

  it("degrades a forward step with nothing selected to the picker", () => {
    expect(resolveAddStep("settings", false)).toBe("target");
    expect(resolveAddStep("review", false)).toBe("target");
    expect(resolveAddStep("done", false)).toBe("target");
  });
});

describe("prevAddStep", () => {
  it("walks back review → settings → target, and nowhere from the ends", () => {
    expect(prevAddStep("review")).toBe("settings");
    expect(prevAddStep("settings")).toBe("target");
    expect(prevAddStep("target")).toBeNull();
    expect(prevAddStep("done")).toBeNull();
  });
});

describe("the flow's query", () => {
  it("parses the open flag, the step and the comma-separated selection", () => {
    const q = parseAddQuery("add=1&addStep=review&repos=c1%3A%3Aacme%2Fapi,c2%3A%3Aacme%2Finfra&bots=a,,a,b");
    expect(q).toEqual({
      open: true,
      step: "review",
      repos: ["c1::acme/api", "c2::acme/infra"],
      bots: ["a", "b"],
    });
    expect(parseAddQuery("").open).toBe(false);
  });

  it("writes its own keys and leaves the page's alone", () => {
    const qs = addQueryString("step=secrets&add=1&repos=x", {
      step: "settings",
      repos: ["c1::acme/api"],
    });
    const q = new URLSearchParams(qs);
    expect(q.get("step")).toBe("secrets");
    expect(q.get("add")).toBe("1");
    expect(q.get("addStep")).toBe("settings");
    expect(q.get("repos")).toBe("c1::acme/api");
    expect(q.has("bots")).toBe(false);
  });

  it("closes by removing only its own keys", () => {
    expect(addQueryString("step=secrets&add=1&addStep=review&repos=x&bots=y", null)).toBe(
      "step=secrets",
    );
  });

  it("builds the entry links of both pages", () => {
    expect(addToRepoHref({ bot: "triage bot" })).toBe("/bots/triage%20bot?add=1");
    expect(addToRepoHref({ bot: "revi", repos: ["c1::acme/api"] })).toBe(
      "/bots/revi?add=1&repos=c1%3A%3Aacme%2Fapi",
    );
    expect(addToRepoHref({ repoKey: "c1::acme/api" })).toBe("/repos/c1%3A%3Aacme%2Fapi?add=1");
    expect(addToRepoHref({})).toBe("/bots");
  });
});

describe("redirects of the retired entries", () => {
  it("sends /integrations/bind with a bot to the bot page's flow, keeping the repo", () => {
    expect(bindRedirectTarget("bot=revi&repo=c1%3A%3Aacme%2Fapi&returnTo=%2Fx")).toBe(
      "/bots/revi?add=1&repos=c1%3A%3Aacme%2Fapi",
    );
    expect(bindRedirectTarget("bot=revi")).toBe("/bots/revi?add=1");
  });

  it("sends /integrations/bind with only a repo to the repo page's flow", () => {
    expect(bindRedirectTarget("repo=c1%3A%3Aacme%2Fapi&step=bot")).toBe(
      "/repos/c1%3A%3Aacme%2Fapi?add=1",
    );
  });

  it("sends a bare /integrations/bind to the Bots list", () => {
    expect(bindRedirectTarget("")).toBe("/bots");
    expect(bindRedirectTarget("bot=%20&repo=")).toBe("/bots");
  });

  it("sends /integrations?bot=X to the bot's flow, and nothing without a bot", () => {
    expect(integrationsBotRedirect("tab=forges&bot=revi")).toBe("/bots/revi?add=1");
    expect(integrationsBotRedirect("tab=forges")).toBeNull();
  });
});

describe("the connect wizard's round trip", () => {
  it("appends the connected repo to the selection of the flow it returns to", () => {
    expect(appendRepoToReturn("/bots/revi?add=1", "c1::acme/api")).toBe(
      "/bots/revi?add=1&repos=c1%3A%3Aacme%2Fapi",
    );
    expect(appendRepoToReturn("/bots/revi?add=1&repos=c0%3A%3Ax#setup", "c1::acme/api")).toBe(
      "/bots/revi?add=1&repos=c0%3A%3Ax%2Cc1%3A%3Aacme%2Fapi#setup",
    );
  });

  it("names the bot a return target comes back to", () => {
    expect(botOfReturnTo("/bots/revi?add=1")).toBe("revi");
    expect(botOfReturnTo("/bots/new")).toBeNull();
    expect(botOfReturnTo("/repos/x")).toBeNull();
    expect(botOfReturnTo(null)).toBeNull();
  });
});

describe("sanitizeReturnTo", () => {
  it("accepts in-app paths", () => {
    expect(sanitizeReturnTo("/bots/revi")).toBe("/bots/revi");
    expect(sanitizeReturnTo("/repos/x%3A%3Ao%2Fr")).toBe("/repos/x%3A%3Ao%2Fr");
  });

  it("rejects absolute and protocol-relative URLs", () => {
    expect(sanitizeReturnTo("https://evil.example")).toBeNull();
    expect(sanitizeReturnTo("//evil.example")).toBeNull();
  });

  // A return target becomes a link's href: what a browser normalizes into
  // another origin is refused as the plain forms are.
  it("rejects paths a browser normalizes into another origin", () => {
    expect(sanitizeReturnTo("/\\evil.example")).toBeNull();
    expect(sanitizeReturnTo("/%2F%2Fevil.example")).toBeNull();
    expect(sanitizeReturnTo("/%5cevil.example")).toBeNull();
    expect(sanitizeReturnTo("javascript:alert(1)")).toBeNull();
  });

  it("rejects empty / missing values", () => {
    expect(sanitizeReturnTo("")).toBeNull();
    expect(sanitizeReturnTo(null)).toBeNull();
    expect(sanitizeReturnTo(undefined)).toBeNull();
  });
});

/* ------------------------- preview view-model ------------------------ */

function fixture(overrides: Partial<ForgeEnablePreview> = {}): ForgeEnablePreview {
  return {
    events_normalized: ["merge_request", "note"],
    forge_native_events: ["pull_request", "issue_comment"],
    scopes: { repo: "read/write code and PRs" },
    secrets: [{ bot_id: "revi", secret: "REVI_TOKEN" }],
    commands: [{ command: "revi", bot_id: "revi" }],
    identity: { handle: "iterion-bot", provider: "github", base_url: "https://github.com" },
    // Both always travel with a real preview response (the server computes
    // them for every call), so the fixture carries them too.
    gates_merges: false,
    hook_base_url: "https://iterion.example.org",
    conflicts: [],
    ...overrides,
  };
}

describe("buildEnablePreviewModel", () => {
  it("returns null without a preview", () => {
    expect(buildEnablePreviewModel(null, [])).toBeNull();
    expect(buildEnablePreviewModel(undefined, [])).toBeNull();
  });

  it("happy path: native events, sorted scopes, identity, no conflicts", () => {
    const m = buildEnablePreviewModel(fixture(), ["REVI_TOKEN"]);
    expect(m).not.toBeNull();
    expect(m!.events).toEqual(["pull_request", "issue_comment"]);
    expect(m!.scopes).toEqual([{ scope: "repo", reason: "read/write code and PRs" }]);
    expect(m!.commands).toEqual([{ command: "revi", botId: "revi" }]);
    expect(m!.secrets).toEqual([
      { botId: "revi", secret: "REVI_TOKEN", missing: false },
    ]);
    expect(m!.hasMissingSecrets).toBe(false);
    expect(m!.identity).toEqual({
      handle: "iterion-bot",
      provider: "github",
      baseUrl: "https://github.com",
      projectBot: false,
    });
    expect(m!.hasConflicts).toBe(false);
    // Binding provisions the repo, so the review step owes the address the
    // hook will be registered under, exactly as the server reported it.
    expect(m!.hookBaseUrl).toBe("https://iterion.example.org");
  });

  it("carries an empty base as the answer it is", () => {
    // The server reports "" when the deployment has no public URL: an empty
    // base is a fact to warn about, not a missing field.
    const m = buildEnablePreviewModel(fixture({ hook_base_url: "" }), []);
    expect(m!.hookBaseUrl).toBe("");
  });

  it("falls back to normalized events when native ones are absent", () => {
    const m = buildEnablePreviewModel(fixture({ forge_native_events: [] }), []);
    expect(m!.events).toEqual(["merge_request", "note"]);
  });

  it("flags a secret the team doesn't have", () => {
    const m = buildEnablePreviewModel(fixture(), ["OTHER"]);
    expect(m!.secrets[0]?.missing).toBe(true);
    expect(m!.hasMissingSecrets).toBe(true);
  });

  it("never flags missing secrets when the secret list is unknown", () => {
    const m = buildEnablePreviewModel(fixture(), null);
    expect(m!.secrets[0]?.missing).toBe(false);
    expect(m!.hasMissingSecrets).toBe(false);
  });

  it("surfaces conflicts", () => {
    const m = buildEnablePreviewModel(
      fixture({ conflicts: ["billy has no forge: block and no invocation"] }),
      [],
    );
    expect(m!.hasConflicts).toBe(true);
    expect(m!.conflicts).toEqual(["billy has no forge: block and no invocation"]);
  });

  it("degrades gracefully on absent fields (older servers)", () => {
    const sparse = {
      events_normalized: undefined,
      forge_native_events: undefined,
      scopes: undefined,
      secrets: undefined,
      commands: undefined,
      identity: undefined,
      hook_base_url: undefined,
      conflicts: undefined,
    } as unknown as ForgeEnablePreview;
    const m = buildEnablePreviewModel(sparse, []);
    expect(m).not.toBeNull();
    expect(m!.events).toEqual([]);
    expect(m!.scopes).toEqual([]);
    expect(m!.commands).toEqual([]);
    expect(m!.secrets).toEqual([]);
    expect(m!.identity).toBeNull();
  });

  it("keeps a project-bot identity with no handle yet: the bot is announced, not nobody", () => {
    const m = buildEnablePreviewModel(
      {
        events_normalized: [],
        forge_native_events: [],
        scopes: {},
        secrets: [],
        identity: { handle: "", provider: "gitlab", base_url: "https://pic.example", project_bot: true },
        gates_merges: false,
        conflicts: [],
      } as unknown as ForgeEnablePreview,
      null,
    );
    expect(m!.identity).toEqual({
      handle: "",
      provider: "gitlab",
      baseUrl: "https://pic.example",
      projectBot: true,
    });
    // Null, not "": a server that reported no base said nothing about the
    // address, and the review step says nothing in turn.
    expect(m!.hookBaseUrl).toBeNull();
    expect(m!.conflicts).toEqual([]);
    expect(m!.hasConflicts).toBe(false);
  });
});
