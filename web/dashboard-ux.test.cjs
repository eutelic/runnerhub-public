const {test} = require('node:test');
const assert = require('node:assert/strict');
const fs = require('node:fs');
const vm = require('node:vm');

const source = require('./dashboard-source.cjs').dashboardSource();
assert.match(source,/initPageNav\(\);\s*window\.addEventListener\('popstate',[\s\S]*?\);\s*renderMachineBootstrap\(\);\s*refresh\(\);\s*refreshMachineOperation\(\);/);
const testSource = source.replace(/(\ninitPageNav\(\);\s*window\.addEventListener\('popstate',[\s\S]*?\n\}\);)[\s\S]*$/, '$1renderMachineBootstrap();');

function createDashboard(endpoints = {}, storage = new Map(), session = new Map()) {
  const elements = new Map();
  const element = id => {
    if (!elements.has(id)) {
      const classes = new Set();
      elements.set(id,{
        id, value:'', checked:true, innerHTML:'', textContent:'', className:'', dataset:{},
        disabled:false, handlers:{}, classList:{
          toggle(name,on){if(on)classes.add(name);else classes.delete(name)},
          contains(name){return classes.has(name)}
        },
        addEventListener(name,handler){this.handlers[name]=handler},
        focus(){},
        querySelector(){return null}, querySelectorAll(){return []}, contains(){return false}
      });
    }
    return elements.get(id);
  };
  const calls = [];
  const requestOptions = new Map();
  const document = {
    activeElement:{tagName:'BODY'},
    hidden:false,
    getElementById:element, querySelector(){return null}, querySelectorAll(){return []},
    body:{classList:{names:new Set(),add(name){this.names.add(name)},remove(name){this.names.delete(name)}}}
  };
  const location={hostname:'localhost',origin:'http://localhost:8788',pathname:'/',hash:'',search:''};
  const urlChanges=[];
  const history={
    state:null,
    pushState(state){this.state=state},
    replaceState(state,_title,url){
      this.state=state;
      if(url===undefined)return;
      urlChanges.push(url);
      const [pathAndQuery,fragment='']=url.split('#');
      const q=pathAndQuery.indexOf('?');
      location.pathname=q>=0?pathAndQuery.slice(0,q):pathAndQuery;
      location.search=q>=0?pathAndQuery.slice(q):'';
      location.hash=fragment?'#'+fragment:'';
    }
  };
  const ctx = vm.createContext({
    document,window:{handlers:{},addEventListener(name,handler){(this.handlers[name]||=[]).push(handler)},confirm(){return true},prompt(){return 'https://github.com/eutelic/runnerhub/actions/runs/10000000001/job/100000000001'}},location,history,sessionStorage:{
      getItem(key){return key==='runnerhub-token'?'test-token':(session.get(key)||null)},
      setItem(key,value){session.set(key,value)},removeItem(key){session.delete(key)}
    },localStorage:{getItem(key){return storage.get(key)||null},setItem(key,value){storage.set(key,value)},removeItem(key){storage.delete(key)}},
    CSS:{escape(text){return text}},
    fetch:async (path,options={})=>{
      calls.push(path);
      requestOptions.set(path,options);
      let value=endpoints[path];
      if(typeof value==='function')value=await value(path,options);
      if(value?.raw)return value.raw;
      if(path==='/auth/github/status'){
        if(value instanceof Error)throw value;
        if(value===undefined)return {json:async()=>({enabled:true,authenticated:true,csrf:'csrf',user:'tester'})};
        return {json:async()=>value};
      }
      if(value===undefined)value=[];
      if(value instanceof Error){
        if(value.response)return {ok:false,status:value.status||400,text:async()=>JSON.stringify(value.response)};
        throw value;
      }
      return {ok:true,status:200,text:async()=>JSON.stringify(value)};
    },
    AbortController,setTimeout,clearTimeout,
    console,Date,Number,Map,Set,URL,URLSearchParams
  });
  vm.runInContext(testSource,ctx,{filename:'app.js'});
  return {ctx,elements,element,document,calls,requestOptions,endpoints,storage,session,location,history,urlChanges};
}

test('pool queue p95 shows sample coverage and never disguises missing data as zero wait',()=>{
  const {ctx}=createDashboard();
  assert.equal(vm.runInContext('poolRecentQueueText(null)',ctx),'—');
  assert.equal(vm.runInContext('poolRecentQueueText({samples:0,startedJobs:3,p95Seconds:null})',ctx),'— · 0/3');
  assert.equal(vm.runInContext('poolRecentQueueText({samples:2,startedJobs:3,p95Seconds:90})',ctx),'1.5m · 2/3');
  assert.equal(vm.runInContext('poolRecentQueueText({samples:1,startedJobs:1,p95Seconds:0})',ctx),'0.00s · 1/1');
});

test('pool counts and idle budget come from the scheduler even with no dashboard worker snapshot',()=>{
  const {ctx,element}=createDashboard();
  ctx.idlePool={id:'p1',minIdle:1,maxConcurrency:6};
  ctx.capacity={activeWorkers:5,readyIdleWorkers:1,provisioningWorkers:2,busyWorkers:1,unconfirmedWorkers:1,
    readyIdleReserved:{cpuMillis:4000,memoryBytes:4*2**30,diskBytes:20*2**30}};
  vm.runInContext('renderPools([idlePool],[],[],new Map([["p1",{capacity}]]))',ctx);
  assert.match(element('pools').innerHTML,/1 ready idle · 2 provisioning · 1 busy · 1 unconfirmed/);
  assert.match(element('pools').innerHTML,/Min idle 1 · Max idle age 1800 s/);
  const read='poolIdleReservationText(idlePool,capacity)';
  assert.equal(vm.runInContext(read,ctx),'1 ready idle · target 1 · 4 CPU · 4 GiB RAM · 20 GiB disk reserved');
  delete ctx.capacity.readyIdleReserved.diskBytes;
  assert.match(vm.runInContext(read,ctx),/0 GiB disk reserved/);
  delete ctx.capacity.readyIdleReserved;
  assert.match(vm.runInContext(read,ctx),/reserve unavailable/);
  assert.equal(vm.runInContext('poolIdleReservationText(idlePool,{})',ctx),'—');
});

test('manual pool creation enforces the warm cap before posting',async()=>{
  const {ctx,element,requestOptions}=createDashboard();
  vm.runInContext('refresh=async()=>{}',ctx);
  for(const [id,value] of Object.entries({'pool-cpu':'1','pool-memory':'2','pool-concurrency':'4','pool-min-idle':'3'})){
    element(id).value=value;
  }
  await vm.runInContext('createPool()',ctx);
  assert.equal(requestOptions.has('/api/v1/pools'),false);
  element('pool-min-idle').value='1';
  await vm.runInContext('createPool()',ctx);
  assert.equal(JSON.parse(requestOptions.get('/api/v1/pools').body).minIdle,1);
});

test('deployer dashboard shows maintenance and remaining CI workers',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("renderDeployerStatus({available:true,configured:true,healthy:true,deployerApp:'runnerhub-deployer'},{paused:true,activeWorkers:2,phase:'draining'})",ctx);
  assert.match(element('deployer-summary').textContent,/Draining CI/);
  assert.match(element('deployer-status').innerHTML,/new CI jobs are paused/);
  assert.match(element('deployer-status').innerHTML,/2 active worker/);
  vm.runInContext("renderDeployerStatus({available:true,configured:true,healthy:true},{paused:false,activeWorkers:0,phase:'running'})",ctx);
  assert.doesNotMatch(element('deployer-status').innerHTML,/new CI jobs are paused/);
});

test('deployer maintenance banner resumes CI once through the click listener',async()=>{
  let release;
  const resumed=new Promise(resolve=>{release=resolve});
  const {ctx,element,calls,requestOptions}=createDashboard({'/api/v1/maintenance/resume':async()=>{await resumed;return {paused:false}}});
  await vm.runInContext('loadAuth()',ctx);
  const healthy="{available:true,configured:true,healthy:true}";
  const paused="{paused:true,activeWorkers:0,phase:'ready_to_redeploy',generation:'mnt-abc',selfRedeploy:{result:'success',manualResume:'open'}}";
  vm.runInContext('renderDeployerStatus('+healthy+','+paused+')',ctx);
  assert.match(element('deployer-status').innerHTML,/data-maintenance-resume="mnt-abc" data-maintenance-gate="open">Resume CI</);
  const button={dataset:{maintenanceResume:'mnt-abc',maintenanceGate:'open'},disabled:false,textContent:'Resume CI'};
  const click=()=>element('deployer-status').handlers.click({target:{closest:sel=>sel==='button[data-maintenance-resume]'?button:null}});
  click();
  // A periodic refresh redraws the banner while the POST is pending: the new
  // button stays disabled and a second click sends nothing.
  vm.runInContext('renderDeployerStatus('+healthy+','+paused+')',ctx);
  assert.match(element('deployer-status').innerHTML,/data-maintenance-gate="open" disabled>Resuming…</);
  click();
  const redrawn={dataset:{maintenanceResume:'mnt-abc',maintenanceGate:'open'},disabled:false,textContent:'Resume CI'};
  element('deployer-status').handlers.click({target:{closest:()=>redrawn}});
  release();
  await new Promise(resolve=>setTimeout(resolve,0));
  await new Promise(resolve=>setTimeout(resolve,0));
  assert.equal(calls.filter(path=>path==='/api/v1/maintenance/resume').length,1);
  const options=requestOptions.get('/api/v1/maintenance/resume');
  assert.equal(options.method,'POST');
  assert.equal(options.headers['X-RunnerHub-CSRF'],'csrf');
  assert.deepEqual(JSON.parse(options.body),{generation:'mnt-abc',manual:true});
});

test('deployer maintenance banner requires a confirmed force resume unless the self-redeploy settled',async()=>{
  const healthy="{available:true,configured:true,healthy:true}";
  for(const [state,label,note] of [
    ["{result:'recovery_required',manualResume:'verify'}",'Resume CI after verifying',/needs recovery/],
    ["{result:'redeploying',manualResume:'blocked'}",'Force resume CI',/Self-redeploy in progress \(redeploying\)/],
    ["{result:'unverified',manualResume:'blocked'}",'Force resume CI',/status cannot be read/]
  ]){
    const {ctx,element,requestOptions}=createDashboard({'/api/v1/maintenance/resume':{paused:false}});
    await vm.runInContext('loadAuth()',ctx);
    vm.runInContext('renderDeployerStatus('+healthy+",{paused:true,activeWorkers:0,phase:'ready_to_redeploy',generation:'mnt-abc',selfRedeploy:"+state+'})',ctx);
    const html=element('deployer-status').innerHTML;
    assert.match(html,note);
    const gate=/data-maintenance-gate="(\w+)"/.exec(html)[1];
    assert.ok(html.includes('>'+label+'<'),html);
    const button={dataset:{maintenanceResume:'mnt-abc',maintenanceGate:gate},disabled:false,textContent:label};
    element('deployer-status').handlers.click({target:{closest:()=>button}});
    await new Promise(resolve=>setTimeout(resolve,0));
    await new Promise(resolve=>setTimeout(resolve,0));
    assert.deepEqual(JSON.parse(requestOptions.get('/api/v1/maintenance/resume').body),{generation:'mnt-abc',manual:true,force:true});
  }
  const {ctx,element}=createDashboard();
  vm.runInContext("renderDeployerStatus({available:true,configured:true,healthy:true},{paused:true,activeWorkers:1,phase:'draining'})",ctx);
  assert.doesNotMatch(element('deployer-status').innerHTML,/data-maintenance-resume/);
  // An older server without a gate keeps the ordinary resume.
  vm.runInContext("renderDeployerStatus({available:true,configured:true,healthy:true},{paused:true,activeWorkers:0,phase:'ready_to_redeploy',generation:'mnt-old'})",ctx);
  assert.match(element('deployer-status').innerHTML,/data-maintenance-gate="open">Resume CI</);
});

test('maintenance resume stays available without a deployer bootstrap and honours cancel',async()=>{
  const {ctx,element,calls}=createDashboard({'/api/v1/maintenance/resume':{paused:false}});
  await vm.runInContext('loadAuth()',ctx);
  const paused="{paused:true,activeWorkers:0,phase:'ready_to_redeploy',generation:'mnt-abc',selfRedeploy:{result:'unverified',manualResume:'blocked'}}";
  for(const status of ["{available:true,configured:false}","{available:false,detail:'bootstrap unreadable'}",'null']){
    vm.runInContext('renderDeployerStatus('+status+','+paused+')',ctx);
    assert.match(element('deployer-status').innerHTML,/data-maintenance-gate="blocked">Force resume CI</,status);
    assert.match(element('deployer-summary').textContent,/Draining CI/);
  }
  vm.runInContext("renderDeployerStatus({available:false,detail:'<b>x</b>'},{paused:false})",ctx);
  assert.equal(element('deployer-status').innerHTML,'&lt;b&gt;x&lt;/b&gt;');
  // Unrecognised or inherited gate names never fall back to ordinary resume.
  assert.equal(vm.runInContext("maintenanceResumeGate('toString')",ctx),'verify');
  assert.equal(vm.runInContext("maintenanceResumeGate(undefined)",ctx),'open');
  // Both force prompts ask whether the TrueNAS job ended; cancel sends nothing.
  const prompts=[];
  ctx.window.confirm=text=>{prompts.push(text);return false};
  for(const gate of ['verify','blocked']){
    await vm.runInContext('resumeMaintenance',ctx)({dataset:{maintenanceResume:'mnt-abc',maintenanceGate:gate},disabled:false,textContent:''});
  }
  assert.equal(prompts.length,2);
  for(const text of prompts){
    assert.match(text,/app is RUNNING/);
    assert.match(text,/redeploy job has ended \(or that (no redeploy job was started for it|none was started)\)/);
  }
  // While an attempt may still be live, "no job yet" is not safe: the
  // blocked prompt requires the attempt itself to be over first.
  assert.match(prompts[1],/this attempt is over \(the deployer finished it, or the deployer was stopped or restarted\)/);
  assert.match(prompts[1],/a stopped deployer alone is not enough/);
  assert.equal(calls.filter(path=>path==='/api/v1/maintenance/resume').length,0);
});

test('deployer status identifies legacy 405 and in-place port upgrade is restricted to original endpoint',()=>{
  const {ctx,element}=createDashboard();
  const current={available:true,configured:true,healthy:false,deployerApp:'runnerhub-deployer',targetId:'runnerhub',deployerUrl:'http://truenas.example:8791',detail:'standalone deployer is outdated: GET self-redeploy capabilities returned 405'};
  vm.runInContext('renderDeployerStatus('+JSON.stringify(current)+',{})',ctx);
  assert.match(element('deployer-status').innerHTML,/Deployer outdated/);
  assert.match(element('deployer-apps-list').textContent,/running but outdated/);
  element('deployer-endpoint').value='wss://truenas.example/api/current';
  assert.equal(vm.runInContext('isConfiguredDeployerPortUpgrade(8791)',ctx),true);
  assert.equal(vm.runInContext('isConfiguredDeployerPortUpgrade(8792)',ctx),false);
  element('deployer-endpoint').value='wss://other.example/api/current';
  assert.equal(vm.runInContext('isConfiguredDeployerPortUpgrade(8791)',ctx),false);
  element('deployer-endpoint').value='wss://truenas.example/api/current';
  vm.runInContext("deployerPortProbeResult={key:'host1:8791',status:'occupied'}",ctx);
  element('deployer-port-host').value='host1';
  element('deployer-port').value='8791';
  assert.equal(vm.runInContext("deployerPortProbeResult.status==='available'||(deployerPortProbeResult.status==='occupied'&&isConfiguredDeployerPortUpgrade(8791))",ctx),true);
  vm.runInContext('deployerBootstrapStatus=null',ctx);
  assert.equal(vm.runInContext('isConfiguredDeployerPortUpgrade(8791)',ctx),false);
});

test('deployer port conflicts show a suggested port next to the field and keep form data',async()=>{
  const conflict=Object.assign(new Error('conflict'),{response:{error:'Conflict',code:'port_conflict',port:8790,suggestedPort:8792,
    detail:'redeployer port 8790 is already used by another listener on the TrueNAS host; choose a different port, e.g. 8792'}});
  const {ctx,element,calls}=createDashboard({
    '/api/v1/hosts/host1/port-preflight':{hostId:'host1',port:8790,status:'available'},
    '/api/v1/deployer/install':conflict,
  });
  element('deployer-port-host').value='host1';
  element('deployer-port-host').selectedOptions=[{textContent:'truenas · host1'}];
  element('deployer-port').value='8790';
  element('deployer-endpoint').value='wss://truenas.example/api/current';
  element('deployer-username').value='deployer';
  element('deployer-api-key').value='typed-secret';
  element('deployer-health-url').value='http://truenas.example:8788/healthz';
  await element('install-deployer').handlers.click();
  assert.ok(calls.includes('/api/v1/deployer/install'));
  const inline=element('deployer-port-preflight').textContent;
  assert.match(inline,/^Redeployer port 8790 is already used/);
  assert.match(inline,/e\.g\. 8792/);
  assert.match(inline,/Nothing was installed and no credentials were changed/);
  assert.equal(element('deployer-api-key').value,'typed-secret');
  assert.equal(element('install-deployer').disabled,false);
  assert.equal(vm.runInContext("deployerPortProbeResult.status",ctx),'occupied');
  assert.equal(vm.runInContext('suggestedPortText(8792)',ctx),'Choose another port, e.g. 8792.');
  assert.equal(vm.runInContext('suggestedPortText(undefined)',ctx),'Choose another port.');
});

test('outdated deployer exposes a repair action with no credentials in the request',async()=>{
  const {ctx,element,requestOptions}=createDashboard({
    '/api/v1/deployer/repair':{state:'configured'},
    '/api/v1/deployer/status':{available:true,configured:true,healthy:true,outdated:false},
  });
  const button=element('repair-deployer');
  vm.runInContext("renderDeployerStatus({available:true,configured:false,outdated:false})",ctx);
  assert.equal(button.classList.contains('hidden'),true);
  vm.runInContext("renderDeployerStatus({available:true,configured:true,healthy:true,outdated:true,outdatedReasons:['Missing maintenance key']})",ctx);
  assert.equal(button.classList.contains('hidden'),false);
  assert.match(element('deployer-status').innerHTML,/Missing maintenance key/);
  const repaired=button.handlers.click();
  assert.equal(button.disabled,true);
  await repaired;
  const request=requestOptions.get('/api/v1/deployer/repair');
  assert.equal(request.method,'POST');
  assert.equal(request.body,undefined);
  assert.equal(button.disabled,false);
  assert.equal(button.classList.contains('hidden'),true);
  assert.match(element('msg').textContent,/existing workflow token still works/);
});

test('fleet overview identifies bad listener and zero online hosts with actionable links',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`renderFleetOverview(
    [{name:'compute',state:'offline'}],
    [{id:'p1',scope:{owner:'acme',repository:'build'},githubInstallationId:42,scaleSetName:'runnerhub',maxConcurrency:4}],
    [{state:'busy',resources:{cpuMillis:2000}}],
    [{poolId:'p1',state:'backing_off'}],
    [{poolId:'p1',state:'degraded'}]
  )`,ctx);
  const html=element('fleet-overview').innerHTML;
  assert.match(html,/Hosts online/);
  assert.match(html,/No machines online/);
  assert.match(html,/listener backing_off/);
  assert.match(html,/Open diagnostics|Inspect readiness/);
});

test('empty Active runners is not mistaken for an empty GitHub queue',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext('renderActiveRunners([],new Map(),new Map(),new Map())',ctx);
  assert.ok(element('active-runners').innerHTML.includes('GitHub may still have queued jobs'));
  assert.ok(!element('active-runners').innerHTML.includes('No queued jobs'));
});

test('server fleet alerts render persisted state and separate observing, acknowledged, muted, and resolved incidents',()=>{
  const {ctx,element}=createDashboard();
  ctx.serverAlerts=[
    {id:'listener:pool-1',title:'Listener pool-1 backing_off',detail:'Inspect listener diagnostics',href:'/diagnostics.html',severity:'warning',state:'active',firstSeenAt:'2026-11-10T10:00:00Z',lastSeenAt:'2026-11-10T10:06:00Z',acknowledgedAt:'2026-11-10T10:04:00Z',mutedUntil:'2030-01-01T00:00:00Z'},
    {id:'host:host-1',title:'Host compute offline',detail:'Check connectivity',href:'/diagnostics.html',severity:'warning',state:'observing',firstSeenAt:'2026-11-10T10:05:00Z',lastSeenAt:'2026-11-10T10:06:00Z'},
    {id:'runtime:old',title:'Runtime recovered',detail:'Resolved',state:'resolved'}
  ];
  vm.runInContext('renderPersistentFleetAlerts(serverAlerts)',ctx);
  const html=element('fleet-alerts').innerHTML;
  assert.ok(html.includes('Server monitored · durable across tabs and restarts'));
  assert.ok(html.includes('Acknowledged'));
  assert.ok(html.includes('Muted until'));
  assert.ok(html.includes('Unmute'));
  assert.ok(html.includes('Observing for 5 minutes'));
  assert.ok(html.includes('Recent resolved alerts'));
  assert.ok(!html.includes('data-fleet-alert-server-action="acknowledge" data-fleet-alert-server-id="listener:pool-1"'));
});

test('GitHub queue summary counts only observed RunnerHub labels and deduplicates workflow runs',()=>{
  const {ctx}=createDashboard();
  ctx.sampleQueue={checkedRuns:3,truncated:true,jobs:[
    {id:1,runId:10,status:'queued',labels:['runnerhub']},
    {id:2,runId:10,status:'queued',labels:['runnerhub-publisher']},
    {id:3,runId:11,status:'queued',labels:['runnerhub-fast']},
    {id:4,runId:11,status:'waiting',labels:['runnerhub']},
    {id:5,runId:12,status:'pending',labels:['runnerhub']},
    {id:6,runId:12,status:'queued',labels:['ubuntu-latest']},
    {id:7,runId:12,status:'queued',labels:[]}
  ]};
  const summary=vm.runInContext('summarizeQueuedGitHubJobs(sampleQueue)',ctx);
  assert.equal(summary.queuedJobs,3);
  assert.equal(summary.queuedRuns,2);
  assert.equal(summary.waitingJobs,2);
  assert.equal(summary.otherJobs,2);
  assert.equal(summary.partial,true);
  assert.equal(summary.checkedRuns,3);
});

test('queue inspection only scans visible connected private repositories and marks failures unavailable',async()=>{
  const endpoints={
    '/api/v1/github/repositories/eutelic/runnerhub/queued-jobs':{
      repository:'eutelic/runnerhub',checkedRuns:1,truncated:true,jobs:[
        {id:10,runId:99,status:'queued',labels:['runnerhub']},
        {id:11,runId:99,status:'queued',labels:['runnerhub-publisher']},
        {id:12,runId:99,status:'queued',labels:['ubuntu-latest']}
      ]
    },
    '/api/v1/github/repositories/eutelic/second/queued-jobs':new Error('GitHub throttled')
  };
  const {ctx,element,calls}=createDashboard(endpoints);
  ctx.queueRepos=[
    {fullName:'eutelic/runnerhub',private:true},
    {fullName:'eutelic/second',private:true},
    {fullName:'eutelic/public',private:false}
  ];
  ctx.queuePools=[
    {scope:{kind:'repository',owner:'eutelic',repository:'runnerhub'},githubInstallationId:42},
    {scope:{kind:'repository',owner:'eutelic',repository:'runnerhub'},githubInstallationId:42},
    {scope:{kind:'repository',owner:'eutelic',repository:'second'},githubInstallationId:42},
    {scope:{kind:'repository',owner:'eutelic',repository:'public'},githubInstallationId:42},
    {scope:{kind:'repository',owner:'eutelic',repository:'not-connected'},githubInstallationId:0},
  ];
  vm.runInContext('auth={authenticated:true};snapshot.repos=queueRepos;snapshot.pools=queuePools;renderGitHubQueue()',ctx);
  assert.ok(element('github-queue-summary').textContent.includes('Not checked'));
  assert.equal(calls.filter(path=>path.includes('/queued-jobs')).length,0);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  const checked=calls.filter(path=>path.endsWith('/queued-jobs'));
  assert.equal(checked.length,2);
  assert.ok(checked.some(path=>path.includes('/runnerhub/queued-jobs')));
  assert.ok(checked.some(path=>path.includes('/second/queued-jobs')));
  assert.ok(!checked.some(path=>path.includes('/public/')));
  const html=element('github-queue-summary').innerHTML;
  assert.ok(html.includes('2 observed queued RunnerHub jobs'));
  assert.ok(html.includes('1 inspection failure'));
  assert.ok(html.includes('≥ 2'));
  assert.ok(html.includes('Unavailable: GitHub throttled'));
  assert.ok(html.includes('Runs with queued RunnerHub jobs'));
  assert.ok(!element('github-queue-refresh').disabled);
});

test('no successful queue inspections never reports a false empty queue',async()=>{
  const {ctx,element}=createDashboard({
    '/api/v1/github/repositories/eutelic/runnerhub/queued-jobs':new Error('403 GitHub unavailable')
  });
  ctx.queueRepos=[{fullName:'eutelic/runnerhub',private:true}];
  ctx.queuePools=[{scope:{kind:'repository',owner:'eutelic',repository:'runnerhub'},githubInstallationId:42}];
  vm.runInContext('auth={authenticated:true};snapshot.repos=queueRepos;snapshot.pools=queuePools',ctx);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  const html=element('github-queue-summary').innerHTML;
  assert.ok(html.includes('queue depth unknown'));
  assert.ok(html.includes('Unavailable: 403 GitHub unavailable'));
  assert.ok(!html.includes('0 observed queued RunnerHub jobs'));
});

test('queue inspection summarizes confirmed missing Actions permission once and continues other installations',async()=>{
  const permission=Object.assign(new Error('Bad Gateway'),{response:{
    code:'github-installation-actions-permission',installationId:42,
    detail:'Installation 42 lacks Actions: read. Grant it in the GitHub App settings.'
  }});
  const endpoints={};
  const repoNames=['one','two','three','four','five'];
  for(const name of repoNames)endpoints['/api/v1/github/repositories/eutelic/'+name+'/queued-jobs']=permission;
  endpoints['/api/v1/github/repositories/octouser/personal/queued-jobs']={
    repository:'octouser/personal',checkedRuns:1,truncated:false,jobs:[{id:11,runId:12,status:'queued',labels:['runnerhub']}]
  };
  const {ctx,element,calls}=createDashboard(endpoints);
  ctx.queueRepos=[
    ...repoNames.map(name=>({fullName:'eutelic/'+name,private:true,installationId:42})),
    {fullName:'octouser/personal',private:true,installationId:88}
  ];
  ctx.queuePools=ctx.queueRepos.map(repo=>{
    const [owner,repository]=repo.fullName.split('/');
    return {scope:{kind:'repository',owner,repository},githubInstallationId:repo.installationId};
  });
  vm.runInContext('auth={authenticated:true};snapshot.repos=queueRepos;snapshot.pools=queuePools',ctx);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  const orgCalls=calls.filter(path=>path.includes('/github/repositories/eutelic/')&&path.endsWith('/queued-jobs'));
  assert.ok(orgCalls.length>=1&&orgCalls.length<=2,'confirmed denial should stop new inspections for installation 42');
  assert.ok(calls.includes('/api/v1/github/repositories/octouser/personal/queued-jobs'),
    'separate installation remains inspectable');
  const html=element('github-queue-summary').innerHTML;
  assert.equal((html.match(/Installation 42 lacks Actions: read/g)||[]).length,1);
  assert.match(html,/not checked after an installation, login, or rate-limit failure/);
  assert.match(html,/Unavailable · installation 42/);
  assert.match(html,/1 observed queued RunnerHub jobs/);
  assert.doesNotMatch(html,/5 inspection failure/);
});

test('repository-specific Actions denials do not block a readable repository in the same installation',async()=>{
  const permission=Object.assign(new Error('Bad Gateway'),{response:{
    code:'github-actions-permission',installationId:42,
    detail:'Check installation access to this repository.'
  }});
  const {ctx,element,calls}=createDashboard({
    '/api/v1/github/repositories/eutelic/first/queued-jobs':permission,
    '/api/v1/github/repositories/eutelic/second/queued-jobs':permission,
    '/api/v1/github/repositories/eutelic/third/queued-jobs':permission,
    '/api/v1/github/repositories/eutelic/working/queued-jobs':{
      checkedRuns:1,jobs:[{id:11,runId:12,status:'queued',labels:['runnerhub']}]
    }
  });
  ctx.queueRepos=['first','second','third','working'].map(name=>({fullName:'eutelic/'+name,private:true,installationId:42}));
  ctx.queuePools=ctx.queueRepos.map(repo=>({scope:{kind:'repository',owner:'eutelic',repository:repo.fullName.split('/')[1]},githubInstallationId:42}));
  vm.runInContext('auth={authenticated:true};snapshot.repos=queueRepos;snapshot.pools=queuePools',ctx);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  assert.equal(calls.filter(path=>path.endsWith('/queued-jobs')).length,4);
  const html=element('github-queue-summary').innerHTML;
  assert.match(html,/1 observed queued RunnerHub jobs/);
  assert.match(html,/Check installation access to this repository/);
});

test('queue inspection honors API-wide rate limit and does not claim an empty queue',async()=>{
  const retryAt=new Date(Date.now()+60000).toISOString();
  const limited=Object.assign(new Error('GitHub API rate limit reached'),{code:'github-rate-limited',retryAt});
  const endpoints={};
  const names=['one','two','three','four','five','six'];
  for(const name of names)endpoints['/api/v1/github/repositories/eutelic/'+name+'/queued-jobs']=limited;
  const {ctx,element,calls}=createDashboard(endpoints);
  ctx.queueRepos=names.map(name=>({fullName:'eutelic/'+name,private:true,installationId:42}));
  ctx.queuePools=names.map(name=>({scope:{kind:'repository',owner:'eutelic',repository:name},githubInstallationId:42}));
  vm.runInContext('auth={authenticated:true};snapshot.repos=queueRepos;snapshot.pools=queuePools',ctx);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  const requestCount=()=>calls.filter(path=>path.endsWith('/queued-jobs')).length;
  const initiallyRequested=requestCount();
  assert.ok(initiallyRequested>0&&initiallyRequested<=2,'rate limit must stop new requests');
  assert.equal(element('github-queue-refresh').disabled,true);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  assert.equal(requestCount(),initiallyRequested,'manual retry must honor the cooldown');
  const html=element('github-queue-summary').innerHTML;
  assert.match(html,/queue depth unknown/);
  assert.match(html,/rate limit reached/);
  assert.match(html,/Retry after/);
  assert.match(html,/Not checked/);
  assert.doesNotMatch(html,/0 observed queued RunnerHub jobs/);
  ctx.Date=class extends Date{static now(){return Date.parse(retryAt)+1;}};
  vm.runInContext('renderGitHubQueue()',ctx);
  assert.equal(element('github-queue-refresh').disabled,false);
  assert.equal(requestCount(),initiallyRequested,'rendering after the cooldown must not retry automatically');
  await vm.runInContext('inspectGitHubQueues()',ctx);
  assert.ok(requestCount()>initiallyRequested);
});

test('fleet overview ignores merged archived enrollments in totals and offline warnings',()=>{
  const {ctx,element}=createDashboard();
  ctx.testHosts=[
    {id:'h1',name:'compute',state:'online'},
    {id:'h2',name:'truenas',state:'online'},
    {id:'h3',name:'builder-android',state:'online'},
    {id:'old-h1',name:'compute',state:'archived',mergedIntoHostId:'h1'},
    {id:'old-h2',name:'truenas',state:'archived',mergedIntoHostId:'h2'}
  ];
  vm.runInContext('renderFleetOverview(testHosts,[],[],[],[])',ctx);
  let html=element('fleet-overview').innerHTML;
  assert.match(html,/Hosts online[\s\S]*?3 \/ 3/);
  assert.doesNotMatch(html,/machines? (is|are) not online/);
  assert.doesNotMatch(html,/No machines online/);

  ctx.testHosts[1].state='offline';
  vm.runInContext('renderFleetOverview(testHosts,[],[],[],[])',ctx);
  html=element('fleet-overview').innerHTML;
  assert.match(html,/Hosts online[\s\S]*?2 \/ 3/);
  assert.match(html,/1 machine is not online/);
  assert.doesNotMatch(html,/3 machines are not online/);

  vm.runInContext('renderFleetOverview(testHosts.slice(3),[],[],[],[])',ctx);
  html=element('fleet-overview').innerHTML;
  assert.match(html,/Hosts online[\s\S]*?0 \/ 0/);
  assert.match(html,/No active machines registered/);
  assert.doesNotMatch(html,/No machines online/);
});

test('host eligibility comes from backend capacity rather than browser tag matching',()=>{
  const {ctx,element}=createDashboard();
  ctx.testPool={id:'pub',githubInstallationId:42,scaleSetName:'runnerhub-publisher',maxConcurrency:2,
    scope:{owner:'acme',repository:'app'},hostSelector:{gpu:'true'}};
  ctx.recommendations=new Map([['pub',{capacity:{bottleneck:'no_compatible_host',
    reason:'No compatible online hosts: verified device unavailable'}}]]);
  assert.equal(vm.runInContext('poolHostBlocker(null)',ctx),'Host eligibility unavailable; check Diagnostics.');
  vm.runInContext('renderPools([testPool],[],[],recommendations,[])',ctx);
  assert.match(element('pools').innerHTML,/verified device unavailable/);
  vm.runInContext("renderFleetOverview([], [testPool], [], [{poolId:'pub',state:'ready'}],[],[],recommendations)",ctx);
  assert.match(element('fleet-overview').innerHTML,/verified device unavailable/);
  assert.match(element('fleet-overview').innerHTML,/Review hosts/);
});

test('finished GitHub job conflicting with busy RunnerHub worker has clear recovery guidance',()=>{
  const {ctx,element}=createDashboard();
  ctx.testPool={id:'pub',maxConcurrency:1,githubInstallationId:42,
    scaleSetName:'runnerhub-publisher',scope:{owner:'eutelic',repository:'runnerhub'}};
  ctx.testWorker={id:'worker-stale',poolId:'pub',state:'busy',jobName:'publish agent',
    repository:'eutelic/runnerhub',workflowRunId:10000000001,startedAt:'2026-10-31T17:40:09Z'};
  ctx.testProgress={workerId:'worker-stale',workflowRunId:10000000001,
    githubJobId:100000000001,available:true,status:'completed',conclusion:'failure',
    currentStep:'complete'};
  assert.equal(vm.runInContext('githubCompletedWorkerMismatch(testWorker,testProgress)',ctx),true);
  const link=vm.runInContext('githubRunLink(testWorker,testPool,testProgress)',ctx);
  assert.match(link,/actions\/runs\/10000000001\/job\/100000000001/);
  vm.runInContext("renderFleetOverview([{id:'h1',name:'compute',state:'online',tags:{'isolation.container-dind':'true'}}],[testPool],[testWorker],[{poolId:'pub',state:'ready'}],[{poolId:'pub',state:'active'}],[testProgress])",ctx);
  assert.match(element('fleet-overview').innerHTML,/GitHub\/RunnerHub state mismatch/);
  assert.match(element('fleet-overview').innerHTML,/GitHub \(failure\)/);
  vm.runInContext("renderActiveRunners([testWorker],new Map([['pub',testPool]]),new Map(),new Map([['worker-stale',testProgress]]))",ctx);
  assert.match(element('active-runners').innerHTML,/GitHub finished \(failure\); RunnerHub still busy/);
  assert.match(element('active-runners').innerHTML,/data-worker-reconcile="worker-stale"/);
  vm.runInContext("renderPools([testPool],[],[{poolId:'pub',activeWorkers:1}],new Map(),[{id:'h1',state:'online',tags:{'isolation.container-dind':'true'}}],[testWorker],[testProgress])",ctx);
  assert.match(element('pools').innerHTML,/finished on GitHub/);
  assert.equal(vm.runInContext("githubCompletedWorkerMismatch(testWorker,{available:true,status:'in_progress'})",ctx),false);
});

test('manual reconciliation requires terminal evidence and sends only the selected worker id',async()=>{
  const {ctx,element,calls}=createDashboard({
    '/api/v1/workers/worker-stale/reconcile-github':{
      detail:'GitHub completion confirmed and worker state reconciled.'
    }
  });
  ctx.testWorker={id:'worker-stale',poolId:'pub',state:'busy',jobName:'publish agent'};
  ctx.testProgress={workerId:'worker-stale',available:true,status:'completed',conclusion:'failure'};
  ctx.testButton={disabled:false,dataset:{workerReconcile:'worker-stale'}};
  vm.runInContext('snapshot.workers=[testWorker];snapshot.progress=[testProgress]',ctx);
  await vm.runInContext('reconcileFinishedGitHubWorker(testButton)',ctx);
  assert.ok(calls.includes('/api/v1/workers/worker-stale/reconcile-github'));
  assert.equal(ctx.testButton.disabled,false);
  assert.match(element('msg').textContent||element('msg').innerHTML,/reconciled/i);
});
test('legacy busy worker can supply a verified GitHub job URL without guessing the outcome',async()=>{
  const {ctx,element,calls,requestOptions}=createDashboard({
    '/api/v1/workers/old-worker/reconcile-github':{
      detail:'GitHub completion confirmed and worker state reconciled.'
    }
  });
  ctx.oldWorker={id:'old-worker',poolId:'pub',state:'busy',
    runnerName:'runnerhub-old',jobName:'publish (agent, runnerhub-agent)',
    startedAt:'2026-10-31T17:40:09Z',workflowRunId:0};
  ctx.oldPool={id:'pub',maxConcurrency:3,scope:{owner:'eutelic',repository:'runnerhub'}};
  vm.runInContext('snapshot.workers=[oldWorker];snapshot.progress=[]',ctx);
  vm.runInContext("renderActiveRunners([oldWorker],new Map([['pub',oldPool]]),new Map(),new Map())",ctx);
  assert.match(element('active-runners').innerHTML,/GitHub run ID missing/);
  assert.match(element('active-runners').innerHTML,/Verify completed GitHub job URL/);
  ctx.oldButton={dataset:{workerReconcile:'old-worker',workerNeedsUrl:'true'},disabled:false};
  await vm.runInContext('reconcileFinishedGitHubWorker(oldButton)',ctx);
  const endpoint='/api/v1/workers/old-worker/reconcile-github';
  assert.ok(calls.includes(endpoint));
  const posted=JSON.parse(requestOptions.get(endpoint)?.body||'{}');
  assert.equal(posted.githubJobUrl,
    'https://github.com/eutelic/runnerhub/actions/runs/10000000001/job/100000000001');
  assert.equal(ctx.oldButton.disabled,false);
});
test('publisher at capacity identifies long-running worker without claiming a confirmed hang',()=>{
  const {ctx,element}=createDashboard();
  const started=new Date(Date.now()-2*24*60*60*1000).toISOString();
  ctx.testPool={id:'pub',maxConcurrency:1,scaleSetName:'runnerhub-publisher',
    githubInstallationId:42,scope:{kind:'repository',owner:'eutelic',repository:'runnerhub'}};
  ctx.testBusy=[{id:'worker-old',poolId:'pub',state:'busy',jobName:'publish agent',
    startedAt:started,createdAt:started}];
  const diag=vm.runInContext('poolConcurrencyBlocker(testPool,testBusy,{activeWorkers:1})',ctx);
  assert.match(diag,/1\/1/);
  assert.match(diag,/Long-running publish agent/);
  assert.match(diag,/Verify its GitHub run/);
  assert.doesNotMatch(diag,/is hung|has stalled/);
  vm.runInContext("renderFleetOverview([{id:'h1',state:'online',tags:{'isolation.container-dind':'true'}}],[testPool],testBusy,[{poolId:'pub',state:'ready'}],[{poolId:'pub',state:'active',activeWorkers:1}])",ctx);
  assert.match(element('fleet-overview').innerHTML,/Long-running publish agent/);
  assert.match(element('fleet-overview').innerHTML,/Review runners/);
  vm.runInContext("renderPools([testPool],[],[{poolId:'pub',activeWorkers:1}],new Map(),[{id:'h1',state:'online',tags:{'isolation.container-dind':'true'}}],testBusy)",ctx);
  assert.match(element('pools').innerHTML,/Long-running publish agent/);
});

