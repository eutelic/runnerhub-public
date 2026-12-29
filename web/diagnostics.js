const statusEl=document.getElementById('diag-status');
const bundleEl=document.getElementById('support-bundle');
const refreshButton=document.getElementById('refresh-bundle');
const copyButton=document.getElementById('copy-bundle');

function token(){try{return sessionStorage.getItem('runnerhub-token')||''}catch{return ''}}

async function request(path){
  const headers={};
  if(token())headers.authorization='Bearer '+token();
  const controller=typeof AbortController==='function'?new AbortController():null;
  const timer=controller?setTimeout(()=>controller.abort(),15000):null;
  let response,text;
  try{
    response=await fetch(path,controller?{headers,signal:controller.signal}:{headers});
    text=await response.text();
  }catch(error){
    if(error&&error.name==='AbortError')throw new Error('Request timed out after 15s');
    throw error;
  }finally{if(timer)clearTimeout(timer)}
  let value;
  try{value=JSON.parse(text)}catch{value=text}
  if(!response.ok){
    const detail=value&&typeof value==='object'?(value.detail||value.error):value;
    throw new Error(detail||('HTTP '+response.status));
  }
  return value;
}

async function collect(name,path){
  try{return {ok:true,value:await request(path)}}
  catch(error){return {ok:false,error:String(error?.message||error)}}
}

let incidentSnapshot=null;
function workerHistoryLink(){
  const link=document.createElement('a');
  link.href='/#activity';
  link.textContent='worker history';
  return link;
}

function renderIncidents(){
  const container=document.getElementById('incident-results');
  if(!container)return;
  container.replaceChildren();
  if(!incidentSnapshot){
    container.textContent='Run investigation is waiting for API data.';
    return;
  }
  const search=document.getElementById('incident-search')?.value||'';
  const [workers,pools,hosts,scalesets,runtime]=incidentSnapshot;
  if([workers,pools,hosts,scalesets,runtime].some(item=>!item.ok)){
    container.textContent='Worker investigation is unavailable: check API authentication or connectivity, then refresh the support bundle.';
    return;
  }
  const report=window.RunnerHubIncidentWorkbench.summarize(
    workers.value,pools.value,hosts.value,scalesets.value,runtime.value,search);
  if(!report.length){
    const empty=document.createElement('div');
    empty.className='empty';
    empty.append('No matching worker record from the last 7 days. For an older run, search ',workerHistoryLink(),
      '. A job that is still queued on GitHub may have no worker yet; check the workflow run on GitHub and the pool readiness above.');
    container.append(empty);
    return;
  }
  const label=document.createElement('p');
  label.className='muted small';
  label.append('Showing up to 30 most recent matching worker records from the last 7 days. For older runs, search ',workerHistoryLink(),'. Evidence is a snapshot, not GitHub queue depth or live job completion percentage.');
  container.append(label);
  const formatTime=value=>{
    const date=new Date(value);
    return Number.isNaN(date.getTime())?value:date.toLocaleString();
  };
  for(const item of report){
    const card=document.createElement('details');
    card.className='incident-record';
    const title=document.createElement('summary');
    title.textContent=[item.repository||'unknown repository',item.job,item.result].join(' · ');
    card.append(title);
    const meta=document.createElement('p');
    meta.className='muted small';
    meta.textContent='Worker: '+item.id+' · host: '+item.host+' · class: '+item.pool+
      ' · listener: '+item.listenerState+' · runtime: '+item.runtimeState;
    card.append(meta,workerLifecycleButton(item.id));
    if(item.githubURL){
      const link=document.createElement('a');
      link.href=item.githubURL;link.target='_blank';link.rel='noopener noreferrer';
      link.textContent='Open GitHub workflow run';
      card.append(link);
    } else {
      const unknown=document.createElement('p');
      unknown.className='muted small';unknown.textContent='No validated GitHub run URL is recorded for this worker.';
      card.append(unknown);
    }
    if(item.evidence.length||item.lastFailureReason){
      const section=document.createElement('div');
      section.className='incident-warning';
      const head=document.createElement('strong');head.textContent='Recorded evidence';section.append(head);
      const list=document.createElement('ul');
      for(const line of [...item.evidence,item.lastFailureReason&&'Current runtime last failure: '+item.lastFailureReason].filter(Boolean)){
        const li=document.createElement('li');li.textContent=line;list.append(li);
      }
      section.append(list);card.append(section);
    }
    const timeline=document.createElement('ol');
    timeline.className='incident-timeline';
    for(const step of item.events){
      const li=document.createElement('li');
      li.textContent=step.label+' — '+formatTime(step.at);
      timeline.append(li);
    }
    if(item.events.length)card.append(timeline);
    else{
      const note=document.createElement('p');note.className='muted small';
      note.textContent='No usable timestamps are recorded for this worker.';
      card.append(note);
    }
    container.append(card);
  }
}
document.getElementById('incident-search')?.addEventListener('input',renderIncidents);
document.getElementById('incident-clear')?.addEventListener('click',()=>{
  document.getElementById('incident-search').value='';
  renderIncidents();
});

