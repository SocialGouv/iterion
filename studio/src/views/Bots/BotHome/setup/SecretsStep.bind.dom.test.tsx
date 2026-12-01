// @vitest-environment jsdom
// The Secrets step binds each name the workflow needs to a team secret, from
// the bot page: pick one (the same-named secret is offered first), or create
// it and bind it in one go. Unbinding asks first. A refusal is said.
import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";

vi.mock("@/api/botBindings", async () => {
  const actual = await vi.importActual<typeof import("@/api/botBindings")>("@/api/botBindings");
  return { ...actual, createBinding: vi.fn(), deleteBinding: vi.fn() };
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

import { createBinding, deleteBinding } from "@/api/botBindings";
import { createTeamSecret } from "@/api/secrets";

import { setupWith } from "../../__fixtures__/botSetup";
import SecretsStep from "./SecretsStep";

const bindMock = vi.mocked(createBinding);
const unbindMock = vi.mocked(deleteBinding);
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
