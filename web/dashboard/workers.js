function githubCompletedWorkerMismatch(worker,progress){
  return String(worker?.state||'').toLowerCase()==='busy' &&
    progress?.available===true &&
    String(progress.status||'').toLowerCase()==='completed';
}
function legacyBusyWorkerNeedsJobURL(worker){
  if(String(worker?.state||'').toLowerCase()!=='busy'||Number(worker.workflowRunId)>0||
    !String(worker.runnerName||'').trim())return false;
  const at=Date.parse(worker.startedAt||'');
  return Number.isFinite(at)&&Date.now()-at>6*60*60*1000;
}
function staleGitHubWorkerDetail(worker,progress){
  if(!githubCompletedWorkerMismatch(worker,progress))return '';
  return (worker.jobName||'Job')+' has finished on GitHub ('+
    (progress.conclusion||'outcome unreported')+
    '), but RunnerHub still marks worker '+(worker.id||'unknown')+
    ' busy and reserves capacity. Inspect the worker and reconcile safely before retrying.';
}

// Dashboard workers feature. Bundled into a private scope; see docs/DASHBOARD.md.
function renderActiveRunners(workers,poolByID,hostByID,progressByWorker){
  const all=Array.isArray(workers)?workers:[];
  const terminal=new Set(['deleted','completed','failed']);
  const active=all.filter(w=>!terminal.has(String(w.state||'').toLowerCase())).sort((a,b)=>{
    const rank={busy:0,ready:1,registering:2,starting:3,provisioning:4,requested:5,deleting:6,cleanup_pending:7};
    const ar=rank[String(a.state||'').toLowerCase()]??8;
    const br=rank[String(b.state||'').toLowerCase()]??8;
    if(ar!==br)return ar-br;
    return new Date(a.createdAt||0)-new Date(b.createdAt||0);
  });
  const filter=els.activeRunnerFilter?.value||'all';
  const visible=active.filter(w=>{
    const state=String(w.state||'').toLowerCase();
    return filter==='all'||(filter==='busy'&&state==='busy')||
      (filter==='ready'&&state==='ready')||
      (filter==='starting'&&state!=='ready'&&state!=='busy');
  });
  const accountingKnown=active.every(w=>w.reservedResources);
  const cpu=active.reduce((sum,w)=>sum+Number(w.reservedResources?.cpuMillis||0),0);
  const memory=active.reduce((sum,w)=>sum+Number(w.reservedResources?.memoryBytes||0),0);
  els.activeRunnerSummary.textContent=active.length+' active · '+(accountingKnown?
    cpuCores(cpu)+' cores · '+gib(memory)+' GiB host-reserved':'host reservations unavailable');
  if(!visible.length){
    els.activeRunners.innerHTML='<div class="empty">'+(active.length?'No active runners match this filter.':'No RunnerHub workers currently exist. GitHub may still have queued jobs: check the GitHub queue by repository below.')+'</div>';
    return;
  }

  renderPreservingTableScroll(els.activeRunners,tab(visible,[
    ['Repository',x=>x.repository||repoName(poolByID?.get(x.poolId))||'—'],
    ['Type',x=>runnerClass(poolByID?.get(x.poolId))],
    ['Job',workerJobLabel],
    ['GitHub',x=>githubRunLink(x,poolByID?.get(x.poolId),progressByWorker?.get(x.id)),true],
    ['Status',x=>{
      const p=progressByWorker?.get(x.id);
      if(githubCompletedWorkerMismatch(x,p)){
        return '<div class="runner-conflict"><strong>GitHub finished ('+esc(p.conclusion||'unknown')+
          '); RunnerHub still busy</strong><button type="button" class="secondary compact" '+
          'data-worker-reconcile="'+esc(x.id)+'">Reconcile / release slot</button></div>';
      }
      if(legacyBusyWorkerNeedsJobURL(x)){
        return '<div class="runner-conflict"><strong>GitHub run ID missing; unable to verify status automatically</strong>'+
          '<button type="button" class="secondary compact" data-worker-reconcile="'+esc(x.id)+
          '" data-worker-needs-url="true">Verify completed GitHub job URL</button></div>';
      }
      return workerStatePill(x);
    },true],
    ['Steps completed',x=>{const p=progressByWorker?.get(x.id);return p?.available&&p.totalSteps>0?p.completedSteps+' / '+p.totalSteps+' ('+p.percent+'% steps)':'—'}],
    ['Current step',x=>progressByWorker?.get(x.id)?.currentStep||'—'],
    ['Host',x=>hostByID?.get(x.hostId)?.name||x.hostId||'pending'],
    ['CPU now · observed',x=>currentUsage(x.usage,'cpu')],
    ['RAM now · observed',x=>currentUsage(x.usage,'ram')],
    ['Last usage sample',x=>x.usage?.samples&&!isZeroTime(x.usage.updatedAt)?fmtTime(x.usage.updatedAt):'—'],
    ['CPU limit / reserve',x=>allocatedCPUText(x,poolByID?.get(x.poolId))],
    ['RAM limit / reserve',x=>allocatedRAMText(x,poolByID?.get(x.poolId))],
    ['Disk',x=>x.resources?.diskBytes?gib(x.resources.diskBytes)+' GiB':'—'],
    ['Runner started',x=>fmtTime(x.createdAt)],
    ['Job started',x=>fmtTime(x.startedAt)],
    ['Age',x=>fmtAge(x.createdAt)]
  ],{stackOnPhone:true}));
}


async function reconcileFinishedGitHubWorker(button){
  const workerID=button.dataset.workerReconcile;
  if(!workerID)return;
  const worker=(snapshot.workers||[]).find(w=>w.id===workerID);
  const progress=(snapshot.progress||[]).find(p=>p.workerId===workerID);
  const confirmed=githubCompletedWorkerMismatch(worker,progress);
  const needsURL=legacyBusyWorkerNeedsJobURL(worker);
  if(!confirmed&&!needsURL){
    return message('GitHub completion is not confirmed for this worker. Refresh before recovery.','error');
  }
  let githubJobUrl='';
  if(needsURL&&!confirmed){
    const entered=window.prompt('Paste the full completed GitHub job URL (https://github.com/owner/repo/actions/runs/123/job/456). RunnerHub will independently verify the assigned runner and terminal result.','');
    if(entered===null)return;
    githubJobUrl=entered.trim();
    if(!/^https:\/\/github\.com\/[^/]+\/[^/]+\/actions\/runs\/[0-9]+\/job\/[0-9]+$/.test(githubJobUrl))
      return message('A full canonical GitHub job URL is required.','error');
  }
  const consequence=(confirmed?'GitHub reports '+(progress.conclusion||'completion')+' for '+(worker.jobName||workerID)+'.':
    'RunnerHub will verify the supplied GitHub job and runner identity before changing any worker state.')+
    ' If completed, reconcile RunnerHub as terminal and queue provider cleanup? This may stop an orphaned container.';
  if(!window.confirm(consequence))return;
  button.disabled=true;
  try{
    const opts=githubJobUrl?{method:'POST',headers:{'content-type':'application/json'},
      body:JSON.stringify({githubJobUrl})}:{method:'POST'};
    const result=await j('/api/v1/workers/'+encodeURIComponent(workerID)+'/reconcile-github',opts);
    message(result.detail||'GitHub completion verified; worker reconciled.','success');
    await refresh(true);
  }catch(e){
    message('Reconciliation refused: '+e.message,'error');
  }finally{button.disabled=false}
}