test('host edits survive subsequent renders and focused inputs are not replaced',()=>{
  const {ctx,element,document}=createDashboard();
  vm.runInContext(`renderHosts([{id:'host1',name:'box',state:'online',priority:2,userTags:{fast:'true'}}])`,ctx);
  assert.match(element('hosts').innerHTML,/value="fast"/);
  vm.runInContext(`hostDrafts.set('host1',{priority:'9',tags:'gpu, fast'})`,ctx);
  const focused = {tagName:'INPUT'};
  document.activeElement=focused;
  element('hosts').contains=el=>el===focused;
  const original=element('hosts').innerHTML;
  vm.runInContext(`renderHosts([{id:'host1',name:'box',state:'online',priority:2,userTags:{fast:'true'}}])`,ctx);
  assert.equal(element('hosts').innerHTML,original);
  document.activeElement={tagName:'BODY'};
  vm.runInContext(`renderHosts([{id:'host1',name:'box',state:'online',priority:2,userTags:{fast:'true'}}])`,ctx);
  assert.match(element('hosts').innerHTML,/value="gpu, fast"/);
  assert.match(element('hosts').innerHTML,/value="9"/);
  assert.match(element('hosts').innerHTML,/Save changes/);
});

test('hosts show online first, preserve separate IDs, and filter offline records',()=>{
  const {ctx,element}=createDashboard();
  const hosts=[
    {id:'old-identity',name:'compute',state:'offline',lastSeenAt:'2026-10-01T00:00:00Z',priority:1},
    {id:'live-identity',name:'compute',state:'online',lastSeenAt:'2026-11-02T15:00:00Z',priority:1},
    {id:'second-live',name:'compute',state:'online',lastSeenAt:'2026-11-02T14:00:00Z'}
  ];
  ctx.hostSamples=hosts;
  vm.runInContext('renderHosts(hostSamples)',ctx);
  const all=element('hosts').innerHTML;
  assert.ok(all.indexOf('data-host-id="live-identity"')<all.indexOf('data-host-id="old-identity"'));
  assert.match(all,/Other host IDs share this name/);
  assert.match(all,/3 active records/);
  element('host-filter').value='offline';
  vm.runInContext('renderHosts(hostSamples)',ctx);
  const filtered=element('hosts').innerHTML;
  assert.match(filtered,/data-host-id="old-identity"/);
  assert.doesNotMatch(filtered,/data-host-id="live-identity"/);
});

test('repair detects Android process hosts from the provider feature',()=>{
  const {ctx,element}=createDashboard();
  ctx.hostSamples=[{id:'native',name:'native',provider:'process',systemTags:{'feature.android-emulator-only':'true'}}];
  vm.runInContext("snapshot.hosts=hostSamples;recoverHost({dataset:{hostRecover:'native'}})",ctx);
  assert.equal(element('machine-mode').value,'android-emulator');
  // A repeat setup is refused under any other name.
  assert.equal(element('machine-name').value,'native');
});

test('repair action prefills scheduling metadata but discards old trust and credentials',()=>{
  const {ctx,element}=createDashboard();
  ctx.hostSamples=[{id:'old-host',name:'compute',state:'offline',priority:4,userTags:{kvm:'true'}}];
  vm.runInContext('snapshot.hosts=hostSamples',ctx);
  element('machine-host-fingerprint').value='SHA256:old-key';
  element('machine-password').value='old-password';
  element('machine-allow-privileged').checked=false;
  vm.runInContext("recoverHost({dataset:{hostRecover:'old-host'}})",ctx);
  assert.equal(element('machine-name').value,'compute');
  assert.equal(element('machine-tags').value,'kvm');
  assert.equal(element('machine-priority').value,'4');
  assert.equal(element('machine-host-fingerprint').value,'');
  assert.equal(element('machine-password').value,'');
  assert.equal(element('machine-allow-privileged').checked,false);
  assert.match(element('machine-duplicate-warning').innerHTML,/Existing host name/);
});

test('bootstrap feedback remains visible and reports unknown outcome after reload',()=>{
  const session=new Map();
  const first=createDashboard({},new Map(),session);
  vm.runInContext("setMachineBootstrap('working',{name:'compute',startedAt:'2026-11-02T18:00:00Z',privateKey:'topsecret',password:'topsecret'})",first.ctx);
  assert.match(first.element('machine-bootstrap-status').innerHTML,/Enrollment in progress/);
  assert.doesNotMatch(session.get('runnerhub-machine-bootstrap-v1'),/password|privateKey|enrollmentToken|topsecret/);
  const second=createDashboard({},new Map(),session);
  assert.match(second.element('machine-bootstrap-status').innerHTML,/Enrollment status unconfirmed/);
  assert.match(second.element('machine-bootstrap-status').innerHTML,/inspect the host before retrying/i);
});
test('tracked bootstrap renders observed stages and persisted progress events',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("machineOperation={id:'op-123',target:'compute',state:'waiting',step:'waiting-for-agent',detail:'Waiting for a new agent heartbeat.',lastProgressAt:'2026-11-02T19:00:00Z',events:[{state:'queued',step:'request-accepted',at:'2026-11-02T18:58:00Z'},{state:'working',step:'verifying-host-key',at:'2026-11-02T18:59:00Z'},{state:'waiting',step:'waiting-for-agent',at:'2026-11-02T19:00:00Z'}]};setMachineBootstrap('working',{operationId:'op-123',name:'compute',startedAt:'2026-11-02T18:58:00Z'})",ctx);
  const html=element('machine-bootstrap-status').innerHTML;
  assert.match(html,/Current stage:.*Waiting for agent heartbeat/);
  assert.match(html,/Verifying SSH host key/);
  assert.match(html,/Waiting for a new agent heartbeat/);
});

test('reload reconnects tracked operations without inventing a success outcome',async()=>{
  const session=new Map();
  session.set('runnerhub-machine-bootstrap-v1',JSON.stringify({
    state:'working',name:'compute',startedAt:'2026-11-02T18:00:00Z',operationId:'op-42'
  }));
  const op={id:'op-42',target:'compute',state:'waiting',step:'waiting-for-agent',
    detail:'Waiting for heartbeat.',startedAt:'2026-11-02T18:00:00Z',
    lastProgressAt:'2026-11-02T18:01:00Z',events:[]};
  const {ctx,element,calls}=createDashboard({'/api/v1/operations/op-42':op},new Map(),session);
  assert.match(element('machine-bootstrap-status').innerHTML,/Enrollment status unconfirmed/);
  await vm.runInContext('refreshMachineOperation()',ctx);
  assert.ok(calls.includes('/api/v1/operations/op-42'));
  assert.match(element('machine-bootstrap-status').innerHTML,/Enrollment in progress/);
  assert.match(element('machine-bootstrap-status').innerHTML,/Waiting for heartbeat/);
});
test('GitHub job links are only emitted for valid repository and run identifiers',()=>{
  const {ctx}=createDashboard();
  assert.match(vm.runInContext(`githubRunLink({repository:'acme/repo',workflowRunId:1234})`,ctx),/github.com\/acme\/repo\/actions\/runs\/1234/);
  assert.equal(vm.runInContext(`githubRunLink({repository:'<script>/repo',workflowRunId:1234})`,ctx),'—');
  assert.equal(vm.runInContext(`githubRunLink({repository:'acme/repo',workflowRunId:'abc'})`,ctx),'—');
});

test('partial endpoint failure does not block other dashboard data',async()=>{
  const endpoints={
    '/api/v1/hosts':[{id:'host1',name:'box',state:'online',priority:0,userTags:{}}],
    '/api/v1/pools':new Error('503 temporary failure'),
    '/api/v1/deployer/status':{available:false,detail:'Not installed'}
  };
  const {ctx,element,calls}=createDashboard(endpoints);
  await vm.runInContext('refresh()',ctx);
  assert.match(element('hosts').innerHTML,/box/);
  assert.match(element('data-freshness').textContent,/Partial update/);
  assert.match(element('fleet-data-warning').textContent,/pools/);
  assert.ok(calls.includes('/api/v1/hosts'));
  endpoints['/api/v1/pools']=[{id:'p1',scope:{kind:'repository',owner:'acme',repository:'repo'},maxConcurrency:2,githubInstallationId:12}];
  await vm.runInContext('refresh(true)',ctx);
  assert.match(element('data-freshness').textContent,/Updated/);
  assert.match(element('fleet-overview').innerHTML,/Listeners ready/);
});

test('history search pages results without requiring a full worker snapshot',async()=>{
  const url='/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=';
  const endpoints={
    [url]:{items:[{id:'worker-1',repository:'eutelic/runnerhub',state:'failed',jobName:'Build',
      workflowRunId:123,updatedAt:'2026-10-30T12:00:00Z',failureReason:'disk full'}],
      total:21,hasMore:true}
  };
  const {ctx,element,calls}=createDashboard(endpoints);
  await vm.runInContext('loadHistory()',ctx);
  assert.ok(calls.includes(url));
  assert.match(element('history-results').innerHTML,/disk full/);
  assert.match(element('history-results').innerHTML,/actions\/runs\/123/);
  assert.match(element('history-count').textContent,/1–1 of 21/);
  assert.equal(element('history-next').disabled,false);
});
test('worker history says what is deleted, that it is final and that a backup comes first',async()=>{
  const html=fs.readFileSync(__dirname+'/index.html','utf8');
  assert.match(html,/id="history-retention"[^>]*>[^<]*RUNNERHUB_HISTORY_RETENTION_DAYS on the control plane[^<]*TrueNAS catalog app, add it under Additional Environment Variables[^<]*can't be undone[^<]*backup first/);
  const url='/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=';
  for(const [retentionDays,retentionHeldBack] of [[undefined,undefined],[200,undefined],[200,true]]){
    const {ctx,element}=createDashboard({[url]:{items:[],total:0,retentionDays,retentionHeldBack}});
    element('history-retention').textContent='unchanged';
    await vm.runInContext('loadHistory()',ctx);
    if(retentionHeldBack){
      assert.match(element('history-retention').textContent,/older than 200 days are due for deletion, but nothing is deleted at the moment.*20 hours.*can't be undone.*backup/);
      assert.doesNotMatch(element('history-retention').textContent,/automatically/);
    }else if(retentionDays)assert.match(element('history-retention').textContent,/workers, operations, alerts and CI records older than 200 days are deleted automatically.*can't be undone.*backup/);
    else assert.equal(element('history-retention').textContent,'unchanged');
  }
});
test('an estimated job start is marked in the history table',async()=>{
  const row={id:'w',state:'completed',jobName:'Build',createdAt:'2026-10-30T12:00:00Z',startedAt:'2026-10-30T12:00:00Z',completedAt:'2026-10-30T12:02:00Z'};
  const url='/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=';
  for(const startedAtEstimated of [false,true]){
    const {ctx,element}=createDashboard({[url]:{items:[{...row,startedAtEstimated}],total:1}});
    await vm.runInContext('loadHistory()',ctx);
    assert.equal(/about 2m/.test(element('history-results').innerHTML),startedAtEstimated);
  }
});
test('onboarding never treats an unconnected listener as passing',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`auth.authenticated=true;renderOnboardingChecklist(
    [{id:'h1',state:'online'}],
    [{id:'p1',scope:{owner:'eutelic',repository:'runnerhub'},githubInstallationId:11,scaleSetName:'runnerhub'}],
    [{poolId:'p1',state:'backing_off'}],
    [{account:'eutelic'}],
    [{fullName:'eutelic/runnerhub',private:true,installationId:11}]
  )`,ctx);
  assert.match(element('repository-onboarding-checks').innerHTML,/5 \/ 6 preflight checks passed/);
  assert.match(element('repository-onboarding-checks').innerHTML,/0 of 1 ready/);
});

test('onboarding verifies an exact successful smoke job after worker cleanup',async()=>{
  const endpoint='/api/v1/workers/history?repository=eutelic%2Frunnerhub&jobId=42&limit=100';
  const worker={repository:'eutelic/runnerhub',poolId:'p1',jobId:'42',workflowRunId:7,
    jobName:'smoke',state:'deleted',jobResult:'success'};
  const {ctx,element,endpoints,calls}=createDashboard({[endpoint]:{items:[{...worker,state:'busy'}]}});
  vm.runInContext(`auth.authenticated=true;
    snapshot.repos=[{fullName:'eutelic/runnerhub',private:true}];
    snapshot.pools=[{id:'p1',githubInstallationId:11,scaleSetName:'runnerhub',
      scope:{owner:'eutelic',repository:'runnerhub'}}];`,ctx);
  element('smoke-job-url').value='https://github.com/eutelic/runnerhub/actions/runs/7/job/42';
  await vm.runInContext('verifySmokeJob()',ctx);
  assert.match(element('smoke-job-status').textContent,/could not be verified/);
  endpoints[endpoint]={items:[{...worker,jobId:'b387886f-cb09-491b-b4ff-cf4442a90482',githubJobId:'42'}]};
  await vm.runInContext('verifySmokeJob()',ctx);
  assert.match(element('smoke-job-status').textContent,/Smoke job passed/);
  assert.equal(calls.filter(call=>call===endpoint).length,2);
  vm.runInContext('clearDashboardSnapshot()',ctx);
  assert.equal(element('smoke-job-url').value,'');
  assert.doesNotMatch(element('smoke-job-status').textContent,/passed/);
});

test('configured runner profile can copy its exact runs-on YAML',async()=>{
  const {ctx}=createDashboard();
  const html=vm.runInContext(`runnerProfileEditor({fullName:'eutelic/runnerhub'},
    [{id:'pool1',scaleSetName:'runnerhub-android',githubInstallationId:11}],true)`,ctx);
  assert.match(html,/data-copy-runner-label="runnerhub-android"/);
  let copied='';
  ctx.navigator={clipboard:{writeText:async value=>{copied=value}}};
  await vm.runInContext(`copyRunnerLabel({dataset:{copyRunnerLabel:'runnerhub-android'}})`,ctx);
  assert.equal(copied,'runs-on: "runnerhub-android"');
});

test('current runner telemetry ages out while retained peak metrics remain historical',()=>{
  const {ctx,element}=createDashboard();
  const now=Date.now();
  const recent=new Date(now-30000).toISOString();
  const old=new Date(now-10*60000).toISOString();
  assert.equal(vm.runInContext(`usageIsFresh({samples:1,updatedAt:'${recent}'},${now})`,ctx),true);
  assert.equal(vm.runInContext(`usageIsFresh({samples:1,updatedAt:'${old}'},${now})`,ctx),false);
  assert.equal(vm.runInContext("currentUsage({samples:0},'cpu')",ctx),'—');
  assert.equal(vm.runInContext(`currentUsage({samples:1,updatedAt:'${old}',currentCpuMillis:1200},'cpu')`,ctx),'stale');
  vm.runInContext(`renderActiveRunners([{
    id:'w1',poolId:'p1',hostId:'h1',state:'busy',repository:'eutelic/runnerhub',
    usage:{samples:5,updatedAt:'${old}',currentCpuMillis:1500,currentMemoryBytes:2147483648},
    resources:{cpuMillis:2000,memoryBytes:4294967296}
  }],new Map([['p1',{id:'p1',scaleSetName:'runnerhub'}]]),
    new Map([['h1',{id:'h1',name:'host'}]]),new Map())`,ctx);
  assert.match(element('active-runners').innerHTML,/stale/);
  assert.doesNotMatch(element('active-runners').innerHTML,/1.5 cores/);
});

test('history investigations restore shareable host, pool, UTC dates, and pagination',async()=>{
  const {ctx,element,calls,location,urlChanges,endpoints}=createDashboard();
  location.search='?h_repository=eutelic%2Frunnerhub&h_state=failed&h_search=timeout&h_host=host-22&h_pool=pool-7&h_from=2026-10-31&h_to=2026-11-02&h_offset=20&other=keep';
  location.hash='#activity';
  vm.runInContext('restoreHistoryFiltersFromURL()',ctx);
  assert.equal(element('history-repo').value,'eutelic/runnerhub');
  assert.equal(element('history-host').value,'host-22');
  assert.equal(element('history-pool').value,'pool-7');
  assert.equal(element('history-from').value,'2026-10-31');
  assert.equal(element('history-to').value,'2026-11-02');
  assert.equal(vm.runInContext('historyOffset',ctx),20);
  const url='/api/v1/workers/history?limit=20&offset=20&repository=eutelic%2Frunnerhub&state=failed&search=timeout&pool=pool-7&host=host-22&from=2026-10-31&to=2026-11-02';
  endpoints[url]={items:[],total:25,hasMore:false};
  await vm.runInContext('loadHistory()',ctx);
  assert.ok(calls.includes(url),JSON.stringify(calls));
  vm.runInContext('writeHistoryFiltersToURL()',ctx);
  assert.match(urlChanges.at(-1),/h_offset=20/);
  assert.match(urlChanges.at(-1),/h_pool=pool-7/);
  assert.match(urlChanges.at(-1),/other=keep/);
  assert.match(urlChanges.at(-1),/#activity$/);
});

test('history URL state rejects invalid page and preserves unrelated query parameters',()=>{
  const {ctx,element,location,urlChanges}=createDashboard();
  location.search='?h_offset=100001&unrelated=123';
  vm.runInContext('restoreHistoryFiltersFromURL()',ctx);
  assert.equal(vm.runInContext('historyOffset',ctx),0);
  element('history-repo').value='another/repo';
  element('history-from').value='2026-11-02';
  element('history-to').value='2026-11-01';
  assert.equal(vm.runInContext('historyDatesAreOrdered()',ctx),false);
  element('history-to').value='2026-11-02';
  vm.runInContext('writeHistoryFiltersToURL()',ctx);
  assert.match(urlChanges.at(-1),/h_repository=another%2Frepo/);
  assert.match(urlChanges.at(-1),/unrelated=123/);
  assert.doesNotMatch(urlChanges.at(-1),/h_offset=/);
});

test('history host/pool suggestions are grounded in known fleet records',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`snapshot.hosts=[{id:'host-7',name:'compute',state:'online'}];
    snapshot.pools=[{id:'pool-8',scaleSetName:'runnerhub-publisher',scope:{owner:'eutelic',repository:'runnerhub'}}];
    updateHistoryFilterSuggestions()`,ctx);
  assert.match(element('history-host-options').innerHTML,/host-7/);
  assert.match(element('history-host-options').innerHTML,/compute/);
  assert.match(element('history-pool-options').innerHTML,/pool-8/);
  assert.match(element('history-pool-options').innerHTML,/runnerhub-publisher/);
});

test('share link never leaks unrelated URL query parameters',async()=>{
  const {ctx,element,location}=createDashboard();
  location.search='?code=private-oauth-code&h_repository=old';
  element('history-repo').value='eutelic/runnerhub';
  let copied='';
  ctx.navigator={clipboard:{writeText:async text=>{copied=text}}};
  element('history-copy-link').handlers.click();
  // Clipboard promise resolves during microtask dispatch.
  await new Promise(resolve=>setImmediate(resolve));
  assert.match(copied,/h_repository=eutelic%2Frunnerhub/);
  assert.doesNotMatch(copied,/private-oauth-code|[?&]code=/);
  assert.match(copied,/#activity$/);
});

test('history GitHub links target the exact job when a validated job ID exists',()=>{
 const {ctx}=createDashboard();
 const job=vm.runInContext("githubRunLink({repository:'eutelic/runnerhub',workflowRunId:1234,jobId:'100000000002'})",ctx);
 assert.match(job,/actions\/runs\/1234\/job\/100000000002/);
 assert.match(job,/View job/);
 const fallback=vm.runInContext("githubRunLink({repository:'eutelic/runnerhub',workflowRunId:1234,jobId:'unexpected'})",ctx);
 assert.match(fallback,/actions\/runs\/1234"/);
 assert.doesNotMatch(fallback,/\/job\//);
});


test('clipboard failure never advises sharing an address bar with OAuth parameters',()=>{
  assert.match(source,/Clipboard unavailable\. No link was copied/);
  assert.match(source,/Do not share the address bar URL/);
  assert.doesNotMatch(source,/Copy the current address bar URL to share this investigation/);
});


test('Android emulator profile preset fills only trusted native KVM settings',()=>{
  const {ctx}=createDashboard();
  const html=vm.runInContext("runnerProfileEditor({fullName:'eutelic/android-app',installationId:1},[],true)",ctx);
  assert.match(html,/data-android-emulator-preset/);
  assert.match(html,/Native profiles run workflow code on the host/);

  const names=['name','tags','isolation','cpu','memory','concurrency','autotune'];
  const fields=new Map(names.map(name=>[name,{value:'',checked:true}]));
  const panel={querySelector(selector){
    const match=selector.match(/data-profile-field="([^"]+)"/);
    return match?fields.get(match[1]):null;
  }};
  ctx.testEmulatorPreset={closest(){return panel}};
  vm.runInContext("applyAndroidEmulatorPreset(testEmulatorPreset)",ctx);

  assert.equal(fields.get('name').value,'android-emulator');
  assert.equal(fields.get('tags').value,'android-emulator, hardware.kvm');
  assert.equal(fields.get('isolation').value,'host-persistent');
  assert.equal(fields.get('cpu').value,'4');
  assert.equal(fields.get('memory').value,'8');
  assert.equal(fields.get('concurrency').value,'1');
  assert.equal(fields.get('autotune').checked,false);
});

test('Windows MSVC profile preset selects native Windows amd64 with one worker',()=>{
  const {ctx}=createDashboard();
  const html=vm.runInContext("runnerProfileEditor({fullName:'eutelic/windows-app',installationId:1},[],true)",ctx);
  assert.match(html,/data-windows-native-preset/);
  assert.match(html,/public\/fork workflows safe/);

  const names=['name','tags','isolation','cpu','memory','concurrency','autotune'];
  const fields=new Map(names.map(name=>[name,{value:'',checked:true}]));
  const panel={querySelector(selector){
    const match=selector.match(/data-profile-field="([^"]+)"/);
    return match?fields.get(match[1]):null;
  }};
  ctx.testWindowsPreset={closest(){return panel}};
  vm.runInContext('applyWindowsNativePreset(testWindowsPreset)',ctx);

  assert.equal(fields.get('name').value,'windows');
  assert.equal(fields.get('tags').value,'windows-msvc');
  assert.equal(fields.get('isolation').value,'host-persistent');
  assert.equal(fields.get('cpu').value,'4');
  assert.equal(fields.get('memory').value,'16');
  assert.equal(fields.get('concurrency').value,'1');
  assert.equal(fields.get('autotune').checked,false);
});

test('native KVM machine setup mode is separate from standard Docker bootstrap',()=>{
  const {ctx,element}=createDashboard();
  element('machine-mode').value='android-emulator';
  element('machine-name').value='builder';
  element('machine-tags').value='fast';
  vm.runInContext('chooseMachineMode()',ctx);
  assert.equal(element('machine-name').value,'builder-android');
  assert.match(element('machine-tags').value,/android-emulator/);
  assert.equal(element('machine-allow-privileged').checked,false);
  assert.equal(element('machine-allow-privileged').disabled,true);
  assert.match(element('add-machine').textContent,/KVM/);
  assert.match(element('machine-mode-help').textContent,/without touching its existing Docker agent/);
  assert.match(element('machine-mode-help').textContent,/disable the host.*no busy workers.*stop its runnerhub-android-agent service.*offline/);
  element('machine-mode').value='docker';
  vm.runInContext('chooseMachineMode()',ctx);
  assert.equal(element('machine-allow-privileged').disabled,false);
});

test('online Docker hosts offer safe KVM onboarding without re-enrolling the Docker host',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("renderHosts([{id:'h1',name:'compute',provider:'docker',state:'online',capacity:{cpuMillis:32000,memoryBytes:50000000000},userTags:{}}])",ctx);
  assert.match(element('hosts').innerHTML,/data-host-android="h1"/);
  assert.match(element('hosts').innerHTML,/Set up KVM/);
  vm.runInContext("renderHosts([{id:'h2',name:'builder-android',provider:'process',state:'online',userTags:{}}])",ctx);
  assert.doesNotMatch(element('hosts').innerHTML,/Set up KVM/);
});

test('fingerprint-linked hosts on separate domains show an explicit admin action',()=>{
  const {ctx,element}=createDashboard();
  const group={id:'sm-1',hostIds:['h1','h2'],hostNames:['compute','builder-android'],sources:['machine-id'],
    placementDomainKeys:['host:h1','host:h2'],suggestedPlacementDomainId:'machine-abc',mismatched:true};
  ctx.hostSamples=[
    {id:'h1',name:'compute',provider:'docker',state:'online',capacity:{cpuMillis:32000,memoryBytes:5e10},userTags:{},sharedMachine:group},
    {id:'h2',name:'builder-android',provider:'process',state:'online',capacity:{cpuMillis:32000,memoryBytes:5e10},userTags:{},sharedMachine:group}
  ];
  vm.runInContext('renderHosts(hostSamples)',ctx);
  const html=element('hosts').innerHTML;
  assert.match(html,/One machine may be counted twice/);
  assert.match(html,/agent-reported machine fingerprints/);
  assert.match(html,/data-host-shared-machine="sm-1" data-host-shared-machine-domain="machine-abc"/);
  assert.doesNotMatch(html,/advertises the same CPU, RAM/);
  ctx.hostSamples.forEach(h=>{h.sharedMachine={...group,mismatched:false,placementDomainKeys:['machine-abc']};h.placementDomainId='machine-abc'});
  vm.runInContext('renderHosts(hostSamples)',ctx);
  assert.doesNotMatch(element('hosts').innerHTML,/data-host-shared-machine=/);
});


