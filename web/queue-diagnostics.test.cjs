const {test} = require('node:test');
const assert = require('node:assert/strict');
const {summarizePlacementDomains, describeStuckJobs, describeInfraRetries, summarize, summarizeListenerReadiness, auditRepositories, planOnboarding, diagnoseQueuedJob, lifecycleEvidence} = require('./queue-diagnostics.js');

function pool(overrides = {}) {
  return {id: 'p1', name: 'default', scope: {kind:'repository',owner:'eutelic',repository:'runnerhub'},
          githubInstallationId: 123, maxConcurrency: 2, ...overrides};
}
function healthy(overrides = {}) {
  return {poolId:'p1',healthy:true,onlineHosts:1,activeWorkers:0,busyWorkers:0,
          reasons:[],...overrides};
}
function listener(state = 'ready') {
  return {poolId:'p1',state,detail:'',updatedAt:new Date().toISOString()};
}

test('empty pool list is handled without inventing queue state', () => {
  assert.deepEqual(summarize([],[],[]), []);
});
test('listener readiness reports zero connected pools without treating them as ready', () => {
  assert.deepEqual(summarizeListenerReadiness([],[]), {ready:0,total:0,unavailable:[]});
});
test('listener readiness counts connected pools and identifies degraded pool IDs', () => {
  const pools = Array.from({length:34},(_,index)=>pool({id:'pool-'+index}));
  const now = Date.parse('2026-11-20T12:00:00Z');
  const ready = pools.map(item=>({poolId:item.id,state:'ready',updatedAt:new Date(now).toISOString()}));
  assert.deepEqual(summarizeListenerReadiness(pools,ready,now), {ready:34,total:34,unavailable:[]});
  const statuses = [...ready];
  statuses[17] = {...ready[17],state:'backing_off',detail:'listener retrying'};
  const partial = summarizeListenerReadiness(pools,statuses,now);
  assert.equal(partial.ready,33);
  assert.equal(partial.total,34);
  assert.deepEqual(partial.unavailable,[{poolId:'pool-17',state:'backing_off',detail:'listener retrying'}]);
  const none = summarizeListenerReadiness(pools,pools.map(item=>({poolId:item.id,state:'error'})));
  assert.equal(none.ready,0);
  assert.equal(none.total,34);
  assert.equal(none.unavailable.length,34);
});
test('a stale listener heartbeat degrades the fleet count and pool row', () => {
  const now = Date.parse('2026-11-20T12:00:00Z');
  const status = {...listener(),updatedAt:'2026-11-20T11:57:59Z'};
  assert.deepEqual(summarizeListenerReadiness([pool()],[status],now), {
    ready:0,total:1,unavailable:[{poolId:'p1',state:'stale',detail:''}]
  });
  assert.equal(summarize([pool()],[status],[healthy()],now)[0].listener,'stale');
});
test('a pool waiting for its turn says so instead of blaming GitHub', () => {
  const turn='waiting for its turn to connect to GitHub';
  const text=(state,detail)=>summarize([pool()],[{...listener(state),detail}],[healthy()])[0].explanation;
  assert.match(text('pending',turn),/waiting for its turn.*No action is needed/);
  assert.match(text('backing_off',turn+'; last failure: request deadline exceeded'),/try again when its turn comes/);
  assert.match(text('backing_off',turn+'; last failure: GitHub message session conflict (409)'),/message-session conflict/);
  assert.match(text('backing_off',turn+'; last failure: GitHub API authorization or rate limit (403)'),/when its turn comes.*permissions/);
  assert.match(text('pending',''),/initializing/);
});
test('disabled pools do not count as connected listener outages', () => {
  assert.deepEqual(summarizeListenerReadiness([pool({scaleSetDisabled:true})],[]),
    {ready:0,total:0,unavailable:[]});
});
test('healthy listener and runtime do not produce a false queue warning', () => {
  const result = summarize([pool()],[listener()],[healthy()]);
  assert.equal(result.length, 1);
  assert.equal(result[0].severity, 'ready');
  assert.match(result[0].explanation, /no known blockers/);
});
test('missing GitHub App installation is actionable', () => {
  const result = summarize([pool({githubInstallationId:0})],[listener()],[healthy()]);
  assert.equal(result[0].severity,'attention');
  assert.match(result[0].explanation,/No GitHub App installation/);
});
test('listener backoff is surfaced without diagnosing a specific underlying cause', () => {
  const result = summarize([pool()],[listener('backing_off')],[healthy()]);
  assert.match(result[0].explanation,/backoff/);
  assert.match(result[0].explanation,/may be involved/);
});
test('404 stale-worker cause is visible without blaming hardware or GitHub rate limits', () => {
  const status = {...listener('backing_off'),
    detail: 'listener retry attempt=2 at 2026-11-04T23:22:00Z; last failure: handle started job: runnerhub /api/v1/scale-events returned 404: scale-set worker not found'};
  const report = summarize([pool()],[status],[healthy()]);
  assert.equal(report[0].severity, 'attention');
  assert.match(report[0].explanation, /unknown worker.*HTTP 404/);
  assert.doesNotMatch(report[0].explanation, /may be involved/);
  assert.equal(report[0].detail, status.detail);
});

