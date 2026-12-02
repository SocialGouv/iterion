// @vitest-environment jsdom
// The Secrets step binds each name the workflow needs to a team secret, from
// the bot page: pick one (the same-named secret is offered first), or create
// it and bind it in one go. Unbinding asks first. A refusal is said.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

vi.mock("@/api/botBindings", async () => {
  const actual = await vi.importActual<typeof import("@/api/botBindings")>("@/api/botBindings");
  return { ...actual, createBinding: vi.fn(), deleteBinding: vi.fn(), updateBinding: vi.fn() };
});
vi.mock("@/api/secrets", async () => {
  const actual = await vi.importActual<typeof import("@/api/secrets")>("@/api/secrets");
  return {
    ...actual,
    listTeamSecrets: vi.fn(async () => [
      { id: "s1", name: "slack-hook", created_at: "" },
      { id: "s2", name: "slack", created_at: "" },
    ]),
    createTeamSecret: vi.fn(),
  };
});

import { createBinding, deleteBinding, updateBinding } from "@/api/botBindings";
import { createTeamSecret } from "@/api/secrets";

import { setupWith } from "../../__fixtures__/botSetup";
import SecretsStep from "./SecretsStep";

const bindMock = vi.mocked(createBinding);
const unbindMock = vi.mocked(deleteBinding);
const updateMock = vi.mocked(updateBinding);
const createSecretMock = vi.mocked(createTeamSecret);

function mount(secrets: Partial<ReturnType<typeof setupWith>["secrets"]>) {
  const setup = setupWith({ secrets: "missing" });
  setup.secrets = { ...setup.secrets, ...secrets };
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <SecretsStep setup={setup} teamID="t1" botName="triage-bot" canManage />
    </QueryClientProvider>,
  );
}

beforeAll(() => {
  class RO {
    observe() {}
    unobserve() {}
    disconnect() {}
  }
  vi.stubGlobal("ResizeObserver", RO);
});
beforeEach(() => {
  vi.clearAllMocks();
  bindMock.mockResolvedValue({} as never);
  unbindMock.mockResolvedValue(undefined);
  updateMock.mockResolvedValue({} as never);
});
afterEach(cleanup);

describe("SecretsStep — bind a required name", () => {
  it("binds the same-named team secret it offers first", async () => {
    mount({ required: ["slack"], unbound: ["slack"] });
    await screen.findByText("slack", { selector: "button span" });
    fireEvent.click(screen.getByRole("button", { name: "Bind" }));
    await waitFor(() =>
      expect(bindMock).toHaveBeenCalledWith("t1", "triage-bot", {
        kind: "secret",
        secret_id: "s2",
        secret_name_for_workflow: "slack",
      }),
    );
  });

  it("offers an unbound optional secret the same Bind, saying the steps reading it skip", async () => {
    mount({ optional: ["slack"], unbound_optional: ["slack"] });
    screen.getByText("optional, unbound");
    screen.getByText("the steps reading it skip");
    await screen.findByText("slack", { selector: "button span" });
    fireEvent.click(screen.getByRole("button", { name: "Bind" }));
    await waitFor(() =>
      expect(bindMock).toHaveBeenCalledWith("t1", "triage-bot", {
        kind: "secret",
        secret_id: "s2",
        secret_name_for_workflow: "slack",
      }),
    );
  });

  it("binds the secret picked in the list", async () => {
    mount({ required: ["slack"], unbound: ["slack"] });
    const picker = await screen.findByLabelText("Team secret for slack");
    await screen.findByText("slack", { selector: "button span" });
    fireEvent.click(picker);
    fireEvent.mouseDown(await screen.findByText("slack-hook"));
    fireEvent.click(screen.getByRole("button", { name: "Bind" }));
    await waitFor(() =>
      expect(bindMock).toHaveBeenCalledWith("t1", "triage-bot", {
        kind: "secret",
        secret_id: "s1",
        secret_name_for_workflow: "slack",
      }),
    );
  });

  it("creates the secret, then binds it", async () => {
    createSecretMock.mockResolvedValue({ id: "s9", name: "slack", created_at: "" });
    mount({ required: ["slack"], unbound: ["slack"] });
    fireEvent.click(await screen.findByRole("button", { name: "Create secret…" }));
    fireEvent.change(await screen.findByLabelText("Value"), { target: { value: "xoxb-1" } });
    fireEvent.click(screen.getByRole("button", { name: "Create and bind" }));
    await waitFor(() =>
      expect(createSecretMock).toHaveBeenCalledWith("t1", { name: "slack", secret: "xoxb-1" }),
    );
    await waitFor(() =>
      expect(bindMock).toHaveBeenCalledWith("t1", "triage-bot", {
        kind: "secret",
        secret_id: "s9",
        secret_name_for_workflow: "slack",
      }),
    );
  });

  it("says a refused bind", async () => {
    bindMock.mockRejectedValue(new Error("API error 409: already bound"));
    mount({ required: ["slack"], unbound: ["slack"] });
    await screen.findByText("slack", { selector: "button span" });
    fireEvent.click(screen.getByRole("button", { name: "Bind" }));
    await screen.findByText(/already bound/);
  });
});