function sortWorkers(workers){
  if(!Array.isArray(workers))return workers;
  return [...workers].sort((a,b)=>String(b.updatedAt||b.createdAt||'').localeCompare(String(a.updatedAt||a.createdAt||''))).slice(0,100);
}

function showReadiness(pools, statuses, poolHealth) {
  const container=document.getElementById('queue-readiness');
  container.replaceChildren();
  if(!pools.ok||!statuses.ok||!poolHealth.ok){
    const note=document.createElement('p');
    note.textContent='Runner readiness unavailable: check authentication and API connectivity.';
    container.append(note);
    return;
  }
  const now=Date.now();
  const report=window.RunnerHubQueueDiagnostics.summarize(pools.value,statuses.value,poolHealth.value,now);
  const readiness=window.RunnerHubQueueDiagnostics.summarizeListenerReadiness(pools.value,statuses.value,now);
  const summary=document.createElement('p');
  summary.className=readiness.unavailable.length?'error':(readiness.total?'success':'muted');
  summary.textContent='Scale-set listeners ready: '+readiness.ready+'/'+readiness.total+'.';
  container.append(summary);
  if(readiness.unavailable.length){
    const heading=document.createElement('p');
    heading.textContent='Unavailable or degraded pools: '+readiness.unavailable
      .map(item=>item.poolId+' ('+item.state+')').join(', ')+'.';
    container.append(heading);
  }else if(readiness.total===0){
    const note=document.createElement('p');
    note.className='muted';
    note.textContent='No connected scale-set listeners are currently configured.';
    container.append(note);
  }
  for(const item of report){
    const section=document.createElement('article');
    section.className='card';
    section.style.marginBottom='12px';
    const title=document.createElement('h3');
    title.textContent=item.label;
    const detail=document.createElement('p');
    const hosts=item.onlineHosts===null?'unknown':String(item.onlineHosts);
    detail.textContent='Listener: '+item.listener+
      ' | Eligible hosts: '+hosts+
      ' | Active workers: '+item.active+
      ' | Busy workers: '+item.busy+
      ' | Pool limit: '+item.capacity;
    const reason=document.createElement('p');
    reason.textContent=item.explanation;
    if(item.severity==='attention')reason.className='error';
    if(item.severity==='ready')reason.className='success';
    section.append(title,detail);
    if(item.admission){
      const {demand,breakdown,domains}=item.admission;
      const target=document.createElement('p');
      target.textContent=demand;
      const workers=document.createElement('p');
      workers.className='muted small';
      workers.textContent=breakdown;
      section.append(target,workers);
      if(domains.length){
        const resources=document.createElement('details');
        const summary=document.createElement('summary');
        summary.textContent='Free resources across '+domains.length+' compatible machine group'+(domains.length===1?'':'s');
        resources.append(summary);
        for(const line of domains){
          const row=document.createElement('p');
          row.textContent=line;
          resources.append(row);
        }
        section.append(resources);
      }
    }
    section.append(reason);
    if(item.detail){
      const provider=document.createElement('p');
      provider.className='muted';
      provider.textContent='Listener detail: '+item.detail;
      section.append(provider);
    }
    container.append(section);
  }
}



