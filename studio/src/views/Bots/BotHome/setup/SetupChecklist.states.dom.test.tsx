// @vitest-environment jsdom
// The setup checklist's states: every verdict renders as itself, the first
// step that needs the operator opens by itself (one at a time, ?step= wins),
// a bot with nothing left collapses to "Setup complete", and neither a load
// failure nor one step's failure is silent.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";

import type { BotEntryWithSchema } from "@/api/bots";

vi.mock("@/api/botSetup", async () => {
  const actual = await vi.importActual<typeof import("@/api/botSetup")>("@/api/botSetup");
  return { ...actual, getBotSetup: vi.fn() };
});
vi.mock("@/api/secrets", async () => {
  const actual = await vi.importActual<typeof import("@/api/secrets")>("@/api/secrets");
  return { ...actual, listTeamSecrets: vi.fn(async () => []) };
});
vi.mock("@/hooks/useCanManageTeam", () => ({ useCanManageTeam: () => true }));
vi.mock("@/auth/AuthContext", async () => {
  const actual = await vi.importActual<typeof import("@/auth/AuthContext")>("@/auth/AuthContext");
  const auth = () => ({ activeTeamID: "t1", activeRole: "admin", user: { id: "u1" }, orgs: [] });
  return { ...actual, useAuth: auth, useMaybeAuth: auth };
});

import { getBotSetup } from "@/api/botSetup";
import { useServerInfoStore } from "@/store/serverInfo";

import { setupWith } from "../../__fixtures__/botSetup";
import SetupChecklist from "./SetupChecklist";

const getMock = vi.mocked(getBotSetup);

const entry = { name: "triage-bot", origin: "tenant", editable: true } as BotEntryWithSchema;

function mount(path = "/bots/triage-bot") {
  const loc = memoryLocation({ path, record: true });
  render(
    <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
      <Router hook={loc.hook} searchHook={loc.searchHook}>
        <SetupChecklist
          entry={entry}
          teamID="t1"
          launchFile={null}
          canTest
          testOpen={false}
          onToggleTest={() => {}}
          onReplace={() => {}}
        />
      </Router>
    </QueryClientProvider>,
  );
  return loc;
}

/** The row header of a step, by its title. */
const row = (title: RegExp) => screen.getByRole("button", { name: title });
const expanded = (title: RegExp) => row(title).getAttribute("aria-expanded") === "true";

beforeEach(() => {
  vi.clearAllMocks();
  useServerInfoStore.setState({ info: { mode: "cloud", bot_editing_enabled: true } as never });
});
afterEach(cleanup);

describe("SetupChecklist — each verdict renders as itself", () => {
  it("names every state on its row, for screen readers too", async () => {
    getMock.mockResolvedValue(
      setupWith({ repositories: "missing", triggers: "attention", secrets: "unknown", funding: "n/a" }),
    );
    mount();
    await screen.findByRole("button", { name: /1 Source/ });
    const state = (id: string) =>
      document.querySelector(`[data-step="${id}"]`)?.getAttribute("data-state");
    expect(state("source")).toBe("ok");
    expect(state("repositories")).toBe("missing");
    expect(state("triggers")).toBe("attention");
    expect(state("secrets")).toBe("unknown");
    expect(state("funding")).toBe("n/a");
    expect(within(row(/1 Source/)).getByText("Done:")).toBeTruthy();
    expect(within(row(/2 Repositories/)).getByText("Missing:")).toBeTruthy();
    expect(within(row(/3 Triggers/)).getByText("Needs attention:")).toBeTruthy();
    expect(within(row(/4 Secrets/)).getByText("Could not be checked:")).toBeTruthy();
    expect(within(row(/5 Funding/)).getByText("Not applicable:")).toBeTruthy();
  });
});

describe("SetupChecklist — one step open, the first that needs the operator", () => {
  it("opens the first step that is not ok by itself, and only it", async () => {
    getMock.mockResolvedValue(setupWith({ triggers: "attention", secrets: "missing" }));
    mount();
    await screen.findByRole("button", { name: /3 Triggers/ });
    expect(expanded(/3 Triggers/)).toBe(true);
    expect(expanded(/1 Source/)).toBe(false);
    expect(expanded(/4 Secrets/)).toBe(false);
  });

  it("opens the step ?step= names instead", async () => {
    getMock.mockResolvedValue(setupWith({ triggers: "attention" }));
    mount("/bots/triage-bot?step=funding");
    await screen.findByRole("button", { name: /5 Funding/ });
    expect(expanded(/5 Funding/)).toBe(true);
    expect(expanded(/3 Triggers/)).toBe(false);
  });

  it("closes the open step on a second click, and keeps it closed", async () => {
    getMock.mockResolvedValue(setupWith({ triggers: "attention" }));
    const loc = mount();
    await screen.findByRole("button", { name: /3 Triggers/ });
    fireEvent.click(row(/3 Triggers/));
    await waitFor(() => expect(expanded(/3 Triggers/)).toBe(false));
    expect(loc.history?.[loc.history.length - 1]).toBe("/bots/triage-bot?step=none");
  });
});

describe("SetupChecklist — a bot with nothing left to do", () => {
  it("collapses to Setup complete, and unfolds on demand with no step open", async () => {
    getMock.mockResolvedValue(setupWith({ funding: "n/a" }));
    mount();
    await screen.findByText("Setup complete ✓");
    expect(screen.queryByRole("button", { name: /1 Source/ })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Show" }));
    expect(expanded(/1 Source/)).toBe(false);
    expect(expanded(/6 First run/)).toBe(false);
  });

  it("does not claim completion while one step still needs the operator", async () => {
    getMock.mockResolvedValue(setupWith({ first_run: "missing" }));
    mount();
    await screen.findByRole("button", { name: /6 First run/ });
    expect(screen.queryByText("Setup complete ✓")).toBeNull();
    expect(expanded(/6 First run/)).toBe(true);
  });
});

describe("SetupChecklist — never silent", () => {
  it("shows a load failure with Retry, which asks again", async () => {
    getMock.mockRejectedValueOnce(new Error("API error 503: bot tier did not answer"));
    mount();
    await screen.findByText(/bot tier did not answer/);
    getMock.mockResolvedValue(setupWith());
    fireEvent.click(screen.getByRole("button", { name: "Retry" }));
    await screen.findByText("Setup complete ✓");
    expect(getMock).toHaveBeenCalledTimes(2);
  });

  it("names a step whose source failed, inside that step", async () => {
    getMock.mockResolvedValue(
      setupWith({}, {
        secrets: {
          state: "unknown",
          summary: "Could not check secrets",
          error: "binding store timed out",
          required: [],
          optional: [],
          bound: [],
          unbound: [],
          unbound_optional: [],
          dangling: [],
          dangling_bindings: [],
          overrides: [],
        },
      }),
    );
    mount();
    await screen.findByText("binding store timed out");
    expect(expanded(/4 Secrets/)).toBe(true);
  });
});