test('agents with matching capacity but separate domains name each other and the fix',()=>{
  const {ctx,element}=createDashboard();
  const render=patch=>{
    ctx.hostSamples=[
      {id:'h1',name:'compute',provider:'docker',state:'online',capacity:{cpuMillis:32000,memoryBytes:5e10,diskBytes:6.09e11},userTags:{}},
      {id:'h2',name:'builder-native',provider:'process',state:'online',capacity:{cpuMillis:32000,memoryBytes:5e10,diskBytes:6.09e11-147456},userTags:{},...patch}
    ];
    vm.runInContext('renderHosts(hostSamples)',ctx);
    return element('hosts').innerHTML;
  };
  // Free disk differs slightly between two readings of one machine.
  const html=render({});
  assert.match(html,/Possibly the same machine as builder-native/);
  assert.match(html,/Possibly the same machine as compute/);
  assert.match(html,/host:h1, host:h2/);
  assert.match(html,/enter the same Machine group under Capacity and scheduling settings/);
  assert.doesNotMatch(render({capacity:{cpuMillis:32000,memoryBytes:5e10,diskBytes:5e11}}),/Possibly the same machine/);
  assert.doesNotMatch(render({provider:'docker'}),/Possibly the same machine/);
  assert.match(html,/Do not do this for separate machines: RunnerHub would then use only one machine's capacity/);
  // One configured domain is not yet an answer; the other agent may be missing it.
  assert.match(render({placementDomainId:'pc2'}),/Possibly the same machine/);
  render({});
  ctx.hostSamples.forEach(h=>{h.placementDomainId='box'});
  vm.runInContext('renderHosts(hostSamples)',ctx);
  assert.doesNotMatch(element('hosts').innerHTML,/Possibly the same machine/);
});

test('separate machines with equal capacity are not reported as one machine',()=>{
  const {ctx,element}=createDashboard();
  const capacity={cpuMillis:32000,memoryBytes:5e10,diskBytes:6e11};
  const render=(docker,native)=>{
    ctx.hostSamples=[
      {id:'h1',name:'pc1',provider:'docker',state:'online',capacity,userTags:{},...docker},
      {id:'h2',name:'pc2',provider:'process',state:'online',capacity,userTags:{},...native}
    ];
    vm.runInContext('renderHosts(hostSamples)',ctx);
    return element('hosts').innerHTML;
  };
  const note=/Possibly the same machine/;
  assert.match(render({},{}),note);
  // Both domains configured, which is also how an operator hides the note.
  assert.doesNotMatch(render({placementDomainId:'pc1'},{placementDomainId:'pc2'}),note);
  // The server knows that their fingerprints disagree.
  assert.doesNotMatch(render({separateMachineHostIds:['h2']},{separateMachineHostIds:['h1']}),note);
  assert.match(render({separateMachineHostIds:['h3']},{}),note);
  // No free disk reading on either agent is unknown, not a match.
  const unknown={capacity:{...capacity,diskBytes:0}};
  assert.doesNotMatch(render(unknown,unknown),note);
});

test('archived enrollments are hidden by default and grouped under the live identity',()=>{
  const {ctx,element}=createDashboard();
  const hosts=[
    {id:'old-enrollment',name:'compute',state:'archived',provider:'docker',mergedIntoHostId:'current-enrollment',
      archivedAt:'2026-11-03T15:00:00Z'},
    {id:'current-enrollment',name:'compute',state:'online',provider:'docker',
      lastSeenAt:'2026-11-03T15:01:00Z'}
  ];
  ctx.hostSamples=hosts;
  vm.runInContext('renderHosts(hostSamples)',ctx);
  const html=element('hosts').innerHTML;
  assert.match(html,/data-host-id="current-enrollment"/);
  assert.doesNotMatch(html,/data-host-id="old-enrollment"/);
  assert.match(html,/Previous enrollments \(1\)/);
  assert.match(html,/old-enrollment/);
  assert.match(html,/1 archived/);
  assert.doesNotMatch(html,/Other host IDs share this name/);

  element('host-filter').value='archived';
  vm.runInContext('renderHosts(hostSamples)',ctx);
  const history=element('hosts').innerHTML;
  assert.match(history,/data-host-id="old-enrollment"/);
  assert.match(history,/Merged history into host ID/);
  assert.doesNotMatch(history,/data-host-recover=/);
});

test('offline duplicate offers archive and merge without auto-merging unrelated hosts',()=>{
  const {ctx,element}=createDashboard();
  ctx.hostSamples=[
    {id:'old',name:'compute',provider:'docker',state:'offline'},
    {id:'current',name:'compute',provider:'docker',state:'online'},
    {id:'different',name:'other',provider:'docker',state:'online'},
  ];
  vm.runInContext('renderHosts(hostSamples)',ctx);
  const html=element('hosts').innerHTML;
  assert.match(html,/data-host-archive="old"/);
  assert.match(html,/data-host-merge="true"/);
  assert.doesNotMatch(html,/data-host-archive="different"/);
});

test('host cards show the capacity held for lost workers and keep archived history read-only',()=>{
  const {ctx,element}=createDashboard();
  const resources={cpuMillis:1000,memoryBytes:2**30,diskBytes:2**30};
  const docker={providerId:'docker',resources,isolation:'container-dind'};
  ctx.host={id:'build',name:'Builder',state:'offline',pendingLostCleanup:[
    {...docker,workerId:'one',providerHandle:'<container>',lostAt:'2026-11-10T12:00:00Z'},
    {...docker,workerId:'two',aggregateResources:true},
    {...docker,workerId:'three',isolation:'container-trusted'},
    {workerId:'<four>',providerId:'proxmox',providerHandle:'104',resources:{gpus:1}}
  ]};
  const render=()=>{vm.runInContext('renderHosts([host])',ctx);return element('hosts').innerHTML};
  for(const role of ['viewer','operator','admin']){
    vm.runInContext(`auth={authenticated:true,role:'admin',access:{role:'${role}'}}`,ctx);
    const html=render();
    assert.match(html,/Capacity held for 4 lost workers/);
    assert.match(html,/4 cores · 4 GiB RAM · 2 GiB disk · 1 GPU/);
    assert.ok(html.includes(vm.runInContext('fmtTime(host.pendingLostCleanup[0].lostAt)',ctx)));
    assert.match(html,/&lt;container&gt;[\s\S]*ID on the machine: <code>not recorded[\s\S]*&lt;four&gt;[\s\S]*proxmox[\s\S]*104/);
    assert.doesNotMatch(html,/<container>|<four>/);
    assert.equal((html.match(/data-host-release=/g)||[]).length,role==='admin'?4:0);
  }
  ctx.host.state='archived';
  element('host-filter').value='archived';
  assert.match(render(),/Lost worker history/);
  assert.doesNotMatch(render(),/Capacity held|data-host-release/);
  ctx.host.pendingLostCleanup=[];
  assert.doesNotMatch(render(),/Lost worker history|data-host-release/);
});

function lostWorkerDashboard(){
  const dashboard=createDashboard();
  const {ctx,element}=dashboard;
  ctx.TextEncoder=TextEncoder;
  const entry={workerId:'w/1',providerId:'proxmox',providerHandle:'104'};
  const host={id:'h 1',name:'Builder',state:'online',pendingLostCleanup:[entry]};
  ctx.host=host;
  vm.runInContext("auth={access:{role:'admin'}};snapshot.hosts=[host];renderHosts(snapshot.hosts)",ctx);
  const dialog=element('lost-release');
  dialog.showModal=()=>{dialog.open=true};
  dialog.close=()=>{dialog.open=false};
  const open=()=>element('hosts').handlers.click({target:{closest:s=>s==='button[data-host-release]'?
    {dataset:{hostRelease:host.id,workerId:entry.workerId}}:null}});
  const submit=()=>element('lost-release-form').handlers.submit({preventDefault(){}});
  return {...dashboard,entry,open,submit,dialog,path:'/api/v1/hosts/h%201/lost-cleanup/w%2F1/resolve'};
}

test('release requires an explicit check and a short note, then posts only the reviewed entry',async()=>{
  const {ctx,element,calls,requestOptions,entry,open,submit,dialog,path,endpoints}=lostWorkerDashboard();
  open();
  assert.equal(dialog.open,true);
  assert.match(element('lost-release-target').textContent,/Builder.*w\/1.*proxmox.*104/);
  const note=element('lost-release-note'),confirmed=element('lost-release-verified');
  note.value='checked';
  await submit();
  confirmed.checked=true;
  for(const bad of ['   ','é'.repeat(251)]){
    note.value=bad;
    await submit();
  }
  element('lost-release-cancel').handlers.click();
  assert.equal(dialog.open,false);
  assert.ok(!calls.includes(path));
  entry.providerHandle='';
  open();
  assert.equal(note.value,'');
  assert.equal(confirmed.checked,false);
  assert.match(element('lost-release-target').textContent,/ID on the machine: not recorded/);
  confirmed.checked=true;
  note.value='  Verified removal on the machine  ';
  endpoints[path]={resolved:entry};
  const pending=submit();
  assert.equal(element('lost-release-submit').disabled,true);
  await submit();
  await pending;
  assert.equal(calls.filter(p=>p===path).length,1);
  assert.equal(requestOptions.get(path).method,'POST');
  assert.deepEqual(JSON.parse(requestOptions.get(path).body),{providerId:'proxmox',providerHandle:'',note:'Verified removal on the machine'});
  assert.equal(dialog.open,false);
  assert.ok(calls.includes('/api/v1/hosts'));
  assert.match(element('msg').textContent,/Released/);
});

test('release keeps the reviewed handle across refresh and explains failed requests',async()=>{
  for(const [status,reason] of [[403,/administrator/],[409,/Close this window, then refresh/],[501,/storage/],[500,/Close this window, then refresh/]]){
    const {element,entry,open,submit,dialog,path,endpoints,requestOptions}=lostWorkerDashboard();
    open();
    entry.providerHandle='105';
    element('lost-release-verified').checked=true;
    element('lost-release-note').value='Verified 104 was removed';
    endpoints[path]=Object.assign(new Error(),{status,response:{error:'internal details'}});
    await submit();
    assert.equal(JSON.parse(requestOptions.get(path).body).providerHandle,'104');
    assert.equal(dialog.open,true);
    assert.equal(element('lost-release-submit').disabled,false);
    assert.match(element('lost-release-error').textContent,reason);
    assert.doesNotMatch(element('lost-release-error').textContent,/internal details/);
  }
});

test('the release dialog keeps its return focus during polls and closes on sign-out',()=>{
  const {ctx,element,open,dialog}=lostWorkerDashboard();
  open();
  const card=element('hosts').innerHTML;
  vm.runInContext('host.lastSeenAt=new Date().toISOString();renderHosts(snapshot.hosts)',ctx);
  assert.equal(element('hosts').innerHTML,card);
  vm.runInContext('forgetPage()',ctx);
  assert.equal(dialog.open,false);
});

test('a successful HTTP response must confirm the reviewed worker before showing success',async()=>{
  const {element,open,submit,dialog,path,endpoints}=lostWorkerDashboard();
  open();
  element('lost-release-verified').checked=true;
  element('lost-release-note').value='Verified removal';
  endpoints[path]={resolved:{workerId:'another'}};
  await submit();
  assert.equal(dialog.open,true);
  assert.match(element('lost-release-error').textContent,/could not confirm/);
});

test('a release that fails after its dialog closed names the worker and blocks a second release until then',async()=>{
  const {element,entry,open,submit,dialog,path,endpoints}=lostWorkerDashboard();
  open();
  element('lost-release-verified').checked=true;
  element('lost-release-note').value='Verified removal';
  endpoints[path]=Object.assign(new Error(),{status:409});
  const pending=submit();
  dialog.close();
  entry.workerId='w/2';
  open();
  assert.equal(dialog.open,false);
  assert.match(element('msg').textContent,/still in progress/);
  await pending;
  assert.match(element('msg').textContent,/^Worker w\/1: .*has changed\. Refresh the host list/);
  assert.equal(element('lost-release-error').textContent,'');
  open();
  assert.equal(dialog.open,true);
});

test('merge requires typing the OLD host ID and sends only selected destination',async()=>{
  const {ctx,calls,requestOptions}=createDashboard();
  ctx.hostSamples=[
    {id:'old',name:'compute',provider:'docker',state:'offline'},
    {id:'current',name:'compute',provider:'docker',state:'online'}
  ];
  ctx.window.prompt=()=> 'old';
  vm.runInContext('snapshot.hosts=hostSamples',ctx);
  const button={dataset:{hostArchive:'old',hostMerge:'true'},disabled:false};
  ctx.archiveButton=button;
  await vm.runInContext('archiveOldHost(archiveButton)',ctx);
  assert.ok(calls.includes('/api/v1/hosts/old/archive'));
  const submitted=JSON.parse(requestOptions.get('/api/v1/hosts/old/archive').body);
  assert.equal(submitted.targetHostId,'current');
  assert.equal(button.disabled,false);
});


test('onboarding displays and copies the exact workflow required by dev CI',async()=>{
  const {ctx,element}=createDashboard();
  const expected=fs.readFileSync(__dirname+'/../.github/workflows/runnerhub-smoke.yml','utf8');
  let copied;
  ctx.navigator={clipboard:{writeText:async text=>{copied=text}}};
  await element('copy-smoke-workflow').handlers.click();
  assert.equal(copied,expected);
  assert.equal(element('smoke-workflow').value,expected);
});

test('publisher editor shows persisted disk budget instead of forcing 40 GiB',()=>{
  const {ctx}=createDashboard();
  ctx.publisherPool={id:'publisher',scope:{owner:'eutelic',repository:'runnerhub'},
    githubInstallationId:42,scaleSetName:'runnerhub-publisher',maxConcurrency:3,
    resources:{cpuMillis:2500,memoryBytes:8*1073741824,diskBytes:24*1073741824}};
  const html=vm.runInContext(
    "publisherEditor({fullName:'eutelic/runnerhub',installationId:42},publisherPool,{state:'ready'},{state:'healthy'},true,true)",
    ctx);
  assert.match(html,/data-publisher-field="disk"[^>]*value="24"/);
  assert.match(html,/data-publisher-field="concurrency"[^>]*value="3"/);
  assert.match(html,/disk on one Docker-in-Docker capable host/);
  const defaultHTML=vm.runInContext(
    "publisherEditor({fullName:'eutelic/runnerhub',installationId:42},null,null,null,true,true)",
    ctx);
  assert.match(defaultHTML,/data-publisher-field="disk"[^>]*value="40"/);
});

test('publisher save submits requested diskBytes instead of hardcoding 40 GiB',async()=>{
  const {ctx,requestOptions}=createDashboard();
  const values={
    '[data-publisher-field="cpu"]':{value:'2.5'},
    '[data-publisher-field="memory"]':{value:'8'},
    '[data-publisher-field="disk"]':{value:'20'},
    '[data-publisher-field="concurrency"]':{value:'3'},
    '[data-publisher-field="autotune"]':{checked:false},
  };
  const panel={open:true,querySelector(selector){return values[selector]||null}};
  ctx.saveButton={
    dataset:{publisherAction:'update',installation:'42',repo:'eutelic/runnerhub'},
    disabled:false,closest(){return panel}
  };
  await vm.runInContext('savePublisher(saveButton)',ctx);
  const options=requestOptions.get('/api/v1/github/publisher');
  assert.equal(options?.method,'POST');
  const saved=JSON.parse(options.body);
  assert.equal(saved.maxConcurrency,3);
  assert.equal(saved.resources.cpuMillis,2500);
  assert.equal(saved.resources.memoryBytes,8*1073741824);
  assert.equal(saved.resources.diskBytes,20*1073741824);
});

test('invalid publisher disk cannot trigger a configuration write',async()=>{
  const {ctx,requestOptions}=createDashboard();
  const values={
    '[data-publisher-field="cpu"]':{value:'2.5'},
    '[data-publisher-field="memory"]':{value:'8'},
    '[data-publisher-field="disk"]':{value:'0'},
    '[data-publisher-field="concurrency"]':{value:'3'},
    '[data-publisher-field="autotune"]':{checked:false},
  };
  const panel={open:true,querySelector(selector){return values[selector]||null}};
  ctx.saveButton={
    dataset:{publisherAction:'update',installation:'42',repo:'eutelic/runnerhub'},
    disabled:false,closest(){return panel}
  };
  await vm.runInContext('savePublisher(saveButton)',ctx);
  assert.equal(requestOptions.has('/api/v1/github/publisher'),false);
  values['[data-publisher-field="disk"]'].value='not-a-number';
  await vm.runInContext('savePublisher(saveButton)',ctx);
  assert.equal(requestOptions.has('/api/v1/github/publisher'),false);
});

test('Docker hosts expose advertised free disk separately from CPU/RAM reservations',()=>{
  const {ctx,element}=createDashboard();
  const hosts=[
    {id:'compute-host',name:'compute',provider:'docker',state:'online',
      capacity:{cpuMillis:32000,memoryBytes:56*1073741824,diskBytes:28*1073741824}},
    {id:'unknown-disk',name:'truenas',provider:'docker',state:'offline',
      capacity:{cpuMillis:6000,memoryBytes:32*1073741824,diskBytes:0}},
  ];
  ctx.testHosts=hosts;
  vm.runInContext('renderHosts(testHosts)',ctx);
  const html=element('hosts').innerHTML;
  assert.match(html,/compute[\s\S]*Disk available: 28 GiB/);
  assert.match(html,/Disk available is filesystem free space at the agent state directory, not total disk capacity/);
  assert.match(html,/Publisher\/DinD runners also reserve their configured disk budget/);
  assert.match(html,/Disk available: unknown/);
});


test('scale-set installation blockers are shown in pool and fleet diagnostics',()=>{
  const {ctx,element}=createDashboard();
  ctx.testPool={id:'pool-missing-installation',maxConcurrency:1,githubInstallationId:0,scaleSetDisabled:false,
    scaleSetName:'runnerhub-publisher',scope:{owner:'eutelic',repository:'sample_tool'}};
  ctx.testStatus={poolId:'pool-missing-installation',state:'error',
    detail:'GitHub App installation mapping is missing; reconnect this repository to register its scale set'};
  vm.runInContext('renderPools([testPool],[testStatus],[],new Map(),[])',ctx);
  assert.match(element('pools').innerHTML,/GitHub App installation mapping is missing/);
  vm.runInContext('renderFleetOverview([], [testPool], [], [testStatus], [], [])',ctx);
  assert.match(element('fleet-overview').innerHTML,/GitHub App installation mapping is missing/);
});


test('CI efficiency distinguishes unavailable queue data from a measured zero',()=>{
  const {ctx,element}=createDashboard();
  ctx.ciItems=[{repository:'eutelic/runnerhub',data:{
    jobs:1,
    queue:{overall:{samples:0,p50Seconds:null,p95Seconds:null}},
    coverage:{queueSamples:0,validationIdentityJobs:0,validationPendingJobs:1,
      analysisWindowComplete:false,detail:'analysis pending'},
    analyzer:{state:'pending'},
    waste:{provablyAvoidablePercent:0,confirmedPercent:0,potentialSavingsPercent:0}
  }}];
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  assert.match(element('ci-efficiency').innerHTML,/— · 0\/1/);
  assert.equal(vm.runInContext("evidenceAwareWastePercent(0,{analysisWindowComplete:false},{state:'pending'},1)",ctx),'—');

  ctx.ciItems[0].data.queue.overall={samples:1,p50Seconds:0,p95Seconds:0};
  ctx.ciItems[0].data.coverage.queueSamples=1;
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  assert.match(element('ci-efficiency').innerHTML,/0\.00s · 1\/1/);
});


test('CI efficiency explains why checkouts are not compared',()=>{
  const {ctx,element}=createDashboard();
  ctx.ciItems=[{repository:'eutelic/runnerhub',data:{jobs:3,queue:{overall:{samples:0}},analyzer:{state:'healthy'},waste:{},
    coverage:{validationExcludedJobs:3,validationExclusions:{'unverified-checkout-tree':2,'movable-checkout-ref':1}}}}];
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  const html=element('ci-efficiency').innerHTML;
  assert.match(html,/<th>Jobs with comparable inputs<\/th><th>Avoidable runner time<\/th>/);
  assert.match(html,/2 Cannot verify which code this event checked out · 1 Checks out a ref or repository that can move/);
  assert.doesNotMatch(html,/unverified-checkout-tree|movable-checkout-ref/);
});

test('CI efficiency findings show identity, severity, measured savings and evidence links',()=>{
  const {ctx,element}=createDashboard();
  ctx.ciItems=[{repository:'eutelic/runnerhub',data:{
    jobs:2,
    queue:{overall:{samples:0}},
    coverage:{analysisWindowComplete:true},
    analyzer:{state:'healthy'},
    waste:{provablyAvoidablePercent:10},
    executionPaths:{observedAttempts:1,measuredAttempts:1,recent:[{runId:500,attempt:1,seconds:130,jobIds:['plan','test'],
      evidenceUrl:'https://github.com/eutelic/runnerhub/actions/runs/500',criticalPathSavingsSeconds:90,avoidableJobIds:['test']}]},
    findings:[
      {id:'cie-0123456789abcdef',detectorId:'equivalent-validation',class:'input-equivalent',severity:'high',workflowRunId:500,
        estimatedSavings:{runnerSeconds:100},savingsKind:'provable',evidenceUrl:'https://github.com/eutelic/runnerhub/actions/runs/500/job/12'},
      {id:'cie-fedcba9876543210',detectorId:'probe',class:'heuristic',severity:'low',
        savingsUnavailable:'the evidence class or interval does not support counting savings',evidenceUrl:'javascript:alert(1)'}
    ],
    workflows:{observedWorkflows:2,analyzedWorkflows:1,detail:'some workflow files have not been fetched',
      workflows:[{path:'.github/workflows/ci.yml',jobs:3,expandedJobs:4,matrixJobs:1,needsDepth:2,criticalPathModelled:true,
        evidenceUrl:'https://github.com/eutelic/runnerhub/blob/abc/.github/workflows/ci.yml'}]},
    advisories:[{id:'cia-0011223344556677',detectorId:'workflow-concurrency-missing',class:'heuristic',severity:'low',
      workflowPath:'.github/workflows/ci.yml',evidence:['workflow is triggered by pull_request'],
      savingsUnavailable:'static workflow configuration alone does not measure avoidable runner time'}]
  }}];
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  const html=element('ci-efficiency').innerHTML;
  assert.match(html,/cie-0123456789abcdef/);
  assert.match(html,/1\.7m runner time/);
  assert.match(html,/actions\/runs\/500\/job\/12/);
  assert.match(html,/savings unavailable/);
  assert.doesNotMatch(html,/javascript:alert/);
  assert.match(html,/1\.5m shorter without test/);
  assert.match(html,/1 of 2 observed workflows analyzed/);
  assert.match(html,/3 jobs → 4 executions/);
  assert.match(html,/workflow-concurrency-missing/);
  assert.match(html,/does not measure avoidable runner time/);
});

test('CI efficiency shows patches for review and only supported savings claims',()=>{
  const {ctx,element}=createDashboard();
  ctx.ciItems=[{repository:'owner/repo',data:{jobs:4,
    findings:[
      {detectorId:'superseded-validation',class:'confirmed',patchAdvisoryId:'cia-1'},
      {detectorId:'superseded-validation',class:'confirmed',patchUnavailable:'branch runs'},
      {detectorId:'equivalent-validation',class:'input-equivalent',patchUnavailable:'no such type'}],
    workflows:{},
    advisories:[
      {id:'cia-1',detectorId:'workflow-concurrency-missing',patch:{startLine:4,endLine:9,diff:'+  group: <img src=x>\n'}},
      {id:'cia-2',detectorId:'setup-cache-disabled',patchUnavailable:'not certain'}],
    realizedSavings:[
      {workflowPath:'a.yml',before:{runs:30,supersededRuns:9,obsoleteRunnerSeconds:900},after:{runs:40,supersededRuns:8,obsoleteRunnerSeconds:40},
        savingsPerRunSeconds:29,chance:0.0004},
      {workflowPath:'b.yml',before:{runs:3},after:{runs:2},unavailable:'too few runs'}]}}];
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  const html=element('ci-efficiency').innerHTML;
  assert.match(html,/Suggested patch for lines 4–9 \(not applied, review it first\)<\/summary><pre>\+  group: &lt;img src=x&gt;/);
  assert.match(html,/Suggested patch: see cia-1/);
  assert.match(html,/No patch: branch runs/);
  assert.match(html,/No patch: not certain/);
  assert.doesNotMatch(html,/no such type/);
  assert.match(html,/a\.yml · 29s less obsolete runner time per run \(0\.04% of random splits of these runs show as much\)/);
  assert.match(html,/Before: 30 runs, 9 superseded, 15m obsolete runner time · After: 40 runs, 8 superseded, 40s/);
  assert.match(html,/b\.yml · no claim: too few runs/);
  assert.ok(!html.includes('<img'));
});

test('CI efficiency reports compute and pipeline savings separately',()=>{
  const {ctx,element}=createDashboard();
  ctx.ciItems=[{repository:'owner/repo',data:{jobs:4,
    waste:{provablyAvoidable:{runnerSeconds:220}},
    criticalPath:{findings:3,measuredFindings:2,runs:2,measuredRuns:1,savingsSeconds:20,unmeasured:{'no-verified-needs-graph':1}},
    findings:[
      {detectorId:'dependency-unaffected',class:'dependency-proven',estimatedSavings:{runnerSeconds:100},savingsKind:'provable',criticalPathSavingsSeconds:0},
      {detectorId:'dependency-unaffected',class:'dependency-proven',estimatedSavings:{runnerSeconds:120},savingsKind:'provable',criticalPathSavingsSeconds:20},
      {detectorId:'equivalent-validation',class:'input-equivalent',criticalPathUnavailable:'<img src=x>'}],
    executionPaths:{observedAttempts:2,measuredAttempts:2,recent:[
      {runId:1,seconds:130,jobIds:['plan'],criticalPathSavingsSeconds:20},
      {runId:2,seconds:130,jobIds:['plan'],criticalPathSavingsSeconds:0,avoidableJobIds:['lint']},
      {runId:3,seconds:130,jobIds:['plan'],criticalPathSavingsSeconds:20,avoidableJobIds:['lint'],partlyAvoidableJobIds:['test']}]}}}];
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  const html=element('ci-efficiency').innerHTML;
  assert.match(html,/Compute: 3\.7m runner time/);
  assert.match(html,/Execution critical path: 20s shorter, summed over 1 of 2 runs \(queueing excluded\)/);
  assert.match(html,/2 of 3 findings measured\. Queue effects are not measured\./);
  assert.match(html,/1 no verified job graph for this run/);
  assert.match(html,/1\.7m runner time · not on the execution critical path; queue effects not measured/);
  assert.match(html,/2\.0m runner time · execution critical path 20s shorter on its own, queueing excluded/);
  assert.match(html,/execution critical path effect unknown: &lt;img src=x&gt;/);
  assert.match(html,/execution critical path 20s shorter without the avoidable matrix legs/);
  assert.match(html,/not on the execution critical path without lint; queue effects not measured/);
  assert.match(html,/execution critical path 20s shorter without lint and the avoidable matrix legs of test/);
  assert.doesNotMatch(html,/pipeline time saved|shorter pipeline/);
  assert.ok(!html.includes('<img'));
});

test('CI efficiency distinguishes missing optimizer evidence from zero and escapes analyzer details',()=>{
  const {ctx,element}=createDashboard();
  const coverage={optimizer:{
    'job-classification':{coveredJobs:2,observedJobs:3,insufficientEvidenceJobs:1},
    'go-dependencies':{coveredJobs:2,observedJobs:3,insufficientEvidenceJobs:1,insufficientReason:'Missing <graph>'},
    'docker-dependencies':{coveredJobs:3,observedJobs:3,insufficientEvidenceJobs:0},
    'nx<script>':{coveredJobs:0,observedJobs:null,insufficientEvidenceJobs:-1}
  }};
  ctx.ciItems=[{repository:'eutelic/runnerhub',data:{jobs:5,coverage}}];
  const render=()=>{
    vm.runInContext('renderCIEfficiency(ciItems)',ctx);
    return element('ci-efficiency').innerHTML;
  };
  const html=render();
  assert.match(html,/job-classification · 2 of 3 observed jobs classified · 1 with insufficient evidence/);
  assert.match(html,/go-dependencies · 2 of 3 observed jobs covered · 1 with insufficient evidence.*Missing &lt;graph&gt;/);
  assert.match(html,/docker-dependencies · 3 of 3 observed jobs covered · 0 with insufficient evidence<\/div>/);
  assert.match(html,/nx&lt;script&gt; · 0 of — observed jobs covered · — with insufficient evidence/);
  assert.doesNotMatch(html,/nx<script>|Missing <graph>/);
  delete coverage.optimizer;
  assert.match(render(),/Optimizer coverage unavailable/);
});

test('CI efficiency surfaces blocking coverage gaps, hotspots and right-sizing',()=>{
  const {ctx,element}=createDashboard();
  ctx.ciItems=[{repository:'eutelic/runnerhub',data:{
    jobs:2,
    queue:{overall:{samples:0}},
    coverage:{analysisWindowComplete:true,detail:'1 blocking coverage gap(s)',gaps:[
      {code:'github-actions-permission',severity:'blocking',runs:3,affects:['waste-findings'],
        detail:'GitHub denied Actions: read for 3 workflow run(s).',remediation:'Approve Actions: read for eutelic/runnerhub.'},
      {code:'usage-samples-missing',severity:'partial',jobs:1,affects:['rightsizing'],detail:'1 of 2 job(s) have no usage samples.'}
    ]},
    analyzer:{state:'healthy'},
    waste:{provablyAvoidablePercent:0,confirmedPercent:0,potentialSavingsPercent:0},
    hotspots:[{workflow:'.github/workflows/ci.yml',jobName:'test<script>',jobs:2,runnerSeconds:600,sharePercent:75,
      p50DurationSeconds:240,p95DurationSeconds:360,failedJobs:1,failedRunnerSeconds:360,cpuUtilizationPercent:20}],
    rightsizing:[{poolId:'pool',runnerClass:'runnerhub',jobs:2,sampledJobs:1,allocated:{cpuMillis:5000,memoryBytes:5368709120},
      cpuUtilizationPercent:20,memoryUtilizationPercent:25,autoTuneResources:false,
      recommendation:{ready:true,confidence:'high',recommended:{cpuMillis:2000,memoryBytes:2147483648}},
      releasableAllocation:{allocatedCpuSeconds:7200,allocatedRamGiBSeconds:3600}}]
  }}];
  vm.runInContext('renderCIEfficiency(ciItems)',ctx);
  const html=element('ci-efficiency').innerHTML;
  assert.match(html,/1 blocking gap</);
  assert.match(html,/blocking gap<\/span> <strong>github-actions-permission/);
  assert.match(html,/Fix:<\/strong> Approve Actions: read for eutelic\/runnerhub/);
  assert.match(html,/partial gap/);
  // Zero waste with a blocking gap is unknown, not zero.
  assert.doesNotMatch(html,/<td>0\.0%<\/td>/);
  assert.match(html,/Runner-time hotspots/);
  assert.match(html,/test&lt;script&gt;/);
  assert.doesNotMatch(html,/test<script>/);
  assert.match(html,/10m · 75\.0%/);
  assert.match(html,/1 \(6\.0m\)/);
  assert.match(html,/5 cores \/ 5 GiB reserved · CPU 20\.0% · RAM 25\.0% used/);
  assert.match(html,/recommended 2 cores \/ 2 GiB \(high confidence\)/);
  assert.match(html,/would have freed 2\.0 CPU-hours and 1\.0 GiB-hours/);
  assert.match(html,/enable auto-tune resources/);
});

test('queue latency panel shows coverage and bottleneck without inventing zero wait',()=>{
  const {ctx,element}=createDashboard();
  ctx.latency={pools:[
    {poolId:'publisher',poolName:'Publisher',windows:{'30d':{startedJobs:4,completeJobs:1,
      queueToStart:{samples:3,p50Seconds:700,p90Seconds:900,p95Seconds:960,p99Seconds:1020},
      bottleneck:{stage:'acquired_to_created',sharePercent:85.5}}}},
    {poolId:'legacy',windows:{'30d':{startedJobs:2,completeJobs:0,
      queueToStart:{samples:0,p50Seconds:null,p90Seconds:null,p95Seconds:null,p99Seconds:null},bottleneck:null}}}
  ]};
  vm.runInContext('renderQueueLatency(latency,"")',ctx);
  const html=element('queue-latency').innerHTML;
  assert.match(html,/Publisher/);
  assert.match(html,/1\/4 · 25\.0%/);
  assert.match(html,/12m \/ 15m \/ 16m \/ 17m · 3\/4/);
  assert.match(html,/Acquired → worker created · 85\.5%/);
  assert.match(html,/<td>— · 0\/2<\/td><td>—<\/td>/);
  vm.runInContext('renderQueueLatency([],"")',ctx);
  assert.match(element('queue-latency').innerHTML,/No started jobs/);
});


test('resource learning shows recent maximum CPU peak and stale sample counts',()=>{
  const {ctx}=createDashboard();
  const observed=vm.runInContext("observedText({resourceSizing:{ready:true,cpuPeakP95Millis:2253,cpuPeakMaxMillis:10823,memoryPeakMaxBytes:2*1073741824}})",ctx);
  assert.match(observed,/2\.25 cores p95 \/ 10\.82 max \/ 2 GiB/);
  const learning=vm.runInContext("learningText({resourceSizing:{jobs:5,confidence:'low',staleJobs:30}})",ctx);
  assert.match(learning,/30 stale ignored/);
});

test('TrueNAS auto-publish selects only an unambiguous GHCR image owner',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("snapshot.repos=[{fullName:'eutelic/team-calendar',private:true},{fullName:'eutelic/sample-ingest',private:true},{fullName:'eutelic/public',private:false}]",ctx);
  const imageOwner=vm.runInContext("guessedAutoPublishRepo({name:'team-scheduler',images:['redis:7','ghcr.io/eutelic/team-calendar:latest']})",ctx);
  assert.equal(imageOwner,'eutelic/team-calendar');
  const ambiguous=vm.runInContext("guessedAutoPublishRepo({name:'multi-service',images:['ghcr.io/eutelic/team-calendar:latest','ghcr.io/eutelic/sample-ingest:latest']})",ctx);
  assert.equal(ambiguous,'');
  assert.equal(vm.runInContext("guessedAutoPublishRepo({name:'sample-ingest',images:[]})",ctx),'');
  assert.equal(vm.runInContext("guessedAutoPublishRepo({name:'sample-ingest',images:['ghcr.io/eutelic/sample-ingest:LATEST']})",ctx),'');
  vm.runInContext("renderManagedDeployerApps([{name:'team-scheduler',state:'RUNNING',enabled:true,protected:false,customApp:true,images:['redis:7','ghcr.io/eutelic/team-calendar:latest']}])",ctx);
  const html=element('deployer-apps-list').innerHTML;
  assert.match(html,/Auto-redeploy after successful image publishing/);
  assert.match(html,/ghcr\.io\/eutelic\/team-calendar:latest/);
  assert.match(html,/data-deployer-repo="team-scheduler"/);
  assert.doesNotMatch(html,/option value="redis:7"/);
  assert.doesNotMatch(html,/data-deployer-auto="team-scheduler"[^>]*disabled/);
  vm.runInContext("renderManagedDeployerApps([{name:'catalog-app',state:'RUNNING',enabled:true,protected:false,customApp:false,images:['ghcr.io/eutelic/sample-ingest:latest']}])",ctx);
  const catalogHTML=element('deployer-apps-list').innerHTML;
  assert.match(catalogHTML,/Not available for catalog\/wizard apps: use manual redeploy instead\./);
  assert.match(catalogHTML,/data-deployer-auto="catalog-app"[^>]*disabled/);
});

test('host agent update inspection is read-only and explains safe blockers',async()=>{
  const endpoint='/api/v1/hosts/host-compute/agent-update-preflight';
  const {ctx,element,calls,requestOptions}=createDashboard({
    [endpoint]:{
      hostId:'host-compute',hostName:'compute',provider:'docker',hostState:'online',
      installedRevision:'f8517937',configuredTargetRevision:'6fcbb42debb32475d9a6854b8e47e43dfe4e2bd0',configuredTargetImage:'ghcr.io/eutelic/runnerhub-agent:latest',
      immutableTarget:false,activeWorkers:1,cleanupReservations:0,canUpdate:false,
      blockers:['active-workers-or-cleanup','immutable-verified-target-required',
        'agent-updater-not-advertised','update-executor-not-implemented']
    }
  });
  ctx.demoHosts=[{id:'host-compute',name:'compute',provider:'docker',state:'online',
    agentVersion:'f8517937',tags:{},capacity:{cpuMillis:4000,memoryBytes:4000000000}}];
  ctx.updateButton={dataset:{hostUpdateCheck:'host-compute'},disabled:false};
  await vm.runInContext(`snapshot.hosts=demoHosts; snapshot.workers=[]; snapshot.pools=[];
    checkHostAgentUpdate(updateButton)`,ctx);
  assert.ok(calls.includes(endpoint));
  assert.equal(requestOptions.get(endpoint)?.method,undefined,'preflight must use GET');
  assert.equal(ctx.updateButton.disabled,false);
  const html=element('hosts').innerHTML;
  assert.match(html,/Update agent/);
  assert.match(html,/Agent update preflight/);
  assert.match(html,/6fcbb42debb32475d9a6854b8e47e43dfe4e2bd0/);
  assert.match(html,/Workers or cleanup reservations are still active/);
  assert.match(html,/detached updater, rollback and same-ID verification/);
  assert.doesNotMatch(html,/data-host-update-agent=/);
});

test('host update inspection is not offered to native or offline agents',()=>{
  const {ctx,element}=createDashboard();
  ctx.demoHosts=[
    {id:'process-1',name:'builder-android',provider:'process',state:'online',capacity:{cpuMillis:3000}},
    {id:'docker-old',name:'compute-old',provider:'docker',state:'offline',capacity:{cpuMillis:3000}}
  ];
  vm.runInContext('renderHosts(demoHosts,[],new Map())',ctx);
  assert.doesNotMatch(element('hosts').innerHTML,/data-host-update-check=/);
});

test('one-click agent update appears only after approved preflight and records durable operation',async()=>{
  const id='host-compute';
  const route='/api/v1/hosts/'+id+'/update-agent';
  const operation={hostId:id,operationId:'update-abc',state:'draining',step:'waiting-for-workers',
    targetRevision:'b'.repeat(40)};
  const preflight='/api/v1/hosts/'+id+'/agent-update-preflight';
  const report={hostId:id,canUpdate:true,configuredTargetRevision:'b'.repeat(40),
    configuredTargetImage:'ghcr.io/eutelic/runnerhub-agent@sha256:'+'a'.repeat(64),blockers:[]};
  const {ctx,element,calls,requestOptions}=createDashboard({
    [preflight]:report,[route]:{operation,reused:false}
  });
  ctx.demoHost={id,name:'compute',provider:'docker',state:'online',agentVersion:'old',capacity:{cpuMillis:5000,memoryBytes:4e9},tags:{}};
  vm.runInContext('snapshot.hosts=[demoHost];snapshot.workers=[];snapshot.pools=[];renderHosts(snapshot.hosts,[],new Map())',ctx);
  assert.match(element('hosts').innerHTML,/data-host-update-check="host-compute"/);
  ctx.updateStartButton={dataset:{hostUpdateCheck:id},disabled:false};
  await vm.runInContext('checkHostAgentUpdate(updateStartButton)',ctx);
  assert.ok(calls.includes(preflight),'one click should perform preflight');
  assert.equal(requestOptions.get(preflight)?.method,undefined,'preflight must use GET');
  assert.ok(calls.includes(route),'approved preflight should start the update');
  assert.equal(requestOptions.get(route)?.method,'POST');
  assert.equal(ctx.updateStartButton.disabled,false);
  // The dashboard may refresh the authenticated snapshot after the POST.
  // The durable operation identity is retrieved independently via GET.
  vm.runInContext('snapshot.hosts=[demoHost];hostUpdateOperations.set("host-compute",{hostId:"host-compute",operationId:"update-abc",state:"draining",step:"waiting-for-workers",targetRevision:"bbbb"});renderHosts(snapshot.hosts,[],new Map())',ctx);
  assert.match(element('hosts').innerHTML,/update-abc/);
});

test('inactive agent updater never displays a mutable update action',()=>{
  const {ctx,element}=createDashboard();
  ctx.demoHost={id:'host-compute',name:'compute',provider:'docker',state:'online',
    agentVersion:'old',capacity:{cpuMillis:5000,memoryBytes:4e9},tags:{}};
  vm.runInContext(`snapshot.hosts=[demoHost];snapshot.workers=[];snapshot.pools=[];
    hostUpdateChecks.set("host-compute",{report:{canUpdate:false,blockers:["agent-update-feature-disabled"]},at:"now"});
    renderHosts(snapshot.hosts,[],new Map())`,ctx);
  assert.doesNotMatch(element('hosts').innerHTML,/data-host-update-start=/);
  assert.match(element('hosts').innerHTML,/One-click updates are disabled/);
});

test('hosts show scheduling status and enable/disable controls regardless of connectivity',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`renderHosts([
    {id:'enabled',name:'compute',state:'online'},
    {id:'disabled',name:'spare',state:'offline',schedulingDisabled:true},
    {id:'archived',name:'old',state:'archived',schedulingDisabled:true}
  ])`,ctx);
  const html=element('hosts').innerHTML;
  assert.match(html,/1 disabled for scheduling/);
  assert.match(html,/data-host-scheduling-toggle="enabled" data-host-scheduling-disabled="true">Disable host/);
  assert.match(html,/data-host-scheduling-toggle="disabled" data-host-scheduling-disabled="false">Enable host/);
  assert.match(html,/Existing running workers are not stopped/);
  assert.doesNotMatch(html,/data-host-scheduling-toggle="archived"/);
});

test('host scheduling action sends boolean flag to API',async()=>{
  const {ctx,requestOptions}=createDashboard();
  vm.runInContext('refresh=async()=>{}',ctx);
  await vm.runInContext(`toggleHostScheduling({dataset:{hostSchedulingToggle:'h1',hostSchedulingDisabled:'true'},disabled:false})`,ctx);
  const req=requestOptions.get('/api/v1/hosts/h1/scheduling');
  assert.equal(req.method,'PUT');
  assert.deepEqual(JSON.parse(req.body),{schedulingDisabled:true});
});

test('host cards show schedule and maintenance status with editable settings',()=>{
  const {ctx,element}=createDashboard();
  ctx.scheduledHosts=[
    {id:'plain',name:'plain',state:'online'},
    {id:'nights',name:'nights',state:'online',
      availabilitySchedule:{timeZone:'Europe/Berlin',windows:[{days:['mon','tue'],start:'22:00',end:'06:00'},{days:['mon','tue','wed','thu','fri','sat','sun'],start:'12:00',end:'13:00'}]},
      unavailable:{kind:'schedule',reason:'outside its availability schedule until <soon>'}},
    {id:'planned',name:'planned',state:'online',maintenanceWindow:{start:'2998-01-01T00:00:00Z',end:'2999-01-01T00:00:00Z',reason:'scrub & swap'}},
    {id:'past',name:'past',state:'online',maintenanceWindow:{start:'2000-01-01T00:00:00Z',end:'2000-01-02T00:00:00Z',reason:'finished work'}}
  ];
  vm.runInContext('renderHosts(scheduledHosts)',ctx);
  const html=element('hosts').innerHTML;
  assert.equal(html.match(/Outside schedule<\/span>/g).length,1);
  assert.match(html,/No new runners: outside its availability schedule until &lt;soon&gt;/);
  assert.match(html,/>mon,tue 22:00-06:00\ndaily 12:00-13:00<\/textarea>/);
  assert.match(html,/value="Europe\/Berlin"/);
  assert.match(html,/Maintenance planned from .*: scrub &amp; swap/);
  assert.doesNotMatch(html,/finished work/);
  assert.equal(html.match(/data-host-availability-action="clear-schedule"/g).length,1);
  assert.equal(html.match(/data-host-availability-action="clear-maintenance"/g).length,1);
});

test('saving host availability sends windows and UTC maintenance times',async()=>{
  const {ctx,element,requestOptions}=createDashboard();
  vm.runInContext('refresh=async()=>{}',ctx);
  let values={zone:'Europe/Berlin',windows:'mon-wed 22:00-06:00\n\nSat-Sun,fri 00:00 - 24:00'};
  element('hosts').querySelector=selector=>({value:values[/availability-field="(\w+)"/.exec(selector)[1]]});
  const save=action=>vm.runInContext(`saveHostAvailability({dataset:{hostAvailabilityId:'h1',hostAvailabilityAction:'${action}'},disabled:false})`,ctx);
  const schedule='/api/v1/hosts/h1/availability-schedule',maintenance='/api/v1/hosts/h1/maintenance-window';
  vm.runInContext('hostAvailabilityDrafts.set("h1",{windows:"x",reason:"unsaved"})',ctx);
  await save('save-schedule');
  assert.equal(requestOptions.get(schedule).method,'PUT');
  assert.deepEqual(JSON.parse(requestOptions.get(schedule).body),{timeZone:'Europe/Berlin',windows:[
    {days:['mon','tue','wed'],start:'22:00',end:'06:00'},{days:['sat','sun','fri'],start:'00:00',end:'24:00'}]});
  assert.equal(vm.runInContext('JSON.stringify(hostAvailabilityDrafts.get("h1"))',ctx),'{"reason":"unsaved"}');
  await save('clear-schedule');
  assert.equal(requestOptions.get(schedule).method,'DELETE');

  requestOptions.delete(schedule);
  for(const windows of ['mon 22:00','noday 01:00-02:00']){
    values={zone:'UTC',windows};
    await save('save-schedule');
    assert.equal(requestOptions.has(schedule),false,windows);
  }
  values={start:'',end:'2030-01-01T10:00',reason:'scrub'};
  await save('save-maintenance');
  assert.equal(requestOptions.has(maintenance),false);
  values.start='2030-01-01T08:00';
  await save('save-maintenance');
  assert.deepEqual(JSON.parse(requestOptions.get(maintenance).body),
    {start:new Date(values.start).toISOString(),end:new Date(values.end).toISOString(),reason:'scrub'});
});

