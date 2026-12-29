// Dashboard queue feature. Bundled into a private scope; see docs/DASHBOARD.md.
function summarizeQueuedGitHubJobs(report,repository=report?.repository||''){
  const jobs=Array.isArray(report?.jobs)?report.jobs:[];
  const runnerhub=jobs.filter(job=>Array.isArray(job.labels)&&
    job.labels.some(label=>/^runnerhub(?:-|$)/i.test(String(label))));
  const queued=runnerhub.filter(job=>String(job.status||'').toLowerCase()==='queued');
  const waiting=runnerhub.filter(job=>['waiting','pending'].includes(String(job.status||'').toLowerCase()));
  const other=jobs.length-runnerhub.length;
  const runs=new Set(queued.map(job=>String(job.runId||'')).filter(Boolean));
  return {delayedRuns:report?.delayedRuns||[],groups:queuedJobGroups(repository,queued,Date.now()),queuedJobs:queued.length,queuedRuns:runs.size,waitingJobs:waiting.length,
    otherJobs:other,partial:report?.truncated===true,checkedRuns:Number(report?.checkedRuns)||0};
}

// Capture fleet evidence when the repository is inspected. Later dashboard
// refreshes must not pair an old queue sample with a newly healthy listener.
function queueCandidateStatus(pool,now){
  if(pool.scaleSetDisabled)return 'disabled';
  if(!(pool.githubInstallationId>0))return 'installation mapping missing';
  const status=snapshot.scalesets?.find(item=>item.poolId===pool.id);
  const heartbeat=Date.parse(status?.updatedAt);
  if(!Number.isFinite(heartbeat)||isZeroTime(status.updatedAt))return 'listener unknown';
  if(heartbeat-now>30000||now-heartbeat>120000)return 'listener stale';
  if(status.state!=='ready')return 'listener '+(status.state||'unknown');
  if(snapshot.maintenance?.paused)return 'maintenance paused';
  const capacity=recommendationCache.value.get(pool.id)?.capacity;
  if(recommendationCache.errors.length||now-recommendationCache.at>60000||
    !Number.isSafeInteger(capacity?.additionalWorkers))return 'listener ready · capacity unknown';
  if(capacity.additionalWorkers>0)return 'listener ready · spare capacity reported';
  return 'no new slots · '+(capacity.reason||bottleneckLabel(capacity.bottleneck));
}

function queuedJobGroups(repository,jobs,now){
  const repo=repository.toLowerCase();
  const pools=(snapshot.pools||[]).filter(pool=>pool.scope?.kind==='repository'
    ?repoName(pool).toLowerCase()===repo:orgPoolAllowlist(pool).some(name=>name.toLowerCase()===repo));
  const groups=new Map();
  for(const job of jobs){
    const labels=job.labels.map(label=>String(label).toLowerCase()).sort();
    const key=JSON.stringify(labels);
    if(!groups.has(key)){
      const candidates=pools.filter(pool=>labels.every(label=>
        [pool.scaleSetName||'runnerhub',...(pool.labels||[])].some(value=>String(value).toLowerCase()===label)
      )).map(pool=>(pool.name||pool.id)+' · '+queueCandidateStatus(pool,now));
      if(!candidates.length&&labels.length>1)candidates.push('No pool matches all labels. Use a single scale-set label or check runs-on.');
      groups.set(key,{labels,candidates,count:0,missing:0});
    }
    const group=groups.get(key);
    group.count++;
    const created=Date.parse(job.createdAt);
    if(isZeroTime(job.createdAt)||!Number.isFinite(created)||created>now){group.missing++;continue}
    if(!group.oldest||created<group.oldest.created){
      group.oldest={created,age:fmtAgeBetween(job.createdAt,new Date(now).toISOString()),id:job.id,runId:job.runId};
    }
  }
  return [...groups.values()];
}

