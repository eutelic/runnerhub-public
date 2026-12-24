const {test}=require('node:test');
const assert=require('node:assert/strict');
const {validJobID,stageLine,eventLine,summarizeTimeline,render,renderJob}=require('./job-timeline.js');

const timeline={
  workerId:'worker-1',hostId:'host-1',poolId:'pool-1',repository:'acme/app',workflowRunId:7,jobId:'9001',jobName:'build',
  workerState:'deleted',jobOutcome:'succeeded',cleanupOutcome:'failed',cleanupOutcomeSource:'derived',currentStage:'done',responsibleSystem:'none',
  lastUpdatedAt:'2026-11-04T12:00:06Z',eventsTruncated:true,
  stages:[
    {stage:'queued',label:'GitHub job queued',status:'recorded',at:'2026-11-04T12:00:00Z',source:'github-via-listener'},
    {stage:'acquired',label:'Job acquired by scale-set listener',status:'not-reported',source:'scale-set-listener'},
    {stage:'cleanup-reported',label:'Provider cleanup result reported by agent',status:'unknown',source:'host-agent'}
  ],
  events:[{auditId:12,at:'2026-11-04T12:00:05Z',classification:'late-duplicate',summary:'A late listener callback arrived after cleanup and was ignored idempotently.'}]
};

