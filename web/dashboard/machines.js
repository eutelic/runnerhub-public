// Dashboard machines feature. Bundled into a private scope; see docs/DASHBOARD.md.
function loadMachineBootstrap(){
  try{
    const value=JSON.parse(sessionStorage.getItem(MACHINE_BOOTSTRAP_KEY)||'null');
    if(!value||typeof value!=='object'||!['working','unknown','failed','blocked','succeeded'].includes(value.state))return null;
    // A reload never proves a request completed. Reconnect by operation ID.
    return {...value,state:value.state==='working'?'unknown':value.state};
  }catch{return null}
}
function setMachineBootstrap(state,fields={}){
  // Explicit allowlist prevents callers from persisting SSH credentials.
  machineBootstrap={
    state,name:String(fields.name||''),startedAt:fields.startedAt||new Date().toISOString(),
    hostId:fields.hostId||'',operationId:fields.operationId||''
  };
  try{sessionStorage.setItem(MACHINE_BOOTSTRAP_KEY,JSON.stringify(machineBootstrap))}catch{}
  renderMachineBootstrap();
}
function machineStepLabel(step){
  return ({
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
    'server-restarted':'Control plane restarted',
    'outcome-unknown':'Outcome unknown'
  })[step]||'Checking operation';
}
function renderMachineBootstrap(){
  const panel=document.getElementById('machine-bootstrap-status');
  if(!panel)return;
  if(!machineBootstrap||signedOut){panel.innerHTML='';return}
  const status=machineBootstrap;
  const op=machineOperation?.id===status.operationId?machineOperation:null;
  const labels={
    working:'Enrollment in progress',unknown:'Enrollment status unconfirmed',
    succeeded:'Enrollment confirmed',failed:'Bootstrap failed',blocked:'Enrollment needs action'
  };
  const summary=op?.detail||({
    working:'Waiting for RunnerHub to acknowledge the operation; do not resubmit.',
    unknown:'Refreshing operation status. If no server record is available, inspect the host before retrying.',
    succeeded:'The agent heartbeat was confirmed.',
    failed:'The remote setup failed. Check the agent logs before retrying.',
    blocked:'An agent was observed, but a post-enrollment step failed. Inspect the remote machine before retrying.'
  })[status.state];
  const stage=op?'<div class="host-meta"><strong>Current stage:</strong> '+esc(machineStepLabel(op.step))+
    ' · Last confirmed progress '+esc(fmtAge(op.lastProgressAt))+' ago</div>':'';
  const timeline=Array.isArray(op?.events)&&op.events.length
    ? '<ol class="machine-timeline">'+op.events.slice(-10).map(e=>'<li>'+esc(machineStepLabel(e.step))+
      ' <span class="muted">'+esc(fmtTime(e.at))+'</span></li>').join('')+'</ol>'
    : '';
  renderPreservingTableScroll(panel,'<div class="machine-progress-head"><strong>'+esc(labels[status.state])+
    '</strong><button type="button" class="secondary compact" data-machine-bootstrap-dismiss>Dismiss</button></div>'+
    '<div class="host-meta">Machine: '+esc(status.name||'unknown')+
    ' · Started '+esc(fmtAge(status.startedAt))+' ago'+
    (status.hostId?' · Host ID <code>'+esc(status.hostId)+'</code>':'')+'</div>'+
    stage+'<div class="resource-note">'+esc(summary)+'</div>'+timeline);
}
async function refreshMachineOperation(){
  const id=machineBootstrap?.operationId;
  if(!id||machineOperationPolling||signedOut)return;
  machineOperationPolling=true;
  try{
    const op=await j('/api/v1/operations/'+encodeURIComponent(id));
    if(machineBootstrap?.operationId!==id)return;
    machineOperation=op;
    const state=['queued','working','waiting'].includes(op.state)?'working':
      ['succeeded','failed','blocked'].includes(op.state)?op.state:'unknown';
    const previous=machineBootstrap.state;
    setMachineBootstrap(state,{operationId:op.id,name:op.target,
      startedAt:op.startedAt,hostId:op.hostId});
    if(previous!=='succeeded'&&state==='succeeded')await refresh(true);
  }catch{
    // A network error says nothing about the remote machine's actual state.
    if(machineBootstrap?.operationId===id){
      machineOperation=null;
      setMachineBootstrap('unknown',{...machineBootstrap});
    }
  }finally{machineOperationPolling=false}
}
let operationsRequest=0;
async function refreshRecentOperations(){
  const panel=document.getElementById('machine-operations');
  if(!panel||signedOut)return;
  const request=++operationsRequest;
  try{
    const ops=await j('/api/v1/operations?limit=10');
    if(request!==operationsRequest)return;
    if(!Array.isArray(ops))throw new Error('Invalid operations response');
    const cards=ops.map(op=>'<div class="machine-operation-row"><div><strong>'+esc(op.target)+
      '</strong> · '+esc(op.state)+' · '+esc(machineStepLabel(op.step))+
      '<div class="host-meta">Updated '+esc(fmtAge(op.updatedAt))+' ago'+
      (op.hostId?' · Host '+esc(op.hostId):'')+'</div></div>'+
      '<button type="button" class="secondary compact" data-operation-view="'+esc(op.id)+
      '" data-operation-name="'+esc(op.target)+'" aria-label="Details for '+esc(op.target)+' operation '+esc(op.id)+'">Details</button></div>').join('');
    if(panel.innerHTML!==cards)panel.innerHTML=cards||'<div class="muted small">No tracked enrollments yet.</div>';
  }catch{
    if(request!==operationsRequest)return;
    panel.innerHTML='<div class="muted small">Operation history unavailable. Check your admin session or server connection.</div>';
  }
}
function renderMachineDuplicateWarning(hosts=snapshot.hosts){
  const panel=document.getElementById('machine-duplicate-warning');
  if(!panel)return;
  const name=document.getElementById('machine-name').value.trim().toLowerCase();
  const matches=(Array.isArray(hosts)?hosts:[]).filter(h=>
    name&&String(h.state||'').toLowerCase()!=='archived'&&String(h.name||'').trim().toLowerCase()===name);
  renderPreservingTableScroll(panel,matches.length
    ? '<strong>Existing host name:</strong> '+matches.map(h=>esc(h.name)+' ('+esc(h.state)+
      ', ID <code>'+esc(h.id)+'</code>)').join(', ')+
      '. This may be a previous enrollment or a distinct machine. Check IDs before creating another record.'
    : '');
}
function setupHostAndroid(button){
  const host=(snapshot.hosts||[]).find(h=>String(h.id)===button.dataset.hostAndroid);
  if(!host||String(host.state).toLowerCase()!=='online'||String(host.provider).toLowerCase()!=='docker'){
    return message('A verified online Docker host is required. Refresh and try again.','error');
  }
  document.getElementById('machine-mode').value='android-emulator';
  document.getElementById('machine-name').value=host.name||'';
  document.getElementById('machine-tags').value='android-emulator';
  document.getElementById('machine-priority').value=String(host.priority||0);
  for(const id of ['machine-host-fingerprint','machine-password','machine-sudo-password','machine-private-key','machine-registry-password'])document.getElementById(id).value='';
  chooseMachineMode();
  renderMachineDuplicateWarning();
  const panel=document.querySelector('.machine-add');
  if(panel){panel.open=true;panel.scrollIntoView?.({behavior:'smooth',block:'start'})}
  message('Setting up a separate Android KVM agent for '+host.name+'. Verify SSH address, user and fingerprint. The Docker agent stays online.','info');
  document.getElementById('machine-address').focus?.();
}
function recoverHost(button){
  const host=(snapshot.hosts||[]).find(h=>String(h.id)===button.dataset.hostRecover);
  if(!host)return message('Host is no longer in the current fleet snapshot. Refresh and try again.','error');
  const isAndroid=String(host.provider||'').toLowerCase()==='process' &&
    (host.systemTags?.['feature.android-emulator-only']==='true' || host.systemTags?.['workload.android-emulator-only']==='true');
  document.getElementById('machine-mode').value=isAndroid?'android-emulator':'docker';
  document.getElementById('machine-tags').value=hostTagText(host);
  document.getElementById('machine-priority').value=String(host.priority||0);
  chooseMachineMode();
  // Set last: the mode adds a suffix to names, but a repeat setup needs this one.
  document.getElementById('machine-name').value=host.name||'';
  // Credentials and fingerprints are not transferable between host identities.
  for(const id of ['machine-host-fingerprint','machine-password','machine-sudo-password',
    'machine-private-key','machine-registry-password'])document.getElementById(id).value='';
  const panel=document.querySelector('.machine-add');
  if(panel){panel.open=true;panel.scrollIntoView?.({behavior:'smooth',block:'start'})}
  renderMachineDuplicateWarning();
  message('Recovery settings copied from '+host.name+' ('+host.id+'). Supply the SSH address and user, verify its host key again, then enroll. Old records will not be deleted.','success');
  document.getElementById('machine-address').focus?.();
}

