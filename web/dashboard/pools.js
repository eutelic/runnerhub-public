function poolConcurrencyBlocker(pool,workers,health){
  const limit=Number(pool?.maxConcurrency||0);
  if(!Number.isFinite(limit)||limit<=0)return '';
  const active=(Array.isArray(workers)?workers:[]).filter(w=>
    w.poolId===pool.id&&!['deleted','completed','failed'].includes(String(w.state||'').toLowerCase()));
  if(!Number.isFinite(Number(health?.activeWorkers))||Number(health.activeWorkers)<limit)return ''; 
  const busy=active.filter(w=>String(w.state||'').toLowerCase()==='busy').sort((a,b)=>
    new Date(a.startedAt||a.createdAt||0)-new Date(b.startedAt||b.createdAt||0));
  const oldest=busy[0];
  let detail='Pool is at its configured runner limit ('+health.activeWorkers+'/'+limit+').';
  if(oldest){
    const started=Date.parse(oldest.startedAt||oldest.createdAt||'');
    const age=Number.isFinite(started)?Math.max(0,Date.now()-started):0;
    if(age>6*60*60*1000){
      detail+=' Long-running '+(oldest.jobName||'job')+' on worker '+(oldest.id||'unknown')+
        ' has been busy '+fmtAge(oldest.startedAt||oldest.createdAt)+
        '. Verify its GitHub run and host diagnostics before manual cleanup.';
      if(legacyBusyWorkerNeedsJobURL(oldest))
        detail+=' The worker has no recorded GitHub run ID; an admin can supply a completed GitHub job URL from Active runners.';
    }else{
      detail+=' '+(oldest.jobName||'A job')+' is running; wait for capacity or inspect the GitHub run.';
    }
  }else{
    detail+=' Active workers may be provisioning or cleaning up. Inspect their state before retrying.';
  }
  return detail;
}
// Pools without the setting are open, which is the stored default.
function poolEgressPolicy(pool){return pool?.egressPolicy||'open'}
function poolEgressText(pool){
  const allow=pool?.egressAllow||[];
  return poolEgressPolicy(pool)+(allow.length?' + '+allow.join(', '):'');
}
function poolHostBlocker(capacity){
  if(!capacity)return 'Host eligibility unavailable; check Diagnostics.';
  return capacity.bottleneck==='no_compatible_host'?(capacity.reason||'No compatible online host'):'';
}

// Dashboard pools feature. Bundled into a private scope; see docs/DASHBOARD.md.
function poolRecentQueueText(queue){
  if(!queue)return '—';
  const samples=Number(queue.samples)||0;
  const started=Number(queue.startedJobs)||0;
  const wait=samples>0?efficiencySeconds(queue.p95Seconds):'—';
  return wait+' · '+samples+'/'+started;
}

function effectivePoolMinIdle(pool){
  const minIdle=Number(pool?.minIdle??0);
  if(!Number.isFinite(minIdle)||minIdle<=0)return 0;
  const maxConc=pool?.maxConcurrency;
  if(maxConc!==undefined&&maxConc!==null&&Number.isFinite(Number(maxConc))){
    return Math.max(0,Math.min(minIdle,Number(maxConc),2));
  }
  return Math.min(minIdle,2);
}

function poolIdleReservationText(pool,capacity,warmStatus){
  if(!Number.isInteger(capacity?.readyIdleWorkers))return '—';
  const target=warmStatus?.warmTarget??(pool?.minIdle==null?'—':effectivePoolMinIdle(pool));
  const count=capacity.readyIdleWorkers+' ready idle · target '+target;
  if(!capacity.readyIdleWorkers)return count;
  const reserve=capacity.readyIdleReserved;
  if(!reserve)return count+' · reserve unavailable';
  return count+' · '+cpuCores(reserve.cpuMillis??0)+' CPU · '+gib(reserve.memoryBytes??0)+
    ' GiB RAM · '+gib(reserve.diskBytes??0)+' GiB disk reserved';
}

