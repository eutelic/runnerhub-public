/* Read-only view of persisted operation records. No automatic polling. */
(function(scope){
  'use strict';
  const clean=value=>String(value??'').trim();
  function age(value,now=Date.now()){
    const at=Date.parse(clean(value));
    if(!Number.isFinite(at)||at<=0||at>now)return 'unknown';
    const seconds=Math.floor((now-at)/1000);
    if(seconds<60)return seconds+'s';
    if(seconds<3600)return Math.floor(seconds/60)+'m';
    if(seconds<86400)return Math.floor(seconds/3600)+'h';
    return Math.floor(seconds/86400)+'d';
  }
  function humanize(value){
    return value.split('-').filter(Boolean).map(part=>part[0].toUpperCase()+part.slice(1)).join(' ');
  }
  function stepLabel(value){
    const labels={
      'request-accepted':'Request accepted',
      'preparing-enrollment':'Preparing enrollment',
      'verifying-host-key':'Verifying SSH host key',
      'configuring-remote-host':'Configuring Docker and agent',
      'waiting-for-agent':'Waiting for agent heartbeat',
      'cleaning-enrollment-secret':'Removing temporary enrollment secret',
      'agent-ready':'Agent confirmed online',
      'bootstrap-failed':'Remote setup failed',
      'bootstrap-timed-out':'Setup timed out',
      'late-enrollment':'Late enrollment (scheduling disabled)',
      'enrollment-cleanup-failed':'Enrollment needs cleanup',
      'native-kvm-unverified':'Native KVM capability unverified',
      'server-restarted':'Control plane restarted',
      'deployer-install-running':'Installing deployer',
      'deployer-install-complete':'Deployer install completed',
      'deployer-install-failed':'Deployer install failed',
      'deployer-repair-running':'Repairing deployer',
      'deployer-repair-complete':'Deployer repair completed',
      'deployer-repair-failed':'Deployer repair failed',
      'draining-workers':'Draining workers (admission paused)',
      'ready-to-redeploy':'Drained; ready to redeploy',
      'admission-resumed':'Admission resumed',
      'superseded':'Superseded by newer maintenance',
      'outcome-unknown':'Outcome unknown',
      'waiting-for-workers':'Waiting for workers to finish',
      'workers-cancelled':'Active workers cancelled (forced update)',
      'dispatching-helper':'Dispatching update helper',
      'helper-launched':'Update helper replacing agent',
      'helper-launch-failed':'Update helper failed to launch',
      'helper-command-could-not-be-persisted':'Update command could not be saved',
      'drain-timed-out':'Drain timed out',
      'verified-and-resumed':'New agent verified; scheduling resumed',
      'old-agent-restored-awaiting-review':'Previous agent restored; review required',
      'journal-recovery-claimed':'Update recovery in progress',
      'manual-recovery-required':'Manual recovery required',
      'rollback-unverified':'Rollback could not be verified'
    };
    const key=clean(value);
    return labels[key]||humanize(key)||'Unknown stage';
  }
  function summarizeOperation(operation,now=Date.now()){
    const events=Array.isArray(operation?.events)?operation.events:[];
    return {
      id:clean(operation?.id),
      kind:humanize(clean(operation?.kind))||'Unknown operation',
      actor:clean(operation?.actor),
      hostId:clean(operation?.hostId),
      target:clean(operation?.target)||'Unknown target',
      state:clean(operation?.state)||'unknown',
      step:stepLabel(operation?.step),
      detail:clean(operation?.detail)||'No additional detail was recorded.',
      startedAge:age(operation?.startedAt,now),
      lastProgressAge:age(operation?.lastProgressAt,now),
      updatedAge:age(operation?.updatedAt,now),
      endedAge:age(operation?.endedAt,now),
      events:events.map(event=>({
        state:clean(event?.state)||'unknown',
        step:stepLabel(event?.step),
        at:clean(event?.at)
      }))
    };
  }
  function renderOperations(container,operations,now=Date.now()){
    const expanded=new Set();
    for(const row of container.children){
      if(row.open&&row.dataset.operationId)expanded.add(row.dataset.operationId);
    }
    container.replaceChildren();
    if(!Array.isArray(operations)||!operations.length){
      const empty=document.createElement('div');
      empty.className='empty';
      empty.textContent='No tracked operations were found.';
      container.append(empty);
      return;
    }
    for(const operation of operations){
      const summary=summarizeOperation(operation,now);
      const card=document.createElement('details');
      card.className='machine-operation-row';
      card.dataset.operationId=summary.id;
      card.open=expanded.has(summary.id);
      const heading=document.createElement('summary');
      const describeAge=value=>value==='unknown'?'unknown':value+' before snapshot';
      const progress='Last confirmed progress '+describeAge(summary.lastProgressAge);
      const active=['queued','working','waiting'].includes(summary.state);
      const title=[summary.kind,summary.target,summary.state,summary.step];
      if(active)title.push(progress);
      heading.textContent=title.join(' · ');
      const meta=document.createElement('p');
      meta.className='muted small';
      meta.textContent=[
        summary.id&&'Operation '+summary.id,
        summary.hostId&&'Host '+summary.hostId,
        summary.actor&&'Requested by '+summary.actor,
        'Started '+describeAge(summary.startedAge),
        !active&&progress,
        'Updated '+describeAge(summary.updatedAge),
        summary.endedAge!=='unknown'&&'Ended '+describeAge(summary.endedAge)
      ].filter(Boolean).join(' · ');
      const detail=document.createElement('p');
      detail.textContent=summary.detail;
      const timeline=document.createElement('ol');
      for(const event of summary.events){
        const item=document.createElement('li');
        const at=Date.parse(event.at);
        const when=Number.isFinite(at)&&at>0&&at<=now?new Date(at).toLocaleString():'time unknown';
        item.textContent=event.step+' · '+event.state+' · '+when;
        timeline.append(item);
      }
      card.append(heading,meta,detail);
      if(summary.events.length)card.append(timeline);
      container.append(card);
    }
  }
  let latestRefresh=0;
  async function loadOperations(){
    const refresh=++latestRefresh;
    const status=document.getElementById('operations-status');
    const list=document.getElementById('operations-list');
    const button=document.getElementById('operations-refresh');
    button.disabled=true;
    status.textContent='Refreshing persisted operations…';
    try{
      const headers={};
      let token='';
      try{token=scope.sessionStorage?.getItem('runnerhub-token')||''}catch{}
      if(token)headers.authorization='Bearer '+token;
      const controller=typeof scope.AbortController==='function'&&typeof scope.setTimeout==='function'?new scope.AbortController():null;
      const timer=controller?scope.setTimeout(()=>controller.abort(),15000):null;
      let response,body;
      try{
        response=await scope.fetch('/api/v1/operations?limit=100',controller?{headers,signal:controller.signal}:{headers});
        body=await response.text();
      }catch(error){
        if(error&&error.name==='AbortError')throw new Error('Request timed out after 15s');
        throw error;
      }finally{if(timer)scope.clearTimeout(timer)}
      if(refresh!==latestRefresh)return;
      let data;
      try{data=JSON.parse(body)}catch{data={detail:body}}
      if(!response.ok)throw new Error((data&&(data.detail||data.error))||('HTTP '+response.status));
      if(!Array.isArray(data))throw new Error('Invalid operations response');
      const now=Date.now();
      renderOperations(list,data,now);
      const noun=data.length===1?'operation':'operations';
      status.textContent='Showing '+data.length+' persisted '+noun+'. Snapshot loaded '+new Date(now).toLocaleString()+'. Use Refresh operations for a new snapshot.';
    }catch(error){
      if(refresh!==latestRefresh)return;
      list.replaceChildren();
      status.textContent='Operation history unavailable: '+String(error?.message||error)+'. Check admin access and RunnerHub connectivity.';
    }finally{
      if(refresh===latestRefresh)button.disabled=false;
    }
  }
  const api={age,stepLabel,summarizeOperation,renderOperations,loadOperations};
  scope.RunnerHubOperations=api;
  if(typeof module!=='undefined'&&module.exports)module.exports=api;
  if(scope.document){
    scope.document.getElementById('operations-refresh')?.addEventListener('click',loadOperations);
    // Back can show this page again after a sign-out, so it loads itself anew.
    scope.addEventListener?.('pagehide',event=>{if(event.persisted)scope.document.body.classList.add('hidden')});
    scope.addEventListener?.('pageshow',event=>{if(event.persisted)scope.location.reload()});
    loadOperations();
  }
})(typeof window!=='undefined'?window:globalThis);
