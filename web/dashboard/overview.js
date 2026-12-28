// Dashboard overview feature. Bundled into a private scope; see docs/DASHBOARD.md.
let fleetAlertSignature=null;
let fleetAlertStates=null;
// Announce only alert changes through one polite live region; unchanged refreshes stay silent.
// Forget the render signature, announcement baseline and live text (sign-out / snapshot clear).
function resetFleetAlertState(){
  fleetAlertSignature=null;
  fleetAlertStates=null;
  const live=document.getElementById('fleet-live-status');
  if(live)live.textContent='';
}
function fleetAlertMuted(a){return !!(a.mutedUntil&&Date.parse(a.mutedUntil)>Date.now())}
// A severity rise after the acknowledgement needs a new one.
function fleetAlertAcknowledged(a){return !!a.acknowledgedAt&&!(a.acknowledgedSeverity==='warning'&&a.severity==='critical')}
// Meaningful state only: timestamps such as lastSeenAt are deliberately ignored.
function fleetAlertStateKey(a){return [a.state,fleetAlertAcknowledged(a)?'ack':'',fleetAlertMuted(a)?'muted':''].join('|')}
// Announce only alert changes through one polite live region; unchanged refreshes stay silent.
function announceFleetAlertChanges(active){
  const states=new Map(active.map(a=>[a.id||a.title,{title:a.title||'Fleet alert',key:fleetAlertStateKey(a)}]));
  const previous=fleetAlertStates;
  fleetAlertStates=states;
  if(!previous)return;
  const parts=[];
  const added=[...states].filter(([k])=>!previous.has(k)).map(([,v])=>v.title);
  const cleared=[...previous.keys()].filter(k=>!states.has(k)).length;
  const changed=[...states].filter(([k,v])=>previous.has(k)&&previous.get(k).key!==v.key).map(([,v])=>v.title);
  if(added.length)parts.push(added.length+(added.length===1?' new fleet alert: ':' new fleet alerts: ')+added.slice(0,3).join(', '));
  if(changed.length)parts.push(changed.length+(changed.length===1?' fleet alert changed state: ':' fleet alerts changed state: ')+changed.slice(0,3).join(', '));
  if(cleared)parts.push(cleared+(cleared===1?' fleet alert cleared':' fleet alerts cleared'));
  const live=document.getElementById('fleet-live-status');
  if(live&&parts.length)live.textContent=parts.join('. ');
}
function renderPersistentFleetAlerts(alerts){
  const container=document.getElementById('fleet-alerts');
  if(!container)return;
  const items=Array.isArray(alerts)?alerts:[];
  const active=items.filter(x=>x.state==='active'||x.state==='observing'||x.state==='resolving');
  const resolved=items.filter(x=>x.state==='resolved').slice(0,5);
  const row=alert=>{
    const observing=alert.state==='observing';
    const muted=fleetAlertMuted(alert);
    const affected=[alert.repository,alert.affectedType&&alert.affectedId?alert.affectedType+' '+alert.affectedId:''].filter(Boolean).join(' · ');
    const actions=alert.state!=='active'?'':
      '<div class="actions">'+(fleetAlertAcknowledged(alert)?'<span class="badge neutral">Acknowledged</span>':
      '<button type="button" class="secondary compact" data-focus-key="fleet-alert:'+esc(alert.id)+':acknowledge" data-fleet-alert-server-id="'+esc(alert.id)+'" data-fleet-alert-server-action="acknowledge">Acknowledge</button>')+
      (muted?'<span class="muted small">Muted until '+esc(fmtTime(alert.mutedUntil))+'</span><button type="button" class="secondary compact" data-focus-key="fleet-alert:'+esc(alert.id)+':unmute" data-fleet-alert-server-id="'+esc(alert.id)+'" data-fleet-alert-server-action="unmute">Unmute</button>':
      '<button type="button" class="secondary compact" data-focus-key="fleet-alert:'+esc(alert.id)+':mute" data-fleet-alert-server-id="'+esc(alert.id)+'" data-fleet-alert-server-action="mute">Mute 1h</button>')+
      '<a class="button secondary compact" data-focus-key="fleet-alert:'+esc(alert.id)+':investigate" href="'+esc(alert.href||'/diagnostics.html')+'">Investigate</a></div>';
    return '<div class="fleet-alert-item"><div><strong>'+esc(alert.title||'Fleet alert')+'</strong><div class="muted small">'+
      esc(alert.detail||'')+(affected?' · '+esc(affected):'')+' · '+(observing?'Observing for 5 minutes':alert.state==='resolving'?'Condition cleared · confirming recovery':esc(alert.severity||'warning')+' · first seen '+esc(fmtTime(alert.firstSeenAt)))+
      (alert.state==='active'&&alert.lastSeenAt?' · last observed '+esc(fmtTime(alert.lastSeenAt)):'')+
      (alert.state==='resolved'&&alert.resolvedAt?' · resolved '+esc(fmtTime(alert.resolvedAt)):'')+
      (alert.acknowledgedAt?' · acknowledged '+esc(fmtTime(alert.acknowledgedAt)):'')+'</div></div>'+actions+'</div>';
  };
  const signature=JSON.stringify([active.map(a=>[a,fleetAlertMuted(a)]),resolved]);
  if(signature===fleetAlertSignature)return;
  fleetAlertSignature=signature;
  announceFleetAlertChanges(active);
  const body=active.length?'<div class="fleet-alert-list">'+active.slice(0,12).map(row).join('')+'</div>':
    '<div class="muted small">No active sustained fleet alerts.</div>';
  renderPreservingTableScroll(container,'<div class="fleet-alert-heading"><strong>Fleet alerts</strong><span class="muted small">Server monitored · durable across tabs and restarts</span></div>'+body+
    (resolved.length?'<details><summary data-focus-key="fleet-alert-resolved-summary">Recent resolved alerts ('+resolved.length+')</summary><div class="fleet-alert-list">'+resolved.map(row).join('')+'</div></details>':''));
}