function workerLifecycleButton(workerID) {
  const section=document.createElement('div');
  const button=document.createElement('button');
  button.type='button';
  button.className='secondary compact';
  button.textContent='Load server lifecycle timeline';
  const result=document.createElement('div');
  result.setAttribute('role','status');
  section.append(button,result);
  button.addEventListener('click',async()=>{
    button.disabled=true;
    result.textContent='Loading recorded lifecycle…';
    try{
      const data=await request('/api/v1/workers/'+encodeURIComponent(workerID)+'/timeline');
      result.replaceChildren(window.RunnerHubJobTimeline.render(document,data));
    }catch(error){
      result.textContent='Server lifecycle timeline unavailable: '+String(error?.message||error);
    }finally{
      button.disabled=false;
    }
  });
  return section;
}

async function traceGitHubJob(event){
  event.preventDefault();
  const output=document.getElementById('job-trace-results');
  const jobID=document.getElementById('job-trace-id').value.trim();
  if(!window.RunnerHubJobTimeline.validJobID(jobID)){
    output.textContent='Enter a GitHub job ID (letters, digits, dot, dash or underscore).';
    return;
  }
  output.textContent='Loading recorded lifecycle for job '+jobID+'…';
  try{
    const data=await request('/api/v1/jobs/'+encodeURIComponent(jobID)+'/timeline');
    output.replaceChildren(window.RunnerHubJobTimeline.renderJob(document,data));
  }catch(error){
    output.textContent='Job lifecycle unavailable: '+String(error?.message||error);
  }
}
document.getElementById('job-trace-form')?.addEventListener('submit',traceGitHubJob);

function renderQueueTimeline(evidence, workersAvailable) {
  const timeline=document.createElement('details');
  const heading=document.createElement('summary');
  heading.textContent='Lifecycle evidence';
  const stages=document.createElement('ul');
  for(const stage of evidence.stages){
    const item=document.createElement('li');
    item.textContent=stage.timestamp
      ? stage.label+' · '+stage.timestamp+' · '+stage.source
      : stage.label+' · unknown';
    stages.append(item);
  }
  const note=document.createElement('p');
  const identity=[evidence.workerId&&'Worker '+evidence.workerId,
    evidence.poolId&&'pool '+evidence.poolId,evidence.hostId&&'host '+evidence.hostId].filter(Boolean);
  note.textContent=evidence.ambiguous?'Multiple worker records match this job.':
    identity.length?identity.join(' · '):workersAvailable?
      'No matching worker in the RunnerHub snapshot.':'RunnerHub worker snapshot unavailable.';
  timeline.append(heading,stages,note);
  if(evidence.workerId)timeline.append(workerLifecycleButton(evidence.workerId));
  if(evidence.workerUpdatedAt){
    const updated=document.createElement('p');
    updated.textContent='Worker record updated '+evidence.workerUpdatedAt+'.';
    timeline.append(updated);
  }
  return timeline;
}