test('host cards show the wake button, state and escaped settings',()=>{
  const {ctx,element}=createDashboard();
  const wakeSettings={mac:'00:11:22:aa:bb:cc',viaHostId:'pi'};
  ctx.wakeHosts=[
    {id:'pi',name:'<pi>',state:'online',wakeSettings},
    {id:'plain',name:'plain',state:'offline'},
    {id:'asleep',name:'asleep',state:'offline',wakeSettings},
    {id:'waking',name:'waking',state:'offline',wakeSettings,wakeState:'waking',wakeAttempt:{}},
    {id:'failed',name:'failed',state:'offline',wakeSettings:{...wakeSettings,viaHostId:'gone'},wakeState:'failed',
      wakeAttempt:{requestedBy:'<op>',requestedAt:'2026-01-05T12:00:00Z',error:'no <route>'}},
    {id:'auto',name:'auto',state:'offline',wakeSettings:{...wakeSettings,autoWake:true},wakeState:'waking',
      wakeAttempt:{reason:'for queued jobs in pool <big>',requestedAt:'2026-01-05T12:00:00Z'}},
    {id:'autofail',name:'autofail',state:'offline',wakeState:'failed',wakeAttempt:{requestedBy:'system',reason:'for queued jobs in pool big'}},
    {id:'woken',name:'woken',state:'online',lastAutoWake:{reason:'for queued jobs in pool <big>',requestedAt:'2026-01-05T12:00:00Z'}},
    {id:'late',name:'late',state:'online',lastAutoWake:{reason:'for queued jobs in pool big',requestedAt:'2026-01-05T12:00:00Z',late:true}},
    {id:'old',name:'old',state:'archived',wakeSettings}
  ];
  vm.runInContext('renderHosts(wakeHosts)',ctx);
  const html=element('hosts').innerHTML;
  assert.deepEqual([...html.matchAll(/data-host-wake="([^"]+)"/g)].map(m=>m[1]).sort(),['asleep','failed']);
  assert.equal(html.match(/>Waking…<\/span>/g).length,1);
  assert.match(html,/title="no &lt;route&gt;">Did not wake<\/span>/);
  assert.match(html,/request from &lt;op&gt; .*: no &lt;route&gt;\./);
  assert.doesNotMatch(html,/<pi>|<route>|<op>|<big>/);
  const card=id=>html.split('<article ').find(part=>part.includes('data-host-id="'+id+'"'));
  assert.match(card('asleep'),/value="00:11:22:aa:bb:cc"/);
  assert.match(card('asleep'),/<option value="pi" selected>&lt;pi&gt; \(pi\)<\/option>/);
  assert.doesNotMatch(card('asleep'),/<option value="(asleep|old)"/);
  assert.match(card('failed'),/<option value="gone" selected>Unavailable host \(gone\)/);
  assert.match(card('auto'),/Waking automatically…<\/span>/);
  assert.match(card('auto'),/Being woken automatically for queued jobs in pool &lt;big&gt; \(/);
  assert.match(card('autofail'),/Did not wake after the automatic request for queued jobs in pool big /);
  assert.match(card('woken'),/Last woken automatically for queued jobs in pool &lt;big&gt; \(/);
  assert.doesNotMatch(card('late'),/Last woken/);
  assert.match(card('auto'),/<option value="on" selected>Automatically/);
  assert.doesNotMatch(card('asleep'),/<option value="on" selected>/);
  assert.doesNotMatch(card('plain'),/data-host-wake-settings="clear"/);
  assert.match(card('asleep'),/data-host-wake-settings="clear"/);
});

test('wake settings and wake actions call the API',async()=>{
  const {ctx,element,requestOptions}=createDashboard();
  vm.runInContext('refresh=async()=>{}',ctx);
  let values={wakeMac:' 00:11:22:AA:BB:CC ',wakeVia:'',wakeAuto:'off'};
  element('hosts').querySelector=selector=>({value:values[/availability-field="(\w+)"/.exec(selector)[1]]});
  const settings='/api/v1/hosts/h1/wake-settings';
  const save=action=>vm.runInContext(`saveHostWakeSettings({dataset:{hostWakeId:'h1',hostWakeSettings:'${action}'},disabled:false})`,ctx);
  await save('save');
  assert.equal(requestOptions.has(settings),false);
  values.wakeVia='pi';
  vm.runInContext('hostAvailabilityDrafts.set("h1",{wakeMac:"x",wakeVia:"pi",wakeAuto:"on",reason:"unsaved"})',ctx);
  await save('save');
  assert.equal(requestOptions.get(settings).method,'PUT');
  assert.deepEqual(JSON.parse(requestOptions.get(settings).body),{mac:'00:11:22:AA:BB:CC',viaHostId:'pi',autoWake:false});
  assert.equal(vm.runInContext('JSON.stringify(hostAvailabilityDrafts.get("h1"))',ctx),'{"reason":"unsaved"}');
  values.wakeAuto='on';
  await save('save');
  assert.equal(JSON.parse(requestOptions.get(settings).body).autoWake,true);
  await save('clear');
  assert.equal(requestOptions.get(settings).method,'DELETE');
  await vm.runInContext(`wakeHost({dataset:{hostWake:'h1'},disabled:false})`,ctx);
  assert.equal(requestOptions.get('/api/v1/hosts/h1/wake').method,'POST');
});

test('silent agents show no stale CPU reading, archive action or pool size change',()=>{
  const {ctx,element}=createDashboard();
  ctx.hostSamples=[{id:'a',name:'worker',state:'offline',heartbeatStale:true,cpuBusyPercent:90}];
  vm.runInContext('renderHosts(hostSamples)',ctx);
  assert.match(element('hosts').innerHTML,/agent is not reporting.*Check that the agent is running/);
  assert.doesNotMatch(element('hosts').innerHTML,/Machine CPU use|data-host-archive/);
  ctx.pool={id:'p',maxConcurrency:4};
  ctx.rec={current:4,recommended:4,hostsNotReporting:true,capacity:{bottleneck:'no_compatible_host',reason:'No matching hosts are reporting.'}};
  vm.runInContext('renderPools([pool],[],[],new Map([[pool.id,rec]]))',ctx);
  assert.match(element('pools').innerHTML,/Hosts not reporting.*Keep current settings. Check the agents under Hosts.*No change.*Keep 4/);
});

test('host cards show sleep apart from an offline incident',()=>{
  const {ctx,element}=createDashboard();
  const unavailable={kind:'sleep',reason:'going to sleep because it was idle'};
  ctx.sleepHosts=[
    {id:'pi',name:'<pi>',state:'online'},
    {id:'asleep',name:'asleep',state:'offline',sleepState:'sleeping',sleep:{acceptedAt:'2026-01-05T12:00:00Z'},wakeSettings:{mac:'x',viaHostId:'pi'},
      idleSleep:{afterMinutes:45},wakeVerified:{at:'2026-01-04T12:00:00Z',viaHostId:'pi'}},
    {id:'going',name:'going',state:'online',sleepState:'going_to_sleep',unavailable},
    {id:'held',name:'held',state:'online',idleSleep:{afterMinutes:30},idleSleepNote:'Kept awake: jobs are queued in pool <big>.'},
    {id:'lost',name:'lost',state:'offline',idleSleepNote:'Turned off 2026-01-05 12:00 UTC because the host did not wake in time.'}
  ];
  vm.runInContext('renderHosts(sleepHosts)',ctx);
  const html=element('hosts').innerHTML;
  const card=id=>html.split('<article ').find(part=>part.includes('data-host-id="'+id+'"'));
  assert.match(html,/2 offline \(1 sleeping\)/);
  assert.match(card('asleep'),/>Sleeping<\/span>/);
  assert.match(card('asleep'),/data-host-wake="asleep"/);
  assert.match(card('asleep'),/value="45"/);
  assert.match(card('asleep'),/Wake verified .* via &lt;pi&gt;\./);
  assert.match(card('asleep'),/data-host-sleep-settings="clear"/);
  assert.doesNotMatch(card('asleep'),/badge warn|agent is not reporting/);
  assert.match(card('going'),/Going to sleep…/);
  assert.doesNotMatch(card('going'),/Outside schedule|Running jobs finish/);
  assert.match(card('held'),/Idle sleep: Kept awake: jobs are queued in pool &lt;big&gt;\./);
  assert.match(card('lost'),/badge warn">offline<\/span>/);
  assert.match(card('lost'),/agent is not reporting/);
  assert.match(card('lost'),/Wake not verified/);
  assert.match(card('lost'),/Idle sleep: Turned off 2026-01-05 12:00 UTC because the host did not wake in time\./);
  assert.doesNotMatch(card('lost'),/data-host-sleep-settings="clear"/);
});

test('idle sleep settings call the API',async()=>{
  const {ctx,element,requestOptions}=createDashboard();
  vm.runInContext('refresh=async()=>{}',ctx);
  const path='/api/v1/hosts/h1/idle-sleep';
  let value='';
  element('hosts').querySelector=()=>({value});
  const save=action=>vm.runInContext(`saveHostIdleSleep({dataset:{hostSleepId:'h1',hostSleepSettings:'${action}'},disabled:false})`,ctx);
  for(value of ['','9','10.5','10081','x'])await save('save');
  assert.equal(requestOptions.has(path),false);
  value=' 30 ';
  vm.runInContext('hostAvailabilityDrafts.set("h1",{sleepAfter:"30",reason:"unsaved"})',ctx);
  await save('save');
  assert.equal(requestOptions.get(path).method,'PUT');
  assert.deepEqual(JSON.parse(requestOptions.get(path).body),{afterMinutes:30});
  assert.equal(vm.runInContext('JSON.stringify(hostAvailabilityDrafts.get("h1"))',ctx),'{"reason":"unsaved"}');
  await save('clear');
  assert.equal(requestOptions.get(path).method,'DELETE');
});

test('host cards render scheduler accounting including retained cleanup reservations',()=>{
 const {ctx,element}=createDashboard();
 ctx.hostsWithAccounting=[{id:'h',name:'shared',state:'online',capacity:{cpuMillis:99000,memoryBytes:99*2**30},
   accounting:{capacity:{cpuMillis:8000,memoryBytes:8*2**30},reserved:{cpuMillis:3000,memoryBytes:3*2**30},activeWorkers:0,busyWorkers:0}}];
 vm.runInContext('renderHosts(hostsWithAccounting)',ctx);
 assert.match(element('hosts').innerHTML,/3 \/ 8 cores/);
 assert.match(element('hosts').innerHTML,/3 \/ 8 GiB/);
 assert.doesNotMatch(element('hosts').innerHTML,/99 cores/);
 vm.runInContext('delete hostsWithAccounting[0].accounting;renderHosts(hostsWithAccounting)',ctx);
 assert.match(element('hosts').innerHTML,/unknown \/ 99 cores/);
});

test('host cards separate physical, effective and reserved CPU',()=>{
 const {ctx,element}=createDashboard();
 const card=(host,accounting)=>{
   ctx.overcommitHosts=[{id:'h',name:'compute',state:'online',...host,accounting:{capacity:{cpuMillis:32000,memoryBytes:2**30},
     reserved:{cpuMillis:35000,memoryBytes:0},...accounting}}];
   vm.runInContext('renderHosts(overcommitHosts)',ctx);
   return element('hosts').innerHTML;
 };
 let html=card({cpuOvercommitPercent:125,cpuBusyPercent:0},{cpuOvercommitPercent:125,effectiveCpuMillis:40000,cpuOvercommitState:'active'});
 assert.match(html,/35 \/ 32 cores · Effective CPU: 40 cores \(1\.25× overcommit, active\) · Machine CPU use: 0%/);
 assert.match(html,/data-host-cpu-overcommit-input="h"[^>]*value="1\.25"/);
 html=card({cpuOvercommitPercent:125},{cpuOvercommitPercent:125,effectiveCpuMillis:32000,cpuOvercommitState:'saturated'});
 assert.match(html,/Effective CPU: 32 cores \(1\.25× overcommit, paused: the machine is busy/);
 html=card({cpuOvercommitPercent:125},{cpuOvercommitPercent:125,effectiveCpuMillis:32000,cpuOvercommitState:'no_telemetry'});
 assert.match(html,/not reporting CPU use/);
 html=card({cpuOvercommitPercent:125},{cpuOvercommitPercent:100,effectiveCpuMillis:32000,cpuOvercommitState:'off'});
 assert.match(html,/1\.25× has no effect: another agent/);
 html=card({},{});
 assert.doesNotMatch(html,/Effective CPU|has no effect/);
 assert.match(html,/data-host-cpu-overcommit-input="h"[^>]*value="1"/);
 assert.equal(vm.runInContext('reservedCPU({reserved:{cpuMillis:35000},capacity:{cpuMillis:32000},effectiveCpuMillis:40000})',ctx),'35 / 32 cores (40 with overcommit)');
 assert.equal(vm.runInContext('reservedCPU({reserved:{cpuMillis:5000},capacity:{cpuMillis:32000},effectiveCpuMillis:32000})',ctx),'5 / 32 cores');
});

test('saving CPU overcommit sends a percentage and refuses values outside 1 to 2',async()=>{
 const {ctx,element,requestOptions}=createDashboard();
 const route='/api/v1/hosts/h1/cpu-overcommit';
 vm.runInContext('refresh=async()=>{};hostCPUOvercommitDrafts.set("h1","1.15")',ctx);
 let value='';
 element('hosts').querySelector=()=>({value});
 for(value of ['2.5','0.9','abc']){
   await vm.runInContext(`saveHostCPUOvercommit({dataset:{hostCpuOvercommit:'h1'},disabled:false})`,ctx);
   assert.equal(requestOptions.has(route),false,value);
 }
 value='1.15';
 await vm.runInContext(`saveHostCPUOvercommit({dataset:{hostCpuOvercommit:'h1'},disabled:false})`,ctx);
 assert.equal(requestOptions.get(route).method,'PUT');
 assert.deepEqual(JSON.parse(requestOptions.get(route).body),{cpuOvercommitPercent:115});
 assert.equal(vm.runInContext('hostCPUOvercommitDrafts.size',ctx),0);
});

test('worker reservation labels use backend resources and preserve unknown data',()=>{
 const {ctx,element}=createDashboard();
 ctx.accountedWorker={id:'w',state:'busy',resources:{cpuMillis:2000,memoryBytes:2**30},reservedResources:{cpuMillis:3000,memoryBytes:3*2**30}};
 assert.match(vm.runInContext('allocatedCPUText(accountedWorker)',ctx),/3 cores host reserve/);
 vm.runInContext('renderActiveRunners([accountedWorker],new Map(),new Map(),new Map())',ctx);
 assert.match(element('active-runner-summary').textContent,/3 cores/);
 vm.runInContext('delete accountedWorker.reservedResources;renderActiveRunners([accountedWorker],new Map(),new Map(),new Map())',ctx);
 assert.match(element('active-runner-summary').textContent,/reservations unavailable/);
});

test('format feature can run independently without a DOM or dashboard state',()=>{
 const ctx=vm.createContext({Date,Number,Map,Set});
 vm.runInContext(fs.readFileSync(require('node:path').join(__dirname,'dashboard/format.js'),'utf8'),ctx);
 assert.equal(vm.runInContext('esc("<script>&\\\"")',ctx),'&lt;script&gt;&amp;&quot;');
 assert.equal(vm.runInContext('gib(1073741824)',ctx),1);
 assert.equal(vm.runInContext('cpuCores(2500)',ctx),2.5);
 assert.equal(vm.runInContext('fmtTime("0001-01-01T00:00:00Z")',ctx),'—');
});

test('host cards show the Docker audit warning only for suspected leaks',()=>{
  const {ctx,element}=createDashboard();
  ctx.auditHosts=[
    {id:'suspected',name:'Docker host',provider:'docker',state:'online',
      resourceAuditVerdict:'leaks suspected',resourceAuditReason:'Found 2 dangling volumes <unattributed>'},
    {id:'stale',name:'Old audit',provider:'docker',state:'online',resourceAuditVerdict:'stale or unavailable'},
    {id:'clean',name:'Clean audit',provider:'docker',state:'online',resourceAuditVerdict:'clean'},
    {id:'missing',name:'Other host',provider:'docker',state:'online'}
  ];
  vm.runInContext('renderHosts(auditHosts)',ctx);
  const html=element('hosts').innerHTML;
  assert.equal((html.match(/Docker leaks suspected/g)||[]).length,1);
  assert.match(html,/data-host-id="suspected"[^]*?<span class="badge warn" title="Found 2 dangling volumes &lt;unattributed&gt;">Docker leaks suspected<\/span>/);
});

test('Compose and TrueNAS managed agents point to their redeploy path instead of Update agent',()=>{
  const {ctx,element}=createDashboard();
  ctx.demoHosts=[
    {id:'h-truenas',name:'truenas-docker',provider:'docker',state:'online',systemTags:{'agent.deployment':'truenas-app'},tags:{}},
    {id:'h-compose',name:'lab',provider:'docker',state:'online',tags:{'agent.deployment':'compose'}},
    {id:'h-standalone',name:'compute',provider:'docker',state:'online',tags:{'agent.deployment':'standalone'}}
  ];
  vm.runInContext('renderHosts(demoHosts,[],new Map())',ctx);
  const html=element('hosts').innerHTML;
  assert.doesNotMatch(html,/data-host-update-check="h-truenas"/);
  assert.doesNotMatch(html,/data-host-update-check="h-compose"/);
  assert.match(html,/data-host-update-check="h-standalone"/);
  assert.match(html,/redeploying that app/);
  assert.match(html,/docker compose pull agent/);
});

test('fleet versions mark hosts behind the control plane revision',()=>{
  const {ctx,element}=createDashboard();
  ctx.demoHosts=[
    {id:'h-old',name:'compute',provider:'docker',state:'online',agentVersion:'f8517937'+'0'.repeat(32),tags:{}},
    {id:'h-new',name:'truenas-docker',provider:'docker',state:'online',agentVersion:'a'.repeat(40),tags:{}}
  ];
  ctx.demoVersions={agents:{controlPlaneRevision:'a'.repeat(40),comparable:true,outdatedHosts:1,hosts:[
    {hostId:'h-old',name:'compute',agentVersion:'f8517937'+'0'.repeat(32),status:'outdated',updatePath:'one-click'},
    {hostId:'h-new',name:'truenas-docker',agentVersion:'a'.repeat(40),status:'current',updatePath:'truenas-app-redeploy'}
  ]}};
  vm.runInContext('snapshot.versions=demoVersions;renderHosts(demoHosts,[],new Map())',ctx);
  const html=element('hosts').innerHTML;
  assert.match(html,/Agents behind the control plane/);
  assert.match(html,/compute \(<code>f8517937<\/code>, Update agent\)/);
  assert.equal((html.match(/Agent outdated/g)||[]).length,1);
  assert.doesNotMatch(html,/Different agent revisions/);
});

test('hosts view lists runner versions and warns about old ones',()=>{
  const {ctx,element}=createDashboard();
  const render=runners=>{
    ctx.demoRunners=runners;
    vm.runInContext('snapshot.versions={runners:demoRunners};renderHosts([{id:"h",name:"h",provider:"docker",state:"online",tags:{}}],[],new Map())',ctx);
    return element('hosts').innerHTML;
  };
  const html=render({checkEnabled:true,checkedAt:'2026-12-26T08:00:00Z',pools:[
    {image:'ghcr.io/actions/actions-runner:2.337.0',poolIds:['a'],pools:['linux <b>'],version:'2.337.0',releasedAt:'2026-08-26T00:00:00Z',ageDays:122,latestVersion:'2.339.1',supportEndsAt:'2026-12-25T15:32:22Z',status:'refused'},
    {image:'custom:1',poolIds:['b'],pools:['gpu'],version:'2.338.0',releasedAt:'2026-10-06T00:00:00Z',ageDays:81,latestVersion:'2.339.1',supportEndsAt:'2027-01-04T16:53:28Z',supportEndsEstimated:true,status:'ending'},
    {image:'custom:2',poolIds:['c'],pools:['new'],version:'2.339.1',releasedAt:'2026-12-16T00:00:00Z',ageDays:10,latestVersion:'2.339.1',status:'current'},
    {poolIds:['d'],pools:['native'],status:'unknown'},
    {poolIds:['e'],pools:['mac'],host:'lab <i>',version:'2.337.0',latestVersion:'2.339.1',status:'refused'}
  ]});
  assert.match(html,/GitHub refuses runner version 2\.337\.0<\/strong>: linux &lt;b&gt;\. Update the runner image to version 2\.339\.1\./);
  assert.match(html,/GitHub support may end soon for runner version 2\.338\.0<\/strong> \(about /);
  assert.equal((html.match(/resource-note warn/g)||[]).length,3);
  assert.match(html,/mac\. Update the runner on host lab &lt;i&gt; to version 2\.339\.1\./);
  assert.match(html,/2\.337\.0 \(from host lab &lt;i&gt;\)/);
  assert.match(html,/Support may end soon<\/td>/);
  assert.match(html,/Runner versions \(5\)/);
  assert.match(html,/<td>new<\/td><td>2\.339\.1<\/td><td>10 days<\/td><td>2\.339\.1<\/td><td>—<\/td><td>Up to date<\/td>/);
  assert.match(html,/<td>native<\/td><td>Unknown \(from the host\)<\/td><td>—<\/td>/);
  assert.match(html,/Releases checked /);
  assert.match(render({checkEnabled:false,pools:[{poolIds:['a'],pools:['a'],status:'unknown'}]}),/check for new runner versions is off/);
  assert.doesNotMatch(render({checkEnabled:true,pools:[]}),/Runner versions/);
});

test('accepting the shared-machine suggestion lets the server choose the domain',async()=>{
  const route='/api/v1/hosts/shared-machines/sm-1/placement-domain';
  for(const [answer,expected] of [['machine-abc',{}],[' my-box ',{placementDomainId:'my-box'}]]){
    const {ctx,requestOptions}=createDashboard({[route]:{groupId:'sm-1',placementDomainId:'machine-abc',updatedHostIds:['h1','h2']}});
    ctx.window.prompt=()=>answer;
    ctx.button={dataset:{hostSharedMachine:'sm-1',hostSharedMachineDomain:'machine-abc'},disabled:false};
    await vm.runInContext('assignSharedMachineDomain(button)',ctx);
    const options=requestOptions.get(route);
    assert.equal(options?.method,'POST');
    assert.deepEqual(JSON.parse(options.body),expected);
  }
});

test('draining agent update offers an explicit force that confirms the active worker count',async()=>{
  const id='host-compute';
  const route='/api/v1/hosts/'+id+'/update-agent';
  const preflight='/api/v1/hosts/'+id+'/agent-update-preflight';
  const operation={hostId:id,operationId:'update-abc',state:'draining',step:'waiting-for-workers',targetRevision:'b'.repeat(40)};
  const {ctx,element,calls,requestOptions}=createDashboard({
    [preflight]:{hostId:id,activeWorkers:2,canUpdate:false,blockers:[]},
    [route]:{operation,reused:true,cancelledWorkers:2}
  });
  ctx.demoHost={id,name:'compute',provider:'docker',state:'draining',tags:{'agent.deployment':'standalone'}};
  vm.runInContext('snapshot.hosts=[demoHost];snapshot.workers=[];snapshot.pools=[];hostUpdateOperations.set("host-compute",'+JSON.stringify(operation)+');renderHosts(snapshot.hosts,[],new Map())',ctx);
  assert.match(element('hosts').innerHTML,/data-host-update-force="host-compute"/);
  ctx.forceButton={dataset:{hostUpdateForce:id},disabled:false};
  await vm.runInContext('forceHostAgentUpdate(forceButton)',ctx);
  assert.ok(calls.includes(preflight));
  const options=requestOptions.get(route);
  assert.equal(options?.method,'POST');
  assert.deepEqual(JSON.parse(options.body),{force:true,confirmActiveWorkers:2});
});

function deferred(){
  let resolve,reject;
  const promise=new Promise((res,rej)=>{resolve=res;reject=rej});
  return {promise,resolve,reject};
}

async function flushMicrotasks(){
  await new Promise(resolve=>setTimeout(resolve,5));
}

test('j() aborts hung requests on timeout and respects caller AbortSignal',async()=>{
  let capturedSignal=null;
  const {ctx,calls}=createDashboard({
    '/api/v1/hung':(_path,opts)=>{
      capturedSignal=opts.signal;
      return new Promise(()=>{});
    },
    '/api/v1/slow-body':()=>({
      ok:true,
      text:()=>new Promise(()=>{})
    }),
    '/api/v1/fast':{ok:true}
  });
  // Override fetch for /api/v1/slow-body to return a raw hanging response body.
  const baseFetch=ctx.fetch;
  ctx.fetch=async(path,opts={})=>{
    if(path==='/api/v1/slow-body'){
      calls.push(path);
      return {ok:true,status:200,text:()=>new Promise(()=>{})};
    }
    return baseFetch(path,opts);
  };
  await assert.rejects(
    vm.runInContext("j('/api/v1/hung',{timeoutMs:25})",ctx),
    /request timed out/
  );
  assert.equal(capturedSignal?.aborted,true);
  await assert.rejects(
    vm.runInContext("j('/api/v1/slow-body',{timeoutMs:25})",ctx),
    /request timed out/
  );
  // Mutating actions get no default deadline; only reads are bounded.
  const slowFetch=ctx.fetch;
  ctx.fetch=async(path,opts={})=>{
    if(path==='/api/v1/slow-post')return new Promise(resolve=>setTimeout(()=>resolve({ok:true,status:200,text:async()=>'{"done":true}'}),60));
    return slowFetch(path,opts);
  };
  vm.runInContext('defaultRequestTimeoutMs=20',ctx);
  assert.deepEqual(JSON.parse(JSON.stringify(await vm.runInContext("j('/api/v1/slow-post',{method:'POST'})",ctx))),{done:true});
  await assert.rejects(vm.runInContext("j('/api/v1/hung')",ctx),/request timed out/);
  vm.runInContext('defaultRequestTimeoutMs=15000',ctx);
  ctx.callerController=new AbortController();
  const cancelledPromise=vm.runInContext("j('/api/v1/hung',{signal:callerController.signal,timeoutMs:5000})",ctx);
  await flushMicrotasks();
  ctx.callerController.abort(new Error('caller cancelled'));
  await assert.rejects(cancelledPromise,/caller cancelled/);
  const preAborted=new AbortController();
  preAborted.abort(new Error('already aborted'));
  ctx.preAborted=preAborted;
  const callsBefore=calls.length;
  await assert.rejects(
    vm.runInContext("j('/api/v1/fast',{signal:preAborted.signal})",ctx),
    /already aborted/
  );
  assert.equal(calls.length,callsBefore);
});

test('progressive refresh renders core sections immediately without waiting for slow secondary or audit endpoints',async()=>{
  const auditGate=deferred();
  const recGate=deferred();
  const effGate=deferred();
  const latGate=deferred();
  const pool={id:'p1',scope:{kind:'repository',owner:'acme',repository:'repo'},maxConcurrency:4,githubInstallationId:12};
  const {ctx,element,calls}=createDashboard({
    '/api/v1/hosts':[{id:'h1',name:'fast-box',state:'online',priority:0,userTags:{}}],
    '/api/v1/pools':[pool],
    '/api/v1/audit?limit=12':()=>auditGate.promise,
    '/api/v1/pools/recommendations':()=>recGate.promise,
    '/api/v1/repositories/acme/repo/ci-efficiency?window=30d':()=>effGate.promise,
    '/api/v1/latency?window=30d':()=>latGate.promise,
    '/api/v1/deployer/status':{available:false,detail:'Not installed'}
  });
  const pending=vm.runInContext('refresh()',ctx);
  await flushMicrotasks();

  // Core fleet sections render immediately, and secondary fetches have already started off pools/root.
  assert.match(element('hosts').innerHTML,/fast-box/);
  assert.match(element('pools').innerHTML,/acme\/repo/);
  assert.match(element('fleet-overview').innerHTML,/Listeners ready/);
  assert.ok(calls.includes('/api/v1/pools/recommendations'));
  assert.ok(calls.includes('/api/v1/repositories/acme/repo/ci-efficiency?window=30d'));
  assert.ok(calls.includes('/api/v1/latency?window=30d'));

  // Freshness stays Refreshing and refreshInFlight prevents stacked cycles until everything settles.
  assert.equal(element('data-freshness').textContent,'Refreshing…');
  assert.equal(element('refresh-now').disabled,true);
  assert.equal(vm.runInContext('refreshInFlight',ctx),true);
  await vm.runInContext('refresh()',ctx);
  assert.equal(vm.runInContext('refreshPending',ctx),true);
  assert.equal(calls.filter(c=>c==='/api/v1/hosts').length,1);

  recGate.resolve({p1:{capacity:{activeWorkers:1,busyWorkers:0,additionalWorkers:3,bottleneck:'none'}}});
  await flushMicrotasks();
  assert.match(element('pools').innerHTML,/1 \/ 4/);

  effGate.resolve({jobs:4,coverage:{validationIdentityJobs:4},waste:{provablyAvoidablePercent:12}});
  latGate.resolve({pools:[{poolId:'p1',poolName:'acme/repo',windows:{'30d':{startedJobs:3,completeJobs:3,queueToStart:{samples:3,p50Seconds:5,p90Seconds:9,p99Seconds:12}}}}]});
  auditGate.resolve([{createdAt:'2026-12-03T12:00:00Z',actor:'github:<octo>',action:'pool.create',result:'ok',safeDetail:'created'}]);
  await pending;
  await flushMicrotasks();

  assert.match(element('ci-efficiency').innerHTML,/acme\/repo/);
  assert.match(element('queue-latency').innerHTML,/acme\/repo/);
  assert.match(element('audit').innerHTML,/pool\.create/);
  assert.match(element('audit').innerHTML,/<th>Who<\/th>.*<td>github:&lt;octo&gt;<\/td>/);
  assert.match(element('data-freshness').textContent,/^Updated · /);
  assert.equal(element('refresh-now').disabled,false);
  assert.equal(vm.runInContext('refreshInFlight',ctx),false);
  // Coalesced pending refresh ran after the first cycle completed.
  assert.equal(calls.filter(c=>c==='/api/v1/hosts').length,2);
});

test('hung endpoint times out without blocking core UI and reports partial update',async()=>{
  const {ctx,element}=createDashboard({
    '/api/v1/hosts':[{id:'h1',name:'live-box',state:'online',priority:0,userTags:{}}],
    '/api/v1/pools':[{id:'p1',scope:{kind:'repository',owner:'acme',repository:'repo'},maxConcurrency:2,githubInstallationId:12}],
    '/api/v1/latency?window=30d':()=>new Promise(()=>{}),
    '/api/v1/deployer/status':{available:false,detail:'Not installed'}
  });
  vm.runInContext('defaultRequestTimeoutMs=30',ctx);
  const pending=vm.runInContext('refresh()',ctx);
  await flushMicrotasks();
  assert.match(element('hosts').innerHTML,/live-box/);
  assert.equal(element('data-freshness').textContent,'Refreshing…');
  await pending;
  assert.match(element('data-freshness').textContent,/^Partial update · /);
  assert.match(element('fleet-data-warning').textContent,/queue latency unavailable/);
  assert.equal(vm.runInContext('refreshInFlight',ctx),false);
});

test('stale refresh generation and mid-flight identity change discard late responses',async()=>{
  const hostGate=deferred();
  const latGate=deferred();
  let hostName='old-box';
  let latName='Old Pool';
  let useDeferred=true;
  const {ctx,element}=createDashboard({
    '/api/v1/hosts':()=>useDeferred?hostGate.promise:[{id:'new-h',name:hostName,state:'online',priority:0,userTags:{}}],
    '/api/v1/latency?window=30d':()=>useDeferred?latGate.promise:{pools:[{poolId:'p1',poolName:latName,windows:{'30d':{startedJobs:2,completeJobs:2,queueToStart:{samples:2,p50Seconds:1,p90Seconds:2,p99Seconds:3}}}}]},
    '/api/v1/deployer/status':{available:false,detail:'Not installed'}
  });
  const first=vm.runInContext('refresh()',ctx);
  await flushMicrotasks();

  // Supersede with a newer cycle and let it finish first.
  useDeferred=false;
  hostName='new-box';
  latName='New Pool';
  vm.runInContext('refreshInFlight=false',ctx);
  await vm.runInContext('refresh(true)',ctx);
  assert.match(element('hosts').innerHTML,/new-box/);
  assert.match(element('queue-latency').innerHTML,/New Pool/);

  // Late arrival from stale generation must be discarded.
  hostGate.resolve([{id:'old-h',name:'old-box',state:'online',priority:0,userTags:{}}]);
  latGate.resolve({pools:[{poolId:'p1',poolName:'Old Pool',windows:{'30d':{startedJobs:1,completeJobs:1,queueToStart:{samples:1,p50Seconds:9,p90Seconds:9,p99Seconds:9}}}}]});
  await first;
  assert.match(element('hosts').innerHTML,/new-box/);
  assert.doesNotMatch(element('hosts').innerHTML,/old-box/);
  assert.match(element('queue-latency').innerHTML,/New Pool/);
  assert.doesNotMatch(element('queue-latency').innerHTML,/Old Pool/);
  assert.equal(vm.runInContext('snapshot.hosts[0].id',ctx),'new-h');

  // Mid-flight token identity change aborts the active cycle and discards its results.
  const tokenHostGate=deferred();
  let capturedSignal=null;
  const tokenDash=createDashboard({
    '/auth/github/status':{enabled:false,authenticated:false},
    '/api/v1/hosts':(_path,opts)=>{
      if(opts.headers.authorization==='Bearer token-a'){
        capturedSignal=opts.signal;
        return tokenHostGate.promise;
      }
      return [{id:'h-b',name:'token-b-box',state:'online',priority:0,userTags:{}}];
    },
    '/api/v1/deployer/status':{available:false,detail:'Not installed'}
  });
  tokenDash.element('apitoken').value='token-a';
  const cycleA=vm.runInContext('refresh()',tokenDash.ctx);
  await flushMicrotasks();
  tokenDash.element('apitoken').value='token-b';
  tokenDash.element('apitoken').handlers.input();
  assert.equal(capturedSignal?.aborted,false); // Not while it is being typed.
  tokenDash.element('apitoken').handlers.change();
  assert.equal(capturedSignal?.aborted,true);
  tokenHostGate.resolve([{id:'h-a',name:'token-a-box',state:'online',priority:0,userTags:{}}]);
  await cycleA;
  await flushMicrotasks();
  assert.match(tokenDash.element('hosts').innerHTML,/token-b-box/);
  assert.doesNotMatch(tokenDash.element('hosts').innerHTML,/token-a-box/);
});

test('loadAuth caches status across 10s cycles for 60s and resets on force refresh or logout',async()=>{
  let authState={enabled:true,authenticated:true,csrf:'csrf',user:'tester'};
  const {ctx,element,calls}=createDashboard({
    '/auth/github/status':()=>authState,
    '/api/v1/hosts':[{id:'h1',name:'box',state:'online',priority:0,userTags:{}}],
    '/api/v1/deployer/status':{available:false,detail:'Not installed'},
    '/auth/logout':{ok:true}
  });
  await vm.runInContext('refresh()',ctx);
  assert.equal(calls.filter(c=>c==='/auth/github/status').length,1);
  await vm.runInContext('refresh()',ctx);
  assert.equal(calls.filter(c=>c==='/auth/github/status').length,1);
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(calls.filter(c=>c==='/auth/github/status').length,2);

  element('apitoken').value='';
  authState={enabled:true,authenticated:false,csrf:''};
  await vm.runInContext('logout()',ctx);
  assert.ok(calls.includes('/auth/logout'));
  assert.equal(calls.filter(c=>c==='/auth/github/status').length,3);
  assert.equal(element('data-freshness').textContent,'Sign in required');
});

test('switching tokens under one GitHub session drops sections the new credential cannot read',async()=>{
  let deployer={available:true,healthy:true,detail:'admin-only detail'};
  const {ctx,element}=createDashboard({
    '/api/v1/deployer/status':()=>deployer
  });
  element('apitoken').value='admin-token';
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(vm.runInContext('snapshot.deployer.detail',ctx),'admin-only detail');
  const adminIdentity=vm.runInContext('currentDashboardIdentity()',ctx);
  element('apitoken').value='viewer-token';
  assert.notEqual(vm.runInContext('currentDashboardIdentity()',ctx),adminIdentity);
  const denied=new Error('forbidden');denied.status=403;denied.response={error:'deployer configuration requires admin access'};
  deployer=denied;
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(vm.runInContext("Object.hasOwn(snapshot,'deployer')",ctx),false);
  assert.doesNotMatch(element('deployer-status').innerHTML,/admin-only detail/);
});

test('app discovery discards a response that arrives after the credential changes',async()=>{
  const gate=deferred();
  const {ctx,element}=createDashboard({'/api/v1/deployer/apps':()=>gate.promise});
  element('apitoken').value='first-token';
  vm.runInContext("auth={enabled:true,authenticated:false}",ctx);
  const loading=vm.runInContext('loadManagedDeployerApps(true)',ctx);
  await flushMicrotasks();
  element('apitoken').value='';
  element('deployer-apps-list').textContent='Sign in to manage TrueNAS apps.';
  gate.resolve({apps:[{name:'secret-app',state:'RUNNING'}]});
  await loading;
  assert.equal(element('deployer-apps-list').textContent,'Sign in to manage TrueNAS apps.');
  assert.doesNotMatch(element('deployer-apps-list').innerHTML,/secret-app/);
});

test('shared #activity links and nav section hashes select the same dashboard page',()=>{
  const {ctx}=createDashboard();
  ctx.navLinks=['overview','activity'].map(page=>({dataset:{page},getAttribute:()=>'#'+page+'-section'}));
  assert.equal(vm.runInContext("dashboardPageFromHash('#activity',navLinks)",ctx),'activity');
  assert.equal(vm.runInContext("dashboardPageFromHash('#activity-section',navLinks)",ctx),'activity');
  assert.equal(vm.runInContext("dashboardPageFromHash('#unknown',navLinks)",ctx),'overview');
  assert.equal(vm.runInContext("dashboardPageFromHash('',navLinks)",ctx),'overview');
});

test('a worker whose cleanup keeps failing stands out from routine cleanup',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("renderActiveRunners([{id:'a',state:'cleanup_pending',cleanupOutcome:'failed'},{id:'b',state:'cleanup_pending'},{id:'c',state:'cleanup_pending',cleanupOutcome:'unverified'}],new Map(),new Map(),new Map())",ctx);
  const html=element('active-runners').innerHTML;
  assert.match(html,/state-warn" title="cleanup_pending">cleanup failing, retrying</);
  assert.match(html,/state-neutral" title="cleanup_pending">cleaning up</);
  assert.match(html,/state-warn" title="cleanup_pending">cleanup not confirmed</);
});

test('a running job whose name is not known yet does not look like it is starting',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("renderActiveRunners([{id:'a',state:'busy'},{id:'b',state:'registering'}],new Map(),new Map(),new Map())",ctx);
  const html=element('active-runners').innerHTML;
  assert.match(html,/data-label="Repository"/);
  assert.match(html,/data-label="Age"/);
  assert.match(html,/name not received yet/);
  assert.equal(html.match(/>startup</g).length,1);
});

test('worker state pills keep the state text visible, escape it, and pick a tone',()=>{
  const {ctx}=createDashboard();
  const pill=state=>vm.runInContext('statePill('+JSON.stringify(state)+')',ctx);
  assert.match(pill('busy'),/state-live">busy</);
  assert.match(pill('failed'),/state-bad">failed</);
  assert.match(pill('succeeded'),/state-good">succeeded</);
  assert.match(pill('cleanup_pending'),/state-neutral" title="cleanup_pending">cleaning up</);
  assert.match(pill('registering'),/state-neutral" title="registering">connecting to GitHub</);
  assert.match(pill('stale'),/state-warn">stale</);
  assert.match(pill('<b>odd</b>'),/state-neutral">&lt;b&gt;odd&lt;\/b&gt;</);
  assert.match(pill(''),/>unknown</);
});

test('signed-out placeholders offer GitHub sign-in or the API token path',()=>{
  const {ctx}=createDashboard();
  vm.runInContext("auth={enabled:true,authenticated:false}",ctx);
  assert.match(vm.runInContext("signInPrompt('Sign in to view.',true)",ctx),/href="\/auth\/github\/login">Sign in with GitHub/);
  vm.runInContext("auth={enabled:false,authenticated:false}",ctx);
  const tokenPrompt=vm.runInContext("signInPrompt('Sign in to view.')",ctx);
  assert.match(tokenPrompt,/href="#repositories-section">Use an API token/);
  assert.doesNotMatch(tokenPrompt,/auth\/github\/login/);
});

test('pool diagnosis is quiet without a blocker and highlighted with one',()=>{
  const {ctx,element}=createDashboard();
  ctx.diagPools=[
    {id:'ok',scaleSetName:'runnerhub',scope:{kind:'repository',owner:'acme',repository:'ok'},maxConcurrency:2,resources:{}},
    {id:'bad',scaleSetName:'runnerhub',scope:{kind:'repository',owner:'acme',repository:'bad'},maxConcurrency:2,resources:{}}
  ];
  vm.runInContext(`renderPools(diagPools,[{poolId:'ok',state:'ready'},{poolId:'bad',state:'error',detail:'Runner group <denied>'}],[],
    new Map([['ok',{capacity:{activeWorkers:0,additionalWorkers:2}}],['bad',{capacity:{activeWorkers:0,additionalWorkers:2}}]]))`,ctx);
  const html=element('pools').innerHTML;
  assert.match(html,/<td class="pool-diagnosis"><span class="muted" title="No known host eligibility blocker">None known<\/span>/);
  assert.match(html,/<td class="pool-diagnosis has-blocker">Runner group &lt;denied&gt;<\/td>/);
});

test('organization pools expand only to their explicit allowlist in queue and onboarding views',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`auth={authenticated:true};snapshot.repos=[
    {fullName:'acme/app',private:true},{fullName:'acme/api',private:true},{fullName:'acme/open',private:false},{fullName:'acme/unlisted',private:true}];
    snapshot.pools=[
    {id:'org',scope:{kind:'organization',owner:'acme'},githubInstallationId:7,allowedRepositories:['acme/app','acme/api','acme/open','other/app']},
    {id:'empty',scope:{kind:'organization',owner:'acme'},githubInstallationId:7,allowedRepositories:[]},
    {id:'off',scope:{kind:'organization',owner:'acme'},githubInstallationId:7,scaleSetDisabled:true,allowedRepositories:['acme/unlisted']}]`,ctx);
  assert.deepEqual(JSON.parse(JSON.stringify(vm.runInContext('eligibleQueueRepositories()',ctx))),['acme/api','acme/app']);
  assert.deepEqual(JSON.parse(JSON.stringify(vm.runInContext(`orgPoolRepositories({scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/app','ACME/App']})`,ctx))),['acme/app','ACME/App']);
  assert.deepEqual(vm.runInContext(`orgPoolRepositories({scope:{kind:'organization',owner:'acme'}}).length`,ctx),0);
  assert.equal(element('pools')!==undefined,true);
});

test('pools table shows org eligible repository count and ambiguous routing',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`renderPools([{id:'org',scope:{kind:'organization',owner:'acme'},scaleSetName:'shared',maxConcurrency:2,allowedRepositories:['acme/app','acme/api']},
    {id:'empty',scope:{kind:'organization',owner:'acme'},scaleSetName:'none',maxConcurrency:1}],[],
    [{poolId:'org',routingConflicts:['acme/app']}],new Map())`,ctx);
  const html=element('pools').innerHTML;
  assert.match(html,/acme <span class="muted">\(2 eligible repositories\)<\/span>/);
  assert.match(html,/acme <span class="muted">\(0 eligible repositories\)<\/span>/);
  assert.match(html,/Ambiguous routing:<\/strong> acme\/app/);
});

test('pools table shows idle runners that a tightened network profile left behind',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`renderPools([{id:'p',scope:{kind:'repository',owner:'acme',repository:'app'},egressPolicy:'internet-only',maxConcurrency:2},
    {id:'q',scope:{kind:'repository',owner:'acme',repository:'api'},maxConcurrency:2}],[],
    [{poolId:'p',outdatedEgressWorkers:['w1','w2']},{poolId:'q'}],new Map())`,ctx);
  const html=element('pools').innerHTML;
  assert.match(html,/2 idle runners still have the previous, less strict network access.*update the runnerhub-scaleset image/);
  assert.equal(html.match(/less strict network access/g).length,1);
});

test('pools table shows why a repository has no GitHub ID',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`renderPools([{id:'p',scope:{kind:'repository',owner:'acme',repository:'app'},maxConcurrency:2}],[],
    [{poolId:'p',repositoryNote:'acme/app: <b>could not read'}],new Map())`,ctx);
  assert.match(element('pools').innerHTML,/acme\/app: &lt;b&gt;could not read\./);
});

test('connecting shows the notice about a lost network restriction',async()=>{
  const {ctx}=createDashboard({'/api/v1/github/connect':{notice:'Check the network access'},'/api/v1/pools/p/resources':{notice:'Check the network access'}});
  const messages=[];
  ctx.captured=messages;
  const fields={cpu:'1',memory:'2',disk:'20',concurrency:'1',isolation:'container-trusted'};
  const panel={querySelector:q=>{const m=/"(\w+)"/.exec(q);return {value:fields[m?.[1]]??'',checked:false,dataset:{}}},querySelectorAll:()=>[]};
  ctx.button={dataset:{resourceAction:'connect',repo:'acme/new',installation:'7'},closest:()=>panel};
  await vm.runInContext("message=(text)=>captured.push(text);readEgress=()=>({});refresh=async()=>{};saveRepositoryResources(button)",ctx);
  assert.ok(messages.some(m=>/connection requested.*Check the network access\.$/.test(m)),messages.join('|'));
  ctx.button.dataset={resourceAction:'update',repo:'acme/new',poolId:'p'};
  await vm.runInContext('saveRepositoryResources(button)',ctx);
  assert.ok(messages.some(m=>/settings updated.*Check the network access\.$/.test(m)),messages.join('|'));
});

test('pools table warns about fork pull requests and says when it could not check',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext(`renderPools([{id:'p',scope:{kind:'repository',owner:'acme',repository:'app'},maxConcurrency:2},
    {id:'q',scope:{kind:'repository',owner:'acme',repository:'api'},maxConcurrency:2},
    {id:'r',scope:{kind:'repository',owner:'acme',repository:'web'},maxConcurrency:2}],[],
    [{poolId:'p',forkWorkflows:{allowed:['acme/app']}},{poolId:'q',forkWorkflows:{not_checked:['acme/api']}},{poolId:'r'}],new Map())`,ctx);
  const html=element('pools').innerHTML;
  assert.match(html,/Fork pull requests can run here:<\/strong> acme\/app/);
  assert.match(html,/Fork pull request setting not checked: acme\/api/);
  assert.equal(html.match(/Fork pull request/g).length,2);
});

test('onboarding verifies smoke jobs from a shared standard org pool but not a shared publisher',async()=>{
  const endpoint='/api/v1/workers/history?repository=acme%2Fapp&jobId=42&limit=100';
  const worker={repository:'acme/app',poolId:'org-std',jobId:'42',workflowRunId:7,
    jobName:'smoke',state:'deleted',jobResult:'success'};
  const {ctx,element}=createDashboard({[endpoint]:{items:[worker,{...worker,poolId:'org-pub'}]}});
  vm.runInContext(`auth.authenticated=true;
    snapshot.repos=[{fullName:'acme/app',private:true}];
    snapshot.pools=[{id:'org-std',githubInstallationId:7,scaleSetName:'runnerhub-org',isolation:'container-trusted',
      scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/app']}];`,ctx);
  element('smoke-job-url').value='https://github.com/acme/app/actions/runs/7/job/42';
  await vm.runInContext('verifySmokeJob()',ctx);
  assert.match(element('smoke-job-status').textContent,/Smoke job passed/);
  vm.runInContext(`snapshot.pools=[{id:'org-pub',githubInstallationId:7,scaleSetName:'runnerhub-org-publisher',isolation:'container-dind',
      scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/app']}];`,ctx);
  await vm.runInContext('verifySmokeJob()',ctx);
  assert.match(element('smoke-job-status').textContent,/connect the standard runner/);
});

test('pool warm settings show idle age and suppression and submit an admin PATCH',async()=>{
  const route='/api/v1/pools/pool%2Fid/resources';
  const {ctx,element,requestOptions}=createDashboard({[route]:{}});
  ctx.pool={id:'pool/id',minIdle:1,maxIdleAgeSeconds:600,maxConcurrency:3,
    scope:{kind:'repository',owner:'acme',repository:'app'}};
  ctx.recommendation={canEditWarmSettings:false,warmStatus:{warmBlockedReason:'Shared host is draining <test>'}};
  const markup=()=>vm.runInContext('poolWarmSettings(pool,recommendation)',ctx);
  assert.match(markup(),/Min idle 1 · Max idle age 600 s/);
  assert.match(markup(),/Shared host is draining &lt;test&gt;/);
  assert.doesNotMatch(markup(),/data-warm-pool/);
  ctx.recommendation.canEditWarmSettings=true;
  vm.runInContext('renderPools([pool],[],[],new Map([[pool.id,recommendation]]))',ctx);
  assert.match(element('pools').innerHTML,/class="secondary compact" data-warm-pool="pool\/id"/);
  vm.runInContext('refresh=async()=>{}',ctx);
  const answers=['0','0','2'];
  ctx.window.prompt=()=>answers.shift();
  await vm.runInContext("editPoolWarmSettings({warmPool:pool.id,minIdle:'1',maxIdleAge:'600',adaptiveMax:'0',maxConcurrency:'3'})",ctx);
  const request=requestOptions.get(route);
  assert.equal(request.method,'PATCH');
  assert.deepEqual(JSON.parse(request.body),{minIdle:0,maxIdleAgeSeconds:0,adaptiveWarmMax:2});
  assert.match(vm.runInContext('poolWarmSettings({},{})',ctx),/Min idle 0 · Max idle age off/);
  assert.match(vm.runInContext('poolWarmSettings({minIdle:4,maxConcurrency:6},{})',ctx),/Min idle 2 · Max idle age 1800 s/);
  assert.match(vm.runInContext('poolIdleReservationText({minIdle:4,maxConcurrency:6},{readyIdleWorkers:0})',ctx),/0 ready idle · target 2/);
  assert.match(vm.runInContext('poolWarmSettings({minIdle:4,maxConcurrency:1},{})',ctx),/Min idle 1 · Max idle age 1800 s/);
});

test('pools table explains the adaptive warm target and what the reserve did',()=>{
  const {ctx,element}=createDashboard();
  ctx.pool={id:'p',minIdle:0,adaptiveWarmMax:2,maxConcurrency:4,scope:{kind:'repository',owner:'acme',repository:'app'}};
  ctx.recommendation={capacity:{readyIdleWorkers:1,readyIdleReserved:{cpuMillis:2000,memoryBytes:2**30,diskBytes:0}},
    warmStatus:{maxIdleAgeSeconds:1800,warmTarget:1,adaptive:{target:1,cap:2,reason:'12 job arrivals <b>'}},
    warmUsage:{servedWarm:7,servedCold:3,servedUnknown:1,idleRunnerMinutes:61.6,estimatedSecondsSaved:90}};
  const render=()=>{vm.runInContext('renderPools([pool],[],[],new Map([[pool.id,recommendation]]))',ctx);return element('pools').innerHTML};
  const html=render();
  assert.match(html,/Adaptive target 1 of at most 2: 12 job arrivals &lt;b&gt;/);
  assert.match(html,/Last 24 h: 7 warm starts · 3 cold · 1 unknown · 62 idle runner-minutes · about 1\.5m of waiting saved/);
  assert.match(html,/1 ready idle · target 1 · 2 CPU/);
  assert.match(html,/class="pool-warm"/);
  for(const saved of [0,0.001,0.4,null]){
    ctx.recommendation.warmUsage.estimatedSecondsSaved=saved;
    assert.doesNotMatch(render(),/of waiting saved/);
  }
  delete ctx.recommendation.warmStatus.adaptive;
  delete ctx.recommendation.warmUsage;
  assert.doesNotMatch(render(),/Adaptive target|Last 24 h/);
});

test('pool warm settings refuse an adaptive maximum below the minimum idle',async()=>{
  const {ctx,requestOptions}=createDashboard();
  const answers=['2','0','1'];
  ctx.window.prompt=()=>answers.shift();
  await vm.runInContext("editPoolWarmSettings({warmPool:'p',minIdle:'0',maxIdleAge:'0',adaptiveMax:'0',maxConcurrency:'3'})",ctx);
  assert.equal(requestOptions.size,0);
});

test('pool admission weight defaults to 1, says when it is unused and submits an admin PATCH',async()=>{
  const route='/api/v1/pools/pool%2Fid/resources';
  const {ctx,element,requestOptions}=createDashboard({[route]:{}});
  ctx.pool={id:'pool/id',maxConcurrency:3,scope:{kind:'repository',owner:'acme',repository:'app'}};
  ctx.recommendation={canEditWarmSettings:false,admissionFairness:false};
  const markup=()=>vm.runInContext('poolAdmissionWeight(pool,recommendation)',ctx);
  assert.equal(markup(),'1');
  ctx.pool.admissionWeight=4;
  assert.match(markup(),/^4.*fair scheduling is off/);
  assert.doesNotMatch(markup(),/data-weight-pool/);
  ctx.recommendation={canEditWarmSettings:true,admissionFairness:true};
  assert.doesNotMatch(markup(),/fair scheduling is off/);
  vm.runInContext('renderPools([pool],[],[],new Map([[pool.id,recommendation]]))',ctx);
  assert.match(element('pools').innerHTML,/<th>Runners per turn<\/th>/);
  assert.match(element('pools').innerHTML,/class="secondary compact" data-weight-pool="pool\/id" data-weight="4" data-fairness="true"/);
  vm.runInContext('refresh=async()=>{}',ctx);
  const edit=async answer=>{ctx.window.prompt=()=>answer;await vm.runInContext("editPoolAdmissionWeight({weightPool:pool.id,weight:'4',fairness:'true'})",ctx)};
  for(const answer of [null,'','0','11','1.5'])await edit(answer);
  assert.equal(requestOptions.has(route),false);
  await edit('7');
  assert.equal(requestOptions.get(route).method,'PATCH');
  assert.deepEqual(JSON.parse(requestOptions.get(route).body),{admissionWeight:7});
});

test('pool forms show the network profile and send it only when it changes',()=>{
  const {ctx,element}=createDashboard();
  ctx.pool={id:'p1',name:'ci',scope:{owner:'acme',repository:'app'},resources:{cpuMillis:1000,memoryBytes:2**30},maxConcurrency:1,
    egressPolicy:'internet-only',egressAllow:['192.168.1.10:5000','<b>']};
  for(const editor of ["resourceEditor({fullName:'acme/app',installationId:42},pool)",
    "publisherEditor({fullName:'acme/app',installationId:42},pool,null,null,true,true)"]){
    const html=vm.runInContext(editor,ctx);
    assert.match(html,/<option value="internet-only" selected>/);
    assert.match(html,/value="192\.168\.1\.10:5000, &lt;b&gt;"/);
    assert.match(html,/newly created runners/);
  }
  assert.match(vm.runInContext("runnerProfileEditor({fullName:'acme/app'},[pool],true)",ctx),/network: internet-only \+ 192\.168\.1\.10:5000, &lt;b&gt;/);
  vm.runInContext('renderPools([pool],[],[],new Map())',ctx);
  assert.match(element('pools').innerHTML,/<td>internet-only \+ 192\.168\.1\.10:5000, &lt;b&gt;<\/td>/);
  assert.equal(vm.runInContext('poolEgressText({})',ctx),'open');

  const read=(saved,policy,allow)=>{
    const fields={policy:{value:policy},allow:{value:allow}};
    const box={dataset:{egressPolicy:saved.policy,egressAllow:saved.allow},querySelector:selector=>fields[/field="(\w+)"/.exec(selector)[1]]};
    ctx.panel={querySelector:()=>box};
    return JSON.parse(vm.runInContext('JSON.stringify(readEgress(panel))',ctx));
  };
  const restricted={policy:'internet-only',allow:'10.0.0.1:53'};
  assert.deepEqual(read({policy:'open',allow:''},'open',''),{});
  assert.deepEqual(read(restricted,'internet-only','10.0.0.1:53'),{});
  assert.deepEqual(read({policy:'',allow:''},'',''),{});
  assert.deepEqual(read({policy:'',allow:''},'open',''),{egressPolicy:'open'});
  assert.deepEqual(read(restricted,'open','10.0.0.1:53'),{egressPolicy:'open'});
  assert.deepEqual(read(restricted,'internet-only',''),{egressPolicy:'internet-only',egressAllow:[]});
  assert.deepEqual(read({policy:'open',allow:''},'internet-only','10.0.0.1:53, 10.1.0.0/16'),
    {egressPolicy:'internet-only',egressAllow:['10.0.0.1:53','10.1.0.0/16']});
});

test('Docker hosts show whether they can enforce internet-only networking',()=>{
  const {ctx}=createDashboard();
  const text=tags=>{ctx.host={systemTags:tags};return vm.runInContext('hostEgressText(host)',ctx)};
  assert.equal(text({'feature.egressInternetOnly':'true'}),'verified');
  assert.equal(text({'docker.egress-unavailable-reason':'iptables_not_found_on_host'}),'unavailable (iptables not found on host)');
  assert.match(text({'docker.egress-unavailable-reason':'not_checked'}),/^not checked \(runs when/);
  assert.match(text({}),/not reported/);
  const reason={'docker.egress-unavailable-reason':'iptables_rules_rejected'};
  assert.equal(text({...reason,'docker.egress-isolation':'unprotected'}),'isolation lost, workers may be unrestricted (iptables rules rejected)');
  assert.equal(text({...reason,'docker.egress-isolation':'workers_stopped'}),'isolation lost, workers stopped (iptables rules rejected)');
});

test('a Docker host without a free network says why it gets no isolated runners',()=>{
  const {ctx,element}=createDashboard();
  const render=(provider,systemTags)=>{
    ctx.hosts=[{id:'h',name:'h',state:'online',provider,systemTags,tags:{}}];
    vm.runInContext("renderHosts(hosts)",ctx);
    return element('hosts').innerHTML;
  };
  const full={'docker.worker-network-unavailable-reason':'docker_address_pools_exhausted'};
  assert.match(render('docker',full),/No new isolated runners: Docker has no free network \(docker address pools exhausted\)/);
  assert.match(render('docker',{'docker.worker-network-unavailable-reason':'docker_test_network_name_taken'}),/No new isolated runners: a Docker network that is not RunnerHub's/);
  assert.doesNotMatch(render('docker',{}),/No new isolated runners/);
  assert.doesNotMatch(render('process',full),/No new isolated runners/);
});

test('publisher with a missing mapping can be disabled even without a DinD host',async()=>{
  const {ctx,requestOptions}=createDashboard();
  ctx.publisher={id:'publisher',scaleSetName:'runnerhub-publisher'};
  const render=available=>vm.runInContext(
    "publisherEditor({fullName:'acme/repo',installationId:42},publisher,null,null,"+available+",true)",ctx);
  const html=render(false);
  assert.match(html,/Publisher runner · Mapping missing/);
  assert.doesNotMatch(html,/Publisher disabled/);
  assert.match(html,/data-publisher-action="enable"[^>]* disabled>/);
  assert.match(html,/data-publisher-action="disable"[^>]*data-installation="42">/);
  assert.match(render(true),/data-publisher-action="enable"[^>]*data-installation="42">/);
  ctx.saveButton={dataset:{publisherAction:'disable',installation:'42',repo:'acme/repo'},
    closest(){return {open:true}}};
  await vm.runInContext('savePublisher(saveButton)',ctx);
  const request=requestOptions.get('/api/v1/github/publisher');
  assert.deepEqual(JSON.parse(request.body),{installationId:42,repository:'acme/repo',enabled:false});
  ctx.publisher.scaleSetDisabled=true;
  assert.doesNotMatch(render(true),/Mapping missing|data-publisher-action="disable"/);
  assert.match(render(true),/Publisher disabled/);
});

test('queue pickup evidence groups all requested labels and freezes job age and pool state at inspection',async()=>{
  const now=Date.now();
  const at=seconds=>new Date(now-seconds*1000).toISOString();
  const endpoint='/api/v1/github/repositories/acme/app/queued-jobs';
  const {ctx,element,calls}=createDashboard({[endpoint]:{jobs:[
    {id:1,runId:51,status:'queued',labels:['runnerhub-linux'],createdAt:at(60)},
    {id:2,runId:52,status:'queued',labels:['RunnerHub-LINUX'],createdAt:at(300),url:'javascript:bad'},
    {id:3,runId:53,status:'queued',labels:['runnerhub-linux']},
    {id:4,runId:54,status:'queued',labels:['runnerhub-publisher'],createdAt:at(40)},
    {id:5,runId:55,status:'waiting',labels:['runnerhub'],createdAt:at(600)},
    {id:6,runId:56,status:'queued',labels:['runnerhub','<gpu>'],createdAt:at(-100)},
    {id:7,runId:57,status:'queued',labels:['runnerhub-missing']}
  ]}});
  const scope={kind:'repository',owner:'acme',repository:'app'};
  ctx.pools=[
    {id:'std',name:'Standard',scope,githubInstallationId:1,labels:['runnerhub']},
    {id:'org',name:'Shared <Linux>',scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/App'],
      githubInstallationId:1,scaleSetName:'runnerhub-linux',labels:['runnerhub-linux']},
    {id:'pub',name:'Publisher',scope,scaleSetName:'runnerhub-publisher'},
    {id:'off',name:'Shared publisher',scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/app'],
      scaleSetDisabled:true,scaleSetName:'runnerhub-publisher'},
    {id:'other',name:'Other repo',scope:{...scope,repository:'other'},labels:['runnerhub-linux']}
  ];
  ctx.heartbeat=at(10);
  vm.runInContext(`auth={authenticated:true};snapshot.repos=[{fullName:'acme/app',private:true}];
    snapshot.pools=pools;snapshot.scalesets=[{poolId:'org',state:'ready',updatedAt:heartbeat}];
    recommendationCache.at=Date.now();recommendationCache.value.set('org',{capacity:{additionalWorkers:2}})`,ctx);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  const html=element('github-queue-summary').innerHTML;
  assert.match(html,/3 × runnerhub-linux/);
  assert.match(html,/github.com\/acme\/app\/actions\/runs\/52\/job\/2/);
  assert.match(html,/Oldest known age 5m/);
  assert.match(html,/1 without age/);
  assert.match(html,/Shared &lt;Linux&gt; · listener ready · spare capacity reported/);
  assert.match(html,/Publisher · installation mapping missing/);
  assert.match(html,/Shared publisher · disabled/);
  assert.match(html,/Use a single scale-set label/);
  assert.match(html,/No matching pool in snapshot/);
  assert.match(html,/Age unavailable/);
  assert.doesNotMatch(html,/javascript:|<gpu>|Other repo|Standard ·|\/job\/5/);
  vm.runInContext("snapshot.scalesets[0].state='error';snapshot.maintenance={paused:true};recommendationCache.value.clear();const inspected=Date.now();Date.now=()=>inspected+65000;renderGitHubQueue()",ctx);
  assert.equal(element('github-queue-summary').innerHTML,html);
  assert.deepEqual(calls,[endpoint]);
});

test('queue pickup distinguishes stalled listeners, maintenance, unknown capacity and exhausted slots',()=>{
  const {ctx}=createDashboard();
  ctx.pool={id:'std',githubInstallationId:1};
  const status=()=>vm.runInContext('queueCandidateStatus(pool,Date.now())',ctx);
  assert.equal(status(),'listener unknown');
  vm.runInContext("snapshot.scalesets=[{poolId:'std',state:'ready',updatedAt:new Date(Date.now()-180000).toISOString()}]",ctx);
  assert.equal(status(),'listener stale');
  vm.runInContext("snapshot.scalesets[0].updatedAt=new Date(Date.now()+180000).toISOString()",ctx);
  assert.equal(status(),'listener stale');
  vm.runInContext("snapshot.scalesets[0]={poolId:'std',state:'backing_off',updatedAt:new Date().toISOString()}",ctx);
  assert.equal(status(),'listener backing_off');
  vm.runInContext("snapshot.scalesets[0].state='ready';snapshot.maintenance={paused:true}",ctx);
  assert.equal(status(),'maintenance paused');
  vm.runInContext("snapshot.maintenance.paused=false;recommendationCache.at=Date.now();recommendationCache.value.set('std',{capacity:{additionalWorkers:0,reason:'pool concurrency exhausted (2/2)'}})",ctx);
  assert.equal(status(),'no new slots · pool concurrency exhausted (2/2)');
  vm.runInContext("recommendationCache.at=Date.now()-61000",ctx);
  assert.equal(status(),'listener ready · capacity unknown');
  vm.runInContext("recommendationCache.at=Date.now();recommendationCache.value.clear()",ctx);
  assert.equal(status(),'listener ready · capacity unknown');
  vm.runInContext("recommendationCache.value.set('std',{capacity:{additionalWorkers:2}});recommendationCache.errors=['failed']",ctx);
  assert.equal(status(),'listener ready · capacity unknown');
});

test('organization pool setup reads the installation id field the API emits',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/github/runner-groups?org=acme':[]});
  const installations=[{id:77,account:'acme',accountType:'organization'}];
  const repos=[{fullName:'acme/api',account:'acme',accountType:'organization',private:true,installationId:77}];
  ctx.args=[repos,[],[],installations];
  vm.runInContext('renderOrganizationPoolSetup(...args)',ctx);
  assert.match(element('org-pool-account').innerHTML,/data-installation="77"/);
  assert.match(element('org-pool-repositories').innerHTML,/acme\/api/);
  assert.doesNotMatch(element('org-pool-repositories').innerHTML,/No private repositories/);
});

test('organization pool runner-group load failure is retried on the next render',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/github/runner-groups?org=acme':new Error('boom')});
  ctx.args=[[],[],[],[{id:1,account:'acme',accountType:'organization'}]];
  element('org-pool-account').value='acme';
  vm.runInContext('renderOrganizationPoolSetup(...args)',ctx);
  await new Promise(r=>setTimeout(r,20));
  assert.equal(vm.runInContext('organizationPoolLoadedAccount',ctx),'');
});

test('invalidating onboarding preflight discards in-flight results and re-enables run',()=>{
  const {ctx,element}=createDashboard();
  element('run-onboarding-preflight').disabled=true;
  const before=vm.runInContext('onboardingPreflightGeneration',ctx);
  vm.runInContext('invalidateOnboardingPreflight()',ctx);
  assert.ok(vm.runInContext('onboardingPreflightGeneration',ctx)>before);
  assert.equal(element('run-onboarding-preflight').disabled,false);
  assert.equal(element('apply-preflight-pool').disabled,true);
});

test('shared-machine alert links with a leading slash still select the Compute page',()=>{
  const {ctx}=createDashboard();
  ctx.navLinks=['overview','compute'].map(page=>({dataset:{page},getAttribute:()=>'#'+page+'-section'}));
  assert.equal(vm.runInContext("dashboardPageFromHash('/#compute-section',navLinks)",ctx),'compute');
  assert.equal(vm.runInContext("dashboardPageFromHash('#compute-section',navLinks)",ctx),'compute');
});

test('history error restores pagination buttons',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=':new Error('down')});
  element('history-prev').disabled=true;
  element('history-next').disabled=false;
  await vm.runInContext('loadHistory()',ctx);
  assert.equal(element('history-prev').disabled,true);
  assert.equal(element('history-next').disabled,false);
  assert.equal(element('history-apply').disabled,false);
});

test('API error with a null JSON body does not crash message extraction',async()=>{
  const {ctx}=createDashboard();
  ctx.fetch=async()=>({ok:false,status:500,text:async()=>'null'});
  await assert.rejects(()=>vm.runInContext("j('/api/v1/x')",ctx),e=>e.status===500);
});

test('saveOrganizationPool posts installation.id and drops the disabled placeholder option',async()=>{
  const {ctx,element,requestOptions}=createDashboard({'/api/v1/github/runner-groups?org=acme':[],'/api/v1/github/organization-pools':{}});
  ctx.args=[[],[],[],[{id:77,account:'acme',accountType:'organization'}]];
  element('org-pool-account').value='acme';
  vm.runInContext('renderOrganizationPoolSetup(...args)',ctx);
  element('org-pool-group').value='5';
  element('org-pool-name').value='shared';
  element('org-pool-workflows').value='';
  element('org-pool-repositories').selectedOptions=[{value:'acme/api',disabled:false},{value:'',disabled:true}];
  await vm.runInContext('saveOrganizationPool(true)',ctx);
  const body=JSON.parse(requestOptions.get('/api/v1/github/organization-pools').body);
  assert.equal(body.installationId,77);
  assert.deepEqual(body.allowedRepositories,['acme/api']);
});

test('a stale runner-group failure does not clear another account\'s loaded marker',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/github/runner-groups?org=acme':new Error('boom')});
  element('org-pool-account').value='acme';
  vm.runInContext("organizationPoolLoadedAccount='other'",ctx);
  await vm.runInContext('loadOrganizationRunnerGroups()',ctx);
  assert.equal(vm.runInContext('organizationPoolLoadedAccount',ctx),'other');
});

test('history error keeps the message and restores non-initial pagination states',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/workers/history?limit=20&offset=20&repository=&state=&search=':new Error('down')});
  vm.runInContext('historyOffset=20',ctx);
  element('history-prev').disabled=false;
  element('history-next').disabled=true;
  await vm.runInContext('loadHistory()',ctx);
  assert.equal(element('history-count').textContent,'down');
  assert.equal(element('history-prev').disabled,false);
  assert.equal(element('history-next').disabled,true);
});

test('invalidating during an in-flight preflight discards the stale result',async()=>{
  let release;
  const gate=new Promise(r=>{release=r});
  const {ctx,element}=createDashboard({'/api/v1/onboarding/preflight':async()=>{await gate;return {ready:true,github:{installationId:5},targetLabels:['runnerhub']}}});
  element('preflight-repo').value='acme/api';
  element('preflight-cpu').value='1';element('preflight-memory').value='2';element('preflight-concurrency').value='1';
  const running=vm.runInContext('runOnboardingPreflight()',ctx);
  await new Promise(r=>setTimeout(r,5));
  vm.runInContext('invalidateOnboardingPreflight()',ctx);
  release();
  await running;
  assert.equal(element('apply-preflight-pool').disabled,true);
  assert.equal(vm.runInContext('lastOnboardingPreflight',ctx),null);
  assert.equal(element('run-onboarding-preflight').disabled,false);
});

test('page navigation click moves focus to the target view heading',()=>{
  const {ctx,document}=createDashboard();
  let focused=0,click;
  const heading={focus(){focused++}};
  const link={dataset:{page:'compute'},getAttribute:()=>'#compute-section',setAttribute(){},removeAttribute(){},addEventListener(n,h){if(n==='click')click=h}};
  const view={dataset:{pageView:'compute'},classList:{toggle(){}},querySelector:s=>s==='h2'?heading:null};
  document.querySelectorAll=s=>s.includes('page-nav')?[link]:s.includes('data-page-view')?[view]:[];
  ctx.window.scrollTo=()=>{};ctx.requestAnimationFrame=()=>{};
  vm.runInContext('initPageNav()',ctx);
  click({preventDefault(){}});
  assert.equal(focused,1);
  assert.equal(heading.tabIndex,-1);
});

test('managed redeploy shows installed images and live per-app progress without credentials',()=>{
  const {ctx,element}=createDashboard();
  ctx.apps=[
    {name:'demo',enabled:true,deploying:true,state:'RUNNING',images:['ghcr.io/acme/demo:latest','<untrusted>'],
      apiKey:'sensitive-key',workflowToken:'sensitive-token',lastDeployment:{result:'failed',detail:'<error>'}},
    {name:'other',enabled:true,state:'RUNNING',automatic:{lastResult:'skipped-unverified',
      lastDetail:'Run 5 ended with "failure", not success.',waiting:'Blocked: <wait>'}},
    {name:'runnerhub',protected:true,state:'RUNNING'}
  ];
  vm.runInContext('renderManagedDeployerApps(apps)',ctx);
  const html=element('deployer-apps-list').innerHTML;
  assert.match(html,/Images: ghcr.io\/acme\/demo:latest, &lt;untrusted&gt;/);
  assert.match(html,/Last deployment: failed · &lt;error&gt;/);
  assert.match(html,/Last publishing run: skipped-unverified · Run 5 ended with &quot;failure&quot;, not success\./);
  assert.match(html,/Automatic redeploy: Blocked: &lt;wait&gt;/);
  assert.match(html,/data-deployer-enabled="demo" checked disabled/);
  assert.match(html,/data-deployer-redeploy="demo" disabled>Deploying…/);
  assert.match(html,/data-deployer-redeploy="other" >Redeploy now/);
  assert.match(html,/data-deployer-redeploy="runnerhub" disabled/);
  assert.doesNotMatch(html,/sensitive-|<untrusted>|<error>|<wait>/);
});

test('refresh during an enable request cannot hide its outcome',async()=>{
  const gate=deferred();
  const path='/api/v1/deployer/apps';
  let reads=0;
  const {ctx,element,requestOptions}=createDashboard({
    [path]:()=>++reads===1?gate.promise:{apps:[{name:'demo',enabled:true}]}
  });
  const first=vm.runInContext('loadManagedDeployerApps(true)',ctx);
  const checkbox={checked:true,dataset:{deployerEnabled:'demo'}};
  await element('deployer-apps-list').handlers.change({target:{closest:()=>checkbox}});
  const action=requestOptions.get(path+'/demo/enabled');
  assert.equal(action.method,'POST');
  assert.deepEqual(JSON.parse(action.body),{enabled:true});
  gate.resolve({apps:[{name:'demo',enabled:false}]});
  await first;
  assert.equal(reads,2);
  assert.match(element('deployer-apps-list').innerHTML,/data-deployer-enabled="demo" checked/);
});

test('fleet alert live region announces only changes and rerender keeps focus',()=>{
  const {ctx,element,document}=createDashboard();
  const live=element('fleet-live-status');
  const box=element('fleet-alerts');
  const a1={id:'a1',title:'Disk full',state:'active',severity:'critical',firstSeenAt:'2026-01-01T00:00:00Z'};
  vm.runInContext('fleetAlertSignature=null;fleetAlertStates=null',ctx);
  ctx.alertsIn=[a1];
  vm.runInContext('renderPersistentFleetAlerts(alertsIn)',ctx);
  assert.equal(live.textContent||'','', 'first render sets baseline silently');
  const html=box.innerHTML;
  live.textContent='';
  vm.runInContext('renderPersistentFleetAlerts(JSON.parse(JSON.stringify(alertsIn)))',ctx);
  assert.equal(live.textContent||'','');
  assert.equal(box.innerHTML,html);
  ctx.alertsIn=[a1,{id:'a2',title:'Listener down',state:'active',firstSeenAt:'2026-01-01T00:00:00Z'}];
  vm.runInContext('renderPersistentFleetAlerts(alertsIn)',ctx);
  assert.match(live.textContent,/1 new fleet alert: Listener down/);
  ctx.alertsIn=[a1];
  vm.runInContext('renderPersistentFleetAlerts(alertsIn)',ctx);
  assert.match(live.textContent,/1 fleet alert cleared/);

  // focus restore by data-* key
  const focused=[];
  const oldBtn={tagName:'BUTTON',attributes:[{name:'data-k',value:'x'}],id:''};
  const newBtn={tagName:'BUTTON',focus(){focused.push('x')}};
  const container={innerHTML:'old',contains:n=>n===oldBtn,querySelectorAll:s=>s==='[data-k="x"]'?[newBtn]:[]};
  document.activeElement=oldBtn;
  ctx.c=container;
  vm.runInContext("renderPreservingTableScroll(c,'new')",ctx);
  assert.equal(container.innerHTML,'new');
  assert.deepEqual(focused,['x']);
  assert.equal(vm.runInContext('isEditableFocus(c)',ctx),false,'buttons do not suppress refresh');
  document.activeElement={tagName:'BODY'};
});

function focusFixture(container,buttons){
  // buttons: [{tag,attrs:{...}}] -> element objects; container.querySelectorAll matches [name="value"] selectors.
  const make=b=>({tagName:b.tag||'BUTTON',attributes:Object.entries(b.attrs).map(([name,value])=>({name,value})),id:'',focused:0,focus(){this.focused++}});
  const list=buttons.map(make);
  container.contains=n=>list.includes(n)||n===container.activeInside;
  container.querySelectorAll=sel=>{
    const conds=[...sel.matchAll(/\[([\w-]+)="((?:[^"\\]|\\.)*)"\]/g)].map(m=>[m[1],m[2].replace(/\\(.)/g,'$1')]);
    if(!conds.length)return [];
    return list.filter(el=>conds.every(([k,v])=>el.attributes.some(a=>a.name===k&&a.value===v)));
  };
  return list;
}

test('duplicate data-fleet-alert-server-id keeps focus on the same control+action via explicit focus key',()=>{
  const {ctx,element,document}=createDashboard();
  const box=element('fleet-alerts');
  const mk=(id,focusKey,action)=>({tag:'BUTTON',attrs:{'data-focus-key':focusKey,'data-fleet-alert-server-id':id,'data-fleet-alert-server-action':action}});
  const olds=focusFixture(box,[mk('a1','fleet-alert:a1:acknowledge','acknowledge'),mk('a1','fleet-alert:a1:mute','mute')]);
  box.innerHTML='old';
  document.activeElement=olds[1]; // Mute
  const news=focusFixture(box,[mk('a1','fleet-alert:a1:acknowledge','acknowledge'),mk('a1','fleet-alert:a1:mute','mute')]);
  box.contains=n=>n===olds[1]||news.includes(n);
  ctx.box=box;
  vm.runInContext("renderPreservingTableScroll(box,'new')",ctx);
  assert.equal(news[0].focused,0,'Acknowledge must not receive focus');
  assert.equal(news[1].focused,1,'Mute keeps focus');
  document.activeElement={tagName:'BODY'};
  // rendered markup carries unique keys per control+action
  vm.runInContext('resetFleetAlertState()',ctx);
  ctx.al=[{id:'a1',title:'X',state:'active',firstSeenAt:'2026-01-01T00:00:00Z'}];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  const html=box.innerHTML;
  for(const k of ['acknowledge','mute','investigate'])assert.ok(html.includes('data-focus-key="fleet-alert:a1:'+k+'"'),k);
});

test('sign-out then sign-in with identical alerts re-renders and resets live text',()=>{
  const {ctx,element}=createDashboard();
  const box=element('fleet-alerts'),live=element('fleet-live-status');
  ctx.al=[{id:'a1',title:'Disk full',state:'active',firstSeenAt:'2026-01-01T00:00:00Z'}];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  const html=box.innerHTML;
  assert.ok(html.includes('Disk full'));
  live.textContent='stale announcement';
  vm.runInContext('renderSignedOutDashboard()',ctx);
  assert.equal(box.innerHTML,'');
  assert.equal(live.textContent,'');
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  assert.equal(box.innerHTML,html);
  assert.equal(live.textContent,'','baseline reset: first render after sign-in is silent');
});

test('mute expiry with an identical payload re-renders the controls',()=>{
  const {ctx,element}=createDashboard();
  const box=element('fleet-alerts');
  let now=Date.parse('2030-01-01T00:00:00Z');
  ctx.Date=class extends Date{static now(){return now}};
  ctx.al=[{id:'a1',title:'Disk',state:'active',firstSeenAt:'2026-01-01T00:00:00Z',mutedUntil:'2030-01-01T01:00:00Z'}];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  assert.ok(box.innerHTML.includes('Unmute'));
  now=Date.parse('2030-01-01T02:00:00Z');
  vm.runInContext('renderPersistentFleetAlerts(JSON.parse(JSON.stringify(al)))',ctx);
  assert.ok(!box.innerHTML.includes('Unmute'));
  assert.ok(box.innerHTML.includes('Mute 1h'));
});

test('failed alert action re-enables its button',async()=>{
  const {element}=createDashboard({'/api/v1/fleet-alerts/a1/mute':Object.assign(new Error('boom'),{response:{error:'boom'},status:500})});
  const button={disabled:false,dataset:{fleetAlertServerId:'a1',fleetAlertServerAction:'mute'}};
  const target={closest:s=>s==='button[data-fleet-alert-server-action]'?button:null};
  element('fleet-alerts').handlers.click({target});
  assert.equal(button.disabled,true);
  await new Promise(r=>setTimeout(r,50));
  assert.equal(button.disabled,false);
});

test('observing -> active transition is announced; timestamp-only changes are not',()=>{
  const {ctx,element}=createDashboard();
  const live=element('fleet-live-status');
  const a={id:'a1',title:'Listener down',state:'observing',firstSeenAt:'2026-01-01T00:00:00Z',lastSeenAt:'2026-01-01T00:01:00Z'};
  ctx.al=[a];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  assert.equal(live.textContent,'');
  ctx.al=[{...a,lastSeenAt:'2026-01-01T00:02:00Z'}];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  assert.equal(live.textContent,'','timestamp-only change is silent');
  ctx.al=[{...a,state:'active',lastSeenAt:'2026-01-01T00:03:00Z'}];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  assert.match(live.textContent,/1 fleet alert changed state: Listener down/);
});

test('host refresh applies removals while a host button is focused but skips while editing',()=>{
  const {ctx,element,document}=createDashboard();
  const hostsEl=element('hosts');
  const h=id=>({id,name:id,state:'online'});
  vm.runInContext('renderHosts([{id:"h1",name:"h1",state:"online"},{id:"h2",name:"h2",state:"online"}])',ctx);
  assert.ok(hostsEl.innerHTML.includes('data-host-id="h2"'));
  const btn={tagName:'BUTTON',attributes:[{name:'data-host-update-check',value:'h1'}],id:'',focused:0,focus(){this.focused++}};
  hostsEl.contains=n=>n===btn;
  hostsEl.querySelectorAll=sel=>sel==='[data-host-update-check="h1"]'?[btn]:[];
  document.activeElement=btn;
  ctx.hs=[h('h1')];
  vm.runInContext('renderHosts(hs)',ctx);
  assert.ok(!hostsEl.innerHTML.includes('data-host-id="h2"'),'removed host disappears');
  assert.ok(hostsEl.innerHTML.includes('data-host-id="h1"'));
  assert.equal(btn.focused,1,'focus restored to the equivalent control');
  // editable control focused -> skipped
  const input={tagName:'INPUT',attributes:[],id:''};
  hostsEl.contains=n=>n===input;
  document.activeElement=input;
  const before=hostsEl.innerHTML;
  vm.runInContext('renderHosts([])',ctx);
  assert.equal(hostsEl.innerHTML,before);
  document.activeElement={tagName:'BODY'};
});

function parseFocusables(html){
  const out=[];
  for(const m of html.matchAll(/<(button|summary)\b([^>]*)>/g)){
    const attrs={};
    for(const a of m[2].matchAll(/([\w-]+)="([^"]*)"/g))attrs[a[1]]=a[2];
    out.push({tag:m[1].toUpperCase(),attrs});
  }
  return out;
}

test('hosts sharing the same shared-machine data attrs keep focus on host B after refresh',()=>{
  const {ctx,element,document}=createDashboard();
  const shared={id:'sm1',mismatched:true,hostNames:['a','b'],sources:['x'],placementDomainKeys:['p','q'],suggestedPlacementDomainId:'dom'};
  ctx.hs=[{id:'hostA',name:'a',state:'online',provider:'docker',sharedMachine:shared},
    {id:'hostB',name:'b',state:'online',provider:'docker',sharedMachine:shared}];
  vm.runInContext('renderHosts(hs)',ctx);
  const items=parseFocusables(element('hosts').innerHTML);
  const interactive=items.filter(i=>i.tag==='BUTTON'||i.tag==='SUMMARY');
  assert.ok(interactive.length>0);
  const keys=interactive.map(i=>i.attrs['data-focus-key']);
  assert.ok(keys.every(Boolean),'every host control carries a focus key');
  assert.equal(new Set(keys).size,keys.length,'focus keys are unique across host cards');
  const box=element('hosts');
  const olds=focusFixture(box,items);
  const idx=items.findIndex(i=>i.attrs['data-focus-key']==='host:hostB:shared-machine');
  assert.ok(idx>=0);
  document.activeElement=olds[idx];
  const news=focusFixture(box,items);
  box.contains=n=>n===olds[idx]||news.includes(n);
  box.innerHTML='stale';
  ctx.box=box;
  vm.runInContext("renderPreservingTableScroll(box,'new')",ctx);
  assert.equal(news[idx].focused,1);
  assert.equal(news.reduce((n,x)=>n+x.focused,0),1,'only host B control is focused');
  document.activeElement={tagName:'BODY'};
});

test('focused host disclosure summaries have stable keys and keep focus after refresh',()=>{
  const {ctx,element,document}=createDashboard();
  ctx.hs=[{id:'hostA',name:'a',state:'online',provider:'docker'}];
  vm.runInContext('renderHosts(hs)',ctx);
  const html=element('hosts').innerHTML;
  assert.ok(html.includes('data-focus-key="host:hostA:settings-summary"'));
  const items=parseFocusables(html);
  const idx=items.findIndex(i=>i.tag==='SUMMARY'&&i.attrs['data-focus-key']==='host:hostA:settings-summary');
  assert.ok(idx>=0);
  const box=element('hosts');
  const olds=focusFixture(box,items);
  document.activeElement=olds[idx];
  assert.deepEqual(vm.runInContext('captureFocus(box)',Object.assign(ctx,{box})).selector,'[data-focus-key="host:hostA:settings-summary"]');
  const news=focusFixture(box,items);
  box.contains=n=>n===olds[idx]||news.includes(n);
  vm.runInContext("renderPreservingTableScroll(box,'new')",ctx);
  assert.equal(news[idx].focused,1);
  document.activeElement={tagName:'BODY'};
});

// --- Connect all and "Add test workflow" -----------------------------------
// Kept in this file because CI runs an explicit list of test files.
const onboardingPlanner=require('./queue-diagnostics.js');
const smokeFile=fs.readFileSync(__dirname+'/../.github/workflows/runnerhub-smoke.yml','utf8');
const privateRepo=(fullName,extra={})=>({fullName,account:fullName.split('/')[0],private:true,
  defaultBranch:'main',installationId:7,...extra});
const standardPool=(owner,repository,extra={})=>({id:'pool-'+repository,githubInstallationId:7,
  scaleSetName:'runnerhub',scope:{kind:'repository',owner,repository},...extra});

function connectDashboard(repos,pools=[],connect){
  const server={pools:[...pools]};
  const posted=[];
  const dash=createDashboard({
    '/api/v1/github/connected-repositories':repos,
    '/api/v1/github/installations':[],
    '/api/v1/pools':()=>server.pools,
    '/api/v1/pools/recommendations':{},
    '/api/v1/github/connect':async(_path,options)=>{
      const body=JSON.parse(options.body);
      posted.push(body);
      if(connect)await connect(body);
      const [owner,name]=body.repository.split('/');
      server.pools.push(standardPool(owner,name));
      return {};
    }
  });
  dash.ctx.window.RunnerHubQueueDiagnostics=onboardingPlanner;
  dash.ctx.testRepos=repos;
  dash.ctx.testPools=pools;
  vm.runInContext(`auth={enabled:true,authenticated:true,user:'tester'};
    dashboardIdentity=currentDashboardIdentity();
    snapshot.repos=testRepos;snapshot.pools=testPools;renderConnectAll()`,dash.ctx);
  const prompts=[];
  dash.ctx.window.confirm=text=>{prompts.push(text);return true};
  const run=code=>vm.runInContext(code,dash.ctx);
  const button=dash.element('connect-all-button');
  const hidden=id=>dash.element(id).classList.contains('hidden');
  return {...dash,posted,prompts,run,button,hidden,click:()=>run('connectAllRepositories()')};
}

test('connect all counts only eligible repositories and says why others are left out',()=>{
  const {element,button,hidden}=connectDashboard([
    privateRepo('acme/a'),privateRepo('acme/b'),privateRepo('acme/c'),
    privateRepo('acme/done'),privateRepo('acme/shared'),privateRepo('acme/open',{private:false}),
    privateRepo('acme/broken',{installationId:0}),privateRepo('other/x')
  ],[standardPool('acme','done'),{id:'org',githubInstallationId:7,isolation:'container-trusted',
    scaleSetName:'runnerhub-org',scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/shared']}]);
  assert.equal(button.textContent,'Connect all 4 repositories');
  assert.equal(button.disabled,false);
  assert.equal(hidden('connect-all'),false);
  assert.equal(element('connect-all-left-out').textContent,'Left out 4 repositories: 1 is already connected; '+
    '1 is already covered by a shared organization pool; 1 is public (trusted runners need a private repository); '+
    '1 has no usable GitHub App installation.');
});

test('archived and inaccessible repositories explain how to restore access and skip connection',async()=>{
  // GitHub's list leaves out acme/lost and acme/off; only their pools remain.
  const repos=[privateRepo('acme/old',{archived:true})];
  const dash=connectDashboard(repos,[standardPool('acme','lost'),standardPool('acme','off',{scaleSetDisabled:true})]);
  await dash.run('refresh()');
  assert.equal(dash.hidden('connect-all-button'),true);
  assert.match(dash.element('connect-all-left-out').textContent,/1 is archived/);
  const cards=dash.element('repos').innerHTML;
  assert.match(cards,/Unarchive.*GitHub/);
  assert.match(dash.element('repository-onboarding-checks').innerHTML,/0 accessible trusted private repo/);
  assert.match(cards,/acme\/lost.*badge warn">Not listed by GitHub.*removed from the GitHub App.*Add \/ manage accounts/);
  assert.doesNotMatch(cards,/acme\/off/);
  assert.doesNotMatch(cards,/data-bulk-repo|data-resource-action|data-enable-runner|Add test workflow/);
  assert.equal(onboardingPlanner.planOnboarding(['acme/old'],repos,[],[],{}).operations.length,0);
  const mixed=firstConnectDashboard({repositories:['acme/old','acme/live']},[...repos,privateRepo('acme/live')]);
  await mixed.start();
  assert.deepEqual(mixed.posted.map(x=>x.repository),['acme/live']);
  const existing=connectDashboard(repos,[standardPool('acme','old')]);
  await existing.run('refresh()');
  assert.doesNotMatch(existing.element('repos').innerHTML,/Add test workflow/);
  assert.equal(existing.element('smoke-workflow-links').innerHTML,'');
});

test('a working pool whose repository only this person cannot see is no warning',async()=>{
  const pool=standardPool('acme','hidden');
  const dash=connectDashboard([privateRepo('acme/app')],[pool]);
  dash.endpoints['/api/v1/scalesets/status']=[{poolId:pool.id,state:'ready'}];
  await dash.run('refresh()');
  const cards=dash.element('repos').innerHTML;
  assert.match(cards,/acme\/hidden.*badge neutral">Not listed by GitHub.*Your GitHub account may not have access.*can still take jobs/);
  assert.doesNotMatch(cards,/removed from the GitHub App/);
});

test('a disabled standard runner stays off until explicitly enabled on its repository card',async()=>{
  const dash=connectDashboard([privateRepo('acme/app')],[standardPool('acme','app',{scaleSetDisabled:true})]);
  await dash.run('refresh()');
  const card=dash.element('repos').innerHTML;
  assert.match(card,/Standard runner disabled.*data-enable-runner="acme\/app".*Enable runner/);
  assert.doesNotMatch(card,/repo connected|Listener pending|Add test workflow/);
  assert.match(card,/resource-summary/);
  assert.match(dash.element('repository-onboarding-checks').innerHTML,/0 connected runner pool/);
  assert.equal(dash.posted.length,0);
  dash.ctx.button={dataset:{enableRunner:'acme/app',installation:'7'}};
  await dash.run('enableRepositoryRunner(button)');
  assert.deepEqual(dash.posted,[{repository:'acme/app',installationId:7,createOnly:true}]);

  dash.endpoints['/api/v1/github/connect']={notice:'Check the network access'};
  await dash.run('enableRepositoryRunner(button)');
  assert.match(dash.element('msg').textContent,/Runner enabled.*Check the network access\./);
  dash.endpoints['/api/v1/github/connect']=()=>{throw Object.assign(new Error('forbidden'),{status:403})};
  await dash.run('enableRepositoryRunner(button)');
  assert.match(dash.element('msg').textContent,/role cannot enable.*Ask an administrator/);
  // The server refuses with 403 for other reasons too, also to administrators.
  dash.endpoints['/api/v1/github/connect']=()=>{throw Object.assign(new Error('container-dind requires privileged worker mode'),{status:403})};
  await dash.run('enableRepositoryRunner(button)');
  assert.match(dash.element('msg').textContent,/Could not enable.*privileged worker mode/);
  assert.doesNotMatch(dash.element('msg').textContent,/role/);
});

test('connection progress follows the current repository and enabled pool',async()=>{
  for(const change of ['disabled','deleted','renamed','replaced','access lost']){
    const dash=connectDashboard([privateRepo('acme/app')]);
    await dash.click();
    const results=()=>dash.element('connect-all-results').innerHTML;
    assert.match(results(),/Add test workflow/);
    dash.endpoints['/api/v1/workers/history?limit=100']={items:[{poolId:'pool-app',workflowRunId:99,jobResult:'succeeded'}]};
    await dash.run('findFirstJobs({})');
    assert.match(results(),/first job passed/);
    if(change==='renamed')dash.endpoints['/api/v1/github/connected-repositories']=[privateRepo('acme/new')];
    else if(change==='access lost')dash.endpoints['/api/v1/github/connected-repositories']=[privateRepo('acme/app',{installationId:0})];
    else dash.endpoints['/api/v1/pools']=change==='deleted'?[]:[standardPool('acme','app',
      change==='disabled'?{scaleSetDisabled:true}:{id:'replacement'})];
    await dash.run('refresh(true)');
    assert.equal(results(),'',change);
    assert.deepEqual(JSON.parse(dash.session.get(dash.run('CONNECTED_KEY'))).repositories,[]);
    if(change==='deleted'||change==='renamed'){
      assert.equal(dash.button.textContent,change==='deleted'?'Connect acme/app':'Connect acme/new');
      assert.equal(dash.button.disabled,false);
    }
  }
});

test('connect all never turns a disabled repository back on',async()=>{
  const dash=connectDashboard([privateRepo('acme/new'),privateRepo('acme/off')],
    [standardPool('acme','off',{scaleSetDisabled:true})]);
  assert.equal(dash.button.textContent,'Connect acme/new');
  assert.match(dash.element('connect-all-left-out').textContent,/1 is disabled in RunnerHub/);
  await dash.click();
  assert.deepEqual(dash.posted.map(x=>x.repository),['acme/new']);
  const only=connectDashboard([privateRepo('acme/off')],[standardPool('acme','off',{scaleSetDisabled:true})]);
  assert.equal(only.hidden('connect-all'),true);
  const publisher={id:'pub',scaleSetName:'runnerhub-publisher',scaleSetDisabled:true};
  const extra=connectDashboard([privateRepo('acme/new'),privateRepo('acme/on'),privateRepo('acme/two')],
    [standardPool('acme','on'),standardPool('acme','on',publisher),standardPool('acme','new',{...publisher,id:'pub2'})]);
  assert.equal(extra.button.textContent,'Connect all 2 repositories');
  assert.match(extra.element('connect-all-left-out').textContent,/^Left out 1 repository: 1 is already connected\.$/);
});

test('hidden accounts are never connected and a single repository reads naturally',async()=>{
  const dash=connectDashboard([privateRepo('acme/app'),privateRepo('other/x')]);
  dash.run(`hiddenRepoAccounts.add('other');renderConnectAll()`);
  assert.equal(dash.button.textContent,'Connect acme/app');
  assert.match(dash.element('connect-all-left-out').textContent,/1 belongs to a hidden account/);
  await dash.click();
  assert.deepEqual(dash.posted.map(x=>x.repository),['acme/app']);
  assert.match(dash.prompts[0],/^Connect acme\/app to this RunnerHub\?/);
});

test('the panel stays hidden without a loaded pool list or when everything is connected',()=>{
  const all=connectDashboard([privateRepo('acme/app')],[standardPool('acme','app')]);
  assert.equal(all.hidden('connect-all'),true);
  const unknown=connectDashboard([privateRepo('acme/app')]);
  unknown.run('delete snapshot.pools;renderConnectAll()');
  assert.equal(unknown.hidden('connect-all'),true);
});

test('connect all asks once, lists every repository, and cancel sends nothing',async()=>{
  const dash=connectDashboard([privateRepo('acme/a'),privateRepo('acme/b')]);
  const prompts=[];
  dash.ctx.window.confirm=text=>{prompts.push(text);return false};
  await dash.click();
  assert.equal(prompts.length,1);
  assert.match(prompts[0],/another RunnerHub.*compete for the same jobs/s);
  assert.match(prompts[0],/\nacme\/a\nacme\/b$/);
  assert.equal(dash.posted.length,0);
  assert.equal(dash.button.disabled,false);
});

test('a second click while connecting sends nothing and the bulk button is locked too',async()=>{
  let release;
  const gate=new Promise(resolve=>{release=resolve});
  const dash=connectDashboard([privateRepo('acme/a'),privateRepo('acme/b')],[],()=>gate);
  const first=dash.click();
  assert.equal(dash.button.disabled,true);
  assert.equal(dash.button.textContent,'Connecting 1 of 2…');
  assert.equal(dash.element('bulk-connect').disabled,true);
  await dash.click();
  release();
  await first;
  assert.equal(dash.prompts.length,1);
  assert.deepEqual(dash.posted.map(x=>x.repository),['acme/a','acme/b']);
});

test('a connection the browser cut is sent once more, and may already have arrived',async()=>{
  const outcome=async(...answers)=>{
    const dash=connectDashboard([privateRepo('acme/a')],[],()=>{
      const answer=answers.shift();
      if(answer)throw answer;
    });
    dash.run('setTimeout=resolve=>resolve()');
    await dash.click();
    return [dash.posted.length,dash.element('connect-all-results').innerHTML];
  };
  const cut=()=>new TypeError('Failed to fetch');
  const refused=text=>Object.assign(new Error(text),{status:409,response:{error:text}});
  for(const second of [null,refused('this repository is already connected; reload')]){
    const [sent,html]=await outcome(cut(),second);
    assert.equal(sent,2);
    assert.match(html,/class="ok"/);
  }
  for(const answers of [[cut(),cut()],[cut(),refused('something else')]]){
    const [sent,html]=await outcome(...answers);
    assert.equal(sent,2);
    assert.match(html,/class="failed"/);
  }
  assert.equal((await outcome(refused('no')))[0],1);
});

test('a cut connection is not repeated for the next person',async()=>{
  const dash=connectDashboard([privateRepo('acme/a')],[],()=>{throw new TypeError('Failed to fetch')});
  let waited;
  const waiting=new Promise(resolve=>{waited=resolve});
  dash.ctx.waited=waited;
  dash.run('setTimeout=resolve=>waited(resolve)');
  let finished=false;
  void dash.click().then(()=>{finished=true});
  const resume=await waiting;
  dash.run("forgetPage();csrf='other'");
  resume();
  await new Promise(resolve=>setTimeout(resolve,20));
  assert.equal(dash.posted.length,1);
  assert.equal(finished,false);
  assert.equal(dash.element('connect-all-results').innerHTML,'');
});

test('partial failure is reported per repository and retry resends only the failure',async()=>{
  let failing=true;
  const dash=connectDashboard([privateRepo('acme/a'),privateRepo('acme/b')],[],body=>{
    if(failing&&body.repository==='acme/b')throw new Error('denied <b>');
  });
  await dash.click();
  const results=()=>dash.element('connect-all-results').innerHTML;
  assert.match(results(),/class="ok".*acme\/a.*connected\. Its GitHub listener is starting/);
  assert.match(results(),/class="failed".*acme\/b.*failed\. denied &lt;b&gt;/);
  assert.equal(dash.button.textContent,'Retry acme/b');
  assert.equal(dash.button.disabled,false);
  failing=false;
  await dash.click();
  assert.deepEqual(dash.posted.map(x=>x.repository),['acme/a','acme/b','acme/b']);
  assert.match(dash.prompts[1],/^Connect acme\/b to/);
  assert.doesNotMatch(results(),/class="failed"/);
  assert.equal(dash.hidden('connect-all-button'),true);
});

test('changing identity clears connect all results and hides the panel',async()=>{
  const dash=connectDashboard([privateRepo('acme/a')]);
  await dash.click();
  dash.run('clearDashboardSnapshot()');
  assert.equal(dash.element('connect-all-results').innerHTML,'');
  assert.equal(dash.element('smoke-workflow-links').innerHTML,'');
  assert.equal(dash.hidden('connect-all'),true);
});

// --- Connecting the repositories picked during setup -------------------------
function firstConnectDashboard(answer,repos=[privateRepo('acme/a'),privateRepo('acme/b')],pools=[]){
  const dash=connectDashboard(repos,pools);
  const asked=[];
  dash.endpoints['/api/v1/github/first-connect']=async(_path,options)=>{
    asked.push(options);
    if(answer instanceof Error)throw answer;
    return typeof answer==='function'?answer():answer;
  };
  dash.run('auth.firstConnect=true;auth.owner=true');
  return {...dash,asked,start:()=>dash.run('connectPickedRepositories()')};
}

test('repositories picked during setup connect once, without a prompt or extras',async()=>{
  const dash=firstConnectDashboard({repositories:['Acme/A']});
  await dash.start();
  await dash.start();
  assert.equal(dash.asked.length,1);
  assert.equal(dash.asked[0].method,'POST');
  assert.equal(dash.prompts.length,0);
  assert.deepEqual(dash.posted.map(x=>x.repository),['acme/a']);
  assert.equal(dash.posted[0].createOnly,true);
  assert.equal(dash.button.textContent,'Connect acme/b');
});

test('nothing connects by itself without the permission, or when the server says no',async()=>{
  const plain=firstConnectDashboard({repositories:['acme/a']});
  plain.run('auth.firstConnect=false');
  await plain.start();
  assert.equal(plain.asked.length,0);
  for(const answer of [{repositories:[],reason:'all'},{},null,new Error('down')]){
    const dash=firstConnectDashboard(answer);
    await dash.start();
    assert.equal(dash.asked.length,1);
    assert.equal(dash.posted.length,0);
    assert.equal(dash.button.textContent,'Connect all 2 repositories');
    assert.equal(dash.button.disabled,false);
  }
  const done=firstConnectDashboard({repositories:['acme/a']},[privateRepo('acme/a')],[standardPool('acme','a')]);
  await done.start();
  assert.equal(done.asked.length,0);
});

test('signing out while the server answers connects nothing',async()=>{
  const dash=firstConnectDashboard(()=>{dash.run('clearDashboardSnapshot()');return {repositories:['acme/a','acme/b']}});
  await dash.start();
  assert.equal(dash.posted.length,0);
});

test('a connected repository shows its listener, then its first passed job',async()=>{
  const dash=connectDashboard([privateRepo('acme/a')]);
  await dash.click();
  const results=()=>dash.element('connect-all-results').innerHTML;
  const listener=state=>dash.run(`snapshot.scalesets=[{poolId:'pool-a',state:'${state}'}];renderConnectAll()`);
  listener('pending');
  assert.match(results(),/listener is starting/);
  listener('error');
  assert.match(results(),/has a problem.*diagnostics\.html/);
  listener('ready');
  assert.match(results(),/ready for jobs.*Add test workflow/);
  assert.equal(dash.element('connect-all-title').textContent,'Step 2 of 2: add the test workflow');

  let items=[{poolId:'pool-other',workflowRunId:5,jobResult:'succeeded'},{poolId:'pool-a',workflowRunId:6,jobResult:'failed'},
    {poolId:'pool-a',workflowRunId:'7"><b>',jobResult:'succeeded'}];
  dash.endpoints['/api/v1/workers/history?limit=100']=()=>({items});
  await dash.run('findFirstJobs({})');
  assert.match(results(),/ready for jobs/);
  items=[...items,{poolId:'pool-a',workflowRunId:8,jobResult:'succeeded'}];
  await dash.run('findFirstJobs({})');
  assert.match(results(),/first job passed.*href="https:\/\/github\.com\/acme\/a\/actions\/runs\/8"/);
  assert.doesNotMatch(results(),/Add test workflow/);
  assert.equal(dash.element('connect-all-title').textContent,'All set');
  const reads=()=>dash.calls.filter(path=>path.startsWith('/api/v1/workers/history')).length;
  const before=reads();
  await dash.run('findFirstJobs({})');
  assert.equal(reads(),before);
});

test('a refresh right after setup connects the picked repositories by itself',async()=>{
  const dash=connectDashboard([privateRepo('acme/a'),privateRepo('acme/b')]);
  let asked=0;
  Object.assign(dash.endpoints,{
    '/auth/github/status':{enabled:true,authenticated:true,user:'tester',owner:true,firstConnect:true},
    '/api/v1/github/first-connect':()=>{asked++;return {repositories:['acme/b']}}});
  await dash.run('refresh(true)');
  for(let i=0;i<5;i++)await nextTask();
  await dash.run('refresh(true)');
  await nextTask();
  assert.equal(asked,1);
  assert.deepEqual(dash.posted.map(x=>x.repository),['acme/b']);
});

test('the connect panel copies the workflow label',async()=>{
  const {ctx,element}=createDashboard();
  let copied;
  ctx.navigator={clipboard:{writeText:async text=>{copied=text}}};
  const button={dataset:{copyRunnerLabel:'runnerhub'},textContent:'Copy runs-on YAML',setAttribute(){},classList:{add(){},remove(){}}};
  await element('connect-all').handlers.click({target:{closest:selector=>selector.includes('data-copy-runner-label')?button:null}});
  await nextTask();
  assert.equal(copied,'runs-on: "runnerhub"');
});

test('newly connected repositories stay listed after a reload, for the same visit only',async()=>{
  const dash=connectDashboard([privateRepo('acme/a')]);
  await dash.click();
  const key=dash.run('CONNECTED_KEY');
  const saved=()=>JSON.parse(dash.session.get(key));
  assert.deepEqual(saved().repositories,[{repository:'acme/a',poolId:'pool-a'}]);
  // What a new page does with what the old one saved.
  const reload=(change,pools)=>{
    dash.ctx.savedText=JSON.stringify(change(saved()));
    dash.ctx.savedPools=pools;
    dash.run(`sessionStorage.setItem(CONNECTED_KEY,savedText);connectAllResults.clear();connectedRestored=false;
      snapshot.pools=savedPools;restoreConnected();renderConnectAll()`);
    return dash.element('connect-all-results').innerHTML;
  };
  const pools=[standardPool('acme','a')];
  assert.equal(reload(x=>x,[standardPool('acme','a',{id:'new'})]),'');
  assert.match(reload(x=>x,pools),/acme\/a.*Add test workflow/);
  assert.equal(dash.element('connect-all-left-out').textContent,'');
  assert.match(reload(x=>({...x,repositories:[{repository:'acme/a',job:'8'}]}),pools),/actions\/runs\/8"/);
  assert.doesNotMatch(reload(x=>({...x,repositories:[{repository:'acme/a',job:'8"><b>'}]}),pools),/<b>|first job passed/);
  assert.equal(reload(x=>({...x,visit:'someone-else'}),pools),'');
  assert.equal(reload(x=>x,[]),'');
  reload(x=>x,pools);
  dash.run('endVisit()');
  assert.equal(dash.session.has(key),false);
});

test('before setup the dashboard asks to finish it, not to sign in',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("auth={enabled:false,setupUrl:'/setup/github-app'};renderSignedOutDashboard()",ctx);
  assert.match(element('fleet-overview').innerHTML,/finish the setup.*Connect GitHub/);
  assert.equal(element('data-freshness').textContent,'Not set up yet');
  for(const id of ['hosts','pools','history-results'])assert.match(element(id).innerHTML,/Connect GitHub to see this/,id);
  vm.runInContext('auth={enabled:true};renderSignedOutDashboard()',ctx);
  for(const id of ['hosts','pools','history-results'])assert.match(element(id).innerHTML,/Sign in to view/,id);
  assert.match(element('fleet-overview').innerHTML,/Sign in to view your runner fleet.*Sign in with GitHub/);
  assert.equal(element('data-freshness').textContent,'Sign in required');
});

test('add test workflow link encodes slashed branches and carries the exact smoke workflow',async()=>{
  const {ctx,element}=createDashboard();
  ctx.repo={fullName:'acme/my.app',private:true,defaultBranch:'release/v2 #1&x?=%'};
  const url=vm.runInContext('smokeWorkflowURL(repo)',ctx);
  assert.ok(url.startsWith('https://github.com/acme/my.app/new/release/v2%20%231%26x%3F%3D%25?filename='));
  const parsed=new URL(url);
  assert.deepEqual([...parsed.searchParams.keys()],['filename','value']);
  assert.equal(parsed.searchParams.get('filename'),'.github/workflows/runnerhub-smoke.yml');
  assert.equal(parsed.searchParams.get('value'),smokeFile);
  assert.equal(parsed.hash,'');
  let copied;
  ctx.navigator={clipboard:{writeText:async text=>{copied=text}}};
  await element('copy-smoke-workflow').handlers.click();
  assert.equal(parsed.searchParams.get('value'),copied);
  ctx.repo={fullName:'acme/app',private:true};
  assert.equal(vm.runInContext('smokeWorkflowURL(repo)',ctx),'');
});

test('add test workflow is offered only for repositories that answer runs-on: runnerhub',()=>{
  const repos=[privateRepo('acme/on'),privateRepo('acme/off'),privateRepo('acme/disabled'),
    privateRepo('acme/shared'),privateRepo('acme/sharedlabel')];
  const org=(scaleSetName,repo)=>({id:'org-'+repo,githubInstallationId:7,isolation:'container-trusted',
    scaleSetName,scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/'+repo]});
  const pools=[standardPool('acme','on'),standardPool('acme','disabled',{scaleSetDisabled:true}),
    org('runnerhub','shared'),org('runnerhub-org','sharedlabel')];
  const {ctx,element}=createDashboard();
  ctx.repos=repos;ctx.pools=pools;
  vm.runInContext('renderRepos(repos,pools,[],[],[],[])',ctx);
  const cards=element('repos').innerHTML;
  const linked=[...cards.matchAll(/href="https:\/\/github\.com\/(acme\/[a-z]+)\/new\/main\?[^"]*" target="_blank" rel="noopener noreferrer"/g)].map(m=>m[1]);
  assert.deepEqual(linked.sort(),['acme/on','acme/shared']);
  assert.equal(cards.match(/data-copy-smoke/g).length,2);
  assert.doesNotMatch(cards,/RunnerHub (added|committed|created)/);
});

test('a failure the server actually applied is dropped once the pool list shows it',async()=>{
  const dash=connectDashboard([privateRepo('acme/a')],[],()=>{throw new Error('timeout')});
  await dash.click();
  assert.match(dash.element('connect-all-results').innerHTML,/failed\. timeout/);
  dash.ctx.applied=standardPool('acme','a');
  dash.run('snapshot.pools=[applied];renderConnectAll()');
  assert.equal(dash.element('connect-all-results').innerHTML,'');
  assert.equal(dash.hidden('connect-all'),true);
});

test('alert delivery shows its state and last result, and offers the test only to admins',()=>{
  const {ctx,element}=createDashboard();
  const box=element('alert-delivery');
  const render=status=>{ctx.status=status;vm.runInContext('renderAlertDelivery(status)',ctx);return box.innerHTML};
  assert.match(render({configured:false,canTest:false}),/notifications are off/);
  const to={name:'default',format:'ntfy',minSeverity:'critical'};
  const base={configured:true,delaySeconds:300,destinations:[to]};
  let html=render({...base,canTest:false});
  assert.match(html,/Notifications on.*ntfy format · critical only · after 5 min · nothing sent yet/);
  assert.doesNotMatch(html,/data-alert-delivery-test/);
  const last={event:'open',title:'<b>Host</b>',state:'pending',attempts:2,error:'HTTP 503',lastAttemptAt:'2026-12-22T10:00:00Z'};
  html=render({...base,canTest:true,destinations:[{...to,endpoint:'https://ntfy.example',last}]});
  assert.match(html,/https:\/\/ntfy\.example/);
  assert.match(html,/&lt;b&gt;Host&lt;\/b&gt; attempt 2 failed \(HTTP 503\), retrying/);
  assert.match(html,/badge warn/);
  assert.match(html,/data-alert-delivery-test/);
  assert.doesNotMatch(html,/default/);
  html=render({...base,canTest:true,destinations:[to,{name:'chat',format:'slack',minSeverity:'warning',kinds:['host_offline','listener_error'],last}]});
  assert.match(html,/badge warn/);
  assert.match(html,/default · ntfy format.*<br>chat · slack format · warning and critical · only host_offline, listener_error · /);
  assert.equal(render(null),'');
});

test('send test notification posts once with CSRF and reports the result',async()=>{
  const path='/api/v1/fleet-alert-delivery/test';
  let release;
  const {ctx,element,calls,requestOptions}=createDashboard({[path]:()=>new Promise(resolve=>{release=()=>resolve({state:'failed',results:[{destination:'default',state:'failed',error:'HTTP 403'}]})})});
  await vm.runInContext('loadAuth()',ctx);
  vm.runInContext("refresh=async()=>{};renderAlertDelivery({configured:true,canTest:true,destinations:[]})",ctx);
  const click=()=>element('alert-delivery').handlers.click({target:{closest:s=>s==='button[data-alert-delivery-test]'?{}:null}});
  click();click();
  await new Promise(r=>setTimeout(r,5));
  assert.match(element('alert-delivery').innerHTML,/disabled>Sending…/);
  release();
  await new Promise(r=>setTimeout(r,5));
  assert.equal(calls.filter(x=>x===path).length,1);
  assert.equal(requestOptions.get(path).method,'POST');
  assert.equal(requestOptions.get(path).headers['X-RunnerHub-CSRF'],'csrf');
  assert.match(element('msg').textContent,/Test notification failed: HTTP 403/);
  assert.match(element('alert-delivery').innerHTML,/>Send test notification</);
  ctx.result={state:'failed',results:[{destination:'default',state:'delivered',statusCode:204},{destination:'chat',state:'failed',statusCode:404,error:'HTTP 404'}]};
  assert.equal(vm.runInContext('alertTestResultText(result)',ctx),'Test notifications: default delivered (HTTP 204) · chat failed: HTTP 404');
});

test('a severity rise after acknowledgement offers Acknowledge again',()=>{
  const {ctx,element}=createDashboard();
  ctx.al=[{id:'a1',title:'Listeners',state:'active',severity:'critical',acknowledgedAt:'2026-12-22T10:00:00Z',acknowledgedSeverity:'warning'}];
  vm.runInContext('renderPersistentFleetAlerts(al)',ctx);
  assert.match(element('fleet-alerts').innerHTML,/data-fleet-alert-server-action="acknowledge"/);
});

test('the footer source link matches the running version and never trusts an unexpected one',()=>{
  const {ctx}=createDashboard();
  const repository='https://github.com/eutelic/runnerhub-public';
  const commit='0123456789abcdef0123456789abcdef01234567';
  const url=version=>{ctx.version=version;return vm.runInContext('sourceURL(version)',ctx)};
  assert.equal(url(commit),repository+'/tree/source-'+commit);
  for(const tag of ['v1.2.3','v1.2.3-rc.1'])assert.equal(url(tag),repository+'/tree/'+tag);
  for(const version of [
    undefined,null,'',42,[commit],'dev',commit.slice(1),commit+'0',commit.toUpperCase(),commit+'\n','source-'+commit,
    '1.2.3','v1.2','v1.2.3-','v1.2.3-rc..1','v1.2.3\n','v1.2.3/../../../../other/repo','v1.2.3?x=1','v1.2.3#x',
    'v1.2.3-"><script>alert(1)</script>','javascript:alert(1)','https://example.com/'+commit
  ])assert.equal(url(version),repository,JSON.stringify(version));
});

test('the footer source link works without JavaScript, follows sign-in and resets on sign-out',async()=>{
  const html=fs.readFileSync(require('node:path').join(__dirname,'index.html'),'utf8');
  assert.match(html,/AGPL-3\.0-only license\. <a id="source-link" href="https:\/\/github\.com\/eutelic\/runnerhub-public" [^>]*>Source code<\/a>/);
  // The support link opens the public page, so the payment service can change without a new image.
  assert.match(html,/Source code<\/a> · <a id="support-link" href="https:\/\/eutelic\.github\.io\/runnerhub-public\/#coffee" target="_blank" rel="noopener noreferrer">Buy the author a coffee<\/a>/);
  const commit='a'.repeat(40);
  const {ctx,element,calls,endpoints}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:false},
    '/api/v1/fleet/versions':{agents:{controlPlaneRevision:commit,hosts:[]}}
  });
  // The harness starts with a stored API token; clear it to be signed out.
  element('apitoken').value='';
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('source-link').href,'https://github.com/eutelic/runnerhub-public');
  assert.equal(calls.includes('/api/v1/fleet/versions'),false);
  endpoints['/auth/github/status']={enabled:true,authenticated:true,csrf:'csrf',user:'tester'};
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('source-link').href,'https://github.com/eutelic/runnerhub-public/tree/source-'+commit);
  endpoints['/auth/github/status']={enabled:true,authenticated:false};
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('source-link').href,'https://github.com/eutelic/runnerhub-public');
});

const bossAccess={via:'github',user:'github:boss',role:'admin',owner:true};

test('only the owner sees and changes access grants, with CSRF',async()=>{
  const grant={id:'g1',kind:'team',name:'acme/<ops>',role:'viewer',createdAt:'2026-12-22T00:00:00Z'};
  const {ctx,element,calls,requestOptions}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin',access:bossAccess},
    '/api/v1/access-grants':[grant],'/api/v1/access-grants/g1':{}
  });
  ctx.confirm=()=>true;
  await vm.runInContext('loadAuth()',ctx);
  await vm.runInContext('loadAccessGrants()',ctx);
  assert.equal(element('access-section').classList.contains('hidden'),false);
  assert.equal(element('install').classList.contains('hidden'),false);
  assert.equal(element('account').textContent,'@boss');
  assert.match(element('access-grants').innerHTML,/acme\/&lt;ops&gt;/);
  assert.match(element('access-grants').innerHTML,/data-access-remove="g1"/);
  element('access-name').value=' octocat ';
  element('access-kind').value='user';element('access-role').value='operator';
  await vm.runInContext('addAccessGrant()',ctx);
  const post=requestOptions.get('/api/v1/access-grants');
  assert.equal(calls.filter(path=>path==='/api/v1/access-grants').length,3);
  assert.equal(post.method,undefined); // The last call is the reload.
  await vm.runInContext('removeAccessGrant({dataset:{accessRemove:"g1",accessName:"acme/ops"}})',ctx);
  const del=requestOptions.get('/api/v1/access-grants/g1');
  assert.equal(del.method,'DELETE');
  assert.equal(del.headers['X-RunnerHub-CSRF'],'csrf');
});

test('adding access posts the chosen kind, name and role with CSRF',async()=>{
  let sent=null;
  const {ctx,element}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin',access:bossAccess},
    '/api/v1/access-grants':(_path,options)=>{if(options.method==='POST')sent=options;return []}
  });
  await vm.runInContext('loadAuth()',ctx);
  element('access-name').value=' acme ';
  element('access-kind').value='org';element('access-role').value='viewer';
  await vm.runInContext('addAccessGrant()',ctx);
  assert.deepEqual(JSON.parse(sent.body),{kind:'org',name:'acme',role:'viewer'});
  assert.equal(sent.headers['X-RunnerHub-CSRF'],'csrf');
  assert.equal(element('access-name').value,'');
});