let alertTestPending=false;
let alertDeliveryStatus=null;
function alertDeliveryResultText(last){
  if(!last)return 'nothing sent yet';
  const what=last.event==='test'?'test notification':(last.event==='resolve'?'resolved: ':'')+(last.title||'alert');
  const reason=last.error?' ('+last.error+')':'';
  const outcome=last.state==='delivered'?'delivered':last.state==='pending'?
    'attempt '+(last.attempts||1)+' '+(last.error?'failed'+reason+', retrying':'in progress'):
    last.state==='cancelled'?'withdrawn':'failed'+reason;
  return 'last: '+what+' '+outcome+' · '+fmtTime(last.lastAttemptAt);
}
function renderAlertDelivery(status){
  const container=document.getElementById('alert-delivery');
  if(!container)return;
  alertDeliveryStatus=status;
  let html='';
  if(status&&status.configured===true){
    const destinations=Array.isArray(status.destinations)?status.destinations:[];
    const failed=to=>Boolean(to.last&&to.last.error&&to.last.state!=='delivered');
    const line=to=>esc([destinations.length>1||to.name!=='default'?to.name:'',to.endpoint,(to.format||'json')+' format',
      to.minSeverity==='critical'?'critical only':'warning and critical',Array.isArray(to.kinds)&&to.kinds.length?'only '+to.kinds.join(', '):'',
      'after '+Math.round(Number(status.delaySeconds||0)/60)+' min',alertDeliveryResultText(to.last)].filter(Boolean).join(' · '));
    html='<span class="badge '+(destinations.some(failed)?'warn':'neutral')+'">Notifications on</span><span class="muted small">'+
      destinations.map(line).join('<br>')+'</span>'+
      (status.canTest?'<button type="button" class="secondary compact" data-focus-key="alert-delivery:test" data-alert-delivery-test'+
        (alertTestPending?' disabled>Sending…':'>Send test notification')+'</button>':'');
  }else if(status&&status.configured===false){
    html='<span class="muted small">Alert notifications are off. Set RUNNERHUB_ALERT_WEBHOOK_URL on the control plane to send alerts to a webhook, ntfy, Slack or Discord.</span>';
  }
  if(container.innerHTML!==html)renderPreservingTableScroll(container,html);
}
function alertTestResultText(result){
  const results=Array.isArray(result?.results)?result.results:[];
  const outcome=r=>r.state==='delivered'?'delivered'+(r.statusCode?' (HTTP '+r.statusCode+')':''):'failed: '+(r.error||'unknown error');
  if(!results.length)return 'Test notification failed: unknown error';
  if(results.length===1)return 'Test notification '+outcome(results[0]);
  return 'Test notifications: '+results.map(r=>r.destination+' '+outcome(r)).join(' · ');
}
async function sendAlertDeliveryTest(){
  if(alertTestPending)return;
  alertTestPending=true;
  renderAlertDelivery(alertDeliveryStatus);
  try{
    const result=await j('/api/v1/fleet-alert-delivery/test',{method:'POST'});
    message(alertTestResultText(result),result?.state==='delivered'?'success':'error');
  }catch(error){message(error.message,'error')}
  finally{
    alertTestPending=false;
    renderAlertDelivery(alertDeliveryStatus);
  }
  void refresh();
}

