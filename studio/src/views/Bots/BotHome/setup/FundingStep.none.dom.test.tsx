// @vitest-environment jsdom
// The Funding step when no account would fund a launch: it says why, and
// offers the two ways out — a team API key, or a subscription.
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";

import { setupWith } from "../../__fixtures__/botSetup";
import FundingStep from "./FundingStep";

afterEach(cleanup);

describe("FundingStep — no candidate", () => {
  it("names why and links to an API key and a subscription", () => {
    const setup = setupWith({ funding: "missing" });
    setup.funding = {
      ...setup.funding,
      provider: "",
      credential_label: "",
      credential_tier: "",
      reason: "no anthropic credential for claude-opus",
    };
    render(<FundingStep setup={setup} teamID="t1" />);
    screen.getByText("no anthropic credential for claude-opus");
    expect(screen.getByRole("link", { name: "Add an API key" }).getAttribute("href")).toBe(
      "/teams/t1?tab=api-keys",
    );
    expect(screen.getByRole("link", { name: "Connect a subscription" }).getAttribute("href")).toBe(
      "/integrations?tab=providers",
    );
  });

  it("says none was found, names the keys the bot asks for, and offers the ways out", () => {
    const setup = setupWith({ funding: "attention" });
    setup.funding = {
      ...setup.funding,
      provider: "",
      credential_label: "",
      credential_tier: "",
      reason: "a run relies on the runner's environment, if it holds one",
      wants: ["oauth:claude_code", "api_key:anthropic", "api_key:somewhere"],
      warnings: ["No database credential is predicted; runner environment availability is unknown."],
    };
    render(<FundingStep setup={setup} teamID="t1" />);
    screen.getByText("No credential found");
    screen.getByText(
      "This bot asks for Claude Code subscription, or Anthropic API key, or somewhere API key.",
    );
    // The preview's own line is not announced twice: the full preview has it.
    expect(screen.queryByText(/No database credential is predicted/)).toBeNull();
    screen.getByRole("link", { name: "Add an API key" });
  });

  it("names the account a funded launch spends, with no way-out links", () => {
    render(<FundingStep setup={setupWith()} teamID="t1" />);
    screen.getByText("“team-prod”");
    expect(screen.queryByRole("link", { name: "Add an API key" })).toBeNull();
  });

  it("says a reached daily cap and the warnings", () => {
    const setup = setupWith({ funding: "attention" });
    setup.funding = { ...setup.funding, warnings: ["key near its window"], daily_cap_reached: true };
    render(<FundingStep setup={setup} teamID="t1" />);
    screen.getByText("key near its window");
    screen.getByText(/daily spending cap is reached/);
  });
});
