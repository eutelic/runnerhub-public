const {test}=require('node:test');
const assert=require('node:assert/strict');
const {age,summarizeOperation}=require('./operations.js');

test('operation summary reports persisted stage and progress ages without inventing activity',()=>{
  const now=Date.parse('2026-11-04T12:00:00Z');
  const result=summarizeOperation({
    id:'op-1',kind:'host-bootstrap',hostId:'host-1',actor:'admin',target:'compute',state:'waiting',step:'waiting-for-agent',
    detail:'Waiting for first heartbeat.',startedAt:'2026-11-04T11:55:00Z',
    lastProgressAt:'2026-11-04T11:59:00Z',updatedAt:'2026-11-04T11:59:00Z',
    events:[{state:'working',step:'preparing-enrollment',at:'2026-11-04T11:55:00Z'}]
  },now);
  assert.equal(result.state,'waiting');
  assert.equal(result.kind,'Host Bootstrap');
  assert.equal(result.hostId,'host-1');
  assert.equal(result.actor,'admin');
  assert.equal(result.endedAge,'unknown');
  assert.equal(result.step,'Waiting for agent heartbeat');
  assert.equal(result.detail,'Waiting for first heartbeat.');
  assert.equal(result.startedAge,'5m');
  assert.equal(result.lastProgressAge,'1m');
  assert.equal(result.events.length,1);
});

test('missing progress is reported as unknown rather than current activity',()=>{
  const result=summarizeOperation({state:'unknown',step:'server-restarted',lastProgressAt:''},Date.now());
  assert.equal(result.lastProgressAge,'unknown');
  assert.equal(result.step,'Control plane restarted');
  assert.equal(age('0001-01-01T00:00:00Z',Date.now()),'unknown');
});

test('known stages use their documented label and unknown stages are humanized',()=>{
  assert.equal(summarizeOperation({step:'late-enrollment'}).step,'Late enrollment (scheduling disabled)');
  assert.equal(summarizeOperation({step:'native-kvm-unverified'}).step,'Native KVM capability unverified');
  assert.equal(summarizeOperation({step:'checking-example'}).step,'Checking Example');
});

test('operation summary preserves recorded terminal time and ignores future progress',()=>{
  const now=Date.parse('2026-11-04T12:00:00Z');
  const result=summarizeOperation({
    id:'op-1',state:'failed',endedAt:'2026-11-04T11:58:00Z',lastProgressAt:'2026-11-04T12:01:00Z'
  },now);
  assert.equal(result.endedAge,'2m');
  assert.equal(result.lastProgressAge,'unknown');
  assert.equal(result.kind,'Unknown operation');
  assert.equal(result.hostId,'');
});

test('deployer and maintenance drain steps have readable labels',()=>{
  const drain=summarizeOperation({kind:'maintenance-drain',state:'waiting',step:'draining-workers',
    events:[{state:'waiting',step:'draining-workers',at:'2026-11-04T11:55:00Z'},{state:'succeeded',step:'admission-resumed',at:'2026-11-04T11:58:00Z'}]});
  assert.equal(drain.kind,'Maintenance Drain');
  assert.equal(drain.step,'Draining workers (admission paused)');
  assert.equal(drain.events[1].step,'Admission resumed');
  assert.equal(summarizeOperation({kind:'deployer-repair',step:'deployer-repair-failed'}).step,'Deployer repair failed');
});

test('agent update operations use explicit step labels and keep rollback state',()=>{
  const result=summarizeOperation({
    id:'update-1',kind:'agent-update',hostId:'host-compute',target:'host-compute',state:'rolled-back',
    step:'old-agent-restored-awaiting-review',endedAt:'2026-11-04T11:58:00Z',
    events:[{state:'waiting',step:'waiting-for-workers',at:'2026-11-04T11:50:00Z'},
      {state:'rolled-back',step:'old-agent-restored-awaiting-review',at:'2026-11-04T11:58:00Z'}]
  },Date.parse('2026-11-04T12:00:00Z'));
  assert.equal(result.kind,'Agent Update');
  assert.equal(result.state,'rolled-back');
  assert.equal(result.step,'Previous agent restored; review required');
  assert.equal(result.events[0].step,'Waiting for workers to finish');
  assert.equal(result.endedAge,'2m');
});