function queuePickupDetails(row){
  if(row.error)return 'Unavailable';
  if(!row.summary.groups.length)return '—';
  return row.summary.groups.map(group=>{
    const job=group.oldest;
    let age=job?'Oldest known age '+esc(job.age):'Age unavailable';
    if(job&&Number.isSafeInteger(job.runId)&&job.runId>0&&Number.isSafeInteger(job.id)&&job.id>0){
      const repo=row.repository.split('/').map(encodeURIComponent).join('/');
      age='<a href="https://github.com/'+repo+'/actions/runs/'+job.runId+'/job/'+job.id+
        '" target="_blank" rel="noopener noreferrer">'+age+'</a>';
    }
    const missing=group.missing&&job?' · '+group.missing+' without age':'';
    const candidates=group.candidates.map(esc).join('<br>')||'No matching pool in snapshot. Check runs-on in Diagnostics.';
    return '<div><strong>'+group.count+' × '+esc(group.labels.join(', '))+'</strong><br>'+age+missing+
      '<div class="muted small">'+candidates+'</div></div>';
  }).join('<hr>');
}

// Keep Github error classification in the server's sanitized response. Unknown
// errors remain per-repository rather than being guessed to affect every app.
function queueInspectionError(error){
  const code=String(error?.code||'');
  const labels={
    'github-installation-actions-permission':'Installation lacks Actions access',
    'github-actions-permission':'GitHub App Actions access denied',
    'github-rate-limited':'GitHub API rate limit reached',
    'github-auth-expired':'GitHub session expired or unauthorized',
    'github-repository-inaccessible':'Repository inaccessible to GitHub App',
    'github-forbidden':'GitHub Actions access forbidden (403)',
    'github-api-failure':'GitHub Actions API request failed'
  };
  return {code,label:labels[code]||String(error?.message||error).slice(0,120)};
}

function queueCoverage(row){
  if(row.errorCode==='github-installation-actions-permission')return 'Unavailable · installation '+esc(row.installation);
  if(row.skipped)return 'Not checked: '+esc(row.error);
  if(!row.error)return (row.summary.partial?'Partial':'Bounded')+' · '+row.summary.checkedRuns+' runs checked';
  const label='Unavailable: '+esc(row.error);
  const detail=[row.detail!==row.error&&row.detail,row.requestId&&'GitHub request '+row.requestId].filter(Boolean).join(' · ');
  return detail?'<details><summary>'+label+'</summary>'+esc(detail)+'</details>':label;
}

function eligibleQueueRepositories(){
  if(!auth.authenticated)return [];
  const visible=new Map((snapshot.repos||[]).filter(repo=>repo?.private===true)
    .map(repo=>[String(repo.fullName||'').toLowerCase(),repo.fullName]));
  const names=[];
  for(const pool of snapshot.pools||[]){
    if(pool.scaleSetDisabled||!(Number(pool.githubInstallationId)>0))continue;
    if(pool.scope?.kind==='repository'&&/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(repoName(pool)))names.push(repoName(pool));
    else names.push(...orgPoolRepositories(pool));
  }
  return [...new Set(names.map(name=>visible.get(name.toLowerCase())).filter(Boolean))].sort((a,b)=>a.localeCompare(b));
}

function githubQueueRetryAt(){
  return githubQueueScan.rows.reduce((latest,row)=>{
    const retryAt=row.errorCode==='github-rate-limited'?Date.parse(row.retryAt):0;
    return Number.isFinite(retryAt)?Math.max(latest,retryAt):latest;
  },0);
}

