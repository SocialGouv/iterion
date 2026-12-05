// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import type { SetupSecretsStep } from "@/api/botSetup";
import BotSecretSources from "./BotSecretSources";

afterEach(cleanup);
function renderSources(step: Partial<SetupSecretsStep>, canManage = false) {
  return render(<BotSecretSources step={{ state: "ok", summary: "", required: ["forge_token"], optional: [], sources: [], dangling_bindings: [], ...step } as SetupSecretsStep}
    bindings={[]} canManage={canManage} onBind={vi.fn()} onEdit={vi.fn()} />);
}
it("keeps team fallback, personal override and both repositories scoped behind details", () => {
  renderSources({ sources: [
    { name: "forge_token", secret_name: "bot_identity", origin: "binding", binding_id: "b1" },
    { name: "forge_token", secret_name: "forge_token", origin: "team" },
    { name: "forge_token", secret_name: "forge_token", origin: "personal" },
    { name: "forge_token", secret_name: "repo_one", origin: "repository", repo_full_name: "org/one" },
    { name: "forge_token", secret_name: "repo_two", origin: "repository", repo_full_name: "org/two" },
    { name: "forge_token", secret_name: "hook_token", origin: "webhook", webhook_name: "PRs" },
    { name: "forge_token", secret_name: "trigger_token", origin: "subscription", subscription_id: "s1" },
  ] });
  expect(screen.getByText("Explicit binding")).toBeTruthy();
  const summary=screen.getByText("6 alternatives");
  const details=summary.closest("details");
  if (!details) throw new Error("Missing disclosure");
  expect(details.open).toBe(false);
  fireEvent.click(summary);
  expect(details.open).toBe(true);
  expect(screen.getByText(/Team fallback/)).toBeTruthy();
  expect(screen.getByText(/your launches only/)).toBeTruthy();
  expect(screen.getByText("Repository · org/one")).toBeTruthy();
  expect(screen.getByText("Repository · org/two")).toBeTruthy();
  expect(screen.getByText("Webhook · PRs")).toBeTruthy();
  expect(screen.getByText("Subscription · s1")).toBeTruthy();
  expect(screen.queryByRole("button")).toBeNull();
});
it("warns about a dangling binding without hiding its team fallback", () => {
  renderSources({ sources: [{ name: "forge_token", secret_name: "forge_token", origin: "team" }], dangling_bindings: [{ name: "forge_token", binding_id: "gone" }] });
  expect(screen.getByText("Inherited from team")).toBeTruthy();
  expect(screen.getByText(/Binding unavailable/)).toBeTruthy();
});
it.each([{ state: "unknown" as const }, { sources: undefined }, { sources: null as unknown as SetupSecretsStep["sources"], state: "n/a" as const }])("keeps unknown or old-server origins explicit: %j", (step) => {
  renderSources(step);
  expect(screen.getByText(/Secret origins are unavailable/)).toBeTruthy();
  expect(screen.queryByText("No team default")).toBeNull();
});


it("names a broken override without hiding its scope or exposing its inaccessible target", () => {
  renderSources({ sources: [
    { name: "forge_token", secret_name: "forge_token", origin: "team" },
    { name: "forge_token", secret_name: "", origin: "webhook", webhook_name: "PRs", unavailable: true },
  ] });
  fireEvent.click(screen.getByText("1 alternative"));
  expect(screen.getByText("Unavailable secret · check this override")).toBeTruthy();
  expect(screen.getByText("Webhook · PRs")).toBeTruthy();
  expect(screen.queryByText("None configured")).toBeNull();
});

it("edits an occupying context instead of proposing a conflicting secret binding", () => {
  const onBind=vi.fn(), onEdit=vi.fn();
  const binding={ id: "ctx", secret_name_for_workflow: "forge_token", kind: "context" };
  render(<BotSecretSources step={{ state: "ok", required: ["forge_token"], optional: [], sources: [], dangling_bindings: [] } as unknown as SetupSecretsStep}
    bindings={[binding as import("@/api/botBindings").BotSecretBinding]} canManage onBind={onBind} onEdit={onEdit} />);
  fireEvent.click(screen.getByRole("button", { name: "Edit context binding" }));
  expect(onBind).not.toHaveBeenCalled();
  expect(onEdit).toHaveBeenCalledWith(binding);
});