function operationsPage(DateClass=Date){
  const {readFileSync}=require('node:fs');
  const vm=require('node:vm');
  function element(tag){
    return {
      tag,dataset:{},children:[],open:false,
      append(...nodes){this.children.push(...nodes)},
      replaceChildren(...nodes){this.children=nodes},
      addEventListener(event,handler){this[event]=handler}
    };
  }
  const list=element('div'),status=element('div'),button=element('button');
  const nodes={'operations-list':list,'operations-status':status,'operations-refresh':button};
  const document={getElementById:id=>nodes[id],createElement:element};
  const requests=[];
  const window={document,fetch:url=>new Promise((resolve,reject)=>{
    assert.equal(url,'/api/v1/operations?limit=100');
    requests.push({
      respond(data,code=200){resolve({ok:code===200,status:code,text:async()=>JSON.stringify(data)})},
      reject
    });
  })};
  vm.runInNewContext(readFileSync(require.resolve('./operations.js'),'utf8'),{window,document,Date:DateClass});
  return {list,status,button,requests,load:window.RunnerHubOperations.loadOperations};
}

const waitingUpdate={
  id:'update-1',kind:'agent-update',target:'compute',state:'waiting',step:'waiting-for-workers',
  events:[{state:'waiting',step:'waiting-for-workers',at:'2026-11-04T11:50:00Z'}]
};
const rollback={
  ...waitingUpdate,state:'rolled-back',step:'old-agent-restored-awaiting-review',
  detail:'Previous agent restored.',endedAt:'2026-11-04T11:58:00Z',
  events:[...waitingUpdate.events,{state:'rolled-back',step:'old-agent-restored-awaiting-review',at:'2026-11-04T11:58:00Z'}]
};

test('manual refresh keeps the expanded operation across reordering and replaces its outcome and timeline',async()=>{
  const {list,status,button,requests}=operationsPage();
  requests[0].respond([waitingUpdate]);
  await new Promise(resolve=>setImmediate(resolve));
  assert.match(status.textContent,/Showing 1 persisted operation\./);
  list.children[0].open=true;
  const refresh=button.click();
  requests[1].respond([{...waitingUpdate,id:'update-2'},rollback]);
  await refresh;
  assert.match(status.textContent,/Showing 2 persisted operations\./);
  const [other,updated]=list.children;
  assert.equal(other.open,false);
  assert.equal(updated.open,true);
  assert.match(updated.children[0].textContent,/rolled-back · Previous agent restored/);
  assert.equal(updated.children[2].textContent,rollback.detail);
  assert.equal(updated.children[3].children.length,2);
  assert.match(updated.children[3].children[1].textContent,/rolled-back/);
  const empty=button.click();
  requests[2].respond([]);
  await empty;
  assert.match(status.textContent,/Showing 0 persisted operations\./);
  assert.equal(list.children.length,1);
  assert.match(list.children[0].textContent,/No tracked operations/);
});

test('late initial response cannot regress a newer rollback snapshot',async()=>{
  const {list,status,load,requests}=operationsPage();
  const latest=load();
  requests[1].respond([rollback]);
  await latest;
  requests[0].respond([waitingUpdate]);
  await new Promise(resolve=>setImmediate(resolve));
  assert.match(list.children[0].children[0].textContent,/rolled-back/);
  assert.match(status.textContent,/Showing 1 persisted/);
});