function poolWorkerCounts(capacity){
  if(!capacity)return '';
  const counts=(capacity.readyIdleWorkers??'—')+' ready idle · '+(capacity.provisioningWorkers??'—')+
    ' provisioning · '+(capacity.busyWorkers??'—')+' busy';
  return counts+(capacity.unconfirmedWorkers?' · '+capacity.unconfirmedWorkers+' unconfirmed':'');
}

function poolWarmSettings(pool,recommendation){
  const minIdle=effectivePoolMinIdle(pool);
  const age=Number(pool?.maxIdleAgeSeconds??0);
  const adaptiveMax=Number(pool?.adaptiveWarmMax??0);
  const clampedAge=age>0?Math.max(60,Math.min(age,86400)):(minIdle>0||adaptiveMax>0?1800:0);
  const effectiveAge=recommendation?.warmStatus?.maxIdleAgeSeconds??clampedAge;
  const summary='Min idle '+minIdle+' · Max idle age '+(effectiveAge?effectiveAge+' s':'off');
  const adaptive=recommendation?.warmStatus?.adaptive;
  // The decision's reason already names what blocks the reserve.
  const reason=adaptive?'Adaptive target '+adaptive.target+' of at most '+adaptive.cap+': '+adaptive.reason:
    recommendation?.warmStatus?.warmBlockedReason;
  const usage=poolWarmUsageText(recommendation?.warmUsage);
  const edit=recommendation?.canEditWarmSettings?
    '<button type="button" class="secondary compact" data-warm-pool="'+esc(pool.id)+'" data-min-idle="'+esc(minIdle)+
    '" data-max-idle-age="'+esc(age)+'" data-adaptive-max="'+esc(adaptiveMax)+'" data-max-concurrency="'+esc(pool.maxConcurrency)+
    '" aria-label="Edit warm runners for '+esc(repoName(pool))+'">Edit</button>':'';
  return esc(summary)+(reason?'<div class="muted">'+esc(reason)+'</div>':'')+(usage?'<div class="muted">'+esc(usage)+'</div>':'')+(edit?' '+edit:'');
}

function poolWarmUsageText(usage){
  if(!usage)return '';
  return 'Last 24 h: '+usage.servedWarm+' warm starts · '+usage.servedCold+' cold'+
    (usage.servedUnknown?' · '+usage.servedUnknown+' unknown':'')+' · '+Math.round(usage.idleRunnerMinutes)+' idle runner-minutes'+
    (usage.estimatedSecondsSaved>=1?' · about '+efficiencySeconds(usage.estimatedSecondsSaved)+' of waiting saved':'');
}

async function editPoolWarmSettings({warmPool,minIdle,maxIdleAge,adaptiveMax,maxConcurrency}){
  const cap=Math.min(2,Number(maxConcurrency)||2);
  const idleInput=window.prompt('Minimum idle runners (0–'+cap+'). Zero disables the reserve. Idle runners hold host resources to reduce startup time.',minIdle);
  if(idleInput===null)return;
  const idle=Number(idleInput);
  if(!idleInput.trim()||!Number.isSafeInteger(idle)||idle<0||idle>cap){
    return message('Minimum idle runners must be a whole number from 0 to '+cap+'.','error');
  }
  const ageInput=window.prompt('Maximum idle age in seconds (60–86400). Zero uses 30 minutes when the reserve is enabled.',maxIdleAge);
  if(ageInput===null)return;
  const age=Number(ageInput);
  if(!ageInput.trim()||!Number.isSafeInteger(age)||(age!==0&&(age<60||age>86400))){
    return message('Enter 0 or a whole number from 60 to 86400 seconds.','error');
  }
  const adaptiveInput=window.prompt('Adaptive maximum (0–'+cap+'). Zero keeps the fixed minimum. Otherwise RunnerHub keeps 0 to this many idle runners, based on recent jobs, and uses the minimum only while it has too little data.',adaptiveMax);
  if(adaptiveInput===null)return;
  const adaptive=Number(adaptiveInput);
  if(!adaptiveInput.trim()||!Number.isSafeInteger(adaptive)||adaptive<0||adaptive>cap||(adaptive&&adaptive<idle)){
    return message('The adaptive maximum must be 0, or from the minimum idle to '+cap+'.','error');
  }
  try{
    await j('/api/v1/pools/'+encodeURIComponent(warmPool)+'/resources',{
      method:'PATCH',headers:{'content-type':'application/json'},
      body:JSON.stringify({minIdle:idle,maxIdleAgeSeconds:age,adaptiveWarmMax:adaptive})
    });
    message('Warm runner settings saved.','success');
    await refresh(true);
  }catch(e){message(e.message,'error')}
}