function renderFleetOverview(hosts,pools,workers,statuses,runtimeHealth,progress=[],recommendationByPool=new Map()){
  const allHosts=Array.isArray(hosts)?hosts:[];
  // Archived enrollments remain in the API for history, but are not fleet capacity.
  const currentHosts=allHosts.filter(h=>String(h.state||'').toLowerCase()!=='archived');
  const allPools=Array.isArray(pools)?pools:[];
  const allWorkers=Array.isArray(workers)?workers:[];
  const progressByWorker=new Map((Array.isArray(progress)?progress:[]).map(p=>[p.workerId,p]));
  // null means the list never loaded, which says nothing about any pool.
  const listenersKnown=statuses!==null,runtimeKnown=runtimeHealth!==null;
  const listenerByPool=new Map((statuses||[]).map(s=>[s.poolId,s]));
  const runtimeByPool=new Map((runtimeHealth||[]).map(s=>[s.poolId,s]));
  const online=currentHosts.filter(h=>String(h.state||'').toLowerCase()==='online').length;
  const active=allWorkers.filter(w=>!['deleted','completed','failed'].includes(String(w.state||'').toLowerCase()));
  const busy=active.filter(w=>String(w.state||'').toLowerCase()==='busy').length;
  const connected=allPools.filter(p=>p.scaleSetDisabled!==true&&(Number(p.githubInstallationId)>0||listenerByPool.get(p.id)?.state==='error'));
  const ready=connected.filter(p=>listenerByPool.get(p.id)?.state==='ready').length;
  const cards=[
    ['Hosts online',online+' / '+currentHosts.length,'Online compute machines','#compute-section'],
    ['Active runners',String(active.length),busy+' running jobs (GitHub queue separate)','#active-runners-section'],
    ['Listeners ready',(listenersKnown?ready:'—')+' / '+connected.length,
      listenersKnown?'Connected scale-set listeners':'Listener status could not be loaded','#compute-section'],
    ['Runner capacity',String(connected.reduce((n,p)=>n+Math.max(0,Number(p.maxConcurrency)||0),0)),
      'Combined configured concurrency limit','#compute-section']
  ];
  let html='<div class="fleet-stats">'+cards.map(([name,value,detail,href])=>
    '<a class="fleet-stat" data-focus-key="fleet-stat:'+esc(name)+'" href="'+href+'"><span class="stat-label">'+esc(name)+'</span>'+
    '<strong>'+esc(value)+'</strong><span class="stat-detail">'+esc(detail)+'</span></a>'
  ).join('')+'</div>';
  const notices=[];
  for(const worker of allWorkers){
    const conflict=staleGitHubWorkerDetail(worker,progressByWorker.get(worker.id));
    if(conflict)notices.push('<strong>GitHub/RunnerHub state mismatch:</strong> '+esc(conflict)+
      ' <a href="#active-runners-section">Review runner</a>.');
  }
  if(!currentHosts.length)notices.push(allHosts.length?
    'No active machines registered. Archived enrollments are retained for history; add a machine under <a href="#compute-section">Compute</a>.':
    'No machines registered. Add a machine under <a href="#compute-section">Compute</a>.');
  else if(!online)notices.push('No machines online. Check agent connectivity and <a href="/diagnostics.html">diagnostics</a>.');
  else if(online<currentHosts.length){
    const down=currentHosts.length-online;
    notices.push(esc(down)+(down===1?' machine is':' machines are')+' not online; check <a href="#compute-section">Compute</a>.');
  }
  if(!connected.length)notices.push('No connected runner pools. Connect a private repository under <a href="#repositories-section">Repositories</a>.');
  if(!listenersKnown)notices.push('Listener status could not be loaded.');
  if(!runtimeKnown)notices.push('Runtime health could not be loaded.');
  for(const pool of connected){
    const name=repoName(pool)+' / '+(pool.scaleSetName||'runnerhub');
    const listener=listenerByPool.get(pool.id);
    const runtime=runtimeByPool.get(pool.id);
    const publisherBlocker=poolHostBlocker(recommendationByPool.get(pool.id)?.capacity);
    const concurrencyBlocker=poolConcurrencyBlocker(pool,allWorkers,runtime);
    if(concurrencyBlocker)notices.push('<strong>'+esc(name)+'</strong>: '+esc(concurrencyBlocker)+' <a href="#active-runners-section">Review runners</a>.');
    if(publisherBlocker)notices.push('<strong>'+esc(name)+'</strong>: '+esc(publisherBlocker)+' <a href="#compute-section">Review hosts</a>.');
    if(listenersKnown&&listener?.state!=='ready')notices.push('<strong>'+esc(name)+'</strong>: listener '+esc(listener?.state||'unknown')+(listener?.detail?' — '+esc(String(listener.detail).replace(/\.+$/,'')):'')+'. <a href="/diagnostics.html">Inspect readiness</a>.');
    else if(!runtimeKnown)continue;
    else if(runtime?.state==='degraded'||runtime?.healthy===false)
      notices.push('<strong>'+esc(name)+'</strong>: runtime degraded. <a href="/diagnostics.html">Inspect failure</a>.');
    else if(!runtime||!['healthy','active'].includes(runtime.state))
      notices.push('<strong>'+esc(name)+'</strong>: runtime '+esc(runtime?.state||'unknown')+'. <a href="/diagnostics.html">Check health</a>.');
  }
  if(notices.length)html+='<div class="fleet-health-alert"><div class="fleet-health-header"><h3>Needs attention ('+notices.length+')</h3></div>'+
    '<ul class="fleet-health-list">'+notices.slice(0,6).map(n=>'<li>'+n+'</li>').join('')+'</ul>'+
    (notices.length>6?'<div class="resource-note muted">And '+(notices.length-6)+' more. Open Diagnostics for the full readiness report.</div>':'')+'</div>';
  else html+='<div class="fleet-health-ok">No known fleet or listener blockers reported. This does not guarantee that a specific queued GitHub job can be scheduled.</div>';
  renderPreservingTableScroll(els.fleetOverview,html);
}