function renderGitHubQueue(){
  const node=els.githubQueueSummary;
  if(!node)return;
  const retryAt=githubQueueRetryAt();
  if(els.githubQueueRefresh)els.githubQueueRefresh.disabled=githubQueueScan.loading||!auth.authenticated||retryAt>Date.now();
  if(!auth.authenticated){
    node.textContent='Sign in with GitHub to inspect connected private repositories. A RunnerHub API token alone cannot query GitHub job queues.';
    return;
  }
  const scan=githubQueueScan;
  if(!scan.complete&&!scan.loading){
    node.textContent='Not checked. Click Check GitHub queues to inspect pending jobs. Zero active runners does not mean GitHub has no queued work.';
    return;
  }
  if(scan.complete&&scan.total===0){
    node.textContent='No connected private repositories available for GitHub queue inspection. Verify repository access and pool configuration.';
    return;
  }
  const rows=scan.rows.filter(Boolean);
  const failures=rows.filter(row=>row.error&&!row.skipped).length;
  const skipped=rows.filter(row=>row.skipped).length;
  const inspected=rows.filter(row=>!row.error&&!row.skipped);
  const queued=inspected.reduce((n,row)=>n+row.summary.queuedJobs,0);
  const waiting=inspected.reduce((n,row)=>n+row.summary.waitingJobs,0);
  const incomplete=inspected.filter(row=>row.summary.partial).length;
  const stamp=scan.at?new Date(scan.at).toLocaleTimeString([],{hour:'numeric',minute:'2-digit'}):'';
  const old=scan.at&&Date.now()-scan.at>2*60*1000;
  let html='<p class="muted small">'+(scan.loading?'Inspecting GitHub queues: '+rows.length+' / '+scan.total+' repositories…':
    'GitHub snapshot checked at '+esc(stamp)+(old?' (stale)':'')+'. ')+
    (scan.loading?'':inspected.length?
      esc(queued+' observed queued RunnerHub jobs across '+inspected.length+' repositories; '+
        waiting+' waiting/pending RunnerHub jobs.'):
      'No successful repository inspections; queue depth unknown.')+
    (failures?' '+failures+' inspection failure(s); counts do not include them.':'')+
    (skipped?' '+skipped+' not checked after an installation, login, or rate-limit failure.':'')+
    (incomplete?' '+incomplete+' repository result(s) truncated; counts are lower bounds.':'')+'</p>';
  for(const row of inspected){
    for(const run of row.summary.delayedRuns){
      const repo=row.repository.split('/').map(encodeURIComponent).join('/');
      html+='<p><a href="https://github.com/'+repo+'/actions/runs/'+encodeURIComponent(run.runId)+
        '" target="_blank" rel="noopener noreferrer">'+esc(row.repository)+' · Open run</a> '+esc(run.detail)+'</p>';
    }
  }
  const failedInstallations=new Map(rows.filter(row=>row.errorCode==='github-installation-actions-permission'&&!row.skipped)
    .map(row=>[row.installation,row.detail]));
  for(const detail of failedInstallations.values()){
    html+='<p class="muted small">'+esc(detail)+' <a href="https://github.com/settings/installations" target="_blank" rel="noopener noreferrer">Review GitHub App installations</a>.</p>';
  }
  if(rows.some(row=>row.errorCode==='github-rate-limited')){
    const retryText=retryAt>Date.now()?' Retry after '+esc(new Date(retryAt).toLocaleString())+'.':' You can check again manually.';
    html+='<p class="muted small">GitHub API rate limit reached. Queue inspection paused.'+retryText+'</p>';
  }
  if(rows.some(row=>row.errorCode==='github-auth-expired')){
    html+='<p class="muted small">The GitHub login cannot read Actions runs. Sign out and sign back in with GitHub, then retry.</p>';
  }
  if(rows.length){
    const sorted=[...rows].sort((a,b)=>
      (b.summary?.queuedJobs||0)-(a.summary?.queuedJobs||0)||
      a.repository.localeCompare(b.repository));
    html+=tab(sorted,[
      ['Repository',row=>{
        const parts=row.repository.split('/');
        return '<a href="https://github.com/'+parts.map(encodeURIComponent).join('/')+
          '/actions" target="_blank" rel="noopener noreferrer">'+esc(row.repository)+'</a>';
      },true],
      ['Queued RunnerHub jobs',row=>row.error?'Unavailable':(row.summary.partial?'≥ ':'')+row.summary.queuedJobs],
      ['Queued by label · candidate pools',queuePickupDetails,true],
      ['Runs with queued RunnerHub jobs',row=>row.error?'Unavailable':(row.summary.partial?'≥ ':'')+row.summary.queuedRuns],
      ['Waiting / pending RunnerHub jobs',row=>row.error?'Unavailable':(row.summary.partial?'≥ ':'')+row.summary.waitingJobs],
      ['Other / unknown-label pending jobs',row=>row.error?'Unavailable':(row.summary.partial?'≥ ':'')+row.summary.otherJobs],
      ['Coverage',queueCoverage,true]
    ]);
  }
  html+='<p class="muted small">Only jobs observed in recent queued/in-progress GitHub workflow runs are counted. '+
    'Ages start at GitHub job creation and stop at inspection. Candidate pools match repository and labels. Spare capacity does not guarantee assignment. '+
    'Counts are point-in-time observations, not GitHub queue positions or scheduling guarantees. '+
    'For waiting or pending jobs, check approvals, environment rules and concurrency groups on GitHub. '+
    'For a specific job\'s labels and blockers, use <a href="/diagnostics.html">Diagnostics</a>. '+
    'GitHub API inspection runs only when you click Check GitHub queues, not on the dashboard refresh timer.</p>';
  node.innerHTML=html;
}