test('a granted user sees their role and no access section',async()=>{
  const {ctx,element,calls}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:true,csrf:'csrf',user:'octocat',role:'viewer'}
  });
  await vm.runInContext('loadAuth()',ctx);
  await vm.runInContext('loadAccessGrants()',ctx);
  assert.equal(element('account').textContent,'@octocat · viewer');
  assert.match(element('authstatus').textContent,/viewer access/);
  assert.equal(element('install').classList.contains('hidden'),true);
  assert.equal(element('access-section').classList.contains('hidden'),true);
  assert.equal(calls.includes('/api/v1/access-grants'),false);
});

test('grants from a previous owner are marked inactive',async()=>{
  const grants=[{id:'g1',kind:'user',name:'old',role:'admin',inactive:true},{id:'g2',kind:'user',name:'new',role:'viewer',inactive:false}];
  const {ctx,element}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin',access:bossAccess},
    '/api/v1/access-grants':()=>grants
  });
  await vm.runInContext('loadAuth()',ctx);
  await vm.runInContext('loadAccessGrants()',ctx);
  let html=element('access-grants').innerHTML;
  assert.match(html,/admin \(inactive\)/);
  assert.doesNotMatch(html,/viewer \(inactive\)/);
  assert.match(html,/admit nobody/);
  assert.match(html,/data-access-remove="g1"/);
  grants.shift();
  await vm.runInContext('loadAccessGrants()',ctx);
  assert.doesNotMatch(element('access-grants').innerHTML,/inactive|admit nobody/i);
});

