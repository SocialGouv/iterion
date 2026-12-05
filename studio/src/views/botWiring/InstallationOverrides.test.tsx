// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { updateForgeRepoBots, updateForgeBotTrigger, type ForgeIntegration } from "@/api/forgeConnections";
import { apiErrorFrom } from "@/api/client";
import InstallationOverrides from "./InstallationOverrides";

vi.mock("@/api/forgeConnections", async () => ({
  ...await vi.importActual<typeof import("@/api/forgeConnections")>("@/api/forgeConnections"),
  updateForgeRepoBots: vi.fn(async () => ({ integration_id: "a", bot_ids: [], created: false, webhook_id: "wa" })),
  updateForgeBotTrigger: vi.fn(async () => ({ integration_id: "a", bot_ids: [], created: false, webhook_id: "wa" })),
}));
afterEach(() => { cleanup(); vi.clearAllMocks(); });
const integration = (id: string): ForgeIntegration => ({
  id, connection_id: `c-${id}`, provider: "github", repo_full_name: `org/${id}`, bot_ids: ["review-pr", "feature-dev"],
  events_normalized: ["pr.opened"], webhook_id: `w-${id}`, hook_id: `h-${id}`, created_at: "2026-12-05",
  launch_vars: { review_tier: id === "a" ? "audit" : "guard", post_to_board: "false" },
  bot_triggers: { "review-pr": { labels: null, launch_vars: { mode: "examine" } }, "feature-dev": { labels: ["implement"] } },
});

function fixture() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const saved = vi.fn(async () => {});
  return { saved, tree: (id: string, canManage = true) => <QueryClientProvider client={client}>
    <InstallationOverrides key={id} teamID="team" integration={integration(id)} bot="review-pr" canManage={canManage} onSaved={saved} />
  </QueryClientProvider> };
}
function open(title: RegExp) { fireEvent.click(screen.getByText(title, { selector: "summary" })); }

describe("installation override commands", () => {
  it("switches Revi A → B without carrying a draft, then writes only B's variables", async () => {
    const f = fixture(); const view = render(f.tree("a"));
    open(/^Variables de lancement partagées/);
    fireEvent.change(screen.getByLabelText("Variables partagées"), { target: { value: '{"wrong":"draft-a"}' } });
    view.rerender(f.tree("b")); open(/^Variables de lancement partagées/);
    expect((screen.getByLabelText("Variables partagées") as HTMLTextAreaElement).value).toContain('"guard"');
    expect((screen.getByLabelText("Variables partagées") as HTMLTextAreaElement).value).not.toContain("draft-a");
    fireEvent.change(screen.getByLabelText("Variables partagées"), { target: { value: '{"review_tier":"audit","post_to_board":"false"}' } });
    fireEvent.click(screen.getAllByRole("button", { name: "Save" })[0]!);
    await waitFor(() => expect(updateForgeRepoBots).toHaveBeenCalledOnce());
    expect(updateForgeRepoBots).toHaveBeenCalledWith("team", "b", undefined, undefined, { review_tier: "audit", post_to_board: "false" }, undefined, undefined);
    expect(updateForgeBotTrigger).not.toHaveBeenCalled();
    expect(screen.getAllByText(/Modification appliquée/).length).toBeGreaterThan(0);
  });
  it("replaces only the selected bot's issue-lane entry, preserving null labels", async () => {
    const f = fixture(); render(f.tree("a")); open(/^Déclenchement des issues/);
    fireEvent.change(screen.getByLabelText("Surcharges du déclenchement d’issues"), { target: { value: '{"labels":null,"enabled":false,"launch_vars":{"mode":"observe"}}' } });
    const box = screen.getByLabelText("Surcharges du déclenchement d’issues");
    fireEvent.click(box.closest("section")!.querySelector("button")!);
    await waitFor(() => expect(updateForgeBotTrigger).toHaveBeenCalledWith("team", "a", "review-pr", { labels: null, enabled: false, launch_vars: { mode: "observe" } }));
    expect(updateForgeRepoBots).not.toHaveBeenCalled();
  });
  it("keeps readers read-only", () => {
    const f = fixture(); render(f.tree("a", false)); open(/^Variables de lancement partagées/); open(/^Déclenchement des issues/); open(/^Routage des modèles/);
    expect(screen.queryByRole("button", { name: "Save" })).toBeNull();
    expect((screen.getByLabelText("Variables partagées") as HTMLTextAreaElement).readOnly).toBe(true);
    expect(updateForgeRepoBots).not.toHaveBeenCalled();
  });
  it("keeps a failed save visible in the closed satellite summary", async () => {
    vi.mocked(updateForgeRepoBots).mockRejectedValueOnce(new Error("Revision refused"));
    const f = fixture(); render(f.tree("a")); open(/^Variables de lancement partagées/);
    fireEvent.change(screen.getByLabelText("Variables partagées"), { target: { value: '{"review_tier":"guard"}' } });
    fireEvent.click(screen.getAllByRole("button", { name: "Save" })[0]!);
    await waitFor(() => expect(screen.getAllByText("Revision refused").length).toBeGreaterThan(0));
    open(/^Variables de lancement partagées/);
    expect(screen.getByText("Revision refused", { selector: "summary span[role=status]" })).toBeTruthy();
  });
});

