// Dashboard hosts feature. Bundled into a private scope; see docs/DASHBOARD.md.
function hostTagText(host){return Object.keys(host?.userTags||{}).sort().join(', ')}
function hostDinDBudgetText(host){
  const tags=host?.tags||{};
  if(tags['feature.aggregateResourceGroups']==='true')return tags['docker.aggregate-mode']==='budget-container'?'aggregate (budget container)':'aggregate';
  if(tags['isolation.container-dind']==='true'){
    const reason=String(tags['docker.aggregate-fallback-reason']||'').replace(/_/g,' ');
    return reason?'legacy x2 ('+reason+')':'legacy x2';
  }
  return '—';
}
// Describe the domain's overcommit in words; the scheduler decides the numbers.
function hostCPUOvercommitText(host){
  const accounting=host?.accounting;
  const percent=Number(accounting?.cpuOvercommitPercent||100);
  const own=Number(host?.cpuOvercommitPercent||100);
  const busy=Number.isFinite(host?.cpuBusyPercent)?' · Machine CPU use: '+host.cpuBusyPercent+'%':'';
  if(percent<=100)return (own>100?' · CPU overcommit '+own/100+'× has no effect: another agent in this placement domain is set to 1×':'')+busy;
  const state={
    active:'active',
    saturated:'paused: the machine is busy, so new jobs are limited to physical CPU',
    no_telemetry:'paused: an online agent here is not reporting CPU use, so new jobs are limited to physical CPU'
  }[accounting.cpuOvercommitState]||'unknown';
  return ' · Effective CPU: '+cpuCores(accounting.effectiveCpuMillis)+' cores ('+percent/100+'× overcommit, '+state+')'+busy;
}
function hostStateRank(host){
  return ({online:0,draining:1,offline:2,archived:3})[String(host?.state||'').toLowerCase()]??3;
}
function hostAgentUpdateBlockerLabel(code){
  const labels={
    'non-docker-agent':'This is not a Docker agent.',
    'host-not-online':'The host is not online.',
    'active-workers-or-cleanup':'Workers or cleanup reservations are still active.',
    'immutable-verified-target-required':'The control plane must select a verified immutable agent image (not :latest).',
    'verified-release-metadata-required':'Configure the verified image digest and exact release revision in RunnerHub before attempting an update.',
    'agent-updater-not-advertised':'This agent does not advertise the in-place updater. An older build may need a one-time upgrade.',
    'update-executor-not-implemented':'The detached updater, rollback and same-ID verification are not implemented yet.',
    'agent-update-feature-disabled':'One-click updates are disabled in the control-plane configuration.',
    'pinned-helper-image-unavailable':'The official detached updater helper image must be pinned to a published digest.',
    'agent-already-current':'This host already reports the configured target release.',
    'compose-managed-agent':'This agent runs in a Docker Compose project; update it with Compose, not in place.',
    'truenas-app-managed-agent':'This agent is part of the runnerhub TrueNAS app; update it by redeploying that app.',
    'deployment-topology-unverified':'This agent did not report how its container is managed, so an in-place update is not safe.'
  };
  return labels[code]||'Update blocked: '+code;
}
function hostAgentDeployment(host){
  return String(host?.systemTags?.['agent.deployment']||host?.tags?.['agent.deployment']||'');
}
// Compose projects (and TrueNAS apps, which are Compose projects) own the
// agent container, so RunnerHub must not swap it in place.
function hostManagedUpdateNote(host){
  const kind=hostAgentDeployment(host);
  if(kind==='truenas-app')return 'Managed by the runnerhub TrueNAS app. Update this agent by redeploying that app (Apps → runnerhub → Update or Redeploy).';
  if(kind==='compose')return 'Managed by Docker Compose. Update this agent with docker compose pull agent && docker compose up -d agent.';
  return '';
}
function hostAgentVersionReport(){
  const report=snapshot.versions?.agents;
  return report&&Array.isArray(report.hosts)?report:null;
}
async function forceHostAgentUpdate(button){
  const id=button.dataset.hostUpdateForce;
  const host=(snapshot.hosts||[]).find(h=>h.id===id);
  if(!host)return;
  button.disabled=true;
  try{
    const report=await j('/api/v1/hosts/'+encodeURIComponent(id)+'/agent-update-preflight');
    if(report?.hostId!==id)throw new Error('The server returned a different host identity.');
    const count=Number(report.activeWorkers||0);
    if(!window.confirm('Force the agent update on '+host.name+' ('+id+')? RunnerHub will CANCEL '+count+
      ' running or reserved job(s) on this host and clean up their containers, then replace the agent. Cancelled GitHub jobs fail and must be re-run.'))return;
    const result=await j('/api/v1/hosts/'+encodeURIComponent(id)+'/update-agent',{method:'POST',
      headers:{'content-type':'application/json'},body:JSON.stringify({force:true,confirmActiveWorkers:count})});
    if(result?.operation?.hostId!==id)throw new Error('The server did not confirm the update operation.');
    hostUpdateOperations.set(id,result.operation);
    message('Forced agent update for '+host.name+': cancelled '+Number(result.cancelledWorkers||0)+' worker(s). Replacement waits for their cleanup.','success');
    await refresh(true);
  }catch(e){message('Could not force agent update: '+e.message,'error')}
  finally{button.disabled=false}
}
async function checkHostAgentUpdate(button){
  const id=button.dataset.hostUpdateCheck;
  const host=(snapshot.hosts||[]).find(h=>h.id===id);
  if(!host||host.provider!=='docker')return message('Only Docker host agents can be inspected for image updates.','error');
  button.disabled=true;
  try{
    const report=await j('/api/v1/hosts/'+encodeURIComponent(id)+'/agent-update-preflight');
    if(report?.hostId!==id)throw new Error('The server returned a different host identity.');
    hostUpdateChecks.set(id,{report,at:new Date().toLocaleString()});
    renderHosts(snapshot.hosts||[],snapshot.workers||[],
      new Map((snapshot.pools||[]).map(p=>[p.id,p])));
    // One user action: run the server-side preflight and, only when
    // eligible, request confirmation for the durable update. A blocked
    // preflight is strictly read-only and shows the reason on the card.
    if(report.canUpdate){
      await startHostAgentUpdate({dataset:{hostUpdateStart:id},disabled:false});
    }
  }catch(e){message('Could not inspect '+host.name+' agent update: '+e.message,'error')}
  finally{button.disabled=false}
}