test('listener diagnostics identify GitHub session conflicts separately', () => {
  const status = {...listener('backing_off'),
    detail: 'listener retry attempt=2 at 2026-11-04T23:22:00Z; last failure: 409 Conflict opening message session'};
  const report = summarize([pool()],[status],[healthy()]);
  assert.match(report[0].explanation, /message-session conflict/);
  assert.doesNotMatch(report[0].explanation, /unknown worker/);
});

test('listener diagnostics identify RunnerHub callback conflicts', () => {
  const status = {...listener('backing_off'),
    detail: 'listener retry attempt=2 at 2026-11-04T23:22:00Z; last failure: RunnerHub scale-event conflict (409)'};
  const report = summarize([pool()], [status], [healthy()]);
  assert.match(report[0].explanation, /RunnerHub rejected a scale-set callback \(HTTP 409\)/);
  assert.doesNotMatch(report[0].explanation, /message-session conflict/);
});

test('host rejection reasons and occupied concurrency are visible', () => {
  const result = summarize([pool()],[listener()],[healthy({
    healthy:false,onlineHosts:0,activeWorkers:2,busyWorkers:2,
    reasons:['agent-1: insufficient RAM']})]);
  assert.match(result[0].explanation,/insufficient RAM/);
  assert.match(result[0].explanation,/additional jobs can wait/);
});
test('readiness diagnostics identify the affected pool ID', () => {
  const result = summarize([pool()],[listener('backing_off')],[healthy()]);
  assert.match(result[0].label, /pool p1/);
});

test('unknown listener is explicitly uncertain', () => {
  const result = summarize([pool()],[],[healthy()]);
  assert.equal(result[0].listener,'unknown');
  assert.match(result[0].explanation,/No listener status/);
});

test('repository audit shows disconnected private repositories and does not invent queued jobs', () => {
  const result = auditRepositories([
    {fullName:'eutelic/disconnected',private:true},
    {fullName:'eutelic/connected',private:true}
  ], [pool({scope:{kind:'repository',owner:'eutelic',repository:'connected'}})], [listener()], [healthy()]);
  assert.equal(result[0].name, 'eutelic/disconnected');
  assert.equal(result[0].code, 'no-standard-pool');
  assert.match(result[0].explanation, /Connect this private repository/);
  assert.equal(result[1].code, 'ready');
  assert.match(result[1].explanation, /no claim about GitHub job queue/);
});

test('public repositories cannot be mistaken for safe bulk-onboarding targets', () => {
  const result = auditRepositories([{fullName:'eutelic/public',private:false}],[],[],[]);
  assert.equal(result[0].code, 'public-unsupported');
});

test('publisher-only repo is not marked standard-connected', () => {
  const result = auditRepositories([{fullName:'eutelic/build',private:true}],
    [pool({scope:{kind:'repository',owner:'eutelic',repository:'build'},
      scaleSetName:'runnerhub-publisher',labels:['runnerhub-publisher']})],[],[]);
  assert.equal(result[0].code, 'no-standard-pool');
  assert.deepEqual(result[0].labels, ['runnerhub-publisher']);
});

test('listener backoff and zero eligible hosts receive different actionable findings', () => {
  const repos=[{fullName:'eutelic/runnerhub',private:true}];
  const pools=[pool({scope:{kind:'repository',owner:'eutelic',repository:'runnerhub'},scaleSetName:'runnerhub'})];
  assert.equal(auditRepositories(repos,pools,[listener('backing_off')],[healthy()])[0].code,'listener-blocked');
  const result=auditRepositories(repos,pools,[listener()],[healthy({healthy:false,onlineHosts:0,reasons:['insufficient RAM']})]);
  assert.equal(result[0].code,'host-ineligible');
  assert.match(result[0].explanation,/insufficient RAM/);
});

test('repository audit is case-insensitive and never treats a different repository pool as connected', () => {
  const result=auditRepositories([
    {fullName:'EUTELIC/RUNNERHUB',private:true},{fullName:'eutelic/other',private:true}
  ],[pool({scope:{kind:'repository',owner:'eutelic',repository:'runnerhub'},scaleSetName:'runnerhub'})],
    [listener()],[healthy()]);
  assert.equal(result.find(r=>r.name==='EUTELIC/RUNNERHUB').code,'ready');
  assert.equal(result.find(r=>r.name==='eutelic/other').code,'no-standard-pool');
});