describe("SecretsStep — unbind", () => {
  it("asks before unbinding, and unbinds only on yes", async () => {
    mount({
      required: ["forge_token"],
      bound: [{ name: "forge_token", secret_name: "gh-token", binding_id: "b1" }],
    });
    fireEvent.click(await screen.findByRole("button", { name: "Unbind forge_token" }));
    expect(unbindMock).not.toHaveBeenCalled();
    fireEvent.click(await screen.findByRole("button", { name: "Unbind" }));
    await waitFor(() => expect(unbindMock).toHaveBeenCalledWith("t1", "triage-bot", "b1"));
  });
});

describe("SecretsStep — a dangling binding", () => {
  const dangling = {
    required: ["GH_TOKEN"],
    unbound: ["GH_TOKEN"],
    dangling: ["GH_TOKEN"],
    dangling_bindings: [{ name: "GH_TOKEN", binding_id: "b7" }],
  };

  it("offers Unbind on the dangling row, by its binding id", async () => {
    mount(dangling);
    fireEvent.click(await screen.findByRole("button", { name: "Unbind GH_TOKEN" }));
    fireEvent.click(await screen.findByRole("button", { name: "Unbind" }));
    await waitFor(() => expect(unbindMock).toHaveBeenCalledWith("t1", "triage-bot", "b7"));
  });

  it("rebinds the dangling binding in place", async () => {
    mount(dangling);
    const picker = await screen.findByLabelText("Team secret to rebind GH_TOKEN to");
    fireEvent.click(picker);
    fireEvent.mouseDown(await screen.findByText("slack-hook"));
    fireEvent.click(screen.getByRole("button", { name: "Rebind" }));
    await waitFor(() =>
      expect(updateMock).toHaveBeenCalledWith("t1", "triage-bot", "b7", { secret_id: "s1" }),
    );
    expect(bindMock).not.toHaveBeenCalled();
  });

  it("binds a name with a dangling binding by updating it, never by a second binding", async () => {
    mount(dangling);
    const picker = await screen.findByLabelText("Team secret for GH_TOKEN");
    fireEvent.click(picker);
    fireEvent.mouseDown(await screen.findByText("slack"));
    fireEvent.click(screen.getByRole("button", { name: "Bind" }));
    await waitFor(() =>
      expect(updateMock).toHaveBeenCalledWith("t1", "triage-bot", "b7", { secret_id: "s2" }),
    );
    expect(bindMock).not.toHaveBeenCalled();
  });

  it("links to the Bot secrets tab", () => {
    mount(dangling);
    expect(screen.getByRole("link", { name: "Bot secrets" }).getAttribute("href")).toBe(
      "/integrations?tab=bindings",
    );
  });

  it("says a name only a webhook override resolves is bound for that webhook's deliveries", () => {
    mount({
      required: ["forge_token"],
      bound: [{ name: "forge_token", secret_name: "forge-gitlab", webhook_id: "w1", webhook_name: "gitlab acme/api" }],
    });
    screen.getByText("for deliveries of webhook gitlab acme/api only");
    expect(screen.queryByRole("button", { name: "Unbind forge_token" })).toBeNull();
  });

  it("says a name only a subscription override resolves is bound for that subscription's launches", () => {
    mount({
      required: ["deploy_key"],
      bound: [{ name: "deploy_key", secret_name: "deploy-key-prod", subscription_id: "sub-deploy" }],
    });
    screen.getByText("for launches of subscription sub-deploy only");
  });

  it("says the forge token a repository launch pins is bound for the launches on that repository", () => {
    mount({
      required: ["forge_token"],
      bound: [{ name: "forge_token", secret_name: "forge-gitlab", repo_integration_id: "ri-1", repo_full_name: "acme/api" }],
    });
    screen.getByText("pinned by every launch on acme/api");
  });
});
