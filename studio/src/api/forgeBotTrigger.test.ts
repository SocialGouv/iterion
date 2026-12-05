import { expect,it,vi } from 'vitest';
import { request } from '@/api/client';
import { updateForgeBotTrigger } from '@/api/forgeConnections';
vi.mock('@/api/client',async()=>({...await vi.importActual('@/api/client'),request:vi.fn(async()=>({}))}));
it('issue lane command encodes exact team+installation and only selected bot',async()=>{
 await updateForgeBotTrigger('team/a','install/b','review-pr',{labels:null,enabled:false});
 expect(request).toHaveBeenCalledWith('/teams/team%2Fa/forge/repo-bots/install%2Fb',{method:'PATCH',body:'{"bot_triggers":{"review-pr":{"labels":null,"enabled":false}}}'});
});