const refusal=(code:string,keys:string[]=[])=>apiErrorFrom(code==='launch_vars_drop'?400:500,{message:'test refusal',errorCode:code,body:{error_code:code,launch_vars_keys:keys}});
async function attempt(code:string,keys:string[]=[]) {
 vi.mocked(updateForgeRepoBots).mockRejectedValueOnce(refusal(code,keys));
 const f=fixture();const view=render(f.tree('a'));open(/^Variables de lancement partagées/);
 fireEvent.change(screen.getByLabelText('Variables partagées'),{target:{value:'{"mode":"new"}'}});
 fireEvent.click(screen.getAllByRole('button',{name:'Save'})[0]!);
 await waitFor(()=>expect(updateForgeRepoBots).toHaveBeenCalledOnce());
 return {f,view};
}
it('retry replays the refused request, not the subsequently edited draft',async()=>{
 await attempt('provision_diverged_retry');
 await screen.findByRole('button',{name:'Retry'});
 expect(screen.queryByRole('button',{name:'Replace the whole map'})).toBeNull();
 fireEvent.change(screen.getByLabelText('Variables partagées'),{target:{value:'{"mode":"later-draft"}'}});
 fireEvent.click(screen.getByRole('button',{name:'Retry'}));
 await waitFor(()=>expect(updateForgeRepoBots).toHaveBeenCalledTimes(2));
 expect(vi.mocked(updateForgeRepoBots).mock.calls[1]).toEqual(vi.mocked(updateForgeRepoBots).mock.calls[0]);
});
it('drop echo keeps named existing pins and sends the desired new vars without replacement',async()=>{
 await attempt('launch_vars_drop',['review_tier','post_to_board']);
 fireEvent.click(await screen.findByRole('button',{name:'Echo the pins'}));
 await waitFor(()=>expect(updateForgeRepoBots).toHaveBeenCalledTimes(2));
 expect(vi.mocked(updateForgeRepoBots).mock.calls[1]).toEqual(['team','a',undefined,undefined,{mode:'new',review_tier:'audit',post_to_board:'false'},undefined,undefined]);
});
it('unknown named pin prevents echo; explicit replacement resends refused map',async()=>{
 await attempt('launch_vars_drop',['unknown']);
 expect((await screen.findByRole('button',{name:'Echo the pins'})as HTMLButtonElement).disabled).toBe(true);
 fireEvent.click(screen.getByRole('button',{name:'Replace the whole map'}));
 await waitFor(()=>expect(updateForgeRepoBots).toHaveBeenCalledTimes(2));
 expect(vi.mocked(updateForgeRepoBots).mock.calls[1]).toEqual(['team','a',undefined,undefined,{mode:'new'},undefined,true]);
});
it('permission loss while refusal is displayed prevents retry mutation',async()=>{
 const {f,view}=await attempt('provision_diverged_retry');
 await screen.findByRole('button',{name:'Retry'});
 view.rerender(f.tree('a',false));
 fireEvent.click(screen.getByRole('button',{name:'Retry'}));
 expect(updateForgeRepoBots).toHaveBeenCalledOnce();
});