test('a host shows who enrolled it when that is known',()=>{
  const {ctx,element}=createDashboard();
  ctx.hosts=[{id:'h1',name:'one',provider:'docker',state:'online',enrolledBy:'github:<octocat>',tags:{}}];
  vm.runInContext('renderHosts(hosts)',ctx);
  assert.match(element('hosts').innerHTML,/Enrolled by github:&lt;octocat&gt;/);
  ctx.hosts[0].renewedBy='github:<hubot>';
  vm.runInContext('renderHosts(hosts)',ctx);
  assert.match(element('hosts').innerHTML,/Enrolled by github:&lt;octocat&gt; · Credential renewed by github:&lt;hubot&gt;/);
  delete ctx.hosts[0].renewedBy;
  delete ctx.hosts[0].enrolledBy;
  vm.runInContext('renderHosts(hosts)',ctx);
  assert.doesNotMatch(element('hosts').innerHTML,/Enrolled by/);
});

function sharedPoolForm(endpoints){
  const dash=createDashboard({'/api/v1/github/runner-groups?org=acme':[],...endpoints});
  const {ctx,element}=dash;
  ctx.args=[[{fullName:'acme/api',account:'acme',accountType:'organization',private:true,installationId:77}],
    [{id:'org1',scope:{kind:'organization',owner:'acme'},scaleSetName:'runnerhub',runnerGroupId:5,githubInstallationId:77,allowedRepositories:['acme/web']}],
    [],[{id:77,account:'acme',accountType:'organization'}]];
  element('org-pool-account').value='acme';
  vm.runInContext('renderOrganizationPoolSetup(...args)',ctx);
  vm.runInContext('refresh=async()=>{}',ctx);
  element('org-pool-group').value='5';
  element('org-pool-repositories').selectedOptions=[{value:'acme/api',disabled:false}];
  return dash;
}
const migrationPath='/api/v1/github/organization-pools/migration';