test('superseded failures leave refresh pending and current access errors clear history',async()=>{
  const {list,status,button,requests,load}=operationsPage();
  requests[0].respond([waitingUpdate]);
  await new Promise(resolve=>setImmediate(resolve));
  const older=button.click();
  const latest=load();
  requests[1].reject(new Error('connection lost'));
  await older;
  assert.equal(button.disabled,true);
  assert.match(status.textContent,/Refreshing/);
  assert.equal(list.children.length,1);
  requests[2].respond({detail:'operations require admin access'},403);
  await latest;
  assert.equal(button.disabled,false);
  assert.match(status.textContent,/operations require admin access/);
  assert.equal(list.children.length,0);
});

test('active rows date confirmed progress against the manual snapshot, independent of updates',async()=>{
  let now=Date.parse('2026-11-04T12:00:00Z');
  const {list,status,button,requests}=operationsPage(class extends Date{static now(){return now}});
  const operation={...waitingUpdate,lastProgressAt:'2026-11-04T11:50:00Z',updatedAt:'2026-11-04T11:59:59Z'};
  requests[0].respond([operation,{...waitingUpdate,id:'queued',state:'queued'},rollback]);
  await new Promise(resolve=>setImmediate(resolve));
  assert.ok(status.textContent.includes(new Date(now).toLocaleString()));
  assert.match(list.children[0].children[0].textContent,/Last confirmed progress 10m before snapshot/);
  assert.match(list.children[0].children[1].textContent,/Updated 1s before snapshot/);
  assert.match(list.children[1].children[0].textContent,/Last confirmed progress unknown/);
  assert.doesNotMatch(list.children[2].children[0].textContent,/Last confirmed progress/);

  now+=300000;
  const refresh=button.click();
  requests[1].respond([{...operation,state:'working',step:'helper-launched'}]);
  await refresh;
  assert.ok(status.textContent.includes(new Date(now).toLocaleString()));
  assert.match(list.children[0].children[0].textContent,/Last confirmed progress 15m before snapshot/);
});

async function withOperationsGlobals(fetchImpl,fn,storage){
  const saved={};
  const els={'operations-status':{textContent:''},'operations-list':{replaceChildren(){},append(){}},'operations-refresh':{disabled:false}};
  const set=(k,v)=>{saved[k]=Object.getOwnPropertyDescriptor(globalThis,k);Object.defineProperty(globalThis,k,{value:v,configurable:true,writable:true})};
  set('document',{getElementById:id=>els[id],createElement:()=>({append(){},replaceChildren(){}})});
  set('fetch',fetchImpl);
  if(storage)set('sessionStorage',storage);
  try{await fn(els)}finally{for(const [k,d] of Object.entries(saved)){if(d)Object.defineProperty(globalThis,k,d);else delete globalThis[k]}}
}

test('operations refresh reports a null error body without crashing and survives throwing storage',async()=>{
  const {loadOperations}=require('./operations.js');
  const storage={getItem(){throw new Error('SecurityError')}};
  await withOperationsGlobals(async()=>({ok:false,status:500,text:async()=>'null'}),async els=>{
    await loadOperations();
    assert.match(els['operations-status'].textContent,/HTTP 500/);
    assert.equal(els['operations-refresh'].disabled,false);
  },storage);
});

test('operations refresh aborts a hung request with a timeout message',async()=>{
  const {loadOperations}=require('./operations.js');
  const realSetTimeout=globalThis.setTimeout;
  globalThis.setTimeout=(fn,ms)=>realSetTimeout(fn,ms>=15000?1:ms);
  try{
    await withOperationsGlobals((url,opts)=>new Promise((_,reject)=>{
      opts.signal.addEventListener('abort',()=>{const e=new Error('aborted');e.name='AbortError';reject(e)});
    }),async els=>{
      await loadOperations();
      assert.match(els['operations-status'].textContent,/timed out/);
      assert.equal(els['operations-refresh'].disabled,false);
    });
  }finally{globalThis.setTimeout=realSetTimeout}
});