test('bulk plan only connects explicitly selected installed private repositories',()=>{
  const repos=[{fullName:'eutelic/a',private:true,installationId:42},{fullName:'eutelic/b',private:true,installationId:42},
    {fullName:'eutelic/public',private:false,installationId:42}];
  const plan=planOnboarding(['eutelic/a','eutelic/public','eutelic/a'],repos,[],[],{publisher:false,fast:false});
  assert.equal(plan.operations.length,1);
  assert.equal(plan.operations[0].kind,'standard');
  assert.equal(plan.operations[0].payload.createOnly,true);
  assert.equal(plan.operations[0].payload.repository,'eutelic/a');
  assert.equal(plan.operations[0].payload.installationId,42);
  assert.equal(plan.skipped.length,1);
});

test('an unloaded host list is reported as unknown, not as no eligible host',()=>{
  const repos=[{fullName:'eutelic/a',private:true,installationId:42}];
  const plan=planOnboarding(['eutelic/a'],repos,[],null,{publisher:true,fast:true});
  assert.deepEqual(plan.operations.map(x=>x.kind),['standard']);
  assert.equal(plan.skipped.length,2);
  for(const item of plan.skipped)assert.match(item.reason,/could not be loaded.*unknown/);
});

test('bulk plan requires eligible hosts for optional isolated publisher and fast labels',()=>{
  const repos=[{fullName:'eutelic/a',private:true,installationId:42}];
  const plan=planOnboarding(['eutelic/a'],repos,[],[],{publisher:true,fast:true});
  assert.deepEqual(plan.operations.map(x=>x.kind),['standard']);
  assert.equal(plan.skipped.length,2);
  const withHosts=planOnboarding(['eutelic/a'],repos,[],[
    {state:'online',tags:{'isolation.container-dind':'true'}},
    {state:'online',tags:{fast:'true'}}
  ],{publisher:true,fast:true});
  assert.deepEqual(withHosts.operations.map(x=>x.kind),['standard','publisher','fast']);
  assert.equal(withHosts.operations[1].endpoint,'/api/v1/github/publisher');
  assert.equal(withHosts.operations[2].payload.name,'fast');
  assert.equal(withHosts.operations[2].payload.tags[0],'fast');
});

test('bulk plan recognizes an installed pool with the default scale-set name', () => {
  const repo = {fullName:'eutelic/a', private:true, installationId:42};
  const existing = {id:'a', scope:{kind:'repository', owner:'eutelic', repository:'a'},
    githubInstallationId:42};
  for (const scaleSetName of [undefined, '', '  ']) {
    const pools = [{...existing, scaleSetName}];
    const [audit] = auditRepositories([repo], pools, [], []);
    assert.deepEqual(audit.labels, ['runnerhub']);
    assert.equal(audit.standardPoolId, existing.id);
    const disabled = {...pools[0], scaleSetDisabled:true};
    const reconnect = planOnboarding([repo.fullName], [repo], [disabled], [], {});
    assert.deepEqual(reconnect.operations.map(op => op.kind), ['standard']);
    const plan = planOnboarding([repo.fullName], [repo], pools, [], {});
    assert.deepEqual(plan.operations, []);
  }
});

test('bulk plan is idempotent for already enabled standard publisher and fast pools',()=>{
  const repos=[{fullName:'eutelic/a',private:true,installationId:42}];
  const pools=['runnerhub','runnerhub-publisher','runnerhub-fast'].map((label,i)=>({
    id:String(i),scope:{kind:'repository',owner:'eutelic',repository:'a'},
    scaleSetName:label,githubInstallationId:42
  }));
  const result=planOnboarding(['eutelic/a'],repos,pools,[
    {state:'online',tags:{'isolation.container-dind':'true',fast:'true'}}
  ],{publisher:true,fast:true});
  assert.deepEqual(result.operations,[]);
});

test('pending job diagnostics distinguish no connection and unsupported label',()=>{
  const job={labels:['runnerhub-publisher']};
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',[],[],[]).code,'not-connected');
  const pools=[{id:'p1',scope:{kind:'repository',owner:'eutelic',repository:'a'},
    scaleSetName:'runnerhub',githubInstallationId:42}];
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',pools,[],[]).code,'wrong-label');
});

test('pending job diagnostics distinguish JIT failures, placement and capacity',()=>{
  const p={id:'p1',scope:{kind:'repository',owner:'eutelic',repository:'a'},
    scaleSetName:'runnerhub',githubInstallationId:42,maxConcurrency:1};
  const job={labels:['runnerhub']};
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',[p],
    [{poolId:'p1',state:'backing_off',detail:'JIT token 403'}],[]).code,'jit-failure');
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',[p],
    [listener()],[{poolId:'p1',healthy:false,onlineHosts:0}]).code,'no-compatible-host');
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',[p],
    [listener()],[{poolId:'p1',healthy:true,onlineHosts:1,activeWorkers:1}]).code,'capacity');
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',[p],
    [listener()],[{poolId:'p1',healthy:true,onlineHosts:1,activeWorkers:0}]).code,'unknown');
});