test('pool migration previews first and applies exactly the confirmed preview',async()=>{
  const sent=[];
  const plan={direction:'to-shared',label:'runnerhub',ready:true,previewId:'p1',repositories:['acme/api'],runningJobs:2,blockers:[],notes:[],
    changes:[{action:'disable',poolName:'<b>api</b>',scope:'acme/api',maxConcurrency:2,detail:'kept'}],
    confirmations:[{id:'jobs-waiting-1a',code:'jobs-waiting',detail:'jobs may be waiting'}]};
  const {ctx,element}=sharedPoolForm({[migrationPath]:(_path,options)=>{sent.push(JSON.parse(options.body));return plan}});
  let asked='';
  ctx.window.confirm=text=>{asked=text;return false};
  element('org-pool-name').value='RunnerHub';
  await vm.runInContext("previewOrganizationMigration('to-shared')",ctx);
  assert.deepEqual(sent,[{direction:'to-shared',poolId:'org1',repositories:['acme/api']}]);
  const html=element('org-pool-migration').innerHTML;
  assert.match(html,/2 running job\(s\) will finish/);
  assert.match(html,/jobs may be waiting/);
  assert.match(html,/data-org-pool-migrate-apply/);
  assert.doesNotMatch(html,/<b>api/);
  await vm.runInContext('applyOrganizationMigration({})',ctx);
  assert.match(asked,/jobs may be waiting/);
  assert.equal(sent.length,1,'declining the confirmation must not send anything');
  ctx.window.confirm=()=>true;
  await vm.runInContext('applyOrganizationMigration({})',ctx);
  assert.deepEqual(sent[1],{direction:'to-shared',poolId:'org1',repositories:['acme/api'],apply:true,previewId:'p1',acknowledge:['jobs-waiting-1a']});
  await vm.runInContext('applyOrganizationMigration({})',ctx);
  assert.equal(sent.length,2,'an applied preview cannot be sent again');
});

test('a blocked or outdated migration preview cannot be applied',async()=>{
  const {ctx,element,calls}=sharedPoolForm({[migrationPath]:{direction:'to-shared',label:'runnerhub',ready:false,previewId:'p1',repositories:['acme/api'],
    blockers:[{code:'runner-group',detail:'group does not list acme/api'}]}});
  const count=()=>calls.filter(x=>x===migrationPath).length;
  element('org-pool-name').value='runnerhub';
  await vm.runInContext("previewOrganizationMigration('to-shared')",ctx);
  assert.match(element('org-pool-migration').innerHTML,/group does not list acme\/api/);
  assert.doesNotMatch(element('org-pool-migration').innerHTML,/migrate-apply/);
  await vm.runInContext('applyOrganizationMigration({})',ctx);
  assert.equal(count(),1);
  vm.runInContext('organizationMigration.plan.ready=true',ctx);
  element('org-pool-repositories').handlers.input();
  await vm.runInContext('applyOrganizationMigration({})',ctx);
  assert.equal(count(),1,'editing the form discards the preview');
  element('org-pool-name').value='missing';
  await vm.runInContext("previewOrganizationMigration('to-dedicated')",ctx);
  assert.match(element('org-pool-migration').innerHTML,/No shared pool with this label/);
  assert.equal(count(),1);
});

test('the migration preview shows the existing pool settings and marks form values that are not used',async()=>{
  let limit=['acme/api/.github/workflows/ci.yml@main'];
  const sharedPool={id:'org1',scaleSetName:'runnerhub',egressPolicy:'',maxConcurrency:4,allowedWorkflows:['acme/api/.github/workflows/ci.yml@main'],
    runnerGroupId:5,isolation:'container-trusted',resources:{cpuMillis:2000,memoryBytes:2**32},hostSelector:{zone:'<ci>'}};
  const {ctx,element}=sharedPoolForm({[migrationPath]:{direction:'to-shared',label:'runnerhub',ready:true,previewId:'p1',repositories:['acme/api'],sharedPool,
    get allowedWorkflows(){return limit}}});
  element('org-pool-name').value='runnerhub';
  element('org-pool-concurrency').value='2';
  element('org-pool-isolation').value='container-dind';
  element('org-pool-workflows').value='acme/api/.github/workflows/other.yml@main';
  element('org-pool-group').value='6';
  const fields={'[data-egress-field="policy"]':{value:'internet-only'},'[data-egress-field="allow"]':{value:''}};
  element('org-pool-egress').querySelector=()=>({dataset:{egressPolicy:'',egressAllow:''},querySelector:key=>fields[key]});
  const preview=async()=>{await vm.runInContext("previewOrganizationMigration('to-shared')",ctx);return element('org-pool-migration').innerHTML};
  let html=await preview();
  assert.match(html,/Network access: <strong>open<\/strong>.*?the form says internet-only, which is not used/);
  assert.match(html,/Max concurrent runners: <strong>4<\/strong>.*?the form says 2,/);
  assert.match(html,/Allowed workflows: <strong>acme\/api\/.*?the form says acme\/api\/[^<]*other\.yml@main,/);
  assert.match(html,/Runner group: <strong>group 5<\/strong>.*?the form says group 6,/);
  assert.match(html,/Workload class: <strong>Shared standard<\/strong>.*?the form says Restricted shared publisher,/);
  assert.match(html,/Create \/ update shared pool/);
  assert.doesNotMatch(html,/<ci>/);
  fields['[data-egress-field="policy"]'].value='';
  element('org-pool-concurrency').value='4';element('org-pool-isolation').value='container-trusted';element('org-pool-group').value='5';
  element('org-pool-workflows').value='acme/api/.github/workflows/ci.yml@main';
  html=await preview();
  assert.match(html,/Settings of the shared pool/);
  assert.doesNotMatch(html,/the form says|Create \/ update/);
  // A limit that only the GitHub runner group sets is not "all".
  delete sharedPool.allowedWorkflows;element('org-pool-workflows').value='';
  html=await preview();
  assert.match(html,/Allowed workflows: <strong>acme\/api\/[^<]*ci\.yml@main \(set on the GitHub runner group\)<\/strong><\/li>/);
  limit=null;
  assert.match(await preview(),/Allowed workflows: <strong>unknown/);
  limit=[];
  assert.match(await preview(),/Allowed workflows: <strong>all<\/strong><\/li>/);
});

test('the shared pool form leaves out blank fields, so an existing limit is kept',async()=>{
  const {ctx,element,requestOptions}=sharedPoolForm({});
  const save=async label=>{
    element('org-pool-name').value=label;
    await vm.runInContext('saveOrganizationPool(true)',ctx);
    return JSON.parse(requestOptions.get('/api/v1/github/organization-pools').body);
  };
  element('org-pool-group').value='';
  const identity={organization:'acme',installationId:77,scaleSetName:'RunnerHub',allowedRepositories:['acme/api'],enabled:true};
  assert.deepEqual(await save('RunnerHub'),identity);
  assert.doesNotMatch(element('org-pool-status').textContent,/limited to/);
  element('org-pool-workflows').value=' acme/api/.github/workflows/ci.yml@main, ';
  element('org-pool-concurrency').value='3';
  element('org-pool-group').value='5';
  element('org-pool-isolation').value='container-trusted';
  assert.deepEqual(await save('RunnerHub'),{...identity,isolation:'container-trusted',maxConcurrency:3,runnerGroupId:5,
    allowedWorkflows:['acme/api/.github/workflows/ci.yml@main']});
  // A new pool still needs a runner group.
  requestOptions.clear();element('org-pool-group').value='';element('org-pool-name').value='another';
  await vm.runInContext('saveOrganizationPool(true)',ctx);
  assert.equal(requestOptions.has('/api/v1/github/organization-pools'),false);
  assert.doesNotMatch(fs.readFileSync(__dirname+'/index.html','utf8'),/id="org-pool-concurrency"[^>]* value=/);
});

test('choosing a workload class never replaces a typed scale-set label',()=>{
  const {element}=createDashboard({});
  const select=element('org-pool-isolation');
  const labels=(start,...classes)=>{
    element('org-pool-name').value=start;
    return classes.map(value=>{select.value=value;select.handlers.change({target:select});return element('org-pool-name').value});
  };
  assert.deepEqual(labels('team-ci','container-dind',''),['team-ci','team-ci']);
  assert.deepEqual(labels('runnerhub-org','container-dind','container-trusted',''),['runnerhub-publisher','runnerhub-org','runnerhub-org']);
  assert.deepEqual(labels('runnerhub-publisher','container-trusted',''),['runnerhub-org','runnerhub-publisher']);
  // A label typed in between is the one to bring back.
  labels('runnerhub-org','container-trusted');
  element('org-pool-name').handlers.change();
  assert.deepEqual(labels('runnerhub-publisher','container-trusted',''),['runnerhub-org','runnerhub-publisher']);
});

test('the shared pool form preselects no runner group or workload class',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/github/runner-groups?org=acme':[{id:5,name:'<ci>',visibility:'selected'},{id:6,name:'all',visibility:'all'}]});
  element('org-pool-account').value='acme';
  await vm.runInContext('loadOrganizationRunnerGroups()',ctx);
  assert.match(element('org-pool-group').innerHTML,/^<option value="">Keep current [^<]*<\/option><option value="5">&lt;ci&gt;[^<]*<\/option>$/);
  assert.equal(element('org-pool-group').disabled,false);
  const page=fs.readFileSync(__dirname+'/index.html','utf8');
  assert.match(page,/id="org-pool-isolation"><option value="">Keep current /);
});

test('a save that leaves the workflow field blank says that the limit stayed',async()=>{
  const {ctx,element}=sharedPoolForm({'/api/v1/github/organization-pools':{allowedWorkflows:['a','b']}});
  element('org-pool-name').value='runnerhub';
  element('org-pool-workflows').value='';
  await vm.runInContext('saveOrganizationPool(true)',ctx);
  assert.match(element('org-pool-status').textContent,/still limited to 2 workflow\(s\), because a blank field keeps the limit/);
  element('org-pool-workflows').value='a,b';
  await vm.runInContext('saveOrganizationPool(true)',ctx);
  assert.doesNotMatch(element('org-pool-status').textContent,/still limited/);
  assert.match(fs.readFileSync(__dirname+'/index.html','utf8'),/cannot remove a workflow limit.*"allowedWorkflows": \[\]/);
});

test('refused pool data disappears from the repositories while a form is open',async()=>{
  const endpoints={'/api/v1/pools':[]};
  const {ctx,element}=createDashboard(endpoints);
  await vm.runInContext('refresh()',ctx);
  element('repos').innerHTML='MARKER';
  const find=element('repos').querySelector;
  element('repos').querySelector=selector=>selector==='.repo-config[open]'?{}:find?.(selector);
  await vm.runInContext('refresh()',ctx);
  assert.equal(element('repos').innerHTML,'MARKER');
  endpoints['/api/v1/pools']=httpError(403,'refused');
  await vm.runInContext('refresh()',ctx);
  assert.match(element('repos').innerHTML,/Runner pools could not be loaded/);
});

test('turning a shared pool on or off sends no settings from the page',async()=>{
  const {ctx,element,requestOptions}=sharedPoolForm({});
  vm.runInContext("Object.assign(organizationPoolRecords.get('org1'),{allowedWorkflows:['old'],maxConcurrency:9,isolation:'container-dind',resources:{cpuMillis:1},admissionWeight:4})",ctx);
  element('org-pool-workflows').value='acme/api/.github/workflows/ci.yml@main';
  element('org-pool-concurrency').value='3';
  for(const enabled of [true,false]){
    await vm.runInContext('saveOrganizationPool('+enabled+",organizationPoolRecords.get('org1'))",ctx);
    assert.deepEqual(JSON.parse(requestOptions.get('/api/v1/github/organization-pools').body),
      {organization:'acme',installationId:77,scaleSetName:'runnerhub',allowedRepositories:['acme/web'],enabled});
  }
});

test('the migration preview lists every pool setting',()=>{
  // A field that pools gain must be shown, or named here with a reason.
  const notShown=['id','name','scope','labels','scaleSetName','githubInstallationId','allowedRepositories','scaleSetDisabled', // identity and the move itself
    'trustClass','learningResetAt','githubRepositoryIds'];
  const model=fs.readFileSync(__dirname+'/../internal/core/model.go','utf8').match(/type RunnerPool struct \{([\s\S]*?)\n\}/)[1];
  const fields=[...model.matchAll(/json:"([^",]+)/g)].map(x=>x[1]);
  assert.ok(fields.includes('admissionWeight'));
  const shown=source.match(/function organizationMigrationSettings[\s\S]*?\n\}/)[0]+source.match(/function poolEgressPolicy[\s\S]*?\n\}/)[0];
  assert.deepEqual(fields.filter(x=>!notShown.includes(x)&&!new RegExp('pool\\??\\.'+x+'\\b').test(shown)),[]);
});

test('the migration preview names the fixed and the adaptive warm runners',()=>{
  const {ctx}=createDashboard();
  const shown=pool=>{ctx.pool={maxConcurrency:4,...pool};return vm.runInContext('organizationMigrationSettings(pool,[],true)',ctx).match(/Warm runners: <strong>(.*?)<\/strong>/)[1]};
  assert.equal(shown({minIdle:0}),'none');
  assert.equal(shown({minIdle:1}),'1 for up to 1800 s');
  assert.equal(shown({minIdle:0,adaptiveWarmMax:2,maxIdleAgeSeconds:600}),'adaptive, 0 to 2 (minimum idle 0) for up to 600 s');
});

test('a moved repository edits the shared pool that serves it, not its disabled pools',()=>{
  const {ctx,element}=createDashboard();
  const scope={kind:'repository',owner:'acme',repository:'api'};
  ctx.repos=[{fullName:'acme/api',account:'acme',accountType:'organization',private:true,installationId:77}];
  const org={scope:{kind:'organization',owner:'acme'},githubInstallationId:77,allowedRepositories:['acme/api','acme/web'],resources:{cpuMillis:3000,memoryBytes:2**33}};
  ctx.pools=[{id:'ded',scope,scaleSetName:'runnerhub',githubInstallationId:77,scaleSetDisabled:true,resources:{cpuMillis:1000,memoryBytes:2**30}},
    {id:'ded-pub',scope,scaleSetName:'runnerhub-publisher',isolation:'container-dind',githubInstallationId:77,scaleSetDisabled:true,resources:{}},
    {...org,id:'org1',scaleSetName:'runnerhub',isolation:'container-trusted',maxConcurrency:4},
    {...org,id:'org2',scaleSetName:'runnerhub-publisher',isolation:'container-dind',maxConcurrency:1}];
  const draw=()=>{vm.runInContext('renderRepos(repos,pools,[],[],[],[])',ctx);return element('repos').innerHTML};
  let html=draw();
  assert.match(html,/Configure shared pool resources/);
  assert.doesNotMatch(html,/data-enable-runner/);
  assert.match(html,/applies to all 2 of its repositories/);
  assert.match(html,/data-resource-action="update"[^>]*data-pool-id="org1"/);
  assert.doesNotMatch(html,/data-resource-action="update"[^>]*data-pool-id="ded"/);
  assert.match(html,/Publisher jobs use the shared pool @acme \/ runnerhub-publisher/);
  assert.doesNotMatch(html,/data-publisher-action/);
  // After a move back the dedicated pools serve the repository again.
  ctx.pools=ctx.pools.map(p=>({...p,scaleSetDisabled:p.scope.kind==='organization'}));
  html=draw();
  assert.match(html,/Configure runner resources/);
  assert.match(html,/data-resource-action="update"[^>]*data-pool-id="ded"/);
  assert.match(html,/data-publisher-action/);
  assert.doesNotMatch(html,/shared pool resources|use the shared pool/);
});

test('shared pool usage shows missing measurements as unknown',()=>{
  const {ctx,element}=createDashboard();
  ctx.usage={pools:[{organization:'acme',label:'runnerhub',eligibleRepositories:3,maxConcurrency:4,demand:{runningJobs:1,startingRunners:0,availableJobs:null},
    before:{startedJobs:2,queueWait:{samples:2,p50Seconds:10,p95Seconds:90}},after:{startedJobs:1,queueWait:{samples:0,p50Seconds:null,p95Seconds:null}},
    repositories:[{repository:'acme/<x>',runningJobs:0,sharedSince:null}]}],limitations:['note']};
  vm.runInContext('renderOrganizationPoolUsage(usage)',ctx);
  const html=element('org-pool-usage').innerHTML;
  assert.match(html,/3 eligible repositories · 1 of 4 running · 0 starting · unknown waiting/);
  assert.match(html,/1\.5m · 2\/2/);
  assert.match(html,/— · 0\/1/);
  assert.match(html,/no job yet/);
  assert.doesNotMatch(html,/acme\/<x>/);
});

test('grants say when the App cannot read members, and hosts to check are listed',async()=>{
  const problem='The GitHub App has no permission to read the members of <acme>.';
  let hosts=[{id:'h1',name:'<one>',state:'offline',enrolledBy:'github:gone',adminAccess:'no'},
    {id:'h2',name:'two',state:'online',schedulingDisabled:true,enrolledBy:'github:maybe',adminAccess:'unknown'},
    {id:'h3',name:'three',state:'online',enrolledBy:'github:boss',renewedBy:'github:<gone>',adminAccess:'no'}];
  const {ctx,element}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin',access:bossAccess},
    '/api/v1/access-grants':[{id:'g1',kind:'org',name:'acme',role:'viewer',problem},{id:'g2',kind:'team',name:'acme/ops',role:'admin',problem}],
    '/api/v1/access-grants/hosts':()=>hosts
  });
  await vm.runInContext('loadAuth()',ctx);
  await vm.runInContext('loadAccessGrants()',ctx);
  const html=element('access-grants').innerHTML;
  assert.equal(html.split('no permission to read the members of &lt;acme&gt;').length,2); // Said once.
  assert.match(html,/viewer \(see note\)/);
  const review=element('access-hosts').innerHTML;
  assert.match(review,/&lt;one&gt;/);
  assert.match(review,/None under this name/);
  assert.match(review,/github:&lt;gone&gt;/);
  assert.match(review,/None under at least one of these names/);
  assert.match(review,/Unknown: an organization or team grant/);
  assert.match(review,/online \(scheduling disabled\)/);
  hosts=[];
  await vm.runInContext('loadAccessGrants()',ctx);
  assert.equal(element('access-hosts').innerHTML,'');
});

test('a failed host check does not hide the grants',async()=>{
  const {ctx,element}=createDashboard({
    '/auth/github/status':{enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin',access:bossAccess},
    '/api/v1/access-grants':[{id:'g1',kind:'user',name:'octocat',role:'viewer'}],
    '/api/v1/access-grants/hosts':()=>{throw new Error('store <down>')}
  });
  await vm.runInContext('loadAuth()',ctx);
  await vm.runInContext('loadAccessGrants()',ctx);
  assert.match(element('access-grants').innerHTML,/octocat/);
  assert.match(element('access-hosts').innerHTML,/Could not check who enrolled your hosts: .*&lt;down&gt;/);
});

test('owner-only enrollment blocks the machine form for granted admins only',async()=>{
  const status={enabled:true,authenticated:true,csrf:'csrf',user:'octocat',role:'admin',ownerOnlyEnrollment:true};
  const {ctx,element}=createDashboard({'/auth/github/status':()=>status});
  const blocked=()=>[element('add-machine').disabled,element('machine-scan-fingerprint').disabled,
    !element('machine-owner-only').classList.contains('hidden')].map(Boolean);
  await vm.runInContext('loadAuth()',ctx);
  assert.deepEqual(blocked(),[true,true,true]);
  status.owner=true;
  await vm.runInContext('loadAuth()',ctx);
  assert.deepEqual(blocked(),[false,false,false]);
  delete status.owner;delete status.ownerOnlyEnrollment;
  await vm.runInContext('loadAuth()',ctx);
  assert.deepEqual(blocked(),[false,false,false]);
});

const signedOutFleet=/Sign in to view your runner fleet/;

test('people the API accepts without GitHub get the dashboard, their name and role, and no sign-out',async()=>{
  for(const [access,account,status] of [
    [{via:'proxy',user:'alice <a@x>',role:'viewer',owner:false},'alice <a@x> · viewer',/sign-in proxy signed you in as alice <a@x> with viewer access/],
    [{via:'local',user:'local',role:'admin',owner:true},'No sign-in · admin',/every program on this machine has admin access/]
  ]){
    const {ctx,element,calls}=createDashboard({'/auth/github/status':{enabled:false,access}});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    assert.ok(calls.includes('/api/v1/hosts'));
    assert.doesNotMatch(element('fleet-overview').innerHTML,signedOutFleet);
    assert.match(element('data-freshness').textContent,/^Updated/);
    assert.equal(element('account').textContent,account);
    assert.match(element('authstatus').textContent,status);
    assert.equal(element('logout').classList.contains('hidden'),true);
    assert.equal(element('login').classList.contains('hidden'),true);
    // These need a GitHub session.
    assert.equal(calls.some(path=>path.startsWith('/api/v1/github/')||path.startsWith('/api/v1/access-grants')),false);
    await vm.runInContext('loadHistory()',ctx);
    assert.ok(calls.some(path=>path.startsWith('/api/v1/workers/history')));
  }
});

test('a visitor without access sees only the sign-in page',async()=>{
  for(const status of [{enabled:false},{enabled:true,authenticated:false},{enabled:false,setupUrl:'/setup/github-app'}]){
    const {ctx,element,calls}=createDashboard({'/auth/github/status':status});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    assert.deepEqual(calls,['/auth/github/status']);
    assert.match(element('fleet-overview').innerHTML,status.setupUrl?/Connect it to GitHub to finish the setup/:signedOutFleet);
    assert.equal(element('account').textContent,'');
    assert.equal(element('data-freshness').textContent,status.setupUrl?'Not set up yet':'Sign in required');
  }
});

test('losing or changing a proxy sign-in clears what the last person saw',async()=>{
  const access={via:'proxy',user:'alice',role:'admin',owner:true};
  const {ctx,element,endpoints}=createDashboard({
    '/auth/github/status':{enabled:false,access},
    '/api/v1/hosts':[{id:'h1',name:'alice-box',state:'online',priority:0,userTags:{}}]
  });
  element('apitoken').value='';
  await vm.runInContext('refresh()',ctx);
  assert.match(element('hosts').innerHTML,/alice-box/);
  endpoints['/auth/github/status']={enabled:false,access:{...access,user:'bob',role:'viewer'}};
  endpoints['/api/v1/hosts']=new Error('offline');
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('account').textContent,'bob · viewer');
  assert.doesNotMatch(element('hosts').innerHTML,/alice-box/);
  endpoints['/auth/github/status']={enabled:false};
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('account').textContent,'');
  assert.match(element('fleet-overview').innerHTML,signedOutFleet);
});

test('the status request carries the API token, and a new token is checked at once',async()=>{
  const sent=[];
  const {ctx,element}=createDashboard({'/auth/github/status':(_path,options)=>{
    sent.push(options.headers.authorization);
    return {enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin',
      access:options.headers.authorization?{via:'key',user:'ci',role:'viewer',owner:false}:{via:'github',user:'github:boss',role:'admin',owner:true}};
  }});
  await vm.runInContext('refresh()',ctx);
  assert.equal(element('account').textContent,'API key ci · viewer');
  // The GitHub session is still there to sign out of.
  assert.equal(element('logout').classList.contains('hidden'),false);
  element('apitoken').value='';
  element('apitoken').handlers.input();
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('account').textContent,'API key ci · viewer');
  element('apitoken').handlers.change();
  await flushMicrotasks();
  assert.deepEqual(sent,['Bearer test-token','Bearer test-token',undefined]);
  assert.equal(element('account').textContent,'@boss');
});

test('owner-only enrollment follows the credential the API uses',async()=>{
  const {ctx,element,endpoints}=createDashboard({'/auth/github/status':{enabled:false,ownerOnlyEnrollment:true,access:{via:'proxy',user:'alice',role:'operator',owner:false}}});
  await vm.runInContext('loadAuth()',ctx);
  assert.equal(element('add-machine').disabled,true);
  endpoints['/auth/github/status']={enabled:true,authenticated:true,user:'octocat',role:'admin',ownerOnlyEnrollment:true,access:{via:'key',user:'ops',role:'admin',owner:true}};
  await vm.runInContext('loadAuth()',ctx);
  assert.equal(element('add-machine').disabled,false);
});

test('back and forward on Activity reload the history for every visitor the API accepts',async()=>{
  for(const [status,loads] of [
    [{enabled:false,access:{via:'proxy',user:'alice',role:'viewer',owner:false}},1],
    [{enabled:false,access:{via:'local',user:'local',role:'admin',owner:true}},1],
    [{enabled:false},0]
  ]){
    const {ctx,element,calls}=createDashboard({'/auth/github/status':status});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    vm.runInContext('activityPageVisible=()=>true',ctx);
    calls.length=0;
    ctx.window.handlers.popstate.at(-1)();
    await flushMicrotasks();
    assert.equal(calls.filter(path=>path.startsWith('/api/v1/workers/history')).length,loads);
  }
});

test('with a GitHub session and another credential, the dashboard follows the one the API uses',async()=>{
  const github={enabled:true,authenticated:true,csrf:'csrf',user:'boss',owner:true,role:'admin'};
  for(const [access,token,account,text,section] of [
    [{via:'proxy',user:'alice',role:'viewer',owner:false},'','alice · viewer',/signed you in as alice with viewer access.*also signed in with GitHub as @boss/,false],
    [{via:'key',user:'ci',role:'viewer',owner:false},'k','API key ci · viewer',/API key "ci" with viewer access.*@boss/,false],
    [undefined,'wrong','API key not accepted',/does not accept the API key.*@boss/,false],
    [{via:'key',user:'ops',role:'admin',owner:true},'k','API key ops · admin',/with admin access.*@boss/,true],
    [bossAccess,'','@boss',/^Connected repositories can run/,true]
  ]){
    const {ctx,element,calls}=createDashboard({'/auth/github/status':{...github,access}});
    element('apitoken').value=token;
    await vm.runInContext('refresh()',ctx);
    assert.equal(element('account').textContent,account);
    assert.equal(element('account').title,account);
    assert.match(element('authstatus').textContent,text);
    assert.equal(!element('access-section').classList.contains('hidden'),section,account);
    assert.equal(calls.includes('/api/v1/access-grants'),section,account);
  }
});

test('an expired proxy sign-in clears the page and offers a reload',async()=>{
  const html=(status,extra={})=>({raw:{ok:status<300,status,headers:new Map([['content-type','text/html; charset=utf-8']]),
    text:async()=>'<h1>login</h1>',json:async()=>JSON.parse('<h1>login</h1>'),...extra}});
  const redirect={raw:{type:'opaqueredirect',ok:false,status:0,headers:new Map(),text:async()=>'',json:async()=>JSON.parse('')}};
  for(const answer of [html(401),html(200),redirect,html(401,{headers:new Map([['content-type','text/plain']])}),html(403),html(403,{headers:new Map([['content-type','application/json']])})]){
    const status={enabled:false,access:{via:'proxy',user:'alice',role:'admin',owner:true}};
    const {ctx,element,endpoints,calls,requestOptions}=createDashboard({'/auth/github/status':status,
      '/api/v1/hosts':[{id:'h1',name:'alice-box',state:'online',priority:0,userTags:{}}]});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    assert.match(element('hosts').innerHTML,/alice-box/);
    // Without this, a redirect to another site looks like an outage.
    assert.equal(requestOptions.get('/auth/github/status').redirect,'manual');
    endpoints['/auth/github/status']=answer;
    calls.length=0;
    await vm.runInContext('refresh(true)',ctx);
    assert.deepEqual(calls,['/auth/github/status']);
    assert.match(element('fleet-overview').innerHTML,/sign-in may have expired.*href="\/">Reload</);
    assert.match(element('authstatus').textContent,/sign-in may have expired/);
    assert.equal(element('account').textContent,'');
    assert.equal(element('msg').textContent,'');
    assert.doesNotMatch(element('hosts').innerHTML,/alice-box/);
    // It recovers by itself once the person has signed in again elsewhere.
    endpoints['/auth/github/status']=status;
    await vm.runInContext('refresh()',ctx);
    assert.equal(element('account').textContent,'alice · admin');
    assert.match(element('hosts').innerHTML,/alice-box/);
  }
  const {ctx,element,endpoints,requestOptions}=createDashboard({'/api/v1/hosts':html(200)});
  await assert.rejects(vm.runInContext("j('/api/v1/hosts')",ctx),{message:/sign-in may have expired/,status:401});
  assert.equal(requestOptions.get('/api/v1/hosts').redirect,'manual');
  // An outage is not an expired sign-in.
  endpoints['/auth/github/status']=html(502);
  await vm.runInContext('refresh(true)',ctx);
  assert.doesNotMatch(element('authstatus').textContent,/expired/);
});

// A page with every id of index.html. Whether a real document is cleared too is
// tested in dashboard-browser.cjs, which needs a browser.
function wholePage(dash){
  const page=[...fs.readFileSync(__dirname+'/index.html','utf8').matchAll(/<([a-z0-9]+)\b[^>]*?\sid="([^"]+)"/g)].map(([,tag,id])=>{
    const node=dash.element(id);
    node.tagName=tag.toUpperCase();
    Object.defineProperty(node,'childNodes',{get(){return this.innerHTML||this.textContent?[{}]:[]}});
    node.replaceChildren=()=>{node.innerHTML=node.textContent=''};
    return node;
  });
  assert.ok(page.length>150);
  dash.ctx.Option=class{};
  dash.ctx.document.body.childNodes=page;
  vm.runInContext('rememberPage()',dash.ctx);
  const fixed=['apitoken','login','install','logout','legacy-auth','refresh-now','auto-refresh','repo-show-public'];
  return {
    fill(){
      for(const node of page){
        if(fixed.includes(node.id))continue;
        if(/^(INPUT|TEXTAREA)$/.test(node.tagName))node.value='MARKER';
        else node.textContent='MARKER';
        if(!['account','authstatus','data-freshness'].includes(node.id))node.innerHTML='MARKER';
      }
    },
    left:()=>page.filter(node=>[node.innerHTML,node.textContent,node.value,node.title].some(x=>String(x).includes('MARKER'))).map(node=>node.id)
  };
}
const nextTask=()=>new Promise(resolve=>setTimeout(resolve,5));

test('signing out in any way leaves nothing of the fleet on the page, also after late answers',async()=>{
  const proxy={enabled:false,access:{via:'proxy',user:'MARKER',role:'admin',owner:true}};
  const github={enabled:true,authenticated:true,csrf:'csrf',user:'MARKER',owner:true,role:'admin',access:bossAccess};
  const html={raw:{ok:false,status:401,headers:new Map([['content-type','text/html']])}};
  for(const [before,after,token,action] of [
    [proxy,html,'','refresh(true)'],
    [proxy,{raw:{...html.raw,status:403}},'','refresh(true)'],
    [proxy,{enabled:false},'','refresh(true)'],
    [github,{enabled:true,authenticated:false},'','logout()'],
    [{...proxy,access:{...proxy.access,via:'key'}},{enabled:false},'secret','els.token.value="";els.token.handlers.input();els.token.handlers.change()']
  ]){
    const dash=createDashboard({'/auth/github/status':before,'/auth/logout':{},'/api/v1/hosts':[{id:'h',name:'MARKER',state:'online',userTags:{}}],
      '/api/v1/pools':[{id:'p',name:'MARKER',scope:{kind:'repository',owner:'MARKER',repository:'r'}}],
      '/api/v1/github/connected-repositories':[{fullName:'MARKER/r',private:true,installationId:42}],'/api/v1/github/installations':[{id:42,account:'MARKER'}]});
    const {ctx,element,endpoints,calls,location,session}=dash;
    element('apitoken').value=token;
    const page=wholePage(dash);
    await vm.runInContext('refresh()',ctx);
    assert.match(element('data-freshness').textContent,/^Updated/,element('fleet-data-warning').textContent);
    vm.runInContext("setMachineBootstrap('working',{name:'MARKER',operationId:'o'})",ctx);
    location.search='?h_repository=MARKER&other=1';
    let answerHistory,refuseChange;
    endpoints['/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=']=()=>new Promise(resolve=>{answerHistory=resolve});
    endpoints['/api/v1/change']=()=>new Promise((_,reject)=>{refuseChange=reject});
    void vm.runInContext('loadHistory()',ctx);
    void vm.runInContext("j('/api/v1/change').catch(e=>message('MARKER: '+e.message))",ctx);
    await flushMicrotasks();
    // A feature that reports its own result once the refresh is over.
    const report=vm.runInContext("async()=>{await refresh();document.getElementById('hosts').innerHTML='MARKER'}",ctx);
    page.fill();
    endpoints['/auth/github/status']=after;
    await vm.runInContext(action,ctx);
    await report();
    await nextTask();
    assert.equal(element('data-freshness').textContent,'Sign in required');
    assert.deepEqual(page.left(),[],action);
    assert.equal(location.search,'?other=1');
    assert.equal(session.has('runnerhub-machine-bootstrap-v1'),false);
    answerHistory({items:[{id:'w',repository:'MARKER',state:'deleted'}],total:1});
    refuseChange(new Error('MARKER is busy'));
    await nextTask();
    assert.deepEqual(page.left(),[],action+', after late answers');
    // What the features remember must not bring anything back either.
    calls.length=0;
    vm.runInContext('rerenderRepositories();updateBulkCount();renderMachineBootstrap();updateHistoryFilterSuggestions();void refreshRecentOperations();void refreshMachineOperation();void loadHistory()',ctx);
    await nextTask();
    assert.deepEqual(page.left(),[],action);
    assert.deepEqual(calls,[]);
    // Nor may the next person to sign in see it.
    for(const path of Object.keys(endpoints))if(path.startsWith('/api/'))delete endpoints[path];
    endpoints['/auth/github/status']={enabled:false,access:{via:'proxy',user:'bob',role:'viewer',owner:false}};
    await vm.runInContext('refresh(true)',ctx);
    vm.runInContext('rerenderRepositories();renderMachineBootstrap()',ctx);
    assert.match(element('data-freshness').textContent,/^Updated/);
    assert.deepEqual(page.left(),[],action+', then someone else');
  }
});

test('an answer for the previous person never reaches the next one',async()=>{
  const as=user=>({enabled:false,access:{via:'proxy',user,role:'admin',owner:true}});
  for(const failed of [false,true]){
    const {ctx,element,endpoints}=createDashboard({'/auth/github/status':as('alice')});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    let answer;
    endpoints['/api/v1/slow']=()=>new Promise((resolve,reject)=>{answer=failed?reject:resolve});
    const late=vm.runInContext("j('/api/v1/slow')",ctx);
    await flushMicrotasks();
    endpoints['/auth/github/status']=as('bob');
    await vm.runInContext('refresh(true)',ctx);
    answer(failed?new Error('alice-box is busy'):{name:'alice-box'});
    // Not even as an error: the caller could put a name into the message.
    assert.equal(await Promise.race([late.then(()=>'answered',()=>'failed'),nextTask()]),undefined);
  }
});

test('a signed-out visitor keeps the history filters of the link they opened',async()=>{
  const refused=Object.assign(new Error('unauthorized'),{status:401,response:{error:'unauthorized'}});
  const dash=createDashboard({'/auth/github/status':{enabled:false},'/api/v1/operations?limit=10':refused});
  dash.element('apitoken').value='';
  dash.location.search='?h_repository=a%2Fb';
  wholePage(dash);
  const early=vm.runInContext('restoreHistoryFiltersFromURL();refreshRecentOperations()',dash.ctx);
  await vm.runInContext('refresh()',dash.ctx);
  await early;
  await nextTask();
  assert.equal(dash.element('history-repo').value,'a/b');
  assert.equal(dash.location.search,'?h_repository=a%2Fb');
});

const proxyUser=(user,role='admin')=>({enabled:false,access:{via:'proxy',user,role,owner:role==='admin'}});
const proxyPage=status=>({raw:{ok:status<300,status,headers:new Map([['content-type','text/html']]),text:async()=>'<h1>no</h1>',json:async()=>JSON.parse('<h1>')}});

test("a proxy's 403 page for a request asks once who is looking and clears nothing by itself",async()=>{
  const {ctx,element,endpoints,calls}=createDashboard({'/auth/github/status':proxyUser('alice'),
    '/api/v1/hosts':[{id:'h',name:'alice-box',state:'online',userTags:{}}],'/api/v1/latency?window=30d':{pools:[]}});
  element('apitoken').value='';
  await vm.runInContext('refresh()',ctx);
  for(const path of ['/api/v1/hosts','/api/v1/pools','/api/v1/change'])endpoints[path]=proxyPage(403);
  calls.length=0;
  await vm.runInContext('refresh()',ctx);
  await nextTask();
  assert.equal(calls.filter(path=>path==='/auth/github/status').length,1);
  assert.match(element('hosts').innerHTML,/alice-box/);
  assert.match(element('fleet-data-warning').textContent,/proxy in front of RunnerHub refused this \(HTTP 403\)/);
  await assert.rejects(vm.runInContext("j('/api/v1/change')",ctx),error=>/refused this/.test(error.message)&&error.status===undefined);
  assert.equal(calls.filter(path=>path==='/auth/github/status').length,1);
  // The same refusal clears the page if the sign-in really is over.
  vm.runInContext('signInCheckedAt=0',ctx);
  endpoints['/auth/github/status']=proxyPage(403);
  await assert.rejects(vm.runInContext("j('/api/v1/change')",ctx));
  await nextTask();
  assert.equal(element('data-freshness').textContent,'Sign in required');
  assert.doesNotMatch(element('hosts').innerHTML,/alice-box/);
});