function poolAdmissionWeight(pool,recommendation){
  const weight=pool?.admissionWeight||1;
  const unused=weight>1&&recommendation?.admissionFairness===false;
  const edit=recommendation?.canEditWarmSettings?
    ' <button type="button" class="secondary compact" data-weight-pool="'+esc(pool.id)+'" data-weight="'+esc(weight)+'" data-fairness="'+esc(recommendation.admissionFairness===true)+
    '" aria-label="Edit runners per turn for '+esc(repoName(pool))+'">Edit</button>':'';
  return esc(weight)+(unused?'<div class="muted">Not used: fair scheduling is off</div>':'')+edit;
}

async function editPoolAdmissionWeight({weightPool,weight,fairness}){
  const input=window.prompt('How many runners can this pool start per turn when pools compete for the same machines? Enter 1–10. The default is 1.'+
    (fairness==='true'?'':' It has no effect until fair scheduling is turned on (RUNNERHUB_ADMISSION_FAIRNESS=true).'),weight);
  if(input===null)return;
  const next=Number(input);
  if(!input.trim()||!Number.isInteger(next)||next<1||next>10)return message('Runners per turn must be a whole number from 1 to 10.','error');
  try{
    await j('/api/v1/pools/'+encodeURIComponent(weightPool)+'/resources',{
      method:'PATCH',headers:{'content-type':'application/json'},body:JSON.stringify({admissionWeight:next})
    });
    message('Runners per turn saved.','success');
    await refresh(true);
  }catch(e){message(e.message,'error')}
}