test('runtime history does not imply live host eligibility',()=>{
  const p={id:'p1',scope:{kind:'repository',owner:'eutelic',repository:'a'},scaleSetName:'runnerhub',githubInstallationId:42,maxConcurrency:2};
  const job={labels:['runnerhub']};
  const runtimeOnly={poolId:'p1',state:'healthy',activeWorkers:0,busyWorkers:0};
  assert.equal(diagnoseQueuedJob(job,'eutelic/a',[p],[listener()],[runtimeOnly]).code,'capacity-unverified');
  const valid={poolId:'p1',healthy:true,onlineHosts:1,activeWorkers:0,busyWorkers:0};
  const result=diagnoseQueuedJob(job,'eutelic/a',[p],[listener()],[valid]);
  assert.equal(result.code,'unknown');
  assert.match(result.detail,/compatible host/);
});

test('host resource exhaustion, offline hosts and pool limit are distinct',()=>{
  const p={id:'p1',scope:{kind:'repository',owner:'eutelic',repository:'a'},scaleSetName:'runnerhub',githubInstallationId:42,maxConcurrency:3};
  const job={labels:['runnerhub']};
  const get=health=>diagnoseQueuedJob(job,'eutelic/a',[p],[listener()],[health]).code;
  assert.equal(get({poolId:'p1',healthy:false,onlineHosts:0,activeWorkers:1,reasons:['compute: CPU exhausted']}),'host-capacity');
  assert.equal(get({poolId:'p1',healthy:false,onlineHosts:0,activeWorkers:0,reasons:['no recently online hosts']}),'no-compatible-host');
  assert.equal(get({poolId:'p1',healthy:false,onlineHosts:0,activeWorkers:3,reasons:['compute: CPU exhausted']}),'capacity');
});

test('missing GitHub job labels never imply the job requests another runner',()=>{
  const result=diagnoseQueuedJob({labels:[]},'eutelic/a',[],[],[]);
  assert.equal(result.code,'labels-unavailable');
});

test('queued job evidence matches a unique worker by repository, run and job', () => {
  const job = {id:11,runId:9,createdAt:'2026-11-06T15:26:07Z'};
  const now = Date.parse('2026-11-06T15:27:07Z');
  const worker = {id:'w1',repository:'eutelic/private',workflowRunId:9,jobId:'11',poolId:'p1',
    hostId:'h1',createdAt:'2026-11-06T15:26:15Z',queuedAt:'0001-01-01T00:00:00Z',
    updatedAt:'2026-11-06T15:26:23Z'};
  const evidence = lifecycleEvidence(job,'Eutelic/Private',[
    {...worker,id:'other',repository:'eutelic/other'}, {...worker,id:'wrong-run',workflowRunId:10}, worker
  ],now);
  assert.equal(evidence.workerId,'w1');
  assert.equal(evidence.poolId,'p1');
  assert.equal(evidence.hostId,'h1');
  assert.equal(evidence.jobAgeSeconds,60);
  assert.equal(evidence.stages.find(stage=>stage.label==='Job queued').timestamp,'');
  assert.equal(evidence.stages.find(stage=>stage.label==='RunnerHub worker created').timestamp,worker.createdAt);
  assert.equal(lifecycleEvidence(job,'eutelic/private',[worker,{...worker,id:'w2'}],now).ambiguous,true);
});

test('a GitHub job without a worker keeps unavailable stages and invalid ages unknown', () => {
  const now = Date.parse('2026-11-06T15:27:07Z');
  const future = lifecycleEvidence({id:11,runId:9,createdAt:'2026-11-06T15:28:07Z'},'eutelic/private',[],now);
  assert.equal(future.jobAgeSeconds,null);
  assert.ok(future.stages.every(stage=>!stage.timestamp));
  const current = lifecycleEvidence({id:11,runId:9,createdAt:new Date(now).toISOString()},'eutelic/private',[],now);
  assert.equal(current.jobAgeSeconds,0);
  assert.ok(current.stages.slice(1).every(stage=>!stage.timestamp));
});

test('queue diagnostics require a fresh listener and an explicit, unambiguous repository route',()=>{
  const org=pool({scope:{kind:'organization',owner:'eutelic'},allowedRepositories:['Eutelic/RunnerHub','other/repo']});
  const diagnose=(pools,status=listener(),repo='eutelic/runnerhub')=>
    diagnoseQueuedJob({labels:['runnerhub']},repo,pools,[status],[healthy()]).code;
  assert.equal(diagnose([org]),'unknown');
  assert.equal(diagnose([org],listener(),'eutelic/other'),'not-connected');
  assert.equal(diagnose([org],listener(),'other/repo'),'not-connected');
  assert.equal(diagnose([org,pool({id:'second'})]),'ambiguous-routing');
  assert.equal(diagnose([org,pool({id:'second',scaleSetDisabled:true})]),'unknown');
  assert.equal(diagnose([org],{...listener(),updatedAt:new Date(Date.now()-180000).toISOString()}),'listener-not-ready');
  assert.equal(diagnose([org],{poolId:'p1',state:'ready'}),'listener-not-ready');
});