async function inspectQueuedJobs(repository, output, workers) {
  output.replaceChildren();
  const loading=document.createElement('p');
  loading.textContent='Checking GitHub jobs and runner availability…';
  output.append(loading);
  try {
    const parts=repository.split('/');
    if(parts.length!==2 || !parts.every(part=>/^[A-Za-z0-9_.-]+$/.test(part)))throw new Error('Invalid GitHub repository name.');
    const path='/api/v1/github/repositories/'+parts.map(encodeURIComponent).join('/')+'/queued-jobs?includeWaiting=true';
    const [report,pools,statuses,health]=await Promise.all([
      request(path),collect('pools','/api/v1/pools'),collect('listeners','/api/v1/scalesets/status'),
      collect('poolHealth','/api/v1/pools/health?includeAdmission=true')
    ]);
    output.replaceChildren();
    const summary=document.createElement('p');
    summary.textContent='Checked '+report.checkedRuns+' recent runs.'+
      (report.truncated?' Some runs or jobs were outside this sample.':'');
    output.append(summary);
    for(const run of report.delayedRuns||[]){
      const note=document.createElement('p');
      note.textContent=run.detail+' ';
      const link=document.createElement('a');
      link.href='https://github.com/'+repository+'/actions/runs/'+encodeURIComponent(run.runId);
      link.textContent='Open run on GitHub';
      note.append(link);
      output.append(note);
    }
    const jobs=Array.isArray(report.jobs)?report.jobs:[];
    if(!jobs.length&&!report.delayedRuns?.length){
      const note=document.createElement('p');
      note.textContent='No pending jobs found in this sample. Open Actions above to check the run.';
      output.append(note);
    }
    for(const job of jobs){
      const diagnosis=pools.ok?window.RunnerHubQueueDiagnostics.diagnoseQueuedJob(job,repository,pools.value,statuses.value,health.value,workers.value):
        {detail:'Pool settings are unknown. Refresh the support bundle.'};
      const card=document.createElement('div');
      card.className='resource-note';
      const name=document.createElement('strong');
      name.textContent=job.name+' · '+job.status;
      const labels=document.createElement('p');
      labels.textContent='Requested: '+(job.labels?.length?job.labels.join(', '):'labels unavailable');
      const reason=document.createElement('p');
      reason.textContent=diagnosis.detail;
      const evidence=window.RunnerHubQueueDiagnostics.lifecycleEvidence(job,repository,workers.value);
      card.append(name,reason,labels);
      if(evidence.jobAgeSeconds!==null){
        const age=document.createElement('p');
        age.textContent='GitHub job age at inspection: '+evidence.jobAgeSeconds+' seconds.';
        card.append(age);
      }
      card.append(renderQueueTimeline(evidence,workers.ok));
      const url=job.url||job.runUrl;
      try{
        const u=new URL(url);
        if(u.protocol==='https:'&&u.hostname==='github.com'&&u.pathname.startsWith('/')){
          const link=document.createElement('a');
          link.href=u.href;
          link.target='_blank';
          link.rel='noopener noreferrer';
          link.textContent='Open GitHub job';
          card.append(link);
        }
      }catch{}
      output.append(card);
    }
  }catch(error){
    output.replaceChildren();
    const note=document.createElement('p');
    note.className='error';
    note.textContent='Could not inspect the queue. '+String(error?.message||'Check GitHub App access and try again.');
    output.append(note);
  }
}