function renderPools(pools,statuses,runtimeHealth,recommendationByPool,hosts=[],workers=[],progress=[]){
  const listeners=new Map((statuses||[]).map(s=>[s.poolId,s]));
  const runtimes=new Map((runtimeHealth||[]).map(s=>[s.poolId,s]));
  const progressByWorker=new Map((progress||[]).map(p=>[p.workerId,p]));
  const egress=document.getElementById('pool-egress');
  if(egress&&!egress.innerHTML)egress.innerHTML=egressFields(null);
  const rows=(pools||[]).map(p=>{
    const r=recommendationByPool.get(p.id);
    const listenerStatus=listeners.get(p.id);
    const listener=listenerStatus?.state||'unknown';
    const runtime=runtimes.get(p.id)?.state||'unknown';
    const label=p.scaleSetName||'runnerhub';
    const confirmed=r?.hostsNotReporting?'Keep current settings. Check the agents under Hosts.':poolHostBlocker(r?.capacity);
    const mismatch=(workers||[]).filter(w=>w.poolId===p.id)
      .map(w=>staleGitHubWorkerDetail(w,progressByWorker.get(w.id))).find(Boolean);
    const poolBusy=poolConcurrencyBlocker(p,workers,r?.capacity||runtimes.get(p.id));
    const capacity=r?.capacity;
    const capacityReason=capacity&&Number(capacity.additionalWorkers)===0&&
      Number(capacity.activeWorkers)<Number(p.maxConcurrency)?
      (capacity.reason||'No free capacity confirmed by the last pool summary.'):'';
    const listenerBlocker=listener==='error'?(listenerStatus?.detail||'Scale-set registration is blocked'):'';
    const blocker=mismatch||listenerBlocker||poolBusy||confirmed||capacityReason;
    // Repeating the no-blocker sentence on every row hides the rows that do
    // have one; keep the claim precise but quiet.
    const diagnosis=blocker?esc(blocker):'<span class="muted" title="No known host eligibility blocker">None known</span>';
    const conflicts=runtimes.get(p.id)?.routingConflicts||[];
    const outdated=runtimes.get(p.id)?.outdatedEgressWorkers?.length||0;
    const repositoryNote=runtimes.get(p.id)?.repositoryNote;
    const orgRepos=p.scope?.kind==='organization'?orgPoolRepositories(p):null;
    const scopeText=orgRepos?esc(repoName(p))+' <span class="muted">('+orgRepos.length+' eligible '+(orgRepos.length===1?'repository':'repositories')+')</span>':esc(repoName(p));
    const forks=runtimes.get(p.id)?.forkWorkflows||{};
    const forkText=(forks.allowed?.length?'<div class="runner-conflict"><strong>Fork pull requests can run here:</strong> '+esc(forks.allowed.join(', '))+' lets workflows from fork pull requests run. Turn this off in the repository settings on GitHub under Actions, General, unless you trust everyone who can fork it.</div>':'')+
      (forks.not_checked?.length?'<div class="muted small">Fork pull request setting not checked: '+esc(forks.not_checked.join(', '))+'</div>':'');
    const routing=conflicts.length?'<div class="runner-conflict"><strong>Ambiguous routing:</strong> '+esc(conflicts.join(', '))+' matches both a shared organization pool and a dedicated repository pool on the same label.</div>':'';
    return '<tr><td>'+scopeText+(repositoryNote?'<div class="runner-conflict">'+esc(repositoryNote)+'.</div>':'')+'</td><td><code>'+esc(label)+'</code></td>'+
      '<td><span class="pool-status '+(listener==='ready'?'ok':listener==='unknown'?'unknown':'attention')+'">'+esc(listener)+'</span></td>'+
      '<td><span class="pool-status '+(['healthy','active'].includes(runtime)?'ok':runtime==='unknown'?'unknown':'attention')+'">'+esc(runtime)+'</span></td>'+
      '<td>'+esc(r?.capacity?String(r.capacity.activeWorkers??'—')+' / '+p.maxConcurrency:'—')+
        '<div class="muted">'+esc(poolWorkerCounts(capacity))+'</div></td>'+
      '<td>'+esc(cpuCores(p.resources?.cpuMillis))+' CPU · '+esc(gib(p.resources?.memoryBytes))+' GiB</td>'+
      '<td>'+esc(poolEgressText(p))+(outdated?'<div class="runner-conflict">'+outdated+' idle '+(outdated===1?'runner still has':'runners still have')+' the previous, less strict network access. The listener replaces them. If this stays, update the runnerhub-scaleset image.</div>':'')+'</td>'+
      '<td class="pool-warm">'+poolWarmSettings(p,r)+'</td>'+
      '<td>'+poolAdmissionWeight(p,r)+'</td>'+
      '<td>'+esc(poolRecentQueueText(r?.latencies?.recentQueue))+'</td>'+
      '<td>'+esc(r?.hostsNotReporting?'Hosts not reporting':bottleneckLabel(r?.capacity?.bottleneck))+'</td>'+
      '<td class="pool-diagnosis'+(blocker?' has-blocker':'')+'">'+diagnosis+routing+forkText+'</td></tr>';
  }).join('');
  const summary=(pools||[]).length
    ? '<div class="table-wrap pool-status-table" tabindex="0" role="region" aria-label="Pool status table" data-focus-key="table:pool-status"><table><thead><tr><th>Repository</th><th>Runner label</th><th>Listener</th><th>Runtime</th><th>Active / limit</th><th>Configured budget</th><th>Network</th><th>Warm runners</th><th>Runners per turn</th><th>Queue p95 (7d) · samples</th><th>Bottleneck</th><th>Host diagnosis</th></tr></thead><tbody>'+rows+'</tbody></table></div>'
    : '<div class="empty">No runner pools configured. Connect a repository to create one.</div>';
  const advanced='<details class="pool-advanced"><summary data-focus-key="pools-advanced-summary">Advanced pool metrics and resource learning</summary>'+tab(pools,[
    ['Repository',x=>repoName(x)],['Class',x=>runnerClass(x)],
    ['CPU / container',x=>cpuCores(x.resources?.cpuMillis)+' cores'],
    ['RAM / container',x=>gib(x.resources?.memoryBytes)+' GiB'],
    ['Eligible agents',x=>recommendationByPool.get(x.id)?.capacity?.compatibleHosts??'—'],
    ['Machine groups',x=>recommendationByPool.get(x.id)?.capacity?.placementDomains??'—'],
    ['Idle runners and host reserve',x=>poolIdleReservationText(x,recommendationByPool.get(x.id)?.capacity,recommendationByPool.get(x.id)?.warmStatus)],
    ['7d queue p50',x=>efficiencySeconds(recommendationByPool.get(x.id)?.latencies?.recentQueue?.p50Seconds)],
    ['7d queue coverage',x=>{const q=recommendationByPool.get(x.id)?.latencies?.recentQueue;return q?efficiencyCoverage(q.samples,q.startedJobs):'—'}],
    ['Provision',x=>fmtDuration(recommendationByPool.get(x.id)?.latencies?.provision)],
    ['Register',x=>fmtDuration(recommendationByPool.get(x.id)?.latencies?.registration)],
    ['Execute',x=>fmtDuration(recommendationByPool.get(x.id)?.latencies?.execution)],
    ['Cleanup',x=>fmtDuration(recommendationByPool.get(x.id)?.latencies?.cleanup)],
    ['CPU reserved',x=>reservedCPU(recommendationByPool.get(x.id)?.capacity)],
    ['RAM reserved',x=>reservedRAM(recommendationByPool.get(x.id)?.capacity)],
    ['Observed peak',x=>observedText(recommendationByPool.get(x.id))],
    ['Suggested size',x=>{const r=recommendationByPool.get(x.id);return r?.hostsNotReporting?'No change':sizingText(r)}],
    ['Learning',x=>learningText(recommendationByPool.get(x.id))],
    ['Auto-size',x=>x.autoTuneResources?'on':'off'],
    ['Can fit',x=>{const n=recommendationByPool.get(x.id)?.capacity?.additionalWorkers;return Number.isFinite(n)?'+'+n:'—'}],
    ['Reason',x=>recommendationByPool.get(x.id)?.capacity?.reason||'—'],
    ['Recommend',x=>{const r=recommendationByPool.get(x.id);return r?.hostsNotReporting?'Keep '+r.current:r?.recommended??'—'}]
  ])+'</details>';
  renderPreservingTableScroll(els.pools,summary+advanced);
}

