// @vitest-environment jsdom
import {afterEach,beforeEach,expect,it,vi} from 'vitest';
import {cleanup,fireEvent,render,screen,waitFor,act} from '@testing-library/react';
import {QueryClient,QueryClientProvider} from '@tanstack/react-query';
const mocks=vi.hoisted(()=>({list:vi.fn()}));
vi.mock('@/api/audit',()=>({listTeamAudit:mocks.list}));
import ResourceAudit from '@/views/botWiring/ResourceAudit';
const row=(id:string)=>({id,target:'forge_integration',target_id:'resource-a',tenant_id:'team-a',action:'changed-'+id,actor_id:'operator-fixture',created_at:'2026-12-05T00:00:00Z',meta:{credential:'NEVER_RENDER_META'},ip:'NEVER_RENDER_IP',user_agent:'NEVER_RENDER_UA'});
const props={teamID:'team-a',target:'forge_integration',targetID:'resource-a',canManage:true};
let client:QueryClient;
beforeEach(()=>{vi.resetAllMocks();client=new QueryClient({defaultOptions:{queries:{retry:false,gcTime:0}}});});
afterEach(()=>{cleanup();client.clear();});
function wrap(p=props){return <QueryClientProvider client={client}><ResourceAudit {...p}/></QueryClientProvider>;}
async function open(){const summary=screen.getByText('Audit de cette ressource');fireEvent.click(summary);fireEvent(summary.closest('details')!,new Event('toggle')); }
it('does not request for readonly and closed viewers',async()=>{
 const view=render(wrap({...props,canManage:false}));await open();
 expect(mocks.list).not.toHaveBeenCalled();expect(screen.getByText('Réservé aux administrateurs de l’équipe.')).toBeTruthy();
 view.unmount();render(wrap());expect(mocks.list).not.toHaveBeenCalled();
});
it('filters server side, follows offsets, and never renders meta',async()=>{
 mocks.list.mockResolvedValueOnce({events:Array.from({length:25},(_,i)=>row(String(i))),next_offset:25}).mockResolvedValueOnce({events:[row('last')],next_offset:26});
 const {container}=render(wrap());await open();await screen.findByText('changed-0');
 expect(mocks.list).toHaveBeenNthCalledWith(1,'team-a',{target:'forge_integration',target_id:'resource-a',offset:0,limit:25});
 expect(container.textContent).not.toContain('NEVER_RENDER');
 fireEvent.click(screen.getByRole('button',{name:'Charger la suite'}));await screen.findByText('changed-last');
 expect(mocks.list).toHaveBeenNthCalledWith(2,'team-a',{target:'forge_integration',target_id:'resource-a',offset:25,limit:25});
 expect(screen.queryByRole('button',{name:'Charger la suite'})).toBeNull();
});
it('late A page cannot appear under team or resource B',async()=>{
 let resolveA!: (value: {events: ReturnType<typeof row>[]; next_offset: number}) => void; mocks.list.mockImplementation((team:string)=>team==='team-a'?new Promise(r=>resolveA=r):Promise.resolve({events:[{...row('b'),tenant_id:'team-b',target:'webhook',target_id:'resource-b'}],next_offset:1}));
 const view=render(wrap());await open();await waitFor(()=>expect(mocks.list).toHaveBeenCalledTimes(1));
 view.rerender(wrap({...props,teamID:'team-b',target:'webhook',targetID:'resource-b'}));await screen.findByText('changed-b');
 await act(async()=>resolveA({events:[row('a')],next_offset:1}));
 expect(screen.queryByText('changed-a')).toBeNull();expect(screen.getByText('changed-b')).toBeTruthy();
 expect(mocks.list).toHaveBeenLastCalledWith('team-b',{target:'webhook',target_id:'resource-b',limit:25,offset:0});
});
it('request failure does not masquerade as an empty history',async()=>{
 mocks.list.mockRejectedValue(new Error('Fixture unavailable'));
 render(wrap());await open();await screen.findByText('Impossible de charger l’audit de cette ressource.');
 expect(screen.queryByText('Aucune opération enregistrée dans le journal disponible.')).toBeNull();
 expect(screen.getByText('Indisponible')).toBeTruthy();
});

for(const mismatch of [{target:'webhook'},{target_id:'other'},{tenant_id:'other-team'}])it('refuses an unscoped page '+JSON.stringify(mismatch),async()=>{
 mocks.list.mockResolvedValue({events:[{...row('mismatch'),...mismatch}],next_offset:1});
 render(wrap());await open();await screen.findByText('Impossible de charger l’audit de cette ressource.');
 expect(screen.queryByText('changed-mismatch')).toBeNull();
 expect(screen.queryByText('Aucune opération enregistrée dans le journal disponible.')).toBeNull();
});
for(const change of [{teamID:'team-b'},{target:'webhook'},{targetID:'resource-b'}])it('isolates one changed axis '+JSON.stringify(change),async()=>{
 let resolveA!: (value: {events: ReturnType<typeof row>[]; next_offset: number}) => void; const next={...props,...change};
 mocks.list.mockImplementationOnce(()=>new Promise(r=>resolveA=r)).mockResolvedValueOnce({events:[{...row('next'),tenant_id:next.teamID,target:next.target,target_id:next.targetID}],next_offset:1});
 const view=render(wrap());await open();await waitFor(()=>expect(mocks.list).toHaveBeenCalledTimes(1));
 view.rerender(wrap(next));await screen.findByText('changed-next');
 await act(async()=>resolveA({events:[row('previous')],next_offset:1}));
 expect(screen.queryByText('changed-previous')).toBeNull();
});
it('hides late results when management permission is withdrawn',async()=>{
 let resolve!: (value: {events: ReturnType<typeof row>[]; next_offset: number}) => void;mocks.list.mockImplementation(()=>new Promise(r=>resolve=r));
 const view=render(wrap());await open();await waitFor(()=>expect(mocks.list).toHaveBeenCalled());
 view.rerender(wrap({...props,canManage:false}));
 await act(async()=>resolve({events:[row('forbidden')],next_offset:1}));
 expect(screen.queryByText('changed-forbidden')).toBeNull();
 expect(screen.getByText('Réservé aux administrateurs de l’équipe.')).toBeTruthy();
});