function showRepositoryAudit(repositories, pools, statuses, poolHealth, installations, workers) {
  const container=document.getElementById('repository-audit');
  if(!container)return;
  container.replaceChildren();
  const note=document.createElement('p');
  for(const message of window.RunnerHubQueueDiagnostics.installationWarnings(installations.value,pools.value)){
    const warning=document.createElement('p');
    warning.textContent=message;
    container.append(warning);
  }
  if(!repositories.ok){
    note.textContent='Repository inventory unavailable: sign in with GitHub or check App installation access. Pool readiness above may still be available.';
    container.append(note);
    return;
  }
  if(!pools.ok||!statuses.ok||!poolHealth.ok){
    note.textContent='Repository audit unavailable: pool eligibility or listener status could not be retrieved.';
    container.append(note);
    return;
  }
  const report=window.RunnerHubQueueDiagnostics.auditRepositories(
    repositories.value,pools.value,statuses.value,poolHealth.value);
  const privateRepos=report.filter(r=>r.private);
  const disconnected=privateRepos.filter(r=>r.code==='no-standard-pool');
  const healthy=privateRepos.filter(r=>r.code==='ready');
  note.textContent=privateRepos.length+' eligible private repositories visible · '+
    disconnected.length+' missing standard pools · '+
    healthy.length+' reporting ready. Optional publisher/fast labels are listed only when configured.';
  container.append(note);
  if(!report.length){
    const empty=document.createElement('p');
    empty.textContent='No repositories exposed to the signed-in identity by the RunnerHub GitHub App.';
    container.append(empty);
  }
  for(const entry of report){
    const article=document.createElement('article');
    article.className='card';
    article.style.marginBottom='12px';
    const heading=document.createElement('h3');
    // Repository names come from GitHub, not a user-authored URL.
    // Validate owner/repo components anyway before making an external link.
    const parts=entry.name.split('/');
    if(parts.length===2&&parts.every(part=>/^[A-Za-z0-9_.-]+$/.test(part))){
      const link=document.createElement('a');
      link.href='https://github.com/'+parts.map(encodeURIComponent).join('/')+'/actions';
      link.target='_blank';
      link.rel='noopener noreferrer';
      link.textContent=entry.name+' · Actions';
      heading.append(link);
    }else{
      heading.textContent=entry.name;
    }
    const status=document.createElement('p');
    status.textContent='Configured labels: '+
      (entry.labels.length?entry.labels.join(', '):'none');
    const detail=document.createElement('p');
    detail.textContent=entry.explanation;
    if(entry.code!=='ready')detail.className='muted';
    article.append(heading,status,detail);
    if(entry.private){
      const button=document.createElement('button');
      button.className='secondary compact';
      button.type='button';
      button.textContent='Inspect pending GitHub jobs';
      const result=document.createElement('div');
      button.addEventListener('click',()=>{
        button.disabled=true;
        inspectQueuedJobs(entry.name,result,workers)
          .finally(()=>{button.disabled=false});
      });
      article.append(button,result);
    }
    container.append(article);
  }
}

function showCleanupEvidence(metrics){
  const container=document.getElementById('cleanup-evidence');
  if(!container)return;
  container.replaceChildren();
  const note=document.createElement('p');
  if(!metrics?.ok||!metrics.value||typeof metrics.value!=='object'){
    note.textContent='Cleanup metrics are unavailable.';
    container.append(note);
    return;
  }
  const current=metrics.value;
  const history=current.providerDeleteHistory;
  note.textContent='Current controller process: '+String(current.providerDeleteAttempts||0)+
    ' provider-delete reports, '+String(current.providerDeleteFailures||0)+' failures; scope '+
    String(current.scope||'unknown')+'.';
  container.append(note);
  const durable=document.createElement('p');
  if(history){
    const window=history.firstObservedAt&&history.lastObservedAt?
      String(history.firstObservedAt)+' through '+String(history.lastObservedAt):'no durable observation window yet';
    durable.textContent='Durable agent reports: '+String(history.reports||0)+' total, '+
      String(history.failures||0)+' failures, '+String(history.measured||0)+' measured durations; coverage '+
      window+'. Physical reclamation independently verified: '+
      String(history.physicalReclamationVerified===true)+'.';
  }else{
    durable.textContent='Durable provider-delete history is unavailable in this controller version.';
  }
  container.append(durable);
  const legacy=document.createElement('p');
  legacy.textContent='cleanupTotal is a process-local duration, not a cleanup count: '+
    String(current.cleanupTotal||0)+' ns.';
  container.append(legacy);
}

function showWatchdog(id,{summary,rows}){
  const container=document.getElementById(id);
  if(!container)return;
  const note=document.createElement('p');
  note.textContent=summary;
  container.replaceChildren(note);
  if(!rows.length)return;
  const list=document.createElement('ul');
  for(const row of rows){
    const item=document.createElement('li');
    item.textContent=row;
    list.append(item);
  }
  container.append(list);
}