async function inspectGitHubQueues(){
  if(githubQueueScan.loading||!auth.authenticated||githubQueueRetryAt()>Date.now())return;
  const repositories=eligibleQueueRepositories();
  const generation=++githubQueueGeneration;
  githubQueueScan={loading:true,complete:false,at:0,rows:[],total:repositories.length};
  if(!repositories.length){
    githubQueueScan={loading:false,complete:true,at:Date.now(),
      rows:[],total:0};
    if(els.githubQueueSummary)els.githubQueueSummary.textContent=
      'No connected private repositories available for GitHub queue inspection. Verify repository access and pool configuration.';
    if(els.githubQueueRefresh)els.githubQueueRefresh.disabled=false;
    return;
  }
  renderGitHubQueue();
  let cursor=0;
  const responses=Array(repositories.length);
  const installationByRepo=new Map((snapshot.repos||[]).map(repo=>[
    String(repo.fullName||'').toLowerCase(),
    String(repo.installationId||String(repo.fullName||'').split('/')[0]).toLowerCase()
  ]));
  const pausedInstallations=new Set();
  let globalBlock=null;
  const inspect=async()=>{
    while(cursor<repositories.length&&generation===githubQueueGeneration){
      const index=cursor++;
      const repository=repositories[index];
      const installation=installationByRepo.get(repository.toLowerCase())||repository.split('/')[0].toLowerCase();
      if(globalBlock){
        responses[index]={repository,skipped:true,error:globalBlock.label,errorCode:globalBlock.code};
      }else if(pausedInstallations.has(installation)){
        responses[index]={repository,installation,skipped:true,error:'Installation lacks Actions access',errorCode:'github-installation-actions-permission'};
      }else{
        const path='/api/v1/github/repositories/'+repository.split('/').map(encodeURIComponent).join('/')+'/queued-jobs';
        try{
          const report=await j(path);
          responses[index]={repository,summary:summarizeQueuedGitHubJobs(report,repository)};
        }catch(error){
          const issue=queueInspectionError(error);
          responses[index]={repository,error:issue.label,errorCode:issue.code,
            detail:error?.message,installation:String(error?.installationId||installation),
            requestId:error?.requestId||'',retryAt:error?.retryAt||''};
          if(issue.code==='github-installation-actions-permission'){
            pausedInstallations.add(responses[index].installation);
          }else if(issue.code==='github-rate-limited'||issue.code==='github-auth-expired'){
            globalBlock=issue;
          }
        }
      }
      if(generation!==githubQueueGeneration)return;
      githubQueueScan.rows=responses.filter(Boolean);
      renderGitHubQueue();
    }
  };
  await Promise.all([inspect(),inspect()]);
  if(generation!==githubQueueGeneration)return;
  githubQueueScan={loading:false,complete:true,at:Date.now(),
    rows:responses.filter(Boolean),total:repositories.length};
  renderGitHubQueue();
}