test('repository readiness expires with the listener heartbeat even when hosts are healthy', () => {
  const now = Date.parse('2026-12-12T12:00:00Z');
  const repos = [{fullName:'eutelic/runnerhub', private:true}];
  const audit = updatedAt => auditRepositories(repos, [pool()], [{...listener(), updatedAt}], [healthy()], now)[0];
  assert.equal(audit('2026-12-12T11:58:00Z').code, 'ready');
  for (const timestamp of ['2026-12-12T11:57:59Z', '2026-12-12T12:00:31Z', undefined]) {
    const entry = audit(timestamp);
    assert.equal(entry.code, 'listener-not-ready');
    assert.match(entry.explanation, /stale/);
  }
});

test('disabled configuration takes precedence over a recent ready callback', () => {
  const pools = [pool({scaleSetDisabled:true})];
  const statuses = [listener()];
  const health = [healthy()];
  const [row] = summarize(pools, statuses, health);
  assert.equal(row.listener, 'disabled');
  assert.equal(row.severity, 'attention');
  const [entry] = auditRepositories([{fullName:'eutelic/runnerhub', private:true}], pools, statuses, health);
  assert.equal(entry.code, 'listener-blocked');
  assert.match(entry.explanation, /disabled/);
});

test('missing pool health leaves eligibility unknown without changing listener readiness', () => {
  const repos = [{fullName:'eutelic/runnerhub', private:true}];
  const statuses = [listener()];
  for (const rows of [[healthy({poolId:'another'})], [{poolId:'p1', state:'healthy', activeWorkers:0, busyWorkers:0}]]) {
    const [row] = summarize([pool()], statuses, rows);
    assert.equal(row.listener, 'ready');
    assert.equal(row.severity, 'unknown');
    assert.equal(row.onlineHosts, null);
    assert.equal(row.active, 'unknown');
    assert.equal(row.busy, 'unknown');
    assert.match(row.explanation, /eligibility.*unavailable/);
    assert.equal(auditRepositories(repos, [pool()], statuses, rows)[0].code, 'runtime-unverified');
  }
});

test('queued jobs require valid concurrency data before reporting free capacity', () => {
  const diagnose = (maxConcurrency, activeWorkers) => diagnoseQueuedJob(
    {labels:['runnerhub']}, 'eutelic/runnerhub', [pool({maxConcurrency})],
    [listener()], [healthy({activeWorkers})]);
  for (const invalid of [undefined, null, -1, 1.5, '2', Number.MAX_SAFE_INTEGER + 1]) {
    for (const result of [diagnose(2, invalid), diagnose(invalid, 0)]) {
      assert.equal(result.code, 'capacity-unverified');
      assert.match(result.detail, /concurrency/i);
      assert.doesNotMatch(result.detail, /free resources|limit occupied/);
    }
  }
  // MaxConcurrency 0 means unlimited: valid, never exhausted.
  assert.equal(diagnose(0, 0).code, 'unknown');
  assert.equal(diagnose(0, 5).code, 'unknown');
  assert.equal(diagnose(0, -1).code, 'capacity-unverified');
  assert.equal(diagnose(2, 0).code, 'unknown');
  assert.equal(diagnose(2, 2).code, 'capacity');
});

test('pool concurrency exhaustion with online hosts is treated as ready/busy without host-ineligible errors', () => {
  const repos = [{fullName:'eutelic/runnerhub', private:true}];
  const pools = [pool({maxConcurrency:2})];
  const statuses = [listener()];
  const busyAtLimit = healthy({
    healthy:false, onlineHosts:1, activeWorkers:2, busyWorkers:2,
    reasons:['pool concurrency exhausted (2/2)']
  });
  const [summaryRow] = summarize(pools, statuses, [busyAtLimit]);
  assert.equal(summaryRow.severity, 'attention');
  assert.doesNotMatch(summaryRow.explanation, /Host eligibility:/);
  assert.match(summaryRow.explanation, /Configured concurrency is occupied/);

  const [idleAtLimit] = summarize(pools, statuses, [{...busyAtLimit, busyWorkers:0}]);
  assert.equal(idleAtLimit.severity, 'ready');
  assert.doesNotMatch(idleAtLimit.explanation, /Host eligibility:/);

  const [auditReady] = auditRepositories(repos, pools, statuses, [busyAtLimit]);
  assert.equal(auditReady.code, 'ready');
  assert.match(auditReady.explanation, /concurrency limit.*free slot/);

  for (const ineligible of [
    {...busyAtLimit, onlineHosts:0},
    {...busyAtLimit, reasons:['pool concurrency exhausted (2/2)', 'agent-1: insufficient RAM']}
  ]) {
    const [degradedSummary] = summarize(pools, statuses, [ineligible]);
    assert.match(degradedSummary.explanation, /Host eligibility:/);
    assert.equal(auditRepositories(repos, pools, statuses, [ineligible])[0].code, 'host-ineligible');
  }
});