async function buildBundle(){
  refreshButton.disabled=true;
  copyButton.disabled=true;
  statusEl.className='';
  statusEl.textContent='Collecting diagnostics…';
  try{
    const [auth,hosts,pools,workers,audit,scalesets,runtime,poolHealth,versions,metrics,repositories,installations,stuckJobs,infraRetries]=await Promise.all([
      collect('auth','/auth/github/status'),
      collect('hosts','/api/v1/hosts'),
      collect('pools','/api/v1/pools'),
      collect('workers','/api/v1/workers?window=7d'),
      collect('audit','/api/v1/audit?limit=200'),
      collect('scalesets','/api/v1/scalesets/status'),
      collect('runtime','/api/v1/runtime-health'),
      collect('poolHealth','/api/v1/pools/health?includeAdmission=true'),
      collect('versions','/api/v1/fleet/versions'),
      collect('metrics','/api/v1/metrics'),
      collect('repositories','/api/v1/github/connected-repositories'),
      collect('installations','/api/v1/github/installations'),
      collect('stuckJobs','/api/v1/stuck-jobs'),
      collect('infraRetries','/api/v1/infra-retries')
    ]);
    const fullWorkerEvidence=workers.ok?{ok:true,value:workers.value}:workers;
    if(workers.ok)workers.value=sortWorkers(workers.value);
    showReadiness(pools,scalesets,poolHealth);
    showRepositoryAudit(repositories,pools,scalesets,poolHealth,installations,fullWorkerEvidence);
    showCleanupEvidence(metrics);
    const {describeStuckJobs,describeInfraRetries}=window.RunnerHubQueueDiagnostics;
    showWatchdog('stuck-jobs',describeStuckJobs(stuckJobs?.ok?stuckJobs.value:null));
    showWatchdog('infra-retries',describeInfraRetries(infraRetries?.ok?infraRetries.value:null));
    incidentSnapshot=[fullWorkerEvidence,pools,hosts,scalesets,runtime];
    renderIncidents();
    if(auth.ok&&auth.value&&typeof auth.value==='object'){
      delete auth.value.csrf;
      delete auth.value.access?.user; // A sign-in proxy often sends an email address.
    }
    const bundle={
      runnerhubSupportBundleVersion:1,
      generatedAt:new Date().toISOString(),
      page:location.origin,
      notes:[
        'Bundle is assembled from authenticated RunnerHub APIs.',
        'Worker startup diagnostics are redacted server-side/agent-side before storage.',
        'RUNNERHUB_DIAGNOSTICS_ENABLED=true enables capture for clean pre-job Docker exits.'
      ],
      auth,
      placementDomains:hosts.ok?{ok:true,value:window.RunnerHubQueueDiagnostics.summarizePlacementDomains(hosts.value)}:hosts,
      hosts,
      pools,
      workers,
      audit,
      scaleSets:scalesets,
      runtimeHealth:runtime,
      poolEligibility:poolHealth,
      versions,
      metrics,
      stuckJobs,
      infraRetries
    };
    bundleEl.value=JSON.stringify(bundle,null,2);
    statusEl.className='success';
    statusEl.textContent='Support bundle ready. Review it, then copy it into an issue or diagnostic session.';
  }catch(error){
    statusEl.className='error';
    statusEl.textContent=String(error?.message||error);
  }finally{
    refreshButton.disabled=false;
    copyButton.disabled=false;
  }
}

async function copyBundle(){
  if(!bundleEl.value)await buildBundle();
  try{
    await navigator.clipboard.writeText(bundleEl.value);
    statusEl.className='success';
    statusEl.textContent='Support bundle copied to clipboard.';
  }catch{
    bundleEl.focus();
    bundleEl.select();
    const ok=document.execCommand('copy');
    statusEl.className=ok?'success':'error';
    statusEl.textContent=ok?'Support bundle copied to clipboard.':'Clipboard access failed; copy the selected text manually.';
  }
}

refreshButton.addEventListener('click',buildBundle);
copyButton.addEventListener('click',copyBundle);
// Back can show this page again after a sign-out, so it loads itself anew.
window.addEventListener('pagehide',event=>{if(event.persisted)document.body.classList.add('hidden')});
window.addEventListener('pageshow',event=>{if(event.persisted)location.reload()});
buildBundle();
