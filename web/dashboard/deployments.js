// Dashboard deployments feature. Bundled into a private scope; see docs/DASHBOARD.md.
function guessedAutoPublishRepo(app){
  const repos=(snapshot.repos||[]).filter(repo=>repo?.private===true&&
    /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(String(repo.fullName||'')));
  // A similar app name cannot establish which repository publishes an image.
  const images=new Set((app.images||[]).filter(image=>String(image).endsWith(':latest'))
    .map(image=>String(image).toLowerCase()));
  const matches=repos.filter(repo=>images.has('ghcr.io/'+repo.fullName.toLowerCase()+':latest'));
  return matches.length===1?matches[0].fullName:'';
}

function renderManagedDeployerApps(apps){
  if(!els.deployerAppsList)return;
  deployerAppsLast=apps;
  deployerAppsRenderedWithoutRepos=!snapshot.repos;
  if(!apps.length){
    els.deployerAppsList.innerHTML='<div class="muted">No TrueNAS apps were discovered.</div>';
    return;
  }
  const repositories=(snapshot.repos||[]).filter(repo=>repo?.private===true&&
    /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(String(repo.fullName||'')));
  els.deployerAppsList.innerHTML=apps.map(app=>{
    const name=esc(app.name);
    const isProtected=Boolean(app.protected);
    const isCustomApp=Boolean(app.customApp);
    const enabled=Boolean(app.enabled);
    const deploying=Boolean(app.deploying);
    const automatic=app.automatic||null;
    const repoSelected=automatic?.repository||guessedAutoPublishRepo(app);
    const workflow=automatic?.workflow||'';
    // The registry host is case-insensitive, but tags are not: only an
    // exact :latest is eligible.
    const images=(app.images||[]).filter(image=>/^ghcr\.io\//i.test(String(image||''))&&
      /^[^/]+\/[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+:latest$/.test(String(image||'')));
    const selectedImage=automatic?.image||images.find(image=>image.toLowerCase()==='ghcr.io/'+repoSelected.toLowerCase()+':latest')||'';
    const imageChoices=['<option value="">Choose installed image</option>'].concat(
      images.map(image=>'<option value="'+esc(image)+'" '+
        (image.toLowerCase()===selectedImage.toLowerCase()?'selected':'')+'>'+esc(image)+'</option>')
    ).join('');
    const repoChoices=['<option value="">Choose publishing repository</option>'].concat(
      repositories.map(repo=>'<option value="'+esc(repo.fullName)+'" '+
        (repo.fullName.toLowerCase()===repoSelected.toLowerCase()?'selected':'')+'>'+
        esc(repo.fullName)+'</option>')
    ).join('');
    const lastStatus=automatic?.lastResult?
      '<span class="muted small">Last publishing run: '+esc(automatic.lastResult)+
      (automatic.lastDetail?' · '+esc(automatic.lastDetail):'')+'</span>':'';
    const waitingStatus=automatic?.waiting?
      '<span class="muted small">Automatic redeploy: '+esc(automatic.waiting)+'</span>':'';
    const lastDeploy=app.lastDeployment;
    const deployStatus=lastDeploy?.result?
      '<span class="muted small">Last deployment: '+esc(lastDeploy.result)+
      (lastDeploy.completedAt?' · '+esc(fmtTime(lastDeploy.completedAt)):'')+
      (lastDeploy.detail?' · '+esc(lastDeploy.detail):'')+'</span>':'';
    return '<div class="deployer-app-row">'+
      '<div class="deployer-app-name"><strong>'+name+'</strong>'+
        '<span class="muted small">'+esc(app.state||'Unknown state')+
        (isProtected?' · Managed by existing deployment configuration':'')+'</span>'+
        (app.images?.length?'<span class="muted small">Images: '+esc(app.images.join(', '))+'</span>':'')+
        lastStatus+waitingStatus+deployStatus+
      '</div>'+
      '<div class="deployer-app-actions">'+
        '<label class="check-row"><input type="checkbox" data-deployer-enabled="'+name+'" '+
          (enabled?'checked ':'')+(isProtected||deploying?'disabled ':'')+'aria-label="Enable redeploy for '+name+'">'+
          ' Enable redeploy</label>'+
        '<button type="button" class="secondary compact" data-deployer-redeploy="'+name+'" '+
          ((!enabled||isProtected||deploying)?'disabled':'')+'>'+(deploying?'Deploying…':'Redeploy now')+'</button>'+
      '</div>'+
      ((!enabled||isProtected)?'':
        '<div class="deployer-auto-settings">'+
          '<label class="check-row"><input type="checkbox" data-deployer-auto="'+name+'" '+
            (automatic?'checked':'')+((isCustomApp||automatic)?'':' disabled')+'> Auto-redeploy after successful image publishing</label>'+
          '<div class="deployer-auto-fields">'+
            '<label>Publishing repository<select data-deployer-repo="'+name+'">'+repoChoices+'</select></label>'+
            '<label>Publishing workflow filename<input data-deployer-workflow="'+name+'" value="'+esc(workflow)+'" placeholder="Auto-detect (e.g. publish-image.yml)" autocomplete="off" spellcheck="false"></label>'+
            '<label>Installed image<select data-deployer-image="'+name+'">'+imageChoices+'</select></label>'+
          '</div>'+
          '<div class="muted small">'+(isCustomApp?'When the newest publishing run on main succeeds, TrueNAS pulls this app\'s images (including :latest) and recreates it, like Redeploy now. No GitHub workflow secrets needed.':'Not available for catalog/wizard apps: use manual redeploy instead.')+'</div>'+
        '</div>')+
    '</div>';
  }).join('');
}

async function loadManagedDeployerApps(force=false){
  if(!els.deployerAppsList)return;
  if(deployerAppsBusy){
    // A GET started before a mutation cannot confirm its outcome.
    if(force)deployerAppsReload=true;
    return;
  }
  if(!force&&Date.now()-deployerAppsLastLoaded<30000)return;
  deployerAppsBusy=true;
  if(!deployerAppsLastLoaded)els.deployerAppsList.textContent='Discovering TrueNAS apps…';
  // Discard a response that arrives after sign-out or a credential change.
  const identity=currentDashboardIdentity();
  try{
    const result=await j('/api/v1/deployer/apps');
    if(currentDashboardIdentity()!==identity||deployerAppsReload)return;
    renderManagedDeployerApps(result.apps||[]);
    if(result.publishingWarning)message(String(result.publishingWarning),'error');
    deployerAppsLastLoaded=Date.now();
    deployerAppsError='';
  }catch(e){
    if(currentDashboardIdentity()!==identity||deployerAppsReload)return;
    deployerAppsLast=null;
    deployerAppsError=String(e.message||e);
    els.deployerAppsList.textContent='App discovery unavailable: '+deployerAppsError+
      '. If the standalone deployer is on an older image, update it to the same release as RunnerHub.';
    deployerAppsLastLoaded=Date.now();
  }finally{
    deployerAppsBusy=false;
    if(deployerAppsReload){
      deployerAppsReload=false;
      await loadManagedDeployerApps(true);
    }
  }
}

function maintenanceBanner(maintenance){
  if(!maintenance?.paused)return '';
  return '<div class="resource-note warn"><strong>RunnerHub maintenance active:</strong> new CI jobs are paused; '+esc(String(maintenance.activeWorkers||0))+' active worker(s) remain · '+esc(maintenance.phase||'draining')+
    maintenanceResumeControl(maintenance)+'</div>';
}

// With the redeployer turned off, the page has nothing to offer. The exception is
// paused CI: the only button that resumes it is on this page.
function renderDeployerPageVisibility(disabled,paused){
  show(document.getElementById('deployer-managed'),!disabled);
  show(document.getElementById('deployer-setup'),!disabled);
  const link=document.getElementById('deployments-link');
  const visible=!disabled||paused;
  if(link.classList.contains('hidden')===!visible)return;
  show(link,visible);
  // Leaves the page if it was open, and opens it if the address asks for it.
  if(/^#deployments/.test(location.hash))showPageFromHash();
}

function renderDeployerStatus(status,maintenance={}){
  maintenance=maintenance||{};
  renderDeployerPageVisibility(Boolean(status?.disabled),Boolean(maintenance.paused));
  deployerBootstrapStatus=status||null;
  const outdated=Boolean(status?.outdated??String(status?.detail||'').includes('outdated'));
  show(els.repairDeployer,Boolean(status?.configured&&status.available!==false&&outdated));
  if(!status||status.available===false){
    els.deployerSummary.textContent=maintenance.paused?'Draining CI':status?.disabled?'Turned off':status?.adminOnly?'Admin only':'Unavailable';
    // Paused admissions must stay recoverable even when the deployer
    // bootstrap cannot be read.
    els.deployerStatus.innerHTML=esc(status?.detail||'Deployer bootstrap is unavailable on this RunnerHub instance.')+maintenanceBanner(maintenance);
    if(els.deployerAppsList)els.deployerAppsList.textContent=status?.adminOnly?'Admin access is required.':'Deployer unavailable.';
    return;
  }
  if(!status.configured){
    els.deployerSummary.textContent=maintenance.paused?'Draining CI':'Not configured';
    els.deployerStatus.innerHTML='Standalone redeployer is not installed. Open <strong>Enable automatic redeploy</strong> to install it.'+maintenanceBanner(maintenance);
    if(els.deployerAppsList)els.deployerAppsList.textContent='Install the redeployer to discover apps.';
    return;
  }
  els.deployerSummary.textContent=maintenance.paused?'Draining CI':outdated?'Outdated':status.healthy?'Healthy':'Needs attention';
  els.deployerStatus.innerHTML=
    '<div class="repo-status"><span class="badge'+(status.healthy&&!outdated?'':' warn')+'">'+esc(outdated?'Deployer outdated':status.healthy?'Deployer healthy':'Deployer needs attention')+'</span></div>'+
    '<div class="resource-summary">'+esc(status.deployerApp||'runnerhub-deployer')+' · '+esc(status.deployerUrl||'')+' · target '+esc(status.targetId||'runnerhub')+'</div>'+
    '<div class="muted small">'+esc(status.detail||'')+(status.configuredAt?' · configured '+esc(fmtTime(status.configuredAt)):'')+'</div>'+
    ((status.outdatedReasons||[]).map(reason=>'<div class="muted small">'+esc(reason)+'</div>').join(''))+
    maintenanceBanner(maintenance);
  if(status.healthy)void loadManagedDeployerApps();
  else if(els.deployerAppsList)els.deployerAppsList.textContent=outdated?'Deployer is running but outdated. Repair the standalone deployer first.':'Deployer is not ready. Check its health and capabilities.';
}

function renderDeployerPortHosts(hosts=[]){
  const select=document.getElementById('deployer-port-host');
  if(!select||typeof select.replaceChildren!=='function'||select===document.activeElement)return;
  const previous=select.value;
  const eligible=(hosts||[]).filter(host=>host.provider==='docker'&&
    String(host.state||'').toLowerCase()==='online');
  select.replaceChildren(new Option('Select an online Docker host',''));
  for(const host of eligible){
    const name=host.name||host.id;
    select.add(new Option(name+' · '+host.id,host.id));
  }
  if(eligible.some(host=>host.id===previous))select.value=previous;
  else if(eligible.length===1)select.value=eligible[0].id;
  if(select.value)void checkDeployerPort();
  else{
    if(previous)deployerPortProbeGeneration++;
    deployerPortProbeResult=null;
    document.getElementById('deployer-port-preflight').textContent=eligible.length?
      'Select the TrueNAS Docker host where the redeployer will be installed.':
      'No online Docker host is available for the host-side port check.';
  }
}

// A selected port may legitimately be occupied by the standalone deployer
// during its own upgrade. The server independently revalidates bootstrap
// ownership and checks the TrueNAS custom-app identity before changing it.
function isConfiguredDeployerPortUpgrade(port){
  const status=deployerBootstrapStatus;
  if(!status?.configured||status.deployerApp!=='runnerhub-deployer'||status.targetId!=='runnerhub')return false;
  const endpoint=String(document.getElementById('deployer-endpoint')?.value||'').trim();
  const previous=String(status.deployerUrl||'').trim();
  const newHost=/^wss:\/\/(\[[^\]]+\]|[^/:?#@]+)(?::[0-9]+)?(?:\/|$)/i.exec(endpoint);
  const oldHost=/^http:\/\/(\[[^\]]+\]|[^/:?#@]+):([0-9]+)\/?$/i.exec(previous);
  return Boolean(newHost&&oldHost&&newHost[1].toLowerCase()===oldHost[1].toLowerCase()&&Number(oldHost[2])===port);
}

function suggestedPortText(suggested){
  return Number.isSafeInteger(suggested)&&suggested>0?'Choose another port, e.g. '+suggested+'.':'Choose another port.';
}

// Server-side preflight rejected the port before any TrueNAS app call or
// secret write. Keep the reason next to the port field (not only in the
// transient banner) and leave the rest of the form untouched.
function showDeployerPortConflict(port,error){
  const hostID=document.getElementById('deployer-port-host')?.value||'';
  deployerPortProbeResult={key:hostID+':'+port,status:'occupied'};
  const detail=String(error?.message||'').trim();
  document.getElementById('deployer-port-preflight').textContent=
    (detail?detail.charAt(0).toUpperCase()+detail.slice(1):'Port '+port+' is already occupied. '+suggestedPortText(error?.suggestedPort))+
    ' Nothing was installed and no credentials were changed.';
}

async function checkDeployerPort(force=false){
  const select=document.getElementById('deployer-port-host');
  const portInput=document.getElementById('deployer-port');
  const status=document.getElementById('deployer-port-preflight');
  const hostID=select?.value||'';
  const port=Number(portInput?.value);
  if(!hostID){status.textContent='Select an online Docker host to check the selected port.';return false}
  if(!Number.isInteger(port)||port<1024||port>65535){status.textContent='Choose a port between 1024 and 65535.';return false}
  const key=hostID+':'+port;
  if(!force&&deployerPortProbeResult?.key===key)return deployerPortProbeResult.status==='available'||(deployerPortProbeResult.status==='occupied'&&isConfiguredDeployerPortUpgrade(port));
  const generation=++deployerPortProbeGeneration;
  deployerPortProbeResult={key,status:'checking'};
  status.textContent='Checking port '+port+' on the selected TrueNAS Docker host…';
  try{
    const result=await j('/api/v1/hosts/'+encodeURIComponent(hostID)+'/port-preflight',{
      method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({port})
    });
    if(generation!==deployerPortProbeGeneration)return false;
    if(result.hostId!==hostID||result.port!==port)throw new Error('The host returned a mismatched port-check result.');
    if(result.status!=='available'&&result.status!=='occupied')throw new Error('The host returned an unknown port-check result.');
    deployerPortProbeResult={key,status:result.status};
    const sameAppUpgrade=result.status==='occupied'&&isConfiguredDeployerPortUpgrade(port);
    if(result.status==='available')status.textContent='Port '+port+' is available on '+(select.selectedOptions[0]?.textContent||hostID)+'.';
    else if(sameAppUpgrade)status.textContent='Port '+port+' is occupied by the previously configured deployer. An in-place upgrade is allowed after server-side ownership checks.';
    else status.textContent='Port '+port+' is already occupied on '+(select.selectedOptions[0]?.textContent||hostID)+'. '+suggestedPortText(result.suggestedPort);
    return result.status==='available'||sameAppUpgrade;
  }catch(e){
    if(generation===deployerPortProbeGeneration){
      deployerPortProbeResult={key,status:'error'};
      status.textContent='Could not verify port '+port+' on the selected host: '+e.message;
    }
    return false;
  }
}

async function installDeployer(){
  const button=document.getElementById('install-deployer');
  const body={
    endpoint:document.getElementById('deployer-endpoint').value.trim(),
    port:Number(document.getElementById('deployer-port').value),
    portCheckHostId:document.getElementById('deployer-port-host').value,
    username:document.getElementById('deployer-username').value.trim(),
    apiKey:document.getElementById('deployer-api-key').value.trim(),
    hostDataPath:document.getElementById('deployer-host-data-path').value.trim(),
    runnerHubApp:document.getElementById('deployer-runnerhub-app').value.trim(),
    healthUrl:document.getElementById('deployer-health-url').value.trim(),
    insecureSkipVerify:document.getElementById('deployer-insecure-tls').checked
  };
  if(!body.endpoint||!body.username||!body.apiKey||!body.healthUrl){
    return message('TrueNAS URL, service user, API key, and health URL are required.','error');
  }
  button.disabled=true;
  show(els.deployerTokenResult,false);
  try{
    if(!await checkDeployerPort(true)){
      message('The selected TrueNAS host must confirm a free port or the previously configured deployer port before installation.','error');
      return;
    }
    message('Installing the standalone RunnerHub redeployer on TrueNAS…');
    const result=await j('/api/v1/deployer/install',{
      method:'POST',
      headers:{'content-type':'application/json'},
      body:JSON.stringify(body)
    });
    document.getElementById('deployer-api-key').value='';
    els.deployerWorkflowToken.textContent=result.workflowToken||'';
    show(els.deployerTokenResult,Boolean(result.workflowToken));
    message('Redeployer installed. Save the one-time workflow token as '+(result.workflowSecretName||'RUNNERHUB_DEPLOY_TOKEN')+' before closing this page.','success');
    deployerAppsLastLoaded=0;
    await refresh();
  }catch(e){
    if(e.code==='port_conflict')showDeployerPortConflict(body.port,e);
    message(e.message,'error');
  }finally{
    button.disabled=false;
  }
}

async function repairDeployer(){
  const button=els.repairDeployer;
  if(button.disabled)return;
  button.disabled=true;
  message('Repairing the standalone RunnerHub deployer on TrueNAS…');
  try{
    await j('/api/v1/deployer/repair',{method:'POST'});
    deployerAppsLastLoaded=0;
    await refresh();
    message('Deployer repaired. The existing workflow token still works.','success');
  }catch(e){
    message(e.message,'error');
  }finally{
    button.disabled=false;
  }
}

// Resuming is the manual way out of a self-redeploy that stopped with
// recovery_required. The server classifies the deployer's state: "open"
// allows an ordinary resume; "verify" (recovery_required: TrueNAS may still
// be restarting RunnerHub) and "blocked" (in flight, unknown or unreadable)
// accept only a confirmed force resume. Older servers send no gate.
const maintenanceResumeCopy={
  open:{label:'Resume CI',question:'Resume new CI jobs now?\n\nCheck that RunnerHub is healthy on the intended image first.'},
  verify:{label:'Resume CI after verifying',
    note:'The last self-redeploy needs recovery. Before resuming, check on TrueNAS that the runnerhub app is RUNNING and that its redeploy job has ended, or that none was started.',
    question:'Have you confirmed on TrueNAS that the runnerhub app is RUNNING, and that this attempt\'s redeploy job has ended (or that no redeploy job was started for it)?\n\nResuming while TrueNAS is still restarting RunnerHub admits jobs that will be cut off.'},
  blocked:{label:'Force resume CI',
    question:'A RunnerHub self-redeploy still looks active or its status cannot be read. Have you confirmed that this attempt is over (the deployer finished it, or the deployer was stopped or restarted), that its TrueNAS redeploy job has ended (or that none was started), and that the runnerhub app is RUNNING?\n\nWhile the attempt is still running it may submit the restart at any moment, and a stopped deployer alone is not enough: TrueNAS may still be pulling images and about to restart RunnerHub.'}
};

// An absent gate (older server) keeps the ordinary resume; an unrecognised
// value is treated as needing verification.
function maintenanceResumeGate(value){
  if(value===undefined||value===null||value==='')return 'open';
  return value==='open'||value==='verify'||value==='blocked'?value:'verify';
}

function maintenanceResumeControl(maintenance){
  const generation=String(maintenance.generation||'');
  if(!generation)return '';
  const result=String(maintenance.selfRedeploy?.result||'');
  const gate=maintenanceResumeGate(maintenance.selfRedeploy?.manualResume);
  const copy=maintenanceResumeCopy[gate];
  const note=gate==='blocked'?(result==='unverified'?
    'The deployer self-redeploy status cannot be read.':
    'Self-redeploy in progress ('+result+'); it resumes CI itself when it finishes.'):copy.note;
  const pending=maintenanceResumePending===generation;
  return (note?'<div class="muted small">'+esc(note)+'</div>':'')+
    ' <button type="button" class="secondary compact" data-maintenance-resume="'+esc(generation)+'"'+
    ' data-maintenance-gate="'+gate+'"'+(pending?' disabled':'')+'>'+esc(pending?'Resuming…':copy.label)+'</button>';
}

async function resumeMaintenance(button){
  const generation=button.dataset.maintenanceResume||'';
  if(!generation||button.disabled||maintenanceResumePending)return;
  const gate=maintenanceResumeGate(button.dataset.maintenanceGate);
  if(!window.confirm(maintenanceResumeCopy[gate].question))return;
  const body=gate==='open'?{generation,manual:true}:{generation,manual:true,force:true};
  maintenanceResumePending=generation;
  button.disabled=true;
  button.textContent='Resuming…';
  try{
    await j('/api/v1/maintenance/resume',{
      method:'POST',
      headers:{'content-type':'application/json'},
      body:JSON.stringify(body)
    });
    message('CI admissions resumed.','success');
  }catch(e){
    message((e.code==='self_redeploy_unsettled'?'Not resumed: ':'Could not resume CI: ')+e.message,'error');
  }finally{
    maintenanceResumePending='';
    await refresh().catch(()=>{});
  }
}

async function copyDeployerToken(){
  const token=els.deployerWorkflowToken.textContent.trim();
  if(!token)return;
  try{
    await navigator.clipboard.writeText(token);
    message('Deployment token copied.','success');
  }catch{
    message('Could not access the clipboard. Copy the token manually.','error');
  }
}

