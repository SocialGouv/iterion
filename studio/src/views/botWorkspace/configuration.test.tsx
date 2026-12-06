// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { Router } from "wouter";
import { memoryLocation } from "wouter/memory-location";
import { getWorkspaceConfiguration, type WorkspaceConfiguration as Config } from "@/api/botWorkspace";
import WorkspaceConfiguration from "./Configuration";
import { botWorkspaceHref, withBotWorkspace, workspaceFromSearch } from "./context";

vi.mock("@/auth/AuthContext", () => ({ useAuth: () => ({user:{id:"u1"}}) }));
vi.mock("@/api/botWorkspace", () => ({getWorkspaceConfiguration:vi.fn()}));
vi.mock("@/views/botWiring/ResourceAudit", () => ({default: () => <div>Resource audit satellite</div>}));
const context = {team:"t1",bot:"review-pr",target:"one",tab:"configuration" as const};
const selected = {id:"one",connection_id:"c1",repository:"org/one",provider:"github"};
function response(target="one"): Config {
 return {team_id:"t1",bot:"review-pr",target,source:"webhook",observed_at:"2026-01-01T10:00:00Z",can_manage:true,defaults_visible:true,
 settings:[{name:"gate",value:target,override:target,inherited:"inherited-value",source:"installation override"},{name:"blank",value:"",override:"",source:"installation override"}],
 routing:{sources:{providers:"team",strict:"default",overrides:"webhook"},providers:["openai"],overrides:[{selector:"*",model:"openai/example"}]},
 inherited_routing:{providers:["openai","anthropic"]},notices:["Static values only"],
 funding:{observed_at:"2026-01-01T10:00:00Z",context:{team_id:"t1",bot_id:"review-pr",source:{kind:"webhook",id:"wh-one"}},pool:{considered:false,wants:[]},wires:[],warnings:["No provider was probed."],candidates:[
 {id:"c1",label:"Team key",tier:"team",provider:"openai",wire:"openai",source:"api_key",rank:0,pinned:true,selected:true,selection:"selected",state:"available",conditional:true,windows:[]},
 {id:"c2",label:"Other repo key",tier:"team",provider:"openai",wire:"openai",source:"api_key",rank:0,pinned:false,selected:false,selection:"not_consulted",state:"withheld",conditional:false,windows:[],reason:"Repository not allowed"},
 ]}};
}
function mount(target="one") {
 const loc=memoryLocation({path:botWorkspaceHref({...context,target}),record:true});
 const qc=new QueryClient({defaultOptions:{queries:{retry:false}}});
 const tree=(t:string)=> <Router hook={loc.hook} searchHook={loc.searchHook}><QueryClientProvider client={qc}><WorkspaceConfiguration context={{...context,target:t}} selected={{...selected,id:t}} configLink={`/repos/${t}?installation=${t}`} /></QueryClientProvider></Router>;
 return {loc,tree,...render(tree(target))};
}
beforeEach(()=>{vi.clearAllMocks();vi.mocked(getWorkspaceConfiguration).mockImplementation(async(_t,_b,target)=>response(target));});
afterEach(cleanup);
it("shows origin and selected slots while keeping alternatives and advanced routing collapsed",async()=>{
 const app=mount();await screen.findByText("gate");
 expect(screen.getByText("inherited-value").closest("details")?.open).toBe(false);
 expect(screen.getByText("Team · Team key")).toBeTruthy();
 expect(screen.getByText("Team · Other repo key").closest("details")?.open).toBe(false);
 expect(screen.getByText("Strict routing").parentElement?.textContent).toContain("false");
 expect(screen.getByText(/A selected slot is conditional/)).toBeTruthy();
 expect(screen.getByText("blank").closest("summary")?.textContent).toContain("Empty value");
 expect(screen.getByRole("link",{name:"Open team model providers →"}).getAttribute("href")).toContain("workspace_target=one");
 fireEvent.change(screen.getByLabelText("Launch context"),{target:{value:"issue"}});
 expect(app.loc.history[app.loc.history.length - 1]).toContain("source=issue");
});
it("does not render a late configuration from the previous repository",async()=>{
 let release!:(v:Config)=>void;
 vi.mocked(getWorkspaceConfiguration).mockImplementation(async(_t,_b,target)=>target==="one"?new Promise(r=>{release=r;}):response(target));
 const app=mount();await waitFor(()=>expect(release).toBeTypeOf("function"));
 app.rerender(app.tree("two"));await screen.findByText("gate");
 await act(async()=>release(response("one")));
 expect(screen.getByRole("link",{name:"Open installation settings →"}).getAttribute("href")).toContain("installation=two");
 expect(screen.getByText("gate").closest("summary")?.textContent).toContain("two");
});
it("hides a failed observation and preserves issue context through satellites",async()=>{
 const app=mount();await screen.findByText("gate");
 vi.mocked(getWorkspaceConfiguration).mockRejectedValue(new Error("unavailable"));
 fireEvent.click(screen.getByRole("button",{name:"Refresh observation"}));
 await screen.findByText("Configuration unavailable");expect(screen.queryByText("gate")).toBeNull();
 const c={...context,source:"issue" as const};
 const href=withBotWorkspace("/integrations?tab=providers",c);
 expect(workspaceFromSearch(href.split("?")[1]!)).toEqual(c);
 expect(botWorkspaceHref(c)).toContain("source=issue");
 app.unmount();
});