test('a page that Back brings out of memory stays hidden until the same person is confirmed',async()=>{
  const down=proxyPage(502);
  for(const [answer,shown,kept] of [[proxyUser('alice'),true,true],[proxyUser('alice','viewer'),true,true],
    [proxyUser('bob'),true,false],[proxyPage(403),true,false],[{enabled:false},true,false],[down,false,true],[new Error('offline'),false,true]]){
    const dash=createDashboard({'/auth/github/status':proxyUser('alice'),'/api/v1/hosts':[{id:'h',name:'alice-box',state:'online',userTags:{}}]});
    const {ctx,element,document,endpoints}=dash;
    const hidden=()=>document.body.classList.names.has('checking-sign-in');
    element('apitoken').value='';
    wholePage(dash);
    await vm.runInContext('refresh()',ctx);
    element('machine-password').value='secret';
    vm.runInContext('hidePage()',ctx); // pagehide
    assert.equal(hidden(),true);
    endpoints['/auth/github/status']=()=>new Promise(()=>{});
    vm.runInContext('checkRestoredPage()',ctx);
    await nextTask();
    assert.equal(hidden(),true);
    vm.runInContext('activeRefreshController.abort()',ctx);
    await nextTask();
    assert.equal(hidden(),true);
    // A status that was asked for before the page was put away proves nothing.
    let old;
    endpoints['/auth/github/status']=()=>new Promise(resolve=>{old=resolve});
    vm.runInContext('pageHidden=false;void refresh(true)',ctx);
    await flushMicrotasks();
    vm.runInContext('hidePage()',ctx);
    let now;
    endpoints['/auth/github/status']=()=>new Promise(resolve=>{now=resolve});
    old(proxyUser('alice'));
    await flushMicrotasks();
    assert.equal(hidden(),true);
    vm.runInContext('checkRestoredPage()',ctx);
    await nextTask();
    assert.equal(hidden(),true);
    assert.match(element('sign-in-check').textContent,/Checking your sign-in/);
    endpoints['/auth/github/status']=answer;
    now(proxyPage(502));
    await nextTask();
    // Without an answer it says why, and the timer asks again.
    if(hidden())await vm.runInContext('refresh()',ctx);
    assert.equal(hidden(),!shown);
    if(!shown)assert.match(element('sign-in-check').textContent,/stays hidden.*(HTTP 502|offline)/);
    else assert.equal(element('sign-in-check').textContent,'');
    assert.equal(element('machine-password').value,kept?'secret':'');
    if(!shown){
      endpoints['/auth/github/status']=proxyUser('alice');
      await vm.runInContext('refresh()',ctx);
      assert.equal(hidden(),false);
    }
  }
});

test("adding a machine for the last person writes nothing into the next person's page",async()=>{
  for(const failed of [false,true]){
    const {ctx,element,endpoints,session}=createDashboard({'/auth/github/status':proxyUser('alice')});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    for(const id of ['machine-address','machine-user','machine-name','machine-host-fingerprint'])element(id).value='alice-box';
    let answer;
    endpoints['/api/v1/hosts/bootstrap-operations']=()=>new Promise((resolve,reject)=>{answer=failed?reject:resolve});
    void vm.runInContext('addMachine()',ctx);
    const never=()=>new Promise(()=>{});
    Object.assign(endpoints,{'/api/v1/fleet-alert-delivery/test':never,'/api/v1/deployer/apps':never,'/api/v1/operations/o':never});
    void vm.runInContext("sendAlertDeliveryTest();loadManagedDeployerApps(true);changeAccess(()=>j('/api/v1/fleet-alert-delivery/test'));refreshMachineOperation.call(machineBootstrap.operationId='o')",ctx);
    await flushMicrotasks();
    assert.equal(vm.runInContext('machineOperationPolling&&accessGrantsBusy&&alertTestPending&&deployerAppsBusy',ctx),true);
    assert.match(session.get('runnerhub-machine-bootstrap-v1'),/alice-box/);
    endpoints['/auth/github/status']=proxyUser('bob');
    await vm.runInContext('refresh(true)',ctx);
    answer(failed?new Error('alice-box'):{id:'o',target:'alice-box'});
    await nextTask();
    assert.equal(session.has('runnerhub-machine-bootstrap-v1'),false);
    assert.doesNotMatch(element('machine-bootstrap-status').innerHTML+element('msg').textContent,/alice-box/);
    // The next person's own actions are not blocked by it.
    assert.equal(vm.runInContext('machineOperationPolling||bulkConnecting||accessGrantsBusy||alertTestPending||deployerAppsBusy',ctx),false);
  }
});

test('another role of the same person keeps forms and results, and drops only what it may not see',async()=>{
  const refused=Object.assign(new Error('x'),{status:403,response:{error:'forbidden'}});
  const down=Object.assign(new Error('x'),{status:500,response:{error:'down'}});
  const {ctx,element,endpoints,session}=createDashboard({'/auth/github/status':proxyUser('alice'),
    '/api/v1/hosts':[{id:'h',name:'visible-box',state:'online',userTags:{}}],
    '/api/v1/audit?limit=12':[{actor:'x',action:'secret-action',result:'ok'}],'/api/v1/scalesets/status':[{poolId:'secret'}],
    '/api/v1/operations?limit=10':[{id:'o',target:'secret-machine',state:'succeeded'}],
    '/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=':{items:[{id:'w',repository:'secret/repo',state:'deleted'}],total:1}});
  element('apitoken').value='';
  await vm.runInContext('refresh()',ctx);
  await vm.runInContext('loadHistory()',ctx);
  await nextTask();
  assert.match(element('history-results').innerHTML,/secret\/repo/);
  assert.match(element('machine-operations').innerHTML,/secret-machine/);
  element('machine-name').value='half-typed';
  element('smoke-job-url').value='https://example.test';
  vm.runInContext("setMachineBootstrap('succeeded',{name:'my-machine'});message('Saved.','success');hostDrafts.set('h',{priority:5});bulkSelected.add('a/b');connectAllResults.set('a/b',{repository:'a/b',ok:true})",ctx);
  endpoints['/auth/github/status']=proxyUser('alice','viewer');
  endpoints['/api/v1/audit?limit=12']=refused;
  // What cannot be read now may be something the role lost.
  endpoints['/api/v1/operations?limit=10']=down;
  endpoints['/api/v1/scalesets/status']=down;
  assert.equal(vm.runInContext('snapshot.scalesets.length',ctx),1);
  await vm.runInContext('refresh(true)',ctx);
  await nextTask();
  assert.equal(element('account').textContent,'alice · viewer');
  assert.match(element('hosts').innerHTML,/visible-box/);
  assert.equal(vm.runInContext('snapshot.scalesets',ctx),undefined);
  for(const id of ['audit','machine-operations','history-results'])assert.doesNotMatch(element(id).innerHTML,/secret/,id);
  assert.equal(element('machine-name').value,'half-typed');
  assert.equal(element('smoke-job-url').value,'https://example.test');
  assert.equal(element('msg').textContent,'Saved.');
  assert.match(element('machine-bootstrap-status').innerHTML,/my-machine/);
  assert.match(session.get('runnerhub-machine-bootstrap-v1'),/my-machine/);
  assert.equal(vm.runInContext('hostDrafts.size+bulkSelected.size+connectAllResults.size',ctx),3);
});

test('history entries from before a sign-out or of someone else do not fill the filters',async()=>{
  const {ctx,element,endpoints,location,history}=createDashboard({'/auth/github/status':proxyUser('alice')});
  element('apitoken').value='';
  await vm.runInContext('refresh()',ctx);
  element('history-repo').value='alice/secret';
  vm.runInContext('writeHistoryFiltersToURL()',ctx);
  const old={state:history.state,search:location.search};
  const back=entry=>{history.state=entry.state;location.search=entry.search;ctx.window.handlers.popstate.at(-1)()};
  element('history-repo').value='';
  back(old); // Her own.
  assert.equal(element('history-repo').value,'alice/secret');
  endpoints['/auth/github/status']=proxyPage(403);
  await vm.runInContext('refresh(true)',ctx);
  for(const user of ['alice','bob']){
    endpoints['/auth/github/status']=proxyUser(user);
    await vm.runInContext('refresh(true)',ctx);
    back(old);
    assert.equal(element('history-repo').value,'');
    assert.equal(location.search,'');
  }
  // A jump within the page makes an entry without a mark. It is the visitor's own.
  back({state:null,search:'?h_repository=bob%2Fapp'});
  assert.equal(element('history-repo').value,'bob/app');
});

test("signing in on the proxy's own pages, which reloads the dashboard, also ends the last visit",async()=>{
  for(const [status,same] of [[proxyUser('alice','viewer'),true],[proxyUser('bob'),false],[{enabled:false},false]]){
    const storage=new Map([['runnerhub-hidden-repo-accounts','["alice-org"]']]),session=new Map();
    const first=createDashboard({'/auth/github/status':proxyUser('alice')},storage,session);
    first.element('apitoken').value='';
    await vm.runInContext('refresh()',first.ctx);
    first.element('history-repo').value='alice/secret';
    vm.runInContext("writeHistoryFiltersToURL();setMachineBootstrap('succeeded',{name:'alice-box'})",first.ctx);
    for(const link of [false,true]){
      const next=createDashboard({'/auth/github/status':status},storage,new Map(session));
      next.element('apitoken').value='';
      next.history.state=link?null:first.history.state;
      next.location.search=first.location.search;
      vm.runInContext('openHistoryEntry()',next.ctx);
      await vm.runInContext('refresh()',next.ctx);
      // A link that was opened just now belongs to whoever opened it.
      assert.equal(next.element('history-repo').value,same||link?'alice/secret':'');
      assert.equal(next.session.has('runnerhub-machine-bootstrap-v1'),same);
      assert.equal(/alice-box/.test(next.element('machine-bootstrap-status').innerHTML),same);
    }
    // Kept after a sign-out, for the same person's return.
    assert.equal(storage.has('runnerhub-hidden-repo-accounts'),status.access?.user!=='bob');
  }
});

test('an API key counts once it is complete, not while it is typed',async()=>{
  const {ctx,element,calls,requestOptions,session}=createDashboard({'/auth/github/status':proxyUser('alice')});
  const key=element('apitoken');
  key.value='';key.handlers.input();key.handlers.change();
  await nextTask();
  element('machine-name').value='half-typed';
  for(const text of ['s','se','sec']){key.value=text;key.handlers.input()}
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(requestOptions.get('/api/v1/hosts').headers.authorization,undefined);
  assert.equal(element('machine-name').value,'half-typed');
  assert.equal(session.get('runnerhub-token'),'');
  calls.length=0;
  key.handlers.change();key.handlers.blur();
  await nextTask();
  assert.equal(calls.filter(path=>path==='/auth/github/status').length,1);
  assert.equal(requestOptions.get('/api/v1/hosts').headers.authorization,'Bearer sec');
  assert.equal(session.get('runnerhub-token'),'sec');
});

test('an API key that hides the sign-in from the proxy is named as a possible cause',async()=>{
  const refused=status=>({raw:{ok:false,status,type:status?'basic':'opaqueredirect',headers:new Map([['content-type','text/html']])}});
  for(const [token,status,hint] of [['k',401,true],['',401,false],['k',0,false]]){
    const {ctx,element}=createDashboard({'/auth/github/status':refused(status)});
    element('apitoken').value=token;
    await vm.runInContext('refresh()',ctx);
    for(const text of [element('authstatus').textContent,element('fleet-overview').innerHTML]){
      assert.match(text,/may have expired/);
      assert.equal(/clear the API key/.test(text),hint);
    }
  }
});

test('an outage is named with its status, keeps the page, and the message goes once a refresh works',async()=>{
  const down={raw:{ok:false,status:502,headers:new Map([['content-type','text/html']]),text:async()=>'<h1>Bad Gateway</h1>',json:async()=>JSON.parse('<')}};
  const ok={enabled:false,access:{via:'proxy',user:'alice',role:'admin',owner:true}};
  const hosts=[{id:'h',name:'alice-box',state:'online',userTags:{}}];
  const {ctx,element,endpoints}=createDashboard({'/auth/github/status':ok,'/api/v1/hosts':hosts});
  element('apitoken').value='';
  await vm.runInContext('refresh()',ctx);
  endpoints['/auth/github/status']=endpoints['/api/v1/hosts']=down;
  await vm.runInContext('refresh(true)',ctx);
  assert.match(element('msg').textContent,/unavailable \(HTTP 502\)/);
  assert.match(element('fleet-data-warning').textContent,/hosts: HTTP 502/);
  assert.match(element('hosts').innerHTML,/alice-box/);
  endpoints['/auth/github/status']=ok;endpoints['/api/v1/hosts']=hosts;
  await vm.runInContext('refresh()',ctx);
  assert.equal(element('msg').textContent,'');
});

test('the queue latency table goes when the API starts refusing, but stays through an outage',async()=>{
  const path='/api/v1/latency?window=30d';
  const {ctx,element,endpoints}=createDashboard({[path]:{pools:[{poolId:'p',poolName:'secret-pool'}]}});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('queue-latency').innerHTML,/secret-pool/);
  for(const [status,kept] of [[500,true],[403,false]]){
    endpoints[path]=Object.assign(new Error('no'),{status,response:{error:'no'}});
    await vm.runInContext('refresh(true)',ctx);
    assert.equal(/secret-pool/.test(element('queue-latency').innerHTML),kept);
  }
});

test('lists that never loaded read as unavailable, not as an empty fleet',async()=>{
  const down=()=>{throw new TypeError('Failed to fetch')};
  const endpoints={'/api/v1/hosts':down,'/api/v1/pools':down,'/api/v1/workers?excludeDeleted=true':down,
    '/api/v1/fleet-alerts':down};
  const {ctx,element}=createDashboard(endpoints);
  await vm.runInContext('refresh()',ctx);
  for(const id of ['fleet-overview','hosts','pools','active-runners'])
    assert.match(element(id).innerHTML,/could not be loaded/,id);
  assert.equal(element('data-freshness').textContent,'Refresh failed');
  assert.equal(element('fleet-alerts').innerHTML,'');
  assert.match(element('fleet-data-warning').textContent,/hosts, pools, workers, fleetAlerts: Failed to fetch/);
  assert.doesNotMatch(element('fleet-data-warning').textContent,/API token/);
});

test('an outage after a good load keeps the data and its time',async()=>{
  const endpoints={'/api/v1/hosts':[{id:'h1',name:'box',state:'online',userTags:{}}]};
  const {ctx,element}=createDashboard(endpoints);
  await vm.runInContext('refresh()',ctx);
  const down=()=>{throw new TypeError('Failed to fetch')};
  for(const path of ['/api/v1/hosts','/api/v1/pools','/api/v1/workers?excludeDeleted=true'])endpoints[path]=down;
  await vm.runInContext('refresh(true)',ctx);
  assert.match(element('hosts').innerHTML,/box/);
  assert.match(element('data-freshness').textContent,/^Refresh failed · data from /);
});

test('a rejected API token is named in the warning',async()=>{
  const denied=Object.assign(new Error('unauthorized'),{status:401,response:{error:'unauthorized'}});
  const {ctx,element}=createDashboard({'/api/v1/hosts':denied,'/api/v1/pools':denied});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('fleet-data-warning').textContent,/^The API token was not accepted\./);
  assert.match(element('hosts').innerHTML,/could not be loaded/);
});

test('a proxy error page is reported by status, not shown as HTML',async()=>{
  const {ctx}=createDashboard();
  ctx.fetch=async()=>({ok:false,status:502,text:async()=>'<html><h1>502 Bad Gateway</h1></html>'});
  await assert.rejects(vm.runInContext("j('/api/v1/x')",ctx),error=>error.message==='HTTP 502');
});

test('wide tables scroll from the keyboard and wrap free-text columns',()=>{
  const {ctx}=createDashboard();
  const html=vm.runInContext(`tab([{a:'<b>',b:'x'}],[['Repository',r=>r.a],['Age',r=>r.b]])`,ctx);
  assert.match(html,/^<div class="table-wrap" tabindex="0" role="region" aria-label="Table: Repository, Age"/);
  assert.match(html,/<td><div class="cell-wrap">&lt;b&gt;<\/div><\/td><td>x<\/td>/);
});

const failRead=()=>{throw new TypeError('Failed to fetch')};
const httpError=(status,detail)=>Object.assign(new Error(detail),{status,response:{error:detail,detail}});
const statusRepo={fullName:'acme/app',private:true,installationId:7,defaultBranch:'main'};
const connectedPool={id:'p1',githubInstallationId:7,scaleSetName:'runnerhub',scope:{kind:'repository',owner:'acme',repository:'app'},maxConcurrency:6,resources:{cpuMillis:8000,memoryBytes:2**34}};

test('each repository hotspot table keeps its own focus identity',()=>{
  const {ctx}=createDashboard();
  const key=name=>vm.runInContext(`renderEfficiencyHotspots([{workflow:'w',jobName:'j'}],'${name}')`,ctx).match(/data-focus-key="([^"]+)"/)[1];
  assert.notEqual(key('acme/one'),key('acme/two'));
});

test('the data time is the oldest list still shown, not the latest success',async()=>{
  const endpoints={};
  const {ctx,element}=createDashboard(endpoints);
  await vm.runInContext('refresh()',ctx);
  vm.runInContext('snapshotAt.hosts=Date.UTC(2020,0,1,3,4,5)',ctx);
  const old=vm.runInContext('fmtClock(snapshotAt.hosts)',ctx);
  endpoints['/api/v1/hosts']=failRead;
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('data-freshness').textContent,'Partial update · data from '+old);
  endpoints['/api/v1/pools']=endpoints['/api/v1/workers?excludeDeleted=true']=failRead;
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('data-freshness').textContent,'Refresh failed · data from '+old);
});

test('no repository is offered Connect while the pool list is unknown',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/pools':failRead,'/api/v1/github/connected-repositories':[statusRepo]});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('repos').innerHTML,/Runner pools could not be loaded/);
  assert.doesNotMatch(element('repos').innerHTML,/data-resource-action|Not connected/);
  assert.match(element('ci-efficiency').innerHTML,/CI efficiency could not be loaded/);
  assert.match(element('repository-onboarding-checks').innerHTML,/could not be checked/);
});

test('lists that failed are not counted as zero or reported as none',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/pools':[connectedPool],'/api/v1/github/connected-repositories':[statusRepo],
    '/api/v1/hosts':failRead,'/api/v1/scalesets/status':failRead,'/api/v1/audit?limit=12':failRead,
    '/api/v1/github/installations':failRead});
  await vm.runInContext('refresh()',ctx);
  const checks=element('repository-onboarding-checks').innerHTML;
  assert.doesNotMatch(checks,/0 of 0 host|0 account installation|0 of 1 ready/);
  assert.match(checks,/3 could not be checked/);
  assert.match(element('audit').innerHTML,/Audit events could not be loaded/);
  assert.match(element('repos').innerHTML,/Listener unknown/);
  assert.match(element('repos').innerHTML,/Account list could not be loaded/);
});

test('unknown listener status is not shown as zero ready',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/pools':[connectedPool],'/api/v1/scalesets/status':failRead,'/api/v1/runtime-health':failRead});
  await vm.runInContext('refresh()',ctx);
  const overview=element('fleet-overview').innerHTML;
  assert.match(overview,/— \/ 1/);
  assert.match(overview,/Listener status could not be loaded/);
  assert.doesNotMatch(overview,/listener unknown|runtime unknown/);
});

test('the repository card asks the server to create, never to overwrite',async()=>{
  const {ctx,calls,requestOptions}=createDashboard();
  const panel={querySelector:selector=>({value:selector.includes('cpu')?'2.5':selector.includes('memory')?'4':'2',checked:false,dataset:{}})};
  ctx.button={dataset:{resourceAction:'connect',repo:'acme/app',installation:'7'},closest:()=>panel};
  vm.runInContext('readEgress=()=>({})',ctx);
  await vm.runInContext('saveRepositoryResources(button)',ctx);
  assert.ok(calls.includes('/api/v1/github/connect'));
  assert.equal(JSON.parse(requestOptions.get('/api/v1/github/connect').body).createOnly,true);
});

test('a viewer or operator refused the deployer status sees no failure warning',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/deployer/status':httpError(403,'deployer configuration requires admin access')});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('data-freshness').textContent,/^Updated · /);
  assert.equal(element('fleet-data-warning').textContent,'');
  assert.equal(element('deployer-summary').textContent,'Admin only');
});

test('Deployments is hidden when the redeployer is turned off, except while CI is paused',async()=>{
  const endpoints={
    '/api/v1/deployer/status':{available:false,disabled:true,detail:'the TrueNAS redeployer is turned off'},
    '/api/v1/maintenance':{paused:false},
    '/api/v1/hosts':[{id:'h1',name:'nas',provider:'docker',state:'online'}]
  };
  const dashboard=createDashboard(endpoints);
  const {ctx,element,location}=dashboard;
  const link=element('deployments-link');
  const hidden=id=>element(id).classList.contains('hidden');
  Object.assign(link,{dataset:{page:'deployments'},getAttribute:()=>'#deployments-section'});
  ctx.links=[{dataset:{page:'overview'},getAttribute:()=>'#overview-section'},link];
  const page=()=>vm.runInContext("dashboardPageFromHash('#deployments-section',links)",ctx);
  vm.runInContext('var shown=0,portChecks=0;showPageFromHash=()=>{shown++};renderDeployerPortHosts=()=>{portChecks++}',ctx);
  location.hash='#deployments-section';
  assert.equal(page(),'deployments');

  await vm.runInContext('refresh()',ctx);
  assert.ok(hidden('deployments-link')&&hidden('deployer-managed')&&hidden('deployer-setup'));
  assert.equal(page(),'overview');
  assert.equal(ctx.shown,1);
  assert.equal(ctx.portChecks,0,'no port check on the host');

  // Another refresh changes nothing, so it must not scroll the open page.
  await vm.runInContext('refresh()',ctx);
  assert.equal(ctx.shown,1);

  endpoints['/api/v1/maintenance']={paused:true,activeWorkers:0,phase:'ready_to_redeploy',generation:'mnt-abc'};
  await vm.runInContext('refresh()',ctx);
  assert.ok(!hidden('deployments-link')&&hidden('deployer-managed')&&hidden('deployer-setup'));
  assert.equal(page(),'deployments');
  assert.match(element('deployer-status').innerHTML,/data-maintenance-resume="mnt-abc"/);

  // Viewers are refused the status, and the refusal says that the feature is off.
  endpoints['/api/v1/maintenance']={paused:false};
  endpoints['/api/v1/deployer/status']=httpError(403,'the TrueNAS redeployer is turned off on this RunnerHub');
  await vm.runInContext('refresh()',ctx);
  assert.ok(hidden('deployments-link'));
  assert.equal(element('fleet-data-warning').textContent,'');

  // A failed read is not a sign that the feature is on.
  endpoints['/api/v1/deployer/status']=new Error('boom');
  await vm.runInContext('refresh()',ctx);
  assert.ok(hidden('deployments-link'));
  await vm.runInContext('delete snapshot.deployer;refresh()',ctx);
  assert.equal(ctx.portChecks,0);

  endpoints['/api/v1/deployer/status']={available:true,configured:false};
  await vm.runInContext('refresh()',ctx);
  assert.ok(!hidden('deployments-link')&&!hidden('deployer-managed')&&!hidden('deployer-setup'));
  assert.equal(ctx.portChecks,1);
});

test('a sign-in status failure is cleared once the status loads again',async()=>{
  const endpoints={'/auth/github/status':new Error('boom')};
  const {ctx,element}=createDashboard(endpoints);
  await vm.runInContext('refresh()',ctx);
  assert.match(element('msg').textContent,/Sign-in status could not be checked: boom/);
  delete endpoints['/auth/github/status'];
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('msg').textContent,'');
});

test('a failed first sign-in check is not shown as signed out',async()=>{
  const {ctx,element}=createDashboard({'/auth/github/status':new Error('boom')});
  element('apitoken').value='';
  vm.runInContext("els.token.value=''",ctx);
  await vm.runInContext('refresh()',ctx);
  assert.match(element('fleet-overview').innerHTML,/could not be loaded/);
  assert.doesNotMatch(element('fleet-overview').innerHTML,/Sign in|API token/);
  assert.equal(element('data-freshness').textContent,'Refresh failed');
});

test('a proxy error on the sign-in status keeps the session and its data',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/hosts':[{id:'h1',name:'box',state:'online',userTags:{}}]});
  vm.runInContext("els.token.value=''",ctx);
  await vm.runInContext('refresh()',ctx);
  const fetch=ctx.fetch;
  ctx.fetch=async(path,options)=>path==='/auth/github/status'
    ?{ok:false,status:502,json:async()=>({error:'bad gateway'})}:fetch(path,options);
  await vm.runInContext('refresh(true)',ctx);
  assert.match(element('hosts').innerHTML,/box/);
  assert.equal(element('account').textContent,'@tester');
});

test('a rejected token shows the field the warning points to',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/hosts':httpError(401,'unauthorized')});
  element('legacy-auth').classList.toggle('hidden',true);
  await vm.runInContext('refresh()',ctx);
  assert.match(element('fleet-data-warning').textContent,/Advanced: API token/);
  assert.equal(element('legacy-auth').classList.contains('hidden'),false);
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('legacy-auth').classList.contains('hidden'),false);
});

// Two pages, their nav links and headings, enough for the real navigation code.
function fakeNavigation(dashboard){
  const {ctx,document,element,location}=dashboard;
  const focused=[],handlers={},frames=[];
  const views=['overview','repositories'].map(page=>{
    const heading={focus(){focused.push(page)}};
    return {dataset:{pageView:page},classList:{toggle(){}},querySelector:()=>heading};
  });
  const links=views.map(view=>{
    const page=view.dataset.pageView;
    const link={dataset:{page},handlers:{},getAttribute:()=>'#'+page+'-section',setAttribute(){},removeAttribute(){},
      addEventListener(name,handler){this.handlers[name]=handler},
      click(){this.handlers.click({preventDefault(){}})}};
    return link;
  });
  document.querySelectorAll=selector=>selector.startsWith('.page-nav')?links:selector==='[data-page-view]'?views:[];
  document.addEventListener=(name,handler)=>{handlers[name]=handler};
  ctx.window.addEventListener=(name,handler)=>{handlers[name]=handler};
  ctx.window.scrollTo=()=>{};
  ctx.requestAnimationFrame=frame=>frames.push(frame);
  element('apitoken').focus=()=>focused.push('token');
  vm.runInContext('initPageNav()',ctx);
  return {focused,handlers,links,location,views,flush:()=>frames.splice(0).forEach(frame=>frame())};
}

test('the API token link opens and focuses the token field',()=>{
  const dashboard=createDashboard();
  const nav=fakeNavigation(dashboard);
  let prevented=false;
  nav.handlers.click({target:{closest:selector=>selector==='[data-use-token]'?{}:null},preventDefault(){prevented=true}});
  assert.ok(prevented);
  assert.equal(dashboard.element('legacy-auth').open,true);
  assert.deepEqual(nav.focused,['repositories','token']);
});

test('a link to another page moves focus to its heading',()=>{
  const dashboard=createDashboard();
  const nav=fakeNavigation(dashboard);
  nav.flush();
  dashboard.document.activeElement={closest:()=>nav.views[0]};
  nav.location.hash='#repositories-section';
  nav.handlers.popstate();
  nav.flush();
  assert.deepEqual(nav.focused,['repositories']);
});

test('leaving a page with browser Back closes its open dialog',()=>{
  const nav=fakeNavigation(createDashboard());
  let closed=0;
  nav.views[1].querySelectorAll=selector=>selector==='dialog[open]'?[{close(){closed++}}]:[];
  nav.location.hash='#repositories-section';
  nav.handlers.popstate();
  assert.equal(closed,0);
  nav.location.hash='#overview-section';
  nav.handlers.popstate();
  assert.equal(closed,1);
});

test('host and repository cards are named and the workflow text is labelled',()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("renderHosts([{id:'h1',name:'box',state:'online',userTags:{}}])",ctx);
  assert.match(element('hosts').innerHTML,/<article class="host-card"[^>]* aria-label="box"/);
  ctx.repo=statusRepo;
  vm.runInContext('renderRepos([repo],[],[],[],[],[])',ctx);
  assert.match(element('repos').innerHTML,/<article class="repo"[^>]* aria-label="acme\/app"/);
  assert.match(vm.runInContext('vercelProfileEditor(repo,null,null,null,true,true)',ctx),/<textarea [^>]*aria-label="Production workflow"/);
});

test('lists read as loading until the first answer',()=>{
  const page=fs.readFileSync(__dirname+'/index.html','utf8');
  for(const [id,what] of [['hosts','hosts'],['pools','pools'],['active-runners','runners']])
    assert.ok(page.includes('<div id="'+id+'"><div class="empty">Loading '+what+'…</div></div>'),id);
});

test('a null list answer is an empty list, not a failed load',async()=>{
  for(const installations of [null,[{account:'acme',accountType:'Organization'}]]){
    const {ctx,element}=createDashboard({'/api/v1/hosts':null,'/api/v1/pools':null,'/api/v1/audit?limit=12':null,
      '/api/v1/github/installations':installations,'/api/v1/github/connected-repositories':null});
    await vm.runInContext('refresh()',ctx);
    for(const id of ['hosts','pools','audit','repos','repository-onboarding-checks'])
      assert.doesNotMatch(element(id).innerHTML,/could not be loaded|Could not be loaded/,id);
    assert.match(element('repos').innerHTML,/Add personal account/);
    assert.match(element('repos').innerHTML,/No repositories are available/);
  }
});

test('refused fleet alerts and their buttons are removed',async()=>{
  for(const status of [401,403]){
    const endpoints={'/api/v1/fleet-alerts':[{id:'a1',state:'active',title:'Host offline'}]};
    const {ctx,element}=createDashboard(endpoints);
    await vm.runInContext('refresh()',ctx);
    assert.match(element('fleet-alerts').innerHTML,/data-fleet-alert-server-action/);
    endpoints['/api/v1/fleet-alerts']=httpError(status,'refused');
    await vm.runInContext('refresh()',ctx);
    assert.equal(element('fleet-alerts').innerHTML,'');
  }
});

test('clearing the token before sign-in status ever loaded removes its data',async()=>{
  const {ctx,element}=createDashboard({'/auth/github/status':new Error('boom'),
    '/api/v1/hosts':[{id:'h1',name:'secretbox',state:'online',userTags:{}}],
    '/api/v1/fleet-alerts':[{id:'a1',state:'active',title:'secretbox offline'}]});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('hosts').innerHTML,/secretbox/);
  vm.runInContext("els.token.value=''",ctx);
  await vm.runInContext('refresh()',ctx);
  for(const id of ['hosts','fleet-alerts','fleet-overview'])assert.doesNotMatch(element(id).innerHTML,/secretbox/,id);
  assert.equal(vm.runInContext('Object.keys(snapshot).length',ctx),0);
});

test('a session-only refusal does not blame the API token',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/github/connected-repositories':httpError(401,'github login required'),
    '/api/v1/github/installations':httpError(401,'github login required')});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('fleet-data-warning').textContent,/github login required/);
  assert.doesNotMatch(element('fleet-data-warning').textContent,/token was not accepted/);
});

test('another deployer refusal is still reported as a failure',async()=>{
  const {ctx,element}=createDashboard({'/api/v1/deployer/status':httpError(403,'forbidden')});
  await vm.runInContext('refresh()',ctx);
  assert.match(element('fleet-data-warning').textContent,/deployer: forbidden/);
});

test('an error status on sign-in is ignored even when its body looks like one',async()=>{
  const {ctx,element}=createDashboard();
  vm.runInContext("els.token.value=''",ctx);
  await vm.runInContext('refresh()',ctx);
  const fetch=ctx.fetch;
  ctx.fetch=async(path,options)=>path==='/auth/github/status'
    ?{ok:false,status:502,json:async()=>({enabled:false,authenticated:false})}:fetch(path,options);
  await vm.runInContext('refresh(true)',ctx);
  assert.equal(element('account').textContent,'@tester');
  assert.match(element('msg').textContent,/HTTP 502/);
});

test('no preflight repository is chosen while the pool list is unknown',()=>{
  const {ctx,element}=createDashboard();
  ctx.repo=statusRepo;
  vm.runInContext('populatePreflightRepositories([repo],null)',ctx);
  assert.equal(element('preflight-repo').value,'');
  vm.runInContext('populatePreflightRepositories([repo],[])',ctx);
  assert.equal(element('preflight-repo').value,'acme/app');
});

test('removing or replacing the token leaves no names or counts on screen',async()=>{
  for(const next of ['','other-token']){
    const dash=createDashboard({'/auth/github/status':{enabled:true,authenticated:false},
      '/api/v1/hosts':[{id:'h1',name:'MARKER',state:'online',userTags:{}}]});
    const {ctx,element}=dash,page=wholePage(dash);
    await vm.runInContext('refresh()',ctx);
    assert.match(element('hosts').innerHTML,/MARKER/);
    page.fill();
    ctx.fetch=async path=>path==='/auth/github/status'
      ?{json:async()=>({enabled:true,authenticated:false})}:{ok:false,status:401,text:async()=>'unauthorized'};
    vm.runInContext(`els.token.value='${next}'`,ctx);
    await vm.runInContext('refresh(true)',ctx);
    await nextTask();
    assert.deepEqual(page.left(),[],'next token: '+next);
  }
});

test('a late action cannot turn an unknown sign-in into signed out',async()=>{
  const {ctx,element}=createDashboard({'/auth/github/status':new Error('boom')});
  await vm.runInContext('refresh()',ctx);
  vm.runInContext("els.token.value=''",ctx);
  await vm.runInContext('refresh()',ctx);
  await vm.runInContext("j('/api/v1/hosts').catch(()=>{})",ctx);
  await nextTask();
  assert.match(element('fleet-overview').innerHTML,/could not be loaded/);
  assert.equal(element('data-freshness').textContent,'Refresh failed');
});

test('a role change forgets when each list arrived',async()=>{
  const {ctx}=createDashboard();
  assert.equal(vm.runInContext('snapshotAt.hosts=1;apiTokenRejected=true;clearDashboardData();Object.keys(snapshotAt).length+Number(apiTokenRejected)',ctx),0);
});

test('a delayed GitHub run is visible even when the queue has no jobs',async()=>{
  const path='/api/v1/github/repositories/acme/app/queued-jobs';
  const {ctx,element,calls}=createDashboard({[path]:{checkedRuns:1,jobs:[],delayedRuns:[{runId:45,detail:'GitHub has no jobs yet. <Wait>'}]}});
  vm.runInContext(`auth={authenticated:true};snapshot.repos=[{fullName:'acme/app',private:true}];
    snapshot.pools=[{scope:{kind:'repository',owner:'acme',repository:'app'},githubInstallationId:1}]`,ctx);
  await vm.runInContext('inspectGitHubQueues()',ctx);
  const html=element('github-queue-summary').innerHTML;
  assert.match(html,/github.com\/acme\/app\/actions\/runs\/45/);
  assert.match(html,/GitHub has no jobs yet. &lt;Wait&gt;/);
  assert.match(html,/0 observed queued RunnerHub jobs/);
  assert.deepEqual(calls,[path]);
});

test('worker history opens the Activity page and keeps failed starts visible after cleanup',async()=>{
  const page=fs.readFileSync(__dirname+'/index.html','utf8');
  const first=page.slice(page.indexOf('data-page-view="activity"'));
  assert.match(first.slice(0,400),/<h2>Worker history<\/h2>/);
  const {ctx,element}=createDashboard({'/api/v1/workers/history?limit=20&offset=0&repository=&state=&search=':{items:[
    {id:'a',state:'deleted',failureReason:"the host's disk is full; free some space on it"},{id:'b',state:'deleted'},
    {id:'c',state:'deleted',jobResult:'idle-removed'},{id:'d',state:'deleted',jobResult:'succeeded',workflowRunId:5}],total:4}});
  await vm.runInContext('loadHistory()',ctx);
  const html=element('history-results').innerHTML;
  assert.match(html,/state-bad">failed<[^]*no job[^]*disk is full[^]*cleaned up[^]*removed while idle<[^]*no job[^]*succeeded<[^]*name not received/);
  assert.doesNotMatch(html,/>deleted</);
});

test('a signed-out visitor gets a sign-in prompt in Worker history, and scripts find its section',()=>{
  const {ctx,element}=createDashboard({});
  vm.runInContext('renderSignedOutDashboard()',ctx);
  assert.match(element('history-results').innerHTML,/Sign in to view/);
  const page=fs.readFileSync(__dirname+'/index.html','utf8');
  const tour=fs.readFileSync(__dirname+'/../scripts/render-dashboard-tour.cjs','utf8');
  for(const [,id] of tour.matchAll(/querySelector\('#([\w-]+)'\)/g))assert.ok(page.includes('id="'+id+'"'),id);
});

test('a signed-out visitor is not told that TrueNAS apps are being looked up',async()=>{
  for(const [status,text] of [
    [{enabled:true,authenticated:false},'Sign in to manage TrueNAS apps.'],
    [{enabled:false,authenticated:false,setupUrl:'/setup/github-app'},'Connect GitHub to manage TrueNAS apps.']]){
    const {ctx,element}=createDashboard({'/auth/github/status':status});
    element('apitoken').value='';
    await vm.runInContext('refresh()',ctx);
    assert.equal(element('deployer-apps-list').textContent,text);
  }
});

test('Reset clears the mark on folded filters, also while signed out',()=>{
  const {ctx,element}=createDashboard({});
  element('apitoken').value='';
  vm.runInContext('auth={enabled:true,authenticated:false}',ctx);
  element('history-pool').value='p1';element('history-filter-form').handlers.input();
  assert.equal(element('history-more-used').hidden,false);
  element('history-reset').handlers.click();
  assert.equal(element('history-more-used').hidden,true);
});

test('folded history filters say when they are in use and open for a wrong date order',async()=>{
  const {ctx,element}=createDashboard({});
  element('history-pool').value='p1';
  await vm.runInContext('loadHistory()',ctx);
  assert.equal(element('history-more-used').hidden,false);
  assert.notEqual(element('history-more').open,true);
  element('history-pool').value='';element('history-filter-form').handlers.input();
  assert.equal(element('history-more-used').hidden,true);
  element('history-from').value='2026-12-02';element('history-to').value='2026-12-01';
  await vm.runInContext('historyLastUpdated=0;loadHistory()',ctx);
  assert.equal(element('history-more').open,true);
  assert.match(element('history-results').innerHTML,/Correct the dates/);
});