test('admission explanations describe the next worker and shared physical resources', () => {
  const admission = {
    target:3, unmet:1, workers:{running:1,ready:0,starting:1,cleanupReserved:2},
    eligibleDomains:[{domain:'domain:shared', hostIds:['one','two'],
      residual:{cpuMillis:1500,memoryBytes:2**30,diskBytes:2**31,gpus:1}}],
  };
  for (const [waitReason, expected] of [
    ['pool_concurrency', /concurrency slots are occupied/],
    ['eligible_compute_exhausted', /short of free resources/],
    ['higher_priority_reservation', /another pool has priority/],
    ['missing_listener', /no recent ready heartbeat/],
    ['runner_start_retry', /failing to start.*within about a minute.*Failure column/],
    ['host_incompatible', /even when empty/],
  ]) {
    const [row] = summarize([pool({maxConcurrency:3})], [listener()],
      [healthy({admission:{...admission,waitReason}})]);
    assert.equal(row.severity, 'attention');
    assert.match(row.explanation, expected);
    assert.match(row.admission.demand, /target 3 .*1 more worker/);
    assert.match(row.admission.breakdown, /1 running .*0 ready .*1 starting .*2 holding resources/);
    assert.deepEqual(row.admission.domains, ['domain:shared — 1500 mCPU, 1.00 GiB RAM, 2.00 GiB disk, 1 GPU free']);
  }
});

test('waking a sleeping host is explained even without a listener target', () => {
  for (const [waitReason, expected] of [
    ['host_waking', /being woken\. Waking nas\./],
    ['wake_blocked', /cannot wake it now\. Waking nas\./],
  ]) {
    const [row] = summarize([pool()], [listener()],
      [healthy({admission:{target:null,unmet:null,waitReason,waitDetail:'Waking nas.'}})]);
    assert.equal(row.severity, 'attention');
    assert.match(row.explanation, expected);
  }
});

test('a host that pauses failing starts is named while other hosts still work', () => {
  const [row] = summarize([pool()], [listener()], [healthy({hostNotes:['nas: Runners keep failing to start.']})]);
  assert.equal(row.severity, 'attention');
  assert.match(row.explanation, /hosts of this pool are paused.*nas: Runners keep failing to start/);
});

test('unknown or satisfied admission demand never implies a GitHub queue count', () => {
  const row = admission => summarize([pool()], [listener()], [healthy({admission})])[0];
  assert.equal(row(undefined).admission, null);
  for (const target of [null, undefined, -1, '2']) {
    const result = row({target,unmet:null,waitReason:'none'});
    assert.match(result.admission.demand,/No current listener target/);
    assert.equal(result.severity,'ready');
  }
  assert.match(row({target:2,unmet:0,waitReason:'none'}).admission.demand,/0 more workers needed/);
  assert.match(row({target:2,unmet:1,waitReason:'none'}).admission.demand,/next worker/);
});

test('stuck-job history names the mode and lists recent events',()=>{
  assert.deepEqual(describeStuckJobs(null),{summary:'Watchdog history is unavailable.',rows:[]});
  assert.match(describeStuckJobs({mode:'off',events:[]}).summary,/off\. Nothing is recorded/);
  const event={createdAt:'2026-12-22T00:00:00Z',action:'stuck_job_rerun',result:'helped',resourceId:'o/r#1',safeDetail:'the re-run is running'};
  const shown=describeStuckJobs({mode:'retry',events:Array(30).fill(event)});
  assert.match(shown.summary,/retry mode/);
  assert.equal(shown.rows.length,20);
  assert.equal(shown.rows[0],'2026-12-22T00:00:00Z · stuck_job_rerun (helped) · o/r#1 · the re-run is running');
});

test('infrastructure retry history names the mode and lists recent events',()=>{
  assert.deepEqual(describeInfraRetries(null),{summary:'Watchdog history is unavailable.',rows:[]});
  assert.match(describeInfraRetries({mode:'off',events:[]}).summary,/off\. Nothing is recorded/);
  assert.match(describeInfraRetries({mode:'dry-run',events:[]}).summary,/never re-run/);
  const event={createdAt:'2026-12-22T00:00:00Z',action:'infra_retry_rerun',result:'rerun_requested',resourceId:'o/r#1',safeDetail:'accepted'};
  const shown=describeInfraRetries({mode:'retry',events:[event]});
  assert.match(shown.summary,/re-run once/);
  assert.deepEqual(shown.rows,['2026-12-22T00:00:00Z · infra_retry_rerun (rerun_requested) · o/r#1 · accepted']);
});

