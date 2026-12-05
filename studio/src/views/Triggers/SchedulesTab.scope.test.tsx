// @vitest-environment jsdom
import { afterEach, expect, it, vi } from 'vitest';
import { cleanup, render,screen,fireEvent,waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import SchedulesTab from '@/views/Triggers/SchedulesTab';
import { updateTeamSchedule } from '@/api/schedules';
let search='schedule=A';
const rows=[{id:'A',bot_id:'review-pr',cron:'0 1 * * *',repo_integration_id:'iA'},{id:'B',bot_id:'review-pr',cron:'0 2 * * *',repo_integration_id:'iB'}];
vi.mock('wouter',async()=>({...await vi.importActual('wouter'),useSearch:()=>search}));
vi.mock('@/hooks/useActiveRepo',()=>({useActiveRepo:()=>({teamID:'team',repos:[],enabled:true})}));
vi.mock('@/hooks/useCanManageTeam',()=>({useCanManageTeam:()=>true}));
vi.mock('@/api/bots',()=>({listBots:vi.fn(async()=>[])}));
vi.mock('@/api/schedules',async()=>({...await vi.importActual('@/api/schedules'),listTeamSchedules:vi.fn(async()=>rows),updateTeamSchedule:vi.fn(async()=>({}))}));
afterEach(cleanup);
it('closes schedule A before offering actions for exact-link B',async()=>{
 const client=new QueryClient({defaultOptions:{queries:{retry:false}}});
 const tree=()=> <QueryClientProvider client={client}><SchedulesTab repoFilterParam={null} creating={false} onCreatingChange={()=>{}} onUnavailable={()=>{}}/></QueryClientProvider>;
 const view=render(tree());
 fireEvent.click(await screen.findByRole('button',{name:'Edit'}));
 await screen.findByRole('dialog');
 search='schedule=B';view.rerender(tree());
 expect(screen.queryByRole('dialog')).toBeNull();
 fireEvent.click(await screen.findByRole('button',{name:'Edit'}));
 await screen.findByRole('dialog');
 fireEvent.click(screen.getByRole('button',{name:/Save/}));
 await waitFor(()=>expect(updateTeamSchedule).toHaveBeenCalled());
 expect(vi.mocked(updateTeamSchedule).mock.calls[0]?.slice(0,2)).toEqual(['team','B']);
});