async function createPool(){
  try{
    const cpu=Number(document.getElementById('pool-cpu').value);
    const memory=Number(document.getElementById('pool-memory').value);
    const maxConcurrency=Number(document.getElementById('pool-concurrency').value);
    const minIdle=Number(document.getElementById('pool-min-idle').value);
    if(!Number.isFinite(cpu)||cpu<=0)return message('CPU must be greater than 0.','error');
    if(!Number.isFinite(memory)||memory<=0)return message('RAM must be greater than 0.','error');
    if(!Number.isInteger(maxConcurrency)||maxConcurrency<1)return message('Max concurrent runners must be at least 1.','error');
    if(!Number.isInteger(minIdle)||minIdle<0||minIdle>Math.min(2,maxConcurrency))return message('Minimum idle must be 0, 1 or 2 and within the concurrency limit.','error');
    const body={
      name:document.getElementById('pname').value,
      scope:{kind:'repository',owner:document.getElementById('owner').value,repository:document.getElementById('repo').value},
      labels:document.getElementById('labels').value.split(',').map(x=>x.trim()).filter(Boolean),
      isolation:document.getElementById('isolation').value,
      resources:{cpuMillis:Math.round(cpu*1000),memoryBytes:Math.round(memory*1073741824),diskBytes:21474836480},
      minIdle,maxConcurrency,runnerGroupId:Number(document.getElementById('group').value),
      image:document.getElementById('image').value,
      ...readEgress(document.getElementById('pool-egress'))
    };
    const saved=await j('/api/v1/pools',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    message('Pool created.'+(saved?.notice?' '+saved.notice+'.':''),'success');refresh();
  }catch(e){message(e.message,'error')}
}