test('an estimated job start is labelled as such', () => {
  const at='2026-11-06T15:26:23Z';
  const worker={id:'w1',repository:'acme/app',workflowRunId:9,jobId:'11',startedAt:at};
  const label=w=>lifecycleEvidence({id:11,runId:9},'acme/app',[w],Date.parse(at)+1000).stages[5].label;
  assert.equal(label(worker),'Job execution started');
  assert.equal(label({...worker,startedAtEstimated:true}),'Job execution started (estimated)');
});

test('the run investigation says it covers 7 days and points to worker history', () => {
  const read = name => require('node:fs').readFileSync(require('node:path').join(__dirname, name), 'utf8');
  const script = read('diagnostics.js');
  assert.match(script, /\/api\/v1\/workers\?window=7d/);
  assert.match(script, /No matching worker record from the last 7 days\. For an older run, search ',workerHistoryLink\(\)/);
  assert.match(script, /records from the last 7 days\. For older runs, search ',workerHistoryLink\(\)/);
  assert.match(read('diagnostics.html'), /workers from the last 7 days.*href="\/#activity">worker history/);
});

test('a job inspection asks for the wake reason that its message needs', () => {
  const script = require('node:fs').readFileSync(require('node:path').join(__dirname, 'diagnostics.js'), 'utf8');
  const inspect = script.slice(script.indexOf('async function inspectQueuedJobs'));
  assert.match(inspect.slice(0, inspect.indexOf('\n}\n')), /'\/api\/v1\/pools\/health\?includeAdmission=true'/);
});

test('support bundle lists each placement domain once with its capacity source and no host names', () => {
  const shared = {domain:'domain:box',domainSource:'configured',capacity:{cpuMillis:32000},effectiveCpuMillis:32000,
    capacityHostIds:['h1','h2'],reserved:{cpuMillis:5000},activeWorkers:2};
  const own = {domain:'host:h3',domainSource:'host',capacity:{cpuMillis:6000},effectiveCpuMillis:6000,capacityHostIds:['h3'],reserved:{},activeWorkers:0};
  const rows = summarizePlacementDomains([
    {id:'h3',name:'secret-name',provider:'docker',state:'online',accounting:own,
      sharedMachine:{mismatched:true,hostNames:['secret-name'],placementDomainKeys:['domain:box','host:h3']}},
    {id:'h1',name:'secret-name',provider:'docker',state:'online',accounting:shared},
    {id:'h2',name:'secret-name',provider:'process',state:'draining',accounting:shared},
    {id:'h0',name:'secret-name',state:'archived',accounting:own},
    {id:'h9',name:'secret-name'}
  ]);
  assert.deepEqual(rows.map(r => [r.domain, r.domainSource, r.hosts.map(h => h.id), r.capacityFrom.rule, r.likelySameMachineAs]), [
    ['domain:box','configured',['h1','h2'],'lowest value of all agents',[]],
    ['host:h3','host',['h3'],'single agent',['domain:box']]
  ]);
  assert.deepEqual([rows[0].capacity.cpuMillis, rows[0].reserved.cpuMillis], [32000, 5000]);
  assert.doesNotMatch(JSON.stringify(rows), /secret-name/);
  assert.deepEqual(summarizePlacementDomains(null), []);
});

test('pickup distinguishes typos, extra labels, repository scope and disabled listeners',()=>{
  const repo='acme/app';
  const local=pool({scope:{kind:'repository',owner:'acme',repository:'app'},labels:['linux']});
  const other=pool({id:'other',scope:{kind:'repository',owner:'acme',repository:'other'},scaleSetName:'gpu'});
  const check=(labels,pools=[local,other])=>diagnoseQueuedJob({status:'queued',labels},repo,pools,[listener()],[healthy()]);
  assert.match(check(['runerhub']).detail,/runs-on.*runnerhub/);
  assert.match(check(['runnerhub','self-hosted']).detail,/all these labels/);
  assert.equal(check(['runnerhub','linux']).code,'unknown');
  assert.match(check(['gpu']).detail,/outside this repository/);
  assert.match(check(['ubuntu-latest']).detail,/GitHub-hosted runner.*not involved/);
  assert.equal(check(['ubuntu-latest'],[]).code,'github-hosted');
  for(const label of ['ubuntu-24.04-arm','ubuntu-latest-8-cores','windows-2025','macos-15-xlarge'])assert.equal(check([label]).code,'github-hosted',label);
  assert.match(check(['runnerhub','ubuntu-latest']).detail,/all these labels/);
  assert.equal(check(['ubuntu-latst']).code,'wrong-label');
  assert.match(check(['big-runner']).detail,/meant for another runner/);
  assert.equal(check(['ubuntu-latest'],[{...local,labels:['ubuntu-latest']}]).code,'unknown');
  assert.match(check(['runnerhub'],[]).detail,/connect it/);
  assert.equal(check(['runnerhub'],[{...local,scaleSetDisabled:true}]).code,'listener-disabled');
  assert.equal(check(['runnerhub'],[{...local,githubInstallationId:0}]).code,'installation-missing');
  const shared=pool({scope:{kind:'organization',owner:'acme'},allowedRepositories:['acme/app']});
  assert.equal(auditRepositories([{fullName:repo,private:true}],[shared],[listener()],[healthy()])[0].code,'ready');
  assert.match(auditRepositories([{fullName:repo,private:false}],[shared],[],[])[0].explanation,/GitHub-hosted/);
});

test('installed, suspended, hidden and denied installations use only the reported facts',()=>{
  const {installationWarnings}=require('./queue-diagnostics.js');
  const app={id:123,account:'acme'};
  const warnings=items=>installationWarnings(items,[pool()]).join(' ');
  assert.equal(warnings(undefined),'');
  assert.equal(warnings([app]),'');
  assert.match(warnings([{...app,suspended:true}]),/suspended.*resume/);
  assert.match(warnings([]),/unknown.*still installed/);
  assert.doesNotMatch(warnings([]),/uninstalled/);
  assert.match(warnings([{...app,permissionsKnown:true,actionsPermission:'none'}]),/Approve Actions read/);
});

test('pickup gives a next step for scheduler and listener evidence without guessing assignment',()=>{
  const check=(health,status=listener(),job={})=>diagnoseQueuedJob({status:'queued',labels:['runnerhub'],...job},
    'eutelic/runnerhub',[pool()],[status],[healthy(health)]);
  for(const [hostBlocker,step] of [['runner-start-retry',/failing to start/],['draining',/resume/],['offline',/is offline.*agent/],['no-hosts',/Add one/],['sleeping',/asleep.*wake it/],['scheduled',/schedule or in a maintenance window/],['disabled',/Enable it/],['cleanup-full',/host card.*Compute → Hosts.*administrator.*check/],['runner-refused',/too old.*Update/],['incompatible',/host requirements/],['too-large',/even when empty/],['full',/Wait for resources/],['lost-worker',/host card.*Compute → Hosts.*administrator.*check/]]){
    assert.match(check({onlineHosts:0,healthy:false,hostBlocker}).detail,step);
  }
  // A dead host keeps its workers on record until they count as lost.
  assert.match(check({onlineHosts:0,healthy:false,hostBlocker:'offline',activeWorkers:2,busyWorkers:2}).detail,/Check its agent/);
  assert.match(check({onlineHosts:0,healthy:false,hostBlocker:'offline',readyIdleWorkers:1}).detail,/Check its agent/);
  assert.match(check({onlineHosts:0,healthy:false,hostBlocker:'sleeping',admission:{waitReason:'host_waking'}}).detail,/being woken/);
  assert.match(check({onlineHosts:0,healthy:false,hostBlocker:'offline',admission:{waitReason:'wake_blocked',waitDetail:'Three attempts failed.'}}).detail,/cannot wake it now\. Three attempts/);
  assert.match(diagnoseQueuedJob({status:'queued',labels:['runnerhub']},'eutelic/runnerhub',[pool()],undefined,[healthy()]).detail,/could not be loaded/);
  assert.match(check({activeWorkers:2}).detail,/2\/2.*Wait/);
  assert.match(check({activeWorkers:2,maintenancePaused:true}).detail,/Maintenance.*Wait/);
  assert.match(check({activeWorkers:2,readyIdleWorkers:1}).detail,/Assignment is unknown/);
  assert.match(check({},{}).detail,/Check that the listener is running/);
  assert.match(check({},listener('backing_off')).detail,/next retry/);
  assert.match(check({},{...listener('backing_off'),updatedAt:new Date(Date.now()-180000).toISOString()}).detail,/unknown/);
  assert.equal(check({},{...listener('error'),detail:'runner group access refused'}).code,'runner-group');
  assert.match(check({}).detail,/unknown.*runner group/);
  for(const status of ['waiting','pending']){
    assert.match(check({activeWorkers:2},listener(),{status,labels:[]}).detail,/unknown.*approvals.*environment.*concurrency/);
  }
  assert.equal(check({activeWorkers:2},listener(),{runnerName:'assigned'}).code,'assigned');
});

test('image pull hints are recent pre-job evidence for this pool only',()=>{
  const failure={poolId:'p1',failedAt:new Date().toISOString(),failureReason:'the image registry refused the runner image; private detail'};
  const check=changes=>diagnoseQueuedJob({labels:['runnerhub']},'eutelic/runnerhub',[pool()],[listener()],[healthy()],[{...failure,...changes}]);
  assert.match(check({}).detail,/unknown.*image pull.*registry/);
  assert.doesNotMatch(check({}).detail,/private detail/);
  for(const changes of [{poolId:'other'},{failedAt:new Date(Date.now()-700000).toISOString()},{jobId:'1'},{startedAt:new Date().toISOString()},{failureReason:'unrelated'}]){
    assert.equal(check(changes).code,'unknown');
  }
});