async function scanMachineHostKey(){
  const button=document.getElementById('machine-scan-fingerprint');
  const address=document.getElementById('machine-address').value.trim();
  if(!address)return message('Enter the machine IP / hostname before scanning its SSH host key.','error');
  button.disabled=true;
  try{
    message('Scanning SSH host keys for '+address+'…');
    const result=await j('/api/v1/hosts/ssh-fingerprints',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({address})});
    const fingerprints=Array.isArray(result?.fingerprints)?result.fingerprints:[];
    if(!fingerprints.length)throw new Error('No SSH host-key fingerprints were returned.');
    if(fingerprints.length===1)document.getElementById('machine-host-fingerprint').value=fingerprints[0];
    message('Observed SSH fingerprint'+(fingerprints.length===1?'':'s')+': '+fingerprints.join(', ')+'. Compare with a trusted console, then paste the matching SHA256 fingerprint before adding the machine.','success');
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}

// The server refuses enrollment by granted admins when it is owner-only; say so
// before someone fills in the form.
let enrollmentBlocked=false;
function renderEnrollmentPolicy(){
  const blocked=Boolean(auth.ownerOnlyEnrollment)&&(auth.access?!auth.access.owner:isGrantedUser());
  if(blocked===enrollmentBlocked)return; // Leave a button alone that is busy.
  enrollmentBlocked=blocked;
  show(document.getElementById('machine-owner-only'),blocked);
  for(const id of ['add-machine','machine-scan-fingerprint'])document.getElementById(id).disabled=blocked;
}

