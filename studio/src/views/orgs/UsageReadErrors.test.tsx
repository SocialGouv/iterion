// @vitest-environment jsdom
// A usage view whose reads failed says which, so a partial figure never
// reads as a complete zero; a complete view shows nothing.
import { afterEach, describe, expect, it } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";

import type { OrgUsage, TeamUsage } from "@/api/usage";
import { UsageReadErrors } from "./UsageReadErrors";

afterEach(cleanup);

const base = { team_usage: [] } as unknown as OrgUsage;

describe("UsageReadErrors", () => {
  it("names every failed read, the team listing first", () => {
    render(
      <UsageReadErrors
        usage={{ ...base, teams_error: "the org's teams could not be listed: down", read_errors: ["the org's month could not be read: down", "team t1: api keys could not be read: down"] }}
      />,
    );
    const items = screen.getAllByRole("listitem").map((li) => li.textContent);
    expect(items).toEqual([
      "the org's teams could not be listed: down",
      "the org's month could not be read: down",
      "team t1: api keys could not be read: down",
    ]);
  });

  it("lists a team's failed reads from its row, named by the team", () => {
    render(
      <UsageReadErrors
        usage={{
          ...base,
          read_errors: ["the org's month could not be read: down"],
          team_usage: [
            { team_id: "t1", name: "alpha", count_errors: ["api keys could not be read: down", "secrets could not be read: down"] },
            { team_id: "t2", name: "beta" },
          ] as unknown as TeamUsage[],
        }}
      />,
    );
    const items = screen.getAllByRole("listitem").map((li) => li.textContent);
    expect(items).toEqual([
      "the org's month could not be read: down",
      "alpha: api keys could not be read: down",
      "alpha: secrets could not be read: down",
    ]);
  });

  it("shows nothing for a complete view", () => {
    const { container } = render(<UsageReadErrors usage={base} />);
    expect(container.textContent).toBe("");
  });
});