async function startHostAgentUpdate(button){
  const id=button.dataset.hostUpdateStart;
  const host=(snapshot.hosts||[]).find(h=>h.id===id);
  const report=hostUpdateChecks.get(id)?.report;
  if(!host||!report||!report.canUpdate)return message('Server preflight did not authorize this update.','error');
  const busy=Number(report.activeWorkers||0);
  if(!window.confirm('Update '+host.name+' ('+id+') from revision '+(report.installedRevision||'unknown')+' to '+report.configuredTargetRevision+
    ' (image '+report.configuredTargetImage+')? RunnerHub will drain this host'+(busy?', wait for '+busy+' running job(s)':'')+
    ' and Docker cleanup, then replace the agent and roll back automatically if it does not re-register. Other hosts remain available.'))return;
  button.disabled=true;
  try{
    const result=await j('/api/v1/hosts/'+encodeURIComponent(id)+'/update-agent',{method:'POST'});
    if(result?.operation?.hostId!==id||!result?.operation?.operationId)throw new Error('The server did not confirm a durable update operation.');
    hostUpdateChecks.delete(id);
    hostUpdateOperations.set(id,result.operation);
    message('Agent update started for '+host.name+'. Operation '+result.operation.operationId+' · '+result.operation.state+'.','success');
    await refresh(true);
  }catch(e){message('Agent update could not start: '+e.message,'error')}
  finally{button.disabled=false}
}
async function inspectHostAgentUpdateOperation(button){
  const id=button.dataset.hostUpdateStatus;
  button.disabled=true;
  try{
    const op=await j('/api/v1/hosts/'+encodeURIComponent(id)+'/update-agent');
    if(op?.hostId!==id||!op?.operationId)throw new Error('Unexpected host update operation.');
    hostUpdateOperations.set(id,op);
    renderHosts(snapshot.hosts||[],snapshot.workers||[],
      new Map((snapshot.pools||[]).map(p=>[p.id,p])));
  }catch(e){message('Could not inspect host agent update: '+e.message,'error')}
  finally{button.disabled=false}
}
function renderHosts(hosts,workers=[],poolByID=new Map()){
  renderMachineDuplicateWarning(hosts);
  // Leave edits and the caret alone during background refresh.
  if(isEditableFocus(els.hosts))return;
  if(!Array.isArray(hosts)||!hosts.length){els.hosts.innerHTML='<span class="muted">No hosts enrolled.</span>';return}
  const previousOpen=new Set([...els.hosts.querySelectorAll('details[data-host-settings]')]
    .filter(el=>el.open).map(el=>el.dataset.hostSettings));
  const previousHistoryOpen=new Set([...els.hosts.querySelectorAll('details[data-host-previous]')]
    .filter(el=>el.open).map(el=>el.dataset.hostPrevious));
  const online=hosts.filter(h=>String(h.state||'').toLowerCase()==='online');
  const offline=hosts.filter(h=>String(h.state||'').toLowerCase()==='offline');
  const archived=hosts.filter(h=>String(h.state||'').toLowerCase()==='archived');
  const filter=document.getElementById('host-filter')?.value||'all';
  const visible=hosts.filter(h=>filter==='all'?String(h.state||'').toLowerCase()!=='archived':String(h.state||'').toLowerCase()===filter)
    .slice().sort((a,b)=>hostStateRank(a)-hostStateRank(b)||
      new Date(b.lastSeenAt||0)-new Date(a.lastSeenAt||0)||
      String(a.name||'').localeCompare(String(b.name||'')));
  const nameCounts=new Map();
  const sharedCapacityCandidates=new Set();
  for(const h of hosts){
    if(String(h.state||'').toLowerCase()==='archived')continue;
    const name=String(h.name||'').trim().toLowerCase();
    if(name)nameCounts.set(name,(nameCounts.get(name)||0)+1);
  }
  for(let i=0;i<hosts.length;i++)for(let j=i+1;j<hosts.length;j++){
    const a=hosts[i],b=hosts[j];
    if(String(a.state||'').toLowerCase()==='archived'||String(b.state||'').toLowerCase()==='archived'||String(a.provider||'').toLowerCase()===String(b.provider||'').toLowerCase())continue;
    const dimensions=['cpuMillis','memoryBytes','diskBytes','gpus'];
    if(dimensions.every(k=>Number(a.capacity?.[k]||0)===Number(b.capacity?.[k]||0))&&Number(a.capacity?.cpuMillis||0)>0&&Number(a.capacity?.memoryBytes||0)>0){sharedCapacityCandidates.add(a.id);sharedCapacityCandidates.add(b.id)}
  }
  const versions=[...new Set(online.map(h=>String(h.agentVersion||'').trim()).filter(Boolean))];
  const warnings=[];
  const agentVersions=hostAgentVersionReport();
  const versionByHost=new Map((agentVersions?.hosts||[]).map(v=>[v.hostId,v]));
  const outdated=(agentVersions?.hosts||[]).filter(v=>v.status==='outdated');
  if(agentVersions?.comparable){
    if(outdated.length)warnings.push('<div class="resource-note warn"><strong>Agents behind the control plane</strong> (revision <code>'+
      esc(String(agentVersions.controlPlaneRevision).slice(0,8))+'</code>): '+
      outdated.map(v=>esc(v.name||v.hostId)+' (<code>'+esc(String(v.agentVersion||'unknown').slice(0,8))+'</code>, '+
        esc(({'one-click':'Update agent','compose-redeploy':'Compose redeploy','truenas-app-redeploy':'TrueNAS app redeploy'})[v.updatePath]||'manual update')+')').join(', ')+'.</div>');
  }else if(versions.length>1)warnings.push('<div class="resource-note warn"><strong>Different agent revisions on online hosts:</strong> '+
    online.map(h=>esc(h.name)+' ('+esc(String(h.agentVersion||'unknown').slice(0,8))+')').join(', ')+
    '. Revision hashes alone cannot establish which agent is newer; verify the intended deployment version before updating.</div>');
  const fallbackDinD=online.filter(h=>h.tags?.['isolation.container-dind']==='true'&&h.tags?.['feature.aggregateResourceGroups']!=='true');
  if(fallbackDinD.length)warnings.push('<div class="resource-note warn"><strong>DinD aggregate budget unavailable:</strong> '+
    fallbackDinD.map(h=>esc(h.name||h.id)).join(', ')+
    ' will keep conservative x2 CPU/RAM reservation until the aggregate cgroup probe passes.</div>');
  const disabledCount=hosts.filter(h=>String(h.state||'').toLowerCase()!=='archived'&&h.schedulingDisabled===true).length;
  const summary='<div class="host-counts">'+online.length+' online · '+offline.length+
    ' offline · '+archived.length+' archived · '+(hosts.length-archived.length)+' active records · '+disabledCount+' disabled for scheduling</div>';
  const previousByHost=new Map();
  const hostByID=new Map(hosts.map(h=>[h.id,h]));
  const currentHostID=id=>{
    const visited=new Set();
    while(id&&!visited.has(id)){
      visited.add(id);
      const h=hostByID.get(id);
      if(!h)return '';
      if(String(h.state).toLowerCase()!=='archived')return id;
      id=h.mergedIntoHostId;
    }
    return '';
  };
  for(const retired of archived){
    const id=currentHostID(retired.mergedIntoHostId);
    if(!id)continue;
    const group=previousByHost.get(id)||[];
    group.push(retired);
    previousByHost.set(id,group);
  }
  const cards=visible.map(h=>{
    const state=String(h.state||'unknown').toLowerCase();
    const mergeTargets=hosts.filter(t=>String(t.state).toLowerCase()==='online'&&t.id!==h.id&&
      String(t.name||'').trim().toLowerCase()===String(h.name||'').trim().toLowerCase()&&t.provider===h.provider);
    const previous=previousByHost.get(h.id)||[];
    const previousNote=previous.length?'<details class="host-settings" data-host-previous="'+esc(h.id)+'"><summary data-focus-key="host:'+esc(h.id)+':previous-summary">Previous enrollments ('+previous.length+')</summary>'+
      previous.map(old=>'<div class="host-meta">Archived '+esc(fmtTime(old.archivedAt))+
        ' · '+esc(old.name)+' · <code>'+esc(old.id)+'</code></div>').join('')+'</details>':'';
    const mergedNote=h.mergedIntoHostId?'<div class="host-identity-note">Merged history into host ID <code>'+
      esc(h.mergedIntoHostId)+'</code>. Historical workers retain this enrollment ID.</div>':'';
    const version=String(h.agentVersion||'').trim();
    const draft=hostDrafts.get(String(h.id));
    const capacity=h.accounting?.capacity||h.capacity||{};
    const accounting=h.accounting;
    const used=accounting?{cpu:accounting.reserved?.cpuMillis,ram:accounting.reserved?.memoryBytes,
      active:accounting.activeWorkers,busy:accounting.busyWorkers}:null;
    const sameName=nameCounts.get(String(h.name||'').trim().toLowerCase())>1;
    const sameNameNote=sameName
      ? '<div class="host-identity-note">Other host IDs share this name. They may be previous enrollments or separate machines; verify identity before cleanup.</div>'
      : '';
    const sharedMachine=h.sharedMachine;
    const sharedMachineNote=sharedMachine?.mismatched&&state!=='archived'
      ? '<div class="resource-note warn" role="status"><strong>Likely same physical machine, separate placement domains</strong>: '+
        esc((sharedMachine.hostNames||[]).join(', '))+' have matching agent-reported machine fingerprints ('+esc((sharedMachine.sources||[]).join(', '))+
        ') but use '+esc((sharedMachine.placementDomainKeys||[]).join(', '))+'. If they share hardware, its capacity is counted more than once. '+
        'Agents report this evidence; verify before grouping. Nothing changes until an admin applies a shared domain. '+
        '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':shared-machine" data-host-shared-machine="'+esc(sharedMachine.id)+'" data-host-shared-machine-domain="'+
        esc(sharedMachine.suggestedPlacementDomainId||'')+'">Use one placement domain</button></div>'
      : '';
    const sharedCapacityNote=!sharedMachine&&sharedCapacityCandidates.has(h.id)
      ? '<div class="host-identity-note">A different provider agent advertises the same CPU, RAM, disk, and GPU capacity. Verify whether it shares this physical machine, then set the same placement domain on both identities. Matching capacity alone does not merge or link hosts.</div>'
      : '';
    const offlineNote=state==='offline'
      ? '<div class="host-identity-note">Offline cause is not confirmed by heartbeat data. Check agent logs or use Repair / re-enroll.</div>'
      : '';
    const activeUpdate=hostUpdateOperations.get(h.id);
    const forceButton=activeUpdate?.state==='draining'
      ? '<div><button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':update-force" data-host-update-force="'+esc(h.id)+'">Force update now (cancel running jobs)</button></div>' : '';
    const updateOperationNote=activeUpdate?'<div class="host-identity-note" role="status">'+
      '<strong>Agent update operation</strong> · '+esc(activeUpdate.state||'unknown')+
      ' · '+esc(activeUpdate.step||'')+
      '<div>Operation: <code>'+esc(activeUpdate.operationId||'')+'</code> · Target: <code>'+
      esc(String(activeUpdate.targetRevision||'').slice(0,8))+'</code></div>'+
      (['review','rolled-back'].includes(activeUpdate.state)?
       '<div>Host remains drained until the update outcome is reviewed.</div>':'')+
      forceButton+'</div>':'';
    const managedNote=hostManagedUpdateNote(h);
    const agentStatus=versionByHost.get(h.id)?.status;
    const outdatedBadge=agentStatus==='outdated'
      ? ' <span class="badge warn" title="Agent revision differs from the control plane revision">Agent outdated</span>' : '';
    const updateCheck=hostUpdateChecks.get(h.id);
    const updateNote=updateCheck?'<div class="host-identity-note" role="status">'+
      '<strong>Agent update preflight</strong> · checked '+esc(updateCheck.at)+
      '<div>Installed revision: <code>'+esc(updateCheck.report.installedRevision||'unknown')+
      '</code> · Target revision: <code>'+esc(updateCheck.report.configuredTargetRevision||'not configured')+'</code> · Configured image: <code>'+esc(updateCheck.report.configuredTargetImage||'not configured')+'</code></div>'+
      '<div>Active worker reservations: '+esc(String(updateCheck.report.activeWorkers||0))+
      ' (cleanup: '+esc(String(updateCheck.report.cleanupReservations||0))+')</div>'+
      (updateCheck.report.canUpdate?'<div>Ready to start a graceful update. Existing jobs will finish before replacement.</div>':'<div>Update unavailable until:</div>')+'<ul>'+
      (updateCheck.report.blockers||[]).map(code=>'<li>'+esc(hostAgentUpdateBlockerLabel(code))+'</li>').join('')+
      '</ul>'+(updateCheck.report.updatePath?'<div>How to update: '+esc(updateCheck.report.updatePath)+'</div>':'')+
      '</div>':'';
    const auditBadge=h.resourceAuditVerdict==='leaks suspected'
      ? ' <span class="badge warn" title="'+esc(h.resourceAuditReason||'')+'">Docker leaks suspected</span>' : '';
    const badgeClass=state==='online'?'badge':state==='offline'?'badge warn':'badge neutral';
    return '<article class="host-card" data-host-id="'+esc(h.id)+'">'+
      '<div class="host-card-top"><div class="host-heading"><strong>'+esc(h.name)+'</strong> '+
      '<span class="'+badgeClass+'">'+esc(h.state||'unknown')+'</span>'+ 
      (state==='archived'?'':' <span class="badge neutral">'+(h.schedulingDisabled?'Scheduling disabled':'Scheduling enabled')+'</span>')+auditBadge+outdatedBadge+'</div>'+
      (state==='online'&&String(h.provider||'').toLowerCase()==='docker'&&!managedNote
       ? '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':update-check" data-host-update-check="'+esc(h.id)+'">Update agent</button>' : '')+
      (state!=='archived'&&String(h.provider||'').toLowerCase()==='docker'
       ? '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':update-status" data-host-update-status="'+esc(h.id)+'">Update status</button>' : '')+
      (state==='archived'?'':'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':scheduling-toggle" data-host-scheduling-toggle="'+esc(h.id)+'" data-host-scheduling-disabled="'+(h.schedulingDisabled?'false':'true')+'">'+(h.schedulingDisabled?'Enable host':'Disable host')+'</button>')+
      (state==='archived'?'':'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':recover" data-host-recover="'+esc(h.id)+'">Repair / re-enroll</button>')+
      (state==='offline'?'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':archive" data-host-archive="'+esc(h.id)+'">Archive old host</button>':'')+
      (state==='offline'&&mergeTargets.length?'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':merge" data-host-archive="'+esc(h.id)+'" data-host-merge="true">Merge into active host</button>':'')+
      (state==='online'&&String(h.provider||'').toLowerCase()==='docker'
       ? '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':android" data-host-android="'+esc(h.id)+'">Set up KVM</button>' : '')+'</div>'+
      '<div class="host-meta">Provider: '+esc(h.provider||'unknown')+' · Last seen: '+esc(!isZeroTime(h.lastSeenAt)?fmtAge(h.lastSeenAt)+' ago':'unknown')+
      ' · ID <code title="'+esc(h.id)+'">'+esc(h.id)+'</code></div>'+
      (h.placementDomainId?'<div class="host-identity-note">Shared physical placement domain <code>'+esc(h.placementDomainId)+'</code>; reservations shown here include every agent in that domain.</div>':'')+
      '<div class="host-meta">Workers: '+(used?.busy??'unknown')+' busy / '+(used?.active??'unknown')+' active · Agent revision: '+
      '<code title="'+esc(version)+'">'+esc(version?version.slice(0,8):'unknown')+'</code></div>'+
      (h.schedulingDisabled&&state!=='archived'?'<div class="host-identity-note">New runners will not be assigned here. Existing running workers are not stopped.</div>':'')+
      (managedNote&&state!=='archived'?'<div class="host-identity-note">'+esc(managedNote)+'</div>':'')+
      sameNameNote+sharedMachineNote+sharedCapacityNote+offlineNote+mergedNote+previousNote+updateNote+updateOperationNote+
      (state==='archived'?'':'<details class="host-settings" data-host-settings="'+esc(h.id)+'"><summary data-focus-key="host:'+esc(h.id)+':settings-summary">Capacity and scheduling settings</summary>'+
      '<div class="host-resources">'+(h.placementDomainId?'Shared placement-domain resources':'Agent capacity')+' · CPU: '+esc(capacity?.cpuMillis?(used?cpuCores(used.cpu):'unknown')+' / '+cpuCores(capacity.cpuMillis)+' cores':'unknown')+
      esc(hostCPUOvercommitText(h))+' · RAM: '+esc(capacity?.memoryBytes?(used?gib(used.ram):'unknown')+' / '+gib(capacity.memoryBytes)+' GiB':'unknown')+
      ' · Disk available: '+esc(capacity?.diskBytes?gib(capacity.diskBytes)+' GiB':'unknown')+
      ' · DinD budget: '+esc(hostDinDBudgetText(h))+'</div>'+
      (String(h.provider||'').toLowerCase()==='docker'
        ? '<div class="resource-note muted">Disk available is filesystem free space at the agent state directory, not total disk capacity. Publisher/DinD runners also reserve their configured disk budget when scheduling.</div>'
        : '')+
      '<div class="resource-grid"><label>Priority<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':priority-input" data-host-priority-input="'+esc(h.id)+
      '" type="number" min="-1000" max="1000" step="1" value="'+esc(draft?.priority??Number(h.priority||0))+'"></label>'+
      '<label>Placement domain<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':placement-domain-input" data-host-placement-domain-input="'+esc(h.id)+'" value="'+esc(draft?.placementDomain??h.placementDomainId??'')+'" placeholder="shared-machine-01"></label>'+
      '<div class="resource-note muted">Use the same operator-chosen ID only for agent identities on the same verified physical machine. Set RUNNERHUB_PLACEMENT_DOMAIN_ID on each agent to keep the domain through re-enrollment; domain IDs never match by hostname automatically.</div>'+
      '<label>Tags<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':tag-input" data-host-tag-input="'+esc(h.id)+'" value="'+
      esc(draft?.tags??hostTagText(h))+'" placeholder="gpu, high-memory"></label></div>'+
      '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':save-tags" data-host-tags="'+esc(h.id)+'">'+
      (draft?'Save changes':'Save')+'</button>'+
      '<div class="resource-grid"><label>CPU overcommit factor (admin)<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':cpu-overcommit-input" data-host-cpu-overcommit-input="'+esc(h.id)+
      '" type="number" min="1" max="2" step="0.05" value="'+esc(hostCPUOvercommitDrafts.get(h.id)??Number(h.cpuOvercommitPercent||100)/100)+'"></label>'+
      '<div class="resource-note muted">1 reserves physical CPU only. Above 1, more jobs share the CPU and may run slower when they peak together. RAM, disk and GPUs are never overcommitted. Keep 1 on a NAS or for latency-sensitive jobs.</div></div>'+
      '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':save-cpu-overcommit" data-host-cpu-overcommit="'+esc(h.id)+'">Save CPU overcommit</button></details>')+'</article>';
  }).join('');
  const html=summary+warnings.join('')+'<div class="host-list">'+(cards||'<div class="empty">No hosts match this filter.</div>')+'</div>';
  renderPreservingTableScroll(els.hosts,html);
  els.hosts.querySelectorAll('details[data-host-settings]').forEach(el=>{
    el.open=previousOpen.has(el.dataset.hostSettings);
  });
  els.hosts.querySelectorAll('details[data-host-previous]').forEach(el=>{
    el.open=previousHistoryOpen.has(el.dataset.hostPrevious);
  });
}
async function archiveOldHost(button){
  const id=button.dataset.hostArchive;
  const host=(snapshot.hosts||[]).find(h=>String(h.id)===id);
  if(!host||String(host.state).toLowerCase()!=='offline'){
    return message('Only offline hosts can be archived. Refresh and retry.','error');
  }
  const merging=button.dataset.hostMerge==='true';
  const candidates=(snapshot.hosts||[]).filter(t=>t.id!==id&&String(t.state).toLowerCase()==='online'&&
    String(t.name||'').trim().toLowerCase()===String(host.name||'').trim().toLowerCase()&&t.provider===host.provider);
  let targetHostId='';
  if(merging){
    if(!candidates.length)return message('No matching online host. Refresh the list or archive without merging.','error');
    if(candidates.length===1)targetHostId=candidates[0].id;
    else{
      const choice=window.prompt('Enter the full ID of the destination machine ('+
        candidates.map(h=>h.name+': '+h.id).join(', ')+'). Only matching online hosts are allowed:','');
      if(!choice)return;
      targetHostId=choice.trim();
      if(!candidates.some(c=>c.id===targetHostId))return message('Destination host ID did not match an online candidate.','error');
    }
  }
  const explanation=merging?'Link its previous enrollment history to '+targetHostId+'. ':
    'Archive this old host identity. ';
  const answer=window.prompt(explanation+'The original agent identity will be retired and its historical job records preserved. Confirm you have verified the machines are the same (when merging). Type OLD host ID '+id+' to proceed:','');
  if(answer!==id)return;
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id)+'/archive',{
      method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({targetHostId})
    });
    message(merging?'Merged previous enrollment into '+targetHostId+'.':'Archived old host '+id+'.','success');
    await refresh(true);
  }catch(e){message('Host archival refused: '+e.message,'error')}
  finally{button.disabled=false}
}

async function assignSharedMachineDomain(button){
  const group=button.dataset.hostSharedMachine;
  const names=(snapshot.hosts||[]).filter(h=>h.sharedMachine?.id===group).map(h=>h.name||h.id);
  const domain=window.prompt('Assign one placement domain to '+names.join(', ')+
    '. Continue only if these agents run on the same physical machine; the scheduler will then share its CPU and memory between them. Placement domain ID:',
    button.dataset.hostSharedMachineDomain||'');
  if(domain===null)return;
  if(!domain.trim())return message('A placement domain ID is required.','error');
  // Accepting the displayed suggestion sends no ID so the server chooses a
  // non-colliding one inside its transaction; a typed ID is sent explicitly.
  const typed=domain.trim();
  const body=typed===(button.dataset.hostSharedMachineDomain||'')?{}:{placementDomainId:typed};
  button.disabled=true;
  try{
    const result=await j('/api/v1/hosts/shared-machines/'+encodeURIComponent(group)+'/placement-domain',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    message('Placement domain '+(result?.placementDomainId||typed)+' assigned to '+names.join(', ')+'. Set RUNNERHUB_PLACEMENT_DOMAIN_ID on each agent to keep it across re-enrollment.','success');
    await refresh(true);
  }catch(e){
    // All-or-nothing: on refusal no host changed.
    message('Placement domain not assigned: '+e.message,'error');
    if(e.status===409||e.status===404)await refresh(true);
  }finally{button.disabled=false}
}

async function toggleHostScheduling(button){
  const id=button.dataset.hostSchedulingToggle;
  const disabled=button.dataset.hostSchedulingDisabled==='true';
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id)+'/scheduling',{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify({schedulingDisabled:disabled})});
    message(disabled?'Host disabled for new runner placement. Existing workers remain running.':'Host enabled for runner placement.','success');
    await refresh(true);
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}

async function saveHostCPUOvercommit(button){
  const id=button.dataset.hostCpuOvercommit;
  const input=els.hosts.querySelector('[data-host-cpu-overcommit-input="'+CSS.escape(id)+'"]');
  const factor=Number(input?.value);
  const percent=Math.round(factor*100);
  if(!Number.isFinite(factor)||percent<100||percent>200)return message('CPU overcommit must be between 1 and 2.','error');
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id)+'/cpu-overcommit',{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify({cpuOvercommitPercent:percent})});
    hostCPUOvercommitDrafts.delete(id);
    message('CPU overcommit set to '+percent/100+'×. Running jobs are not affected.','success');
    await refresh(true);
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}

async function saveHostTags(button){
  const id=button.dataset.hostTags;
  const input=els.hosts.querySelector('[data-host-tag-input="'+CSS.escape(id)+'"]');
  const priorityInput=els.hosts.querySelector('[data-host-priority-input="'+CSS.escape(id)+'"]');
  const placementDomainInput=els.hosts.querySelector('[data-host-placement-domain-input="'+CSS.escape(id)+'"]');
  const priority=Number(priorityInput?.value||0);
  if(!Number.isInteger(priority)||priority < -1000||priority > 1000)return message('Host priority must be an integer between -1000 and 1000.','error');
  const tags={};
  (input?.value||'').split(',').map(x=>x.trim()).filter(Boolean).forEach(tag=>{tags[tag]='true'});
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id),{method:'PATCH',headers:{'content-type':'application/json'},body:JSON.stringify({tags,priority,placementDomainId:placementDomainInput?.value||''})});
    hostDrafts.delete(id);
    message('Machine scheduling settings updated.','success');
    await refresh(true);
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}

