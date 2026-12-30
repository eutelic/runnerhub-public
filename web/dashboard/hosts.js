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
function hostEgressText(host){
  const tags=host?.systemTags||{};
  if(tags['feature.egressInternetOnly']==='true')return 'verified';
  const reason=String(tags['docker.egress-unavailable-reason']||'').replace(/_/g,' ');
  const isolation=tags['docker.egress-isolation'];
  if(isolation)return (isolation==='workers_stopped'?'isolation lost, workers stopped':'isolation lost, workers may be unrestricted')+(reason?' ('+reason+')':'');
  if(reason==='not checked')return 'not checked (runs when a pool needs it)';
  return 'unavailable ('+(reason||'not reported; update the agent')+')';
}
function hostNetworkNote(host){
  const reason=(host?.systemTags||{})['docker.worker-network-unavailable-reason'];
  if(!reason||String(host?.provider||'').toLowerCase()!=='docker')return '';
  if(reason==='docker_test_network_name_taken')return '<div class="host-identity-note">No new isolated runners: a Docker network that is not RunnerHub\'s has the name of its test network. The agent log names it; remove it.</div>';
  return '<div class="host-identity-note">No new isolated runners: Docker has no free network ('+esc(String(reason).replace(/_/g,' '))+'). The host comes back by itself when one is free.</div>';
}
// Describe the domain's overcommit in words; the scheduler decides the numbers.
function hostCPUOvercommitText(host){
  const accounting=host?.accounting;
  const percent=Number(accounting?.cpuOvercommitPercent||100);
  const own=Number(host?.cpuOvercommitPercent||100);
  const busy=host?.state!=='offline'&&Number.isFinite(host?.cpuBusyPercent)?' · Machine CPU use: '+host.cpuBusyPercent+'%':'';
  if(percent<=100)return (own>100?' · CPU overcommit '+own/100+'× has no effect: another agent in this machine group is set to 1×':'')+busy;
  const state={
    active:'active',
    saturated:'paused: the machine is busy, so new jobs are limited to physical CPU',
    no_telemetry:'paused: an online agent here is not reporting CPU use, so new jobs are limited to physical CPU'
  }[accounting.cpuOvercommitState]||'unknown';
  return ' · Effective CPU: '+cpuCores(accounting.effectiveCpuMillis)+' cores ('+percent/100+'× overcommit, '+state+')'+busy;
}
const scheduleDayNames=['mon','tue','wed','thu','fri','sat','sun'];
// One window per line, such as "mon-fri 22:00-06:00" or "sat,sun 00:00-24:00".
function scheduleWindowsText(windows){
  return (windows||[]).map(w=>(w.days?.length===7?'daily':(w.days||[]).join(','))+' '+w.start+'-'+w.end).join('\n');
}
// Only the notation is checked here; the server validates times and overlaps.
function parseScheduleWindows(text){
  return String(text||'').split('\n').map(line=>line.trim().toLowerCase()).filter(Boolean).map(line=>{
    const match=/^(\S+)\s+(\d\d:\d\d)\s*-\s*(\d\d:\d\d)$/.exec(line);
    if(!match)throw new Error('Cannot read "'+line+'". Use a line such as mon-fri 22:00-06:00.');
    const days=match[1]==='daily'?[...scheduleDayNames]:match[1].split(',').flatMap(part=>{
      const [first,last=first,...rest]=part.split('-');
      const from=scheduleDayNames.indexOf(first),to=scheduleDayNames.indexOf(last);
      if(from<0||to<0||rest.length)throw new Error('Unknown day "'+part+'". Use mon, tue, wed, thu, fri, sat, sun or daily.');
      // A range such as fri-mon continues into the next week.
      return Array.from({length:(to-from+7)%7+1},(_,i)=>scheduleDayNames[(from+i)%7]);
    });
    return {days,start:match[2],end:match[3]};
  });
}
// Value for a datetime-local input, which shows the browser's local time.
function localDateTimeValue(iso){
  const d=new Date(iso||NaN);
  if(Number.isNaN(d.getTime()))return '';
  const pad=n=>String(n).padStart(2,'0');
  return d.getFullYear()+'-'+pad(d.getMonth()+1)+'-'+pad(d.getDate())+'T'+pad(d.getHours())+':'+pad(d.getMinutes());
}
function hostMaintenanceCurrent(host){
  const window=host?.maintenanceWindow;
  return window&&new Date(window.end)>new Date()?window:null;
}
function hostAvailabilityBadge(host){
  if(!host?.unavailable||host.unavailable.kind==='sleep')return '';
  return ' <span class="badge warn" title="'+esc(host.unavailable.reason)+'">'+(host.unavailable.kind==='maintenance'?'In maintenance':'Outside schedule')+'</span>';
}
function hostAvailabilityNote(host){
  if(host?.unavailable&&host.unavailable.kind!=='sleep')return '<div class="host-identity-note">No new runners: '+esc(host.unavailable.reason)+'. Running jobs finish.</div>';
  const window=hostMaintenanceCurrent(host);
  return window?'<div class="host-identity-note">Maintenance planned from '+esc(new Date(window.start).toLocaleString())+
    ' to '+esc(new Date(window.end).toLocaleString())+': '+esc(window.reason)+'</div>':'';
}
function hostAvailabilitySettings(host){
  const id=esc(host.id),draft=hostAvailabilityDrafts.get(host.id)||{};
  const schedule=host.availabilitySchedule,window=hostMaintenanceCurrent(host);
  const zone=draft.zone??schedule?.timeZone??Intl.DateTimeFormat().resolvedOptions().timeZone??'';
  const attrs=name=>'data-focus-key="host:'+id+':availability-'+name+'" data-host-availability-id="'+id+'" data-host-availability-field="'+name+'"';
  const button=(action,label)=>'<button type="button" class="secondary compact" data-focus-key="host:'+id+':'+action+'" data-host-availability-id="'+id+
    '" data-host-availability-action="'+action+'">'+label+'</button>';
  return '<div class="resource-grid"><label>Weekly availability<textarea rows="3" '+attrs('windows')+' placeholder="mon-fri 22:00-06:00&#10;sat,sun 00:00-24:00">'+
    esc(draft.windows??scheduleWindowsText(schedule?.windows))+'</textarea></label>'+
    '<label>Time zone<input '+attrs('zone')+' value="'+esc(zone)+'" placeholder="Europe/Berlin"></label>'+
    '<div class="resource-note muted">'+(schedule?'New runners start here only in these windows.':'No schedule: always available.')+
    ' One window per line. An end before the start is on the next day.</div></div>'+
    button('save-schedule','Save schedule')+(schedule?button('clear-schedule','Remove schedule'):'')+
    '<div class="resource-grid"><label>Maintenance start<input type="datetime-local" '+attrs('start')+' value="'+esc(draft.start??localDateTimeValue(window?.start))+'"></label>'+
    '<label>Maintenance end<input type="datetime-local" '+attrs('end')+' value="'+esc(draft.end??localDateTimeValue(window?.end))+'"></label>'+
    '<label>Reason<input maxlength="200" '+attrs('reason')+' value="'+esc(draft.reason??window?.reason??'')+'" placeholder="Weekly scrub"></label>'+
    '<div class="resource-note muted">Maintenance times are in this browser\'s time zone.</div></div>'+
    button('save-maintenance','Save maintenance window')+(window?button('clear-maintenance','Remove maintenance window'):'');
}
async function saveHostAvailability(button){
  const id=button.dataset.hostAvailabilityId,action=button.dataset.hostAvailabilityAction;
  const value=name=>String(els.hosts.querySelector('[data-host-availability-id="'+CSS.escape(id)+'"][data-host-availability-field="'+name+'"]')?.value||'').trim();
  const maintenance=action.endsWith('maintenance'),clear=action.startsWith('clear');
  let body;
  try{
    if(!clear&&maintenance){
      const start=new Date(value('start')),end=new Date(value('end'));
      if(Number.isNaN(start.getTime())||Number.isNaN(end.getTime()))throw new Error('Enter a maintenance start and end time.');
      body={start:start.toISOString(),end:end.toISOString(),reason:value('reason')};
    }else if(!clear)body={timeZone:value('zone'),windows:parseScheduleWindows(value('windows'))};
  }catch(e){return message(e.message,'error')}
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id)+(maintenance?'/maintenance-window':'/availability-schedule'),
      clear?{method:'DELETE'}:{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    // Keep unsaved edits to the other setting.
    const draft={...hostAvailabilityDrafts.get(id)};
    for(const name of maintenance?['start','end','reason']:['windows','zone'])delete draft[name];
    hostAvailabilityDrafts.set(id,draft);
    message((maintenance?'Maintenance window ':'Availability schedule ')+(clear?'removed.':'saved. Running jobs are not affected.'),'success');
    await refresh(true);
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}
function hostWakeBadge(host){
  if(host?.wakeState==='waking')return ' <span class="badge neutral">'+(host.wakeAttempt?.reason?'Waking automatically…':'Waking…')+'</span>';
  return host?.wakeState==='failed'?' <span class="badge warn" title="'+esc(host.wakeAttempt?.error||'No heartbeat arrived in time.')+'">Did not wake</span>':'';
}
function hostWakeButton(host){
  if(String(host?.state||'').toLowerCase()!=='offline'||!host.wakeSettings||host.wakeState==='waking')return '';
  return '<button type="button" class="secondary compact" data-focus-key="host:'+esc(host.id)+':wake" data-host-wake="'+esc(host.id)+'">Wake</button>';
}
function hostWakeNote(host){
  const attempt=host?.wakeAttempt,last=host?.lastAutoWake;
  const automatic=(verb,wake)=>'<div class="host-identity-note">'+verb+' automatically '+esc(wake.reason)+' ('+esc(fmtTime(wake.requestedAt))+').</div>';
  if(host?.wakeState==='waking')return attempt?.reason?automatic('Being woken',attempt):'';
  if(host?.wakeState!=='failed')return last&&!last.late&&String(host.state||'').toLowerCase()!=='offline'?automatic('Last woken',last):'';
  return '<div class="host-identity-note">Did not wake after the '+(attempt?.reason?'automatic request '+esc(attempt.reason):'request from '+esc(attempt?.requestedBy||'unknown'))+
    ' ('+esc(fmtTime(host.wakeAttempt?.requestedAt))+'): '+esc(host.wakeAttempt?.error||'no heartbeat arrived in time')+'.</div>';
}
// The fields share the availability drafts, so edits survive a refresh.
function hostWakeForm(host,hosts){
  const id=esc(host.id),draft=hostAvailabilityDrafts.get(host.id)||{},settings=host.wakeSettings;
  const via=draft.wakeVia??settings?.viaHostId??'',auto=draft.wakeAuto??(settings?.autoWake?'on':'off');
  const attrs=name=>'data-focus-key="host:'+id+':availability-'+name+'" data-host-availability-id="'+id+'" data-host-availability-field="'+name+'"';
  const button=(action,label)=>'<button type="button" class="secondary compact" data-focus-key="host:'+id+':wake-'+action+'" data-host-wake-id="'+id+
    '" data-host-wake-settings="'+action+'">'+label+'</button>';
  const choices=(hosts||[]).filter(h=>h.id!==host.id&&String(h.state||'').toLowerCase()!=='archived');
  // Keep showing a saved host that can no longer be chosen.
  if(via&&!choices.some(h=>h.id===via))choices.push({id:via,name:'Unavailable host'});
  return '<div class="resource-grid"><label>MAC address (admin)<input '+attrs('wakeMac')+' value="'+esc(draft.wakeMac??settings?.mac??'')+'" placeholder="00:11:22:aa:bb:cc"></label>'+
    '<label>Wake via host (admin)<select '+attrs('wakeVia')+'><option value="">Choose a host</option>'+
    choices.map(h=>'<option value="'+esc(h.id)+'"'+(h.id===via?' selected':'')+'>'+esc(h.name||h.id)+' ('+esc(h.id)+')</option>').join('')+'</select></label>'+
    '<label>Wake for queued jobs (admin)<select '+attrs('wakeAuto')+'><option value="off">Only by hand</option>'+
    '<option value="on"'+(auto==='on'?' selected':'')+'>Automatically</option></select></label>'+
    '<div class="resource-note muted">Wake-on-LAN: the chosen host sends the packet, so it must be on the same local network. A Docker agent on a bridge network cannot reach it; use a native agent or host networking.</div></div>'+
    button('save','Save wake settings')+(settings?button('clear','Remove wake settings'):'');
}
async function saveHostWakeSettings(button){
  const id=button.dataset.hostWakeId,clear=button.dataset.hostWakeSettings==='clear';
  const value=name=>String(els.hosts.querySelector('[data-host-availability-id="'+CSS.escape(id)+'"][data-host-availability-field="'+name+'"]')?.value||'').trim();
  const body={mac:value('wakeMac'),viaHostId:value('wakeVia'),autoWake:value('wakeAuto')==='on'};
  if(!clear&&(!body.mac||!body.viaHostId))return message('Enter a MAC address and choose the host that sends the wake packet.','error');
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id)+'/wake-settings',
      clear?{method:'DELETE'}:{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    const draft={...hostAvailabilityDrafts.get(id)};
    delete draft.wakeMac;delete draft.wakeVia;delete draft.wakeAuto;
    hostAvailabilityDrafts.set(id,draft);
    message('Wake settings '+(clear?'removed.':'saved.'),'success');
    await refresh(true);
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}
function hostStateBadge(host){
  const state=String(host.state||'unknown').toLowerCase();
  if(host.sleepState==='sleeping')return '<span class="badge neutral" title="RunnerHub put this host to sleep because it was idle.">Sleeping</span>';
  return '<span class="'+(state==='online'?'badge':state==='offline'?'badge warn':'badge neutral')+'">'+esc(host.state||'unknown')+'</span>'+
    (host.sleepState==='going_to_sleep'?' <span class="badge neutral">Going to sleep…</span>':'');
}
function hostSleepNote(host){
  if(host?.sleepState==='sleeping')return '<div class="host-identity-note">RunnerHub put this host to sleep '+esc(fmtTime(host.sleep?.acceptedAt))+
    ' because it was idle. Queued jobs that no awake host can take wake it.</div>';
  return host?.idleSleepNote?'<div class="host-identity-note">Idle sleep: '+esc(host.idleSleepNote)+'</div>':'';
}
// The field shares the availability drafts, so edits survive a refresh.
function hostIdleSleepForm(host,hosts){
  const id=esc(host.id),draft=hostAvailabilityDrafts.get(host.id)||{},verified=host.wakeVerified;
  const sender=(hosts||[]).find(h=>h.id===verified?.viaHostId);
  const button=(action,label)=>'<button type="button" class="secondary compact" data-focus-key="host:'+id+':sleep-'+action+'" data-host-sleep-id="'+id+
    '" data-host-sleep-settings="'+action+'">'+label+'</button>';
  return '<div class="resource-grid"><label>Sleep after idle minutes (admin, experimental)<input type="number" min="10" max="10080" step="1" data-focus-key="host:'+id+
    ':availability-sleepAfter" data-host-availability-id="'+id+'" data-host-availability-field="sleepAfter" value="'+esc(draft.sleepAfter??host.idleSleep?.afterMinutes??'')+'" placeholder="30"></label>'+
    '<div class="resource-note muted">'+(verified?'Wake verified '+esc(fmtTime(verified.at))+' via '+esc(sender?.name||verified.viaHostId)+'.':
      'Wake not verified: let the machine sleep, then wake it with the Wake button.')+
    ' Idle sleep suspends the whole machine. It also needs automatic wake, and an agent started with RUNNERHUB_ALLOW_IDLE_SLEEP=true. '+
    'Do not use it on the machine that runs RunnerHub. It has not been tried on real hardware.</div></div>'+
    button('save','Save idle sleep')+(host.idleSleep?button('clear','Turn off idle sleep'):'');
}
async function saveHostIdleSleep(button){
  const id=button.dataset.hostSleepId,clear=button.dataset.hostSleepSettings==='clear';
  const input=els.hosts.querySelector('[data-host-availability-id="'+CSS.escape(id)+'"][data-host-availability-field="sleepAfter"]');
  const afterMinutes=Number(String(input?.value||'').trim());
  if(!clear&&(!Number.isInteger(afterMinutes)||afterMinutes<10||afterMinutes>10080))return message('Enter the idle time in whole minutes, from 10 to 10080.','error');
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(id)+'/idle-sleep',
      clear?{method:'DELETE'}:{method:'PUT',headers:{'content-type':'application/json'},body:JSON.stringify({afterMinutes})});
    const draft={...hostAvailabilityDrafts.get(id)};
    delete draft.sleepAfter;
    hostAvailabilityDrafts.set(id,draft);
    message(clear?'Idle sleep turned off.':'Idle sleep saved. The host sleeps after '+afterMinutes+' minutes without work.','success');
    await refresh(true);
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}
async function wakeHost(button){
  button.disabled=true;
  try{
    await j('/api/v1/hosts/'+encodeURIComponent(button.dataset.hostWake)+'/wake',{method:'POST'});
    message('Wake requested. The host counts as online once its agent reports in.','success');
    await refresh(true);
  }catch(e){message('Could not wake the host: '+e.message,'error')}finally{button.disabled=false}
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
// Lists the Actions runner version of each image in use. GitHub gives no jobs to
// versions it no longer supports, so those also show above the list.
function runnerVersionsHTML(report){
  const runners=Array.isArray(report?.pools)?report.pools:[];
  if(!runners.length)return '';
  const known=value=>value&&!isZeroTime(value);
  const day=value=>new Date(value).toLocaleDateString([],{dateStyle:'medium',timeZone:'UTC'});
  const names=r=>esc((r.pools||[]).join(', '));
  const support=r=>known(r.supportEndsAt)?(r.supportEndsEstimated?'about ':'')+day(r.supportEndsAt):'';
  const status=r=>({current:'Up to date',outdated:'Newer version available',ending:r.supportEndsEstimated?'Support may end soon':'Support ends soon',ended:'Support has ended',refused:'Refused by GitHub'})[r.status]||'Unknown';
  const notes=runners.filter(r=>['refused','ended','ending'].includes(r.status)).map(r=>
    '<div class="resource-note warn"><strong>'+(r.status==='refused'?'GitHub refuses runner version ':r.status==='ended'?'GitHub support has ended for runner version ':r.supportEndsEstimated?'GitHub support may end soon for runner version ':'GitHub support ends soon for runner version ')+
    esc(r.version)+'</strong>'+(support(r)&&r.status!=='refused'?' ('+esc(support(r))+')':'')+': '+names(r)+'. '+
    (r.image?'Update the runner image':'Update the runner on '+(r.host?'host '+esc(r.host):'the host'))+(r.latestVersion?' to version '+esc(r.latestVersion):'')+'.</div>').join('');
  const rows=runners.map(r=>'<tr><td>'+names(r)+'</td><td>'+esc(r.version||'Unknown')+(r.image?'':' (from '+(r.host?'host '+esc(r.host):'the host')+')')+'</td><td>'+
    (known(r.releasedAt)?esc(Number(r.ageDays||0)+' days'):'—')+'</td><td>'+esc(r.latestVersion||'—')+'</td><td>'+esc(support(r)||'—')+'</td><td>'+esc(status(r))+'</td></tr>').join('');
  const checked=!report.checkEnabled?'The check for new runner versions is off.':
    known(report.checkedAt)?'Releases checked '+esc(fmtTime(report.checkedAt))+'.':'GitHub has not answered the check for new runner versions yet.';
  return notes+'<details class="host-settings" data-runner-versions><summary data-focus-key="runner-versions">Runner versions ('+runners.length+')</summary>'+
    '<div class="table-wrap"><table><thead><tr><th>Pools</th><th>Version</th><th>Age</th><th>Latest</th><th>Support ends</th><th>Status</th></tr></thead><tbody>'+rows+'</tbody></table></div>'+
    '<div class="host-meta">'+checked+'</div></details>';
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
function canReleaseLostWorker(){
  return auth.access?auth.access.role==='admin':auth.authenticated&&auth.role==='admin'&&!apiKey();
}
function lostWorkerCapacity(entries){
  // Match scheduler.EffectiveWorkerResources for these entries only. The
  // host accounting totals also include live workers and other agents.
  let cpu=0,ram=0,disk=0,gpus=0;
  for(const {providerId,isolation,aggregateResources,resources:r={}} of entries){
    const copies=providerId==='docker'&&isolation==='container-dind'&&!aggregateResources?2:1;
    const tmpfs=isolation==='container-trusted'&&['docker','truenas'].includes(providerId);
    cpu+=copies*(r.cpuMillis||0);
    ram+=copies*(r.memoryBytes||0);
    if(!tmpfs)disk+=r.diskBytes||0;
    gpus+=r.gpus||0;
  }
  return [cpu&&cpuCores(cpu)+(cpu===1000?' core':' cores'),ram&&gib(ram)+' GiB RAM',
    disk&&gib(disk)+' GiB disk',gpus&&gpus+(gpus===1?' GPU':' GPUs')].filter(Boolean).join(' · ');
}
function lostWorkerNote(host){
  const entries=host.pendingLostCleanup;
  if(!entries?.length)return '';
  const archived=String(host.state).toLowerCase()==='archived';
  const admin=!archived&&canReleaseLostWorker();
  const title=archived?'Lost worker history · No capacity held':
    'Capacity held for '+entries.length+' lost worker'+(entries.length===1?'':'s');
  const next=admin?'A worker may still be running its job. Look for each container or VM on the machine, and release its capacity only when it is gone.':
    'Ask an administrator to check the machine and release capacity for workers that are gone.';
  const list=entries.length>3?'<ul class="table-wrap" tabindex="0" aria-label="Lost workers">':'<ul>';
  return '<div class="host-identity-note host-lost"><strong>'+title+'</strong>'+
    (archived?'':'<div>'+esc(lostWorkerCapacity(entries))+'</div>'+next)+
    list+entries.map(entry=>'<li><div>Worker <code>'+esc(entry.workerId)+'</code> · '+esc(entry.providerId||'Unknown provider')+
      '<div>ID on the machine: <code>'+esc(entry.providerHandle||'not recorded')+'</code></div>'+
      'Lost '+esc(fmtTime(entry.lostAt))+'</div>'+
      (admin?'<button type="button" class="secondary compact" data-host-release="'+esc(host.id)+'" data-worker-id="'+
        esc(entry.workerId)+'" aria-label="Release capacity for worker '+esc(entry.workerId)+'">Release</button>':'')+
      '</li>').join('')+'</ul></div>';
}

function reviewLostWorker(button){
  const {hostRelease:id,workerId}=button.dataset;
  const host=snapshot.hosts?.find(h=>h.id===id);
  const entry=host?.pendingLostCleanup?.find(e=>e.workerId===workerId);
  if(!entry||host.state==='archived'||!canReleaseLostWorker()){
    return message('This reservation is no longer available to release. Refresh the host list.','error');
  }
  if(document.getElementById('lost-release-submit').disabled){
    return message('Another release is still in progress. Wait for its result, then try again.','error');
  }
  const dialog=document.getElementById('lost-release');
  // Keep the exact identity reviewed here even if a poll replaces the card.
  const {providerId='',providerHandle=''}=entry;
  Object.assign(dialog.dataset,{id,workerId,providerId,providerHandle});
  document.getElementById('lost-release-target').textContent=(host.name&&host.name!==id?host.name+' ('+id+')':id)+' · Worker '+workerId+
    ' · '+(providerId||'Unknown provider')+' · ID on the machine: '+(providerHandle||'not recorded');
  document.getElementById('lost-release-note').value='';
  document.getElementById('lost-release-verified').checked=false;
  document.getElementById('lost-release-error').textContent='';
  dialog.showModal();
}

// The dialog is modal: the page behind it cannot be used until it closes.
function lostReleaseError(status,open=true){
  const refreshHosts=(open?'Close this window, then refresh':'Refresh')+' the host list';
  if(status===401)return 'Your session ended. Sign in again to release capacity.';
  if(status===403)return 'Only an administrator can release capacity. Check your access.';
  if(status===400)return 'The cleanup note was refused. Enter a short description of what you checked.';
  if(status===404||status===409)return 'The host or reservation has changed. '+refreshHosts+' and check the worker again.';
  if(status===501)return 'This storage backend cannot record a release. Ask the administrator to check the storage configuration.';
  return 'RunnerHub could not confirm the release. '+refreshHosts+' before trying again.';
}
async function releaseLostWorker(event){
  event.preventDefault();
  const dialog=document.getElementById('lost-release');
  const submit=document.getElementById('lost-release-submit');
  if(!dialog.open||submit.disabled)return;
  const error=document.getElementById('lost-release-error');
  const note=document.getElementById('lost-release-note').value.trim();
  if(!canReleaseLostWorker()){error.textContent=lostReleaseError(403);return}
  if(!note){error.textContent='Describe what you checked or removed.';return}
  if(new TextEncoder().encode(note).length>500){error.textContent='The cleanup note is too long. Shorten it and try again.';return}
  if(!document.getElementById('lost-release-verified').checked){
    error.textContent='Confirm that the worker is gone before releasing capacity.';return;
  }
  const {id,workerId,providerId,providerHandle}=dialog.dataset;
  const cancel=document.getElementById('lost-release-cancel');
  // Escape or browser Back can close the dialog before the answer arrives.
  const fail=status=>{
    if(dialog.open){error.textContent=lostReleaseError(status);submit.focus()}
    else message('Worker '+workerId+': '+lostReleaseError(status,false),'error');
  };
  let failed=null;
  error.textContent='';
  submit.disabled=cancel.disabled=true;
  submit.textContent='Releasing…';
  try{
    const result=await j('/api/v1/hosts/'+encodeURIComponent(id)+'/lost-cleanup/'+encodeURIComponent(workerId)+'/resolve',{
      method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({providerId,providerHandle,note}),timeoutMs:15000});
    if(result?.resolved?.workerId!==workerId)failed={};
  }catch(e){failed=e}
  finally{submit.disabled=cancel.disabled=false;submit.textContent='Release capacity'}
  if(failed)return fail(failed.status);
  const open=dialog.open;
  dialog.close();
  message('Released the capacity held for worker '+workerId+'.','success');
  // The Release button disappears; move to the result, which can be far above it.
  if(open){els.msg.tabIndex=-1;els.msg.focus()}
  await refresh(true);
}

function renderHosts(hosts,workers=[],poolByID=new Map()){
  renderMachineDuplicateWarning(hosts);
  // Keep edits, the caret and the dialog's return focus during a poll.
  if(isEditableFocus(els.hosts)||document.getElementById('lost-release')?.open)return;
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
  const sharedCapacityCandidates=new Map();
  const placementDomain=h=>h.accounting?.domain||(h.placementDomainId?'domain:'+h.placementDomainId:'host:'+h.id);
  for(const h of hosts){
    if(String(h.state||'').toLowerCase()==='archived')continue;
    const name=String(h.name||'').trim().toLowerCase();
    if(name)nameCounts.set(name,(nameCounts.get(name)||0)+1);
  }
  for(let i=0;i<hosts.length;i++)for(let j=i+1;j<hosts.length;j++){
    const a=hosts[i],b=hosts[j];
    if(String(a.state||'').toLowerCase()==='archived'||String(b.state||'').toLowerCase()==='archived'||String(a.provider||'').toLowerCase()===String(b.provider||'').toLowerCase())continue;
    if(placementDomain(a)===placementDomain(b))continue;
    // An operator who gave both a domain has already said they are separate.
    if((a.placementDomainId&&b.placementDomainId)||(a.separateMachineHostIds||[]).includes(b.id))continue;
    const read=(h,k)=>Number(h.capacity?.[k]||0);
    // Disk is free space, read by each agent at its own moment.
    const disks=[read(a,'diskBytes'),read(b,'diskBytes')];
    if(['cpuMillis','memoryBytes','gpus'].every(k=>read(a,k)===read(b,k))&&read(a,'cpuMillis')>0&&read(a,'memoryBytes')>0&&
      Math.min(...disks)>0&&Math.abs(disks[0]-disks[1])<=Math.max(...disks)*0.01){
      for(const [h,other] of [[a,b],[b,a]])sharedCapacityCandidates.set(h.id,[...(sharedCapacityCandidates.get(h.id)||[]),other]);
    }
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
  warnings.push(runnerVersionsHTML(snapshot.versions?.runners));
  const fallbackDinD=online.filter(h=>h.tags?.['isolation.container-dind']==='true'&&h.tags?.['feature.aggregateResourceGroups']!=='true');
  if(fallbackDinD.length)warnings.push('<div class="resource-note warn"><strong>DinD aggregate budget unavailable:</strong> '+
    fallbackDinD.map(h=>esc(h.name||h.id)).join(', ')+
    ' will keep conservative x2 CPU/RAM reservation until the aggregate cgroup probe passes.</div>');
  const disabledCount=hosts.filter(h=>String(h.state||'').toLowerCase()!=='archived'&&h.schedulingDisabled===true).length;
  const sleeping=offline.filter(h=>h.sleepState==='sleeping').length;
  const summary='<div class="host-counts">'+online.length+' online · '+offline.length+
    ' offline'+(sleeping?' ('+sleeping+' sleeping)':'')+' · '+archived.length+' archived · '+(hosts.length-archived.length)+' active records · '+disabledCount+' disabled for scheduling</div>';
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
      ? '<div class="resource-note warn" role="status"><strong>One machine may be counted twice</strong>: '+
        esc((sharedMachine.hostNames||[]).join(', '))+' have matching agent-reported machine fingerprints ('+esc((sharedMachine.sources||[]).join(', '))+
        ') but use '+esc((sharedMachine.placementDomainKeys||[]).join(', '))+'. If they share hardware, its capacity is counted more than once. '+
        'Agents report this evidence; verify before grouping. Nothing changes until an admin groups the agents. '+
        '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':shared-machine" data-host-shared-machine="'+esc(sharedMachine.id)+'" data-host-shared-machine-domain="'+
        esc(sharedMachine.suggestedPlacementDomainId||'')+'">Group these agents</button></div>'
      : '';
    const sharedCapacityNote=!sharedMachine&&sharedCapacityCandidates.has(h.id)
      ? '<div class="host-identity-note"><strong>Possibly the same machine as '+esc(sharedCapacityCandidates.get(h.id).map(o=>o.name||o.id).join(', '))+
        '</strong>: a different provider agent reports the same CPU, RAM and GPUs and about the same disk, but uses another machine group ('+
        esc([h,...sharedCapacityCandidates.get(h.id)].map(placementDomain).join(', '))+'). If they share hardware, RunnerHub can reserve it more than once. '+
        'To fix that, enter the same Machine group under Capacity and scheduling settings on each of them. '+
        'Do not do this for separate machines: RunnerHub would then use only one machine\'s capacity. To hide this note for separate machines, give each its own Machine group.</div>'
      : '';
    const offlineNote=state==='offline'&&h.sleepState!=='sleeping'
      ? '<div class="host-identity-note">This agent is not reporting. RunnerHub will wait for it to reconnect before sending it new jobs. Check that the agent is running.</div>'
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
    return '<article class="host-card" data-host-id="'+esc(h.id)+'" aria-label="'+esc(h.name||h.id)+'">'+
      '<div class="host-card-top"><div class="host-heading"><strong>'+esc(h.name)+'</strong> '+
      hostStateBadge(h)+
      (state==='archived'?'':' <span class="badge neutral">'+(h.schedulingDisabled?'Scheduling disabled':'Scheduling enabled')+'</span>'+hostAvailabilityBadge(h)+hostWakeBadge(h))+auditBadge+outdatedBadge+'</div>'+
      (state==='online'&&String(h.provider||'').toLowerCase()==='docker'&&!managedNote
       ? '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':update-check" data-host-update-check="'+esc(h.id)+'">Update agent</button>' : '')+
      (state!=='archived'&&String(h.provider||'').toLowerCase()==='docker'
       ? '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':update-status" data-host-update-status="'+esc(h.id)+'">Update status</button>' : '')+
      hostWakeButton(h)+
      (state==='archived'?'':'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':scheduling-toggle" data-host-scheduling-toggle="'+esc(h.id)+'" data-host-scheduling-disabled="'+(h.schedulingDisabled?'false':'true')+'">'+(h.schedulingDisabled?'Enable host':'Disable host')+'</button>')+
      (state==='archived'?'':'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':recover" data-host-recover="'+esc(h.id)+'">Repair / re-enroll</button>')+
      (state==='offline'&&!h.heartbeatStale?'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':archive" data-host-archive="'+esc(h.id)+'">Archive old host</button>':'')+
      (state==='offline'&&!h.heartbeatStale&&mergeTargets.length?'<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':merge" data-host-archive="'+esc(h.id)+'" data-host-merge="true">Merge into active host</button>':'')+
      (state==='online'&&String(h.provider||'').toLowerCase()==='docker'
       ? '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':android" data-host-android="'+esc(h.id)+'">Set up KVM</button>' : '')+'</div>'+
      '<div class="host-meta">Provider: '+esc(h.provider||'unknown')+' · Last seen: '+esc(!isZeroTime(h.lastSeenAt)?fmtAge(h.lastSeenAt)+' ago':'unknown')+
      (h.enrolledBy?' · Enrolled by '+esc(h.enrolledBy):'')+
      (h.renewedBy?' · Credential renewed by '+esc(h.renewedBy):'')+
      ' · ID <code title="'+esc(h.id)+'">'+esc(h.id)+'</code></div>'+
      (h.placementDomainId?'<div class="host-identity-note">Machine group <code>'+esc(h.placementDomainId)+'</code>; reservations shown here include every agent in that group.</div>':'')+
      '<div class="host-meta">Workers: '+(used?.busy??'unknown')+' busy / '+(used?.active??'unknown')+' active · Agent revision: '+
      '<code title="'+esc(version)+'">'+esc(version?version.slice(0,8):'unknown')+'</code></div>'+
      lostWorkerNote(h)+
      (h.schedulingDisabled&&state!=='archived'?'<div class="host-identity-note">New runners will not be assigned here. Existing running workers are not stopped.</div>':'')+
      (state==='archived'?'':hostAvailabilityNote(h)+hostNetworkNote(h)+hostWakeNote(h)+hostSleepNote(h))+
      (managedNote&&state!=='archived'?'<div class="host-identity-note">'+esc(managedNote)+'</div>':'')+
      sameNameNote+sharedMachineNote+sharedCapacityNote+offlineNote+mergedNote+previousNote+updateNote+updateOperationNote+
      (state==='archived'?'':'<details class="host-settings" data-host-settings="'+esc(h.id)+'"><summary data-focus-key="host:'+esc(h.id)+':settings-summary">Capacity and scheduling settings</summary>'+
      '<div class="host-resources">'+(h.placementDomainId?'Shared machine resources':'Agent capacity')+' · CPU: '+esc(capacity?.cpuMillis?(used?cpuCores(used.cpu):'unknown')+' / '+cpuCores(capacity.cpuMillis)+' cores':'unknown')+
      esc(hostCPUOvercommitText(h))+' · RAM: '+esc(capacity?.memoryBytes?(used?gib(used.ram):'unknown')+' / '+gib(capacity.memoryBytes)+' GiB':'unknown')+
      ' · Disk available: '+esc(capacity?.diskBytes?gib(capacity.diskBytes)+' GiB':'unknown')+
      ' · DinD budget: '+esc(hostDinDBudgetText(h))+
      (String(h.provider||'').toLowerCase()==='docker'?' · Internet-only network: '+esc(hostEgressText(h)):'')+'</div>'+
      (String(h.provider||'').toLowerCase()==='docker'
        ? '<div class="resource-note muted">Disk available is filesystem free space at the agent state directory, not total disk capacity. Publisher/DinD runners also reserve their configured disk budget when scheduling.</div>'
        : '')+
      '<div class="resource-grid"><label>Priority<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':priority-input" data-host-priority-input="'+esc(h.id)+
      '" type="number" min="-1000" max="1000" step="1" value="'+esc(draft?.priority??Number(h.priority||0))+'"></label>'+
      '<label>Machine group<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':placement-domain-input" data-host-placement-domain-input="'+esc(h.id)+'" value="'+esc(draft?.placementDomain??h.placementDomainId??'')+'" placeholder="shared-machine-01"></label>'+
      '<div class="resource-note muted">Use the same group name (placement domain) only for agents on the same physical machine. Set RUNNERHUB_PLACEMENT_DOMAIN_ID on each agent to keep the group through re-enrollment. Hostnames do not group agents automatically.</div>'+
      '<label>Tags<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':tag-input" data-host-tag-input="'+esc(h.id)+'" value="'+
      esc(draft?.tags??hostTagText(h))+'" placeholder="gpu, high-memory"></label></div>'+
      '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':save-tags" data-host-tags="'+esc(h.id)+'">'+
      (draft?'Save changes':'Save')+'</button>'+
      '<div class="resource-grid"><label>CPU overcommit factor (admin)<input class="inline-tags" data-focus-key="host:'+esc(h.id)+':cpu-overcommit-input" data-host-cpu-overcommit-input="'+esc(h.id)+
      '" type="number" min="1" max="2" step="0.05" value="'+esc(hostCPUOvercommitDrafts.get(h.id)??Number(h.cpuOvercommitPercent||100)/100)+'"></label>'+
      '<div class="resource-note muted">1 reserves physical CPU only. Above 1, more jobs share the CPU and may run slower when they peak together. RAM, disk and GPUs are never overcommitted. Keep 1 on a NAS or for latency-sensitive jobs.</div></div>'+
      '<button type="button" class="secondary compact" data-focus-key="host:'+esc(h.id)+':save-cpu-overcommit" data-host-cpu-overcommit="'+esc(h.id)+'">Save CPU overcommit</button>'+hostAvailabilitySettings(h)+hostWakeForm(h,hosts)+hostIdleSleepForm(h,hosts)+'</details>')+'</article>';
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
  const domain=window.prompt('Assign one machine group to '+names.join(', ')+
    '. Continue only if these agents run on the same physical machine; the scheduler will then share its CPU and memory between them. Machine group name:',
    button.dataset.hostSharedMachineDomain||'');
  if(domain===null)return;
  if(!domain.trim())return message('A machine group name is required.','error');
  // Accepting the displayed suggestion sends no ID so the server chooses a
  // non-colliding one inside its transaction; a typed ID is sent explicitly.
  const typed=domain.trim();
  const body=typed===(button.dataset.hostSharedMachineDomain||'')?{}:{placementDomainId:typed};
  button.disabled=true;
  try{
    const result=await j('/api/v1/hosts/shared-machines/'+encodeURIComponent(group)+'/placement-domain',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    message('Machine group '+(result?.placementDomainId||typed)+' assigned to '+names.join(', ')+'. Set RUNNERHUB_PLACEMENT_DOMAIN_ID on each agent to keep it across re-enrollment.','success');
    await refresh(true);
  }catch(e){
    // All-or-nothing: on refusal no host changed.
    message('Machine group not assigned: '+e.message,'error');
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