function chooseMachineMode(){
  const native=document.getElementById('machine-mode').value==='android-emulator';
  const name=document.getElementById('machine-name');
  const tags=document.getElementById('machine-tags');
  const privileged=document.getElementById('machine-allow-privileged');
  const button=document.getElementById('add-machine');
  const hint=document.getElementById('machine-mode-help');
  if(native){
    if(name.value.trim()&&!name.value.trim().endsWith('-android'))name.value=name.value.trim()+'-android';
    const existing=tags.value.split(',').map(s=>s.trim()).filter(Boolean);
    if(!existing.includes('android-emulator'))existing.push('android-emulator');
    tags.value=existing.join(', ');
    privileged.checked=false;
    privileged.disabled=true;
    button.textContent='Set up Android KVM agent';
    hint.textContent='Installs a dedicated unprivileged native agent and verified GitHub Actions runner on this machine, without touching its existing Docker agent. Requires Linux x64, KVM, Docker for binary extraction, and sudo during SSH setup. Only trusted private repositories should run here. To run it again on a host that is already set up: disable the host, wait until it has no busy workers, stop its runnerhub-android-agent service and wait until it shows as offline.';
  }else{
    privileged.disabled=false;
    button.textContent='Add machine';
    hint.textContent='SSH is used only for setup. If sudo needs a password, RunnerHub uses the sudo password above or falls back to the SSH password. Publisher support enables privileged per-job Docker-in-Docker sidecars, not host Docker socket access inside workflow jobs.';
  }
}

async function addMachine(){
  const button=document.getElementById('add-machine');
  const body={
    mode:document.getElementById('machine-mode').value,
    address:document.getElementById('machine-address').value.trim(),
    user:document.getElementById('machine-user').value.trim(),
    name:document.getElementById('machine-name').value.trim(),
    tags:document.getElementById('machine-tags').value.split(',').map(x=>x.trim()).filter(Boolean),
    priority:Number(document.getElementById('machine-priority').value||0),
    hostKeyFingerprint:document.getElementById('machine-host-fingerprint').value.trim(),
    password:document.getElementById('machine-password').value,
    sudoPassword:document.getElementById('machine-sudo-password').value,
    privateKey:document.getElementById('machine-private-key').value,
    registryUsername:document.getElementById('machine-registry-username').value.trim(),
    registryPassword:document.getElementById('machine-registry-password').value,
    installDocker:document.getElementById('machine-install-docker').checked,
    allowPrivilegedWorkers:document.getElementById('machine-allow-privileged').checked
  };
  if(!body.address||!body.user||!body.name)return message('Machine address, SSH user, and RunnerHub name are required.','error');
  if(!body.hostKeyFingerprint)return message('Verify and enter the SSH host key fingerprint before adding the machine.','error');
  if(body.mode==='android-emulator'&&body.allowPrivilegedWorkers)return message('Native Android KVM agents cannot enable publisher/DinD privileges.','error');
  if(machineBootstrap?.state==='working')return message('A machine enrollment is already underway. Check its status before retrying.','error');
  button.disabled=true;
  const startedAt=new Date().toISOString();
  setMachineBootstrap('working',{name:body.name,startedAt});
  try{
    const op=await j('/api/v1/hosts/bootstrap-operations',{method:'POST',
      headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    if(!op.id)throw new Error('No enrollment operation ID returned by RunnerHub.');
    // Credentials should not remain in the form after the server has accepted them.
    for(const id of ['machine-password','machine-sudo-password','machine-private-key',
      'machine-registry-password'])document.getElementById(id).value='';
    machineOperation=op;
    setMachineBootstrap('working',{name:op.target||body.name,operationId:op.id,startedAt:op.startedAt});
    message(op.reused?'An enrollment for this machine name is already in progress. Showing the existing operation.':
      'Enrollment accepted; see the stage timeline in Hosts.','success');
    await refreshMachineOperation();
    await refreshRecentOperations();
  }catch(e){
    machineOperation=null;
    setMachineBootstrap('unknown',{name:body.name,startedAt});
    message('Enrollment request not confirmed: '+e.message+'. Verify the host and recent operations before retrying.','error');
  }finally{button.disabled=false}
}
// This action is offered only when GitHub reports completion while the
// RunnerHub worker still says busy. The server independently verifies both.
