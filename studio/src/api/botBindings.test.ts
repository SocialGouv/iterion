import { QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";

import { botSecretsHref, invalidateBotSecretViews, effectiveKind } from "./botBindings";

// The discriminator is absent on every binding stored before kinds existed
// (ADR-147 D2): the UI must never read the raw field, or a pre-kinds
// binding renders as a context with no source.
describe("effectiveKind", () => {
  it("reads an absent kind as secret", () => {
    expect(effectiveKind({})).toBe("secret");
  });
  it("reads an explicit secret kind as secret", () => {
    expect(effectiveKind({ kind: "secret" })).toBe("secret");
  });
  it("reads the context kind as context", () => {
    expect(effectiveKind({ kind: "context" })).toBe("context");
  });
  it("never invents a kind from an unknown value", () => {
    expect(effectiveKind({ kind: "wishful" })).toBe("secret");
  });
});


it("refreshes every derived view in the mutated team, including caller-scoped caches", () => {
  const client=new QueryClient();
  const keys=[
    ["bot-setup", "t1", "vigie", "alice"], ["bot-setup", "t1", "revi", "bob"],
    ["bot-bindings", "t1", "vigie"], ["bot-secret-bindings", "t1", "revi"],
    ["bot-setup-summary", "t1", "alice"],
  ];
  for(const key of keys) client.setQueryData(key, {});
  client.setQueryData(["bot-setup", "t2", "vigie", "alice"], {});
  invalidateBotSecretViews(client, "t1");
  for(const key of keys) expect(client.getQueryState(key)?.isInvalidated).toBe(true);
  expect(client.getQueryState(["bot-setup", "t2", "vigie", "alice"])?.isInvalidated).toBe(false);
  invalidateBotSecretViews(client);
  expect(client.getQueryState(["bot-setup", "t2", "vigie", "alice"])?.isInvalidated).toBe(true);
});

it("encodes the bot in its secret-management link", () => {
  expect(botSecretsHref("org/bot")).toBe("/integrations?tab=bindings&bot=org%2Fbot");
});
