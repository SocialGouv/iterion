// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
const auth=vi.hoisted(()=>({user:{id:"alice"}}));
vi.mock("@/auth/AuthContext",()=>({useAuth:()=>auth}));
vi.mock("wouter",()=>({useLocation:()=>["/integrations",vi.fn()],useSearch:()=>""}));
vi.mock("@/api/secrets",async(importActual)=>({...await importActual<typeof import("@/api/secrets")>(),listTeamSecrets:vi.fn(),listMySecrets:vi.fn(),deleteTeamSecret:vi.fn()}));
import { listTeamSecrets, listMySecrets, deleteTeamSecret } from "@/api/secrets";
import SecretsTab from "./SecretsTab";
const team={id:"team-secret",name:"webhooks",created_at:"",last4:"HIDE_LAST4",fingerprint:"HIDE_FINGERPRINT"};
const personal={id:"personal-secret",name:"PERSONAL_ONLY",scope_user_id:"alice",created_at:""};
beforeEach(()=>{
  vi.clearAllMocks(); auth.user={id:"alice"};
  vi.mocked(listTeamSecrets).mockResolvedValue([team,personal]);
  vi.mocked(listMySecrets).mockResolvedValue([personal]);
  vi.mocked(deleteTeamSecret).mockResolvedValue(undefined);
});
afterEach(cleanup);
function mount(){
  const client=new QueryClient({defaultOptions:{queries:{retry:false}}});
  const ui=(teamID="t1")=><QueryClientProvider client={client}><SecretsTab teamID={teamID} canManage /></QueryClientProvider>;
  return {client,ui,...render(ui())};
}
it("separates personal records from team records and hides all suffixes/fingerprints",async()=>{
  mount();
  const table=await screen.findByRole("table",{name:"Team secrets"});
  expect(within(table).queryByText("PERSONAL_ONLY")).toBeNull();
  expect(within(await screen.findByRole("table",{name:"My secrets"})).getByText("PERSONAL_ONLY")).toBeTruthy();
  expect(document.body.textContent).not.toContain("HIDE_");
});
it("reports a failed personal read instead of claiming no personal secrets",async()=>{
  vi.mocked(listMySecrets).mockRejectedValue(new Error("unavailable"));
  mount();
  await screen.findByText(/Personal secrets could not be loaded/);
  expect(screen.queryByText("No personal secrets yet.")).toBeNull();
  expect(screen.getByRole("table",{name:"Team secrets"})).toBeTruthy();
});
it("closes a rotation dialog on team change",async()=>{
  const view=mount();
  fireEvent.click(await screen.findByRole("button",{name:"Rotate webhooks (team)"}));
  expect(screen.getByRole("dialog")).toBeTruthy();
  view.rerender(view.ui("t2"));
  expect(screen.queryByRole("dialog")).toBeNull();
});
it("does not reuse another caller's personal cache while the new inventory loads",async()=>{
  const view=mount();
  await screen.findByRole("table",{name:"My secrets"});
  auth.user={id:"bob"};
  vi.mocked(listMySecrets).mockImplementation(()=>new Promise(()=>{}));
  vi.mocked(listTeamSecrets).mockImplementation(()=>new Promise(()=>{}));
  view.rerender(view.ui());
  expect(screen.queryByText("PERSONAL_ONLY")).toBeNull();
});
it("refreshes the bot setup after deleting a stored team secret",async()=>{
  const view=mount();
  view.client.setQueryData(["bot-setup","t1","feed-watch","alice"],{});
  fireEvent.click(await screen.findByRole("button",{name:"Delete webhooks (team)"}));
  const dialog=await screen.findByRole("dialog");
  expect(dialog.textContent).toContain("another configured source");
  fireEvent.click(within(dialog).getByRole("button",{name:"Delete"}));
  await waitFor(()=>expect(deleteTeamSecret).toHaveBeenCalledWith("t1","team-secret"));
  await waitFor(()=>expect(view.client.getQueryState(["bot-setup","t1","feed-watch","alice"])?.isInvalidated).toBe(true));
});