test('server timeline keeps job and cleanup outcomes separate and shows unknown stages',()=>{
  const s=summarizeTimeline(timeline);
  assert.equal(s.heading,'acme/app · build · run 7 · deleted');
  assert.equal(s.outcome,'Job outcome: succeeded · Cleanup outcome: failed (derived from older audit evidence)');
  assert.equal(s.current,'Current stage: done · Waiting on: nothing (finished)');
  assert.deepEqual(s.stages,[
    'GitHub job queued · 2026-11-04T12:00:00Z · github-via-listener',
    'Job acquired by scale-set listener · not reported to RunnerHub · scale-set-listener',
    'Provider cleanup result reported by agent · unknown · host-agent'
  ]);
  assert.match(s.events[0],/late-duplicate, audit #12/);
  assert.equal(s.truncated,true);
});

test('unknown stages ignore timestamps and missing outcomes stay unknown',()=>{
  assert.equal(stageLine({label:'Runner registered',status:'unknown',at:'2026-01-01T00:00:00Z'}),'Runner registered · unknown');
  const empty=summarizeTimeline({});
  assert.equal(empty.outcome,'Job outcome: unknown · Cleanup outcome: unknown');
  assert.deepEqual(empty.stages,[]);
});

test('job IDs are validated before requesting a timeline',()=>{
  assert.equal(validJobID('9001'),true);
  assert.equal(validJobID('../etc'),false);
  assert.equal(validJobID(''),false);
});

test('a successful job whose provider worker was already gone is not shown as a cleanup failure',()=>{
  const s=summarizeTimeline({jobOutcome:'succeeded',cleanupOutcome:'already-gone',cleanupOutcomeSource:'worker-record'});
  assert.equal(s.outcome,'Job outcome: succeeded · Cleanup outcome: already gone (not a cleanup failure)');
});

test('event lines carry validated source identifiers for diagnosis',()=>{
  const line=eventLine({auditId:5,at:'2026-11-06T15:08:40Z',classification:'missing-correlation',summary:'x',
    identifiers:{jobId:'c6cb873c',workflowRunId:42,runnerRequestId:777,runnerName:'runner-1',commandId:'',githubRunnerId:-1}});
  assert.equal(line,'2026-11-06T15:08:40Z · x · [missing-correlation, audit #5, job c6cb873c, run 42, runner request 777, runner runner-1]');
  assert.match(eventLine({auditId:6,classification:'late-duplicate'}),/\[late-duplicate, audit #6\]$/);
});

const doc={
  createElement(tag){
    return {tag,children:[],textContent:'',append(...nodes){this.children.push(...nodes)}};
  }
};
function lines(node,tag){
  return [node.tag===tag?node.textContent:[],...node.children.map(child=>lines(child,tag))].flat();
}

test('incomplete command evidence and listener notes explain missing times',()=>{
  assert.equal(stageLine({stage:'cleanup-reported',label:'Provider cleanup result reported by agent',
    status:'recorded',source:'host-agent'}),'Provider cleanup result reported by agent · recorded (time unknown) · host-agent');
  const note='The listener acquires jobs from GitHub but does not report acquisition time to the control plane.';
  assert.equal(stageLine({...timeline.stages[1],note}),timeline.stages[1].label+' · not reported to RunnerHub · scale-set-listener · '+note);
});

test('filtered audit events still disclose truncation when no visible events remain',()=>{
  const root=render(doc,{...timeline,events:[]});
  assert.ok(lines(root,'p').some(line=>line.includes('Older audit events omitted')));
  assert.deepEqual(lines(root,'details'),[]);
});

test('job lookup distinguishes workers in update order and keeps unmatched callbacks separate',()=>{
  // Cleanup updated the earlier worker after the replacement was admitted.
  const first={...timeline,runnerName:'runner-old',jobOutcome:'unknown',cleanupOutcome:'removed',
    cleanupOutcomeSource:'worker-record',events:[],eventsTruncated:false};
  const second={...timeline,workerId:'worker-2',runnerName:'runner-new',workerState:'busy',
    lastUpdatedAt:'2026-11-04T12:00:04Z',jobOutcome:'pending',cleanupOutcome:'pending',
    cleanupOutcomeSource:'worker-record',currentStage:'executing',responsibleSystem:'github',
    stages:[{stage:'worker-created',label:'RunnerHub worker admitted',source:'runnerhub-scheduler',
      status:'recorded',at:'2026-11-04T12:00:03Z'},
      {stage:'started',label:'GitHub job started',source:'github-rest',status:'recorded',at:'2026-11-04T12:00:02Z'}],
    events:[],eventsTruncated:false};
  const root=renderJob(doc,{jobId:'9001',attempts:[first,second],uncorrelatedEvents:[
    {auditId:24,at:'2026-11-04T12:00:07Z',classification:'missing-correlation',action:'scale_event',
      source:'api-client',result:'ignored',summary:'A late completed callback could not be correlated to any RunnerHub worker.',
      identifiers:{jobId:'9001',runnerName:'runner-other'}}]});
  assert.match(lines(root,'p')[0],/2 .*most recently updated first/);
  const attempts=root.children.filter(child=>child.className==='job-timeline');
  assert.deepEqual(attempts.map(node=>lines(node,'strong')[0]),[
    'acme/app · build · run 7 · deleted · runner-old','acme/app · build · run 7 · busy · runner-new']);
  assert.match(lines(attempts[1],'p').join(' '),/lifecycle order/);
  assert.deepEqual(lines(attempts[1],'li'),second.stages.map(stageLine));
  assert.deepEqual(lines(root,'summary'),['Listener events for this job not matched to an attempt (1)']);
  assert.match(lines(root,'li').at(-1),/audit #24, job 9001, runner runner-other/);
});

test('job diagnostics show exit metadata and log text without interpreting it',()=>{
  const log='[2026-11-04 12:00:00Z ERR  JobDispatcher] <img src=x onerror=alert(1)>';
  const root=render(doc,{...timeline,events:[],jobDiagnostics:{trigger:'job-process-crashed',capturedAt:'2026-11-04T12:00:09Z',
    runner:{status:'exited',exitCode:0,finishedAt:'2026-11-04T12:00:04Z'},dind:{status:'running',finishedAt:'0001-01-01T00:00:00Z'},
    runnerLog:log,workerLog:'worker tail',truncated:true}});
  assert.deepEqual(lines(root,'summary'),['Runner diagnostics: job process crashed (older lines omitted)']);
  assert.deepEqual(lines(root,'pre'),[log,'worker tail']);
  const text=lines(root,'p').join('\n');
  assert.match(text,/Runner container: exited · exit code 0 · finished 2026-11-04T12:00:04Z/);
  assert.match(text,/Docker-in-Docker container: running$/m);
  assert.match(text,/the job could have changed it\. Treat it as evidence, not proof\..*check for remaining secrets before sharing/);
});

test('dropped diagnostics say why and a viewer response shows nothing',()=>{
  const root=render(doc,{...timeline,events:[],jobDiagnostics:{trigger:'oom-killed',runner:{status:'exited',exitCode:137,oomKilled:true},dropped:'redaction-failed'}});
  assert.deepEqual(lines(root,'pre'),[]);
  assert.match(lines(root,'p').join('\n'),/Log tails were discarded: redaction failed\./);
  assert.doesNotMatch(lines(render(doc,timeline),'summary').join(),/Runner diagnostics/);
});

test('an unmatched callback alone does not create a worker attempt',()=>{
  const note='No RunnerHub worker is recorded for this job. It may still be queued in GitHub.';
  const root=renderJob(doc,{jobId:'9001',attempts:[],note,uncorrelatedEvents:[
    {auditId:25,at:'2026-11-04T12:00:08Z',classification:'missing-correlation',action:'scale_event',
      source:'api-client',result:'ignored',summary:'A late started callback could not be correlated to any RunnerHub worker.',
      identifiers:{jobId:'9001'}}]});
  assert.deepEqual(lines(root,'p'),[note]);
  assert.deepEqual(lines(root,'strong'),[]);
  assert.match(lines(root,'li')[0],/missing-correlation, audit #25, job 9001/);
});

test('job lookup rejects URL dot segments but allows dots in job IDs',()=>{
  assert.equal(validJobID('.'),false);
  assert.equal(validJobID('..'),false);
  assert.equal(validJobID(' .. '),false);
  assert.equal(validJobID('build.42'),true);
});

test('worker record age keeps the exact update time and never guesses from stage times',()=>{
  const updated=Date.parse(timeline.lastUpdatedAt);
  for(const [seconds,age] of [[0,'0s'],[59,'59s'],[60,'1m'],[3600,'1h'],[86400,'1d']]){
    const summary=summarizeTimeline(timeline,updated+seconds*1000);
    assert.ok(summary.identity.endsWith('record updated '+timeline.lastUpdatedAt+' (age '+age+')'));
  }
  assert.match(summarizeTimeline(timeline,updated-1).identity,/\(age unknown\)$/);
  for(const lastUpdatedAt of [undefined,'invalid','0001-01-01T00:00:00Z']){
    assert.match(summarizeTimeline({...timeline,lastUpdatedAt},updated).identity,/record update time unknown$/);
  }
});

test('job attempts share the server snapshot time for record age',()=>{
  const root=renderJob(doc,{jobId:'9001',generatedAt:'2026-11-04T12:01:05Z',
    attempts:[timeline,{...timeline,workerId:'worker-2',lastUpdatedAt:'2026-11-04T12:00:05Z'}]});
  const records=lines(root,'p').filter(line=>line.includes('record updated'));
  assert.match(records[0],/\(age 59s\)$/);
  assert.match(records[1],/\(age 1m\)$/);
});
