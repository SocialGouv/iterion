import { describe, expect, it } from "vitest";
import { rankCatalog, titleRelevance } from "./catalogSearch";

describe("catalog relevance", () => {
  it("puts exact titles before prefixes, substrings and repeated description matches", () => {
    const entries = [
      { name: "other", description: "Revi ".repeat(100) },
      { name: "legacy-revi", display_name: "Old Revi" },
      { name: "revi-converse", display_name: "Revi (converse)" },
      { name: "review-pr", display_name: "Revi" },
    ];
    expect(rankCatalog(entries, "  REVI  ").map((e) => e.name)).toEqual(["review-pr", "revi-converse", "legacy-revi", "other"]);
    expect(entries[0]!.name).toBe("other");
  });
  it("keeps stable ties and entries matched by server-only fields", () => {
    const entries = [{ name: "one" }, { name: "two" }, { name: "feed-watch", display_name: "Vigie" }];
    expect(rankCatalog(entries, "vigie").map((e) => e.name)).toEqual(["feed-watch", "one", "two"]);
    expect(rankCatalog(entries, "")).toEqual(entries);
  });
  it("searches slugs and tags without treating punctuation as a regex", () => {
    expect(titleRelevance({ name: "feed-watch" }, "feed-")).toBe(3);
    expect(titleRelevance({ name: "other", tags: ["watch"] }, "watch")).toBe(1);
    expect(titleRelevance({ name: "review" }, ".*")).toBe(0);
  });
});
