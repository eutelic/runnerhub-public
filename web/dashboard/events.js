// Dashboard events feature. Bundled into a private scope; see docs/DASHBOARD.md.
try{els.token.value=sessionStorage.getItem('runnerhub-token')||''}catch{}
appliedKey=els.token.value;
els.token.addEventListener('input',()=>{keyEditing=true});
els.token.addEventListener('change',applyAPIKey); // Also fires for Enter.
els.token.addEventListener('blur',applyAPIKey);
bind('create','click',createPool);
bind('access-form','submit',event=>{event.preventDefault();void addAccessGrant()});
bind('access-grants','click',event=>{
  const button=event.target.closest('button[data-access-remove]');
  if(button)void removeAccessGrant(button);
});
bind('bulk-select-visible','click',()=>{
  els.repos.querySelectorAll('input[data-bulk-repo]:not(:disabled)').forEach(box=>bulkSelected.add(box.dataset.bulkRepo.toLowerCase()));
  rerenderRepositories();
});
bind('bulk-clear','click',()=>{bulkSelected.clear();rerenderRepositories()});
bind('bulk-connect','click',bulkConnectRepositories);
bind('connect-all-button','click',()=>{void connectAllRepositories()});
document.getElementById('connect-all')?.addEventListener('click',event=>{
  const runnerLabel=event.target.closest('button[data-copy-runner-label]');
  if(runnerLabel)copyRunnerLabel(runnerLabel);
});
bind('machine-scan-fingerprint','click',scanMachineHostKey);
bind('machine-mode','change',chooseMachineMode); bind('add-machine','click',addMachine);
bind('machine-name','input',()=>renderMachineDuplicateWarning());
document.getElementById('machine-operations')?.addEventListener('click',event=>{
  const button=event.target.closest('button[data-operation-view]');
  if(!button)return;
  setMachineBootstrap('unknown',{operationId:button.dataset.operationView,
    name:button.dataset.operationName||'unknown',startedAt:new Date().toISOString()});
  refreshMachineOperation();
});
bind('host-filter','change',()=>{
  if(snapshot.hosts)renderHosts(snapshot.hosts,snapshot.workers||[],
    new Map((snapshot.pools||[]).map(p=>[p.id,p])));
});
document.getElementById('machine-bootstrap-status')?.addEventListener('click',event=>{
  if(!event.target.closest('[data-machine-bootstrap-dismiss]'))return;
  machineBootstrap=null;
  try{sessionStorage.removeItem(MACHINE_BOOTSTRAP_KEY)}catch{}
  renderMachineBootstrap();
});
bind('install-deployer','click',installDeployer);
bind('repair-deployer','click',repairDeployer);
bind('deployer-port-host','change',()=>{deployerPortProbeGeneration++;deployerPortProbeResult=null;void checkDeployerPort()});
bind('deployer-check-port','click',()=>void checkDeployerPort(true));
bind('deployer-port','input',()=>{
  deployerPortProbeGeneration++;
  deployerPortProbeResult=null;
  clearTimeout(deployerPortProbeTimer);
  deployerPortProbeTimer=setTimeout(()=>void checkDeployerPort(),350);
});
bind('copy-deployer-token','click',copyDeployerToken);
bind('refresh-deployer-apps','click',()=>{void loadManagedDeployerApps(true)});
els.deployerAppsList?.addEventListener('change',event=>{
  const select=event.target.closest('select[data-deployer-repo]');
  if(!select)return;
  const imageSelect=select.closest('.deployer-auto-settings')?.querySelector('select[data-deployer-image]');
  if(!imageSelect)return;
  const match='ghcr.io/'+select.value.toLowerCase()+':latest';
  imageSelect.value=[...imageSelect.options].some(option=>option.value.toLowerCase()===match)?match:'';
});
els.deployerAppsList?.addEventListener('change',async event=>{
  const checkbox=event.target.closest('input[data-deployer-auto]');
  if(!checkbox)return;
  const app=checkbox.dataset.deployerAuto;
  const row=checkbox.closest('.deployer-app-row');
  const repository=row?.querySelector('[data-deployer-repo]')?.value||'';
  const workflow=row?.querySelector('[data-deployer-workflow]')?.value.trim()||'';
  const image=row?.querySelector('[data-deployer-image]')?.value||'';
  // A blank workflow lets the server pick the repository's one image-publishing
  // workflow (publish-image.yml, publish-images.yml, ...).
  if(checkbox.checked&&(!repository||!image)){
    checkbox.checked=false;
    message('Choose a GitHub publishing repository and matching installed image for '+app+'.','error');
    return;
  }
  checkbox.disabled=true;
  try{
    const result=await j('/api/v1/deployer/apps/'+encodeURIComponent(app)+'/automatic',{
      method:'POST',headers:{'content-type':'application/json'},
      body:JSON.stringify({enabled:checkbox.checked,repository,workflow,image})
    });
    const used=result?.automatic?.workflow;
    message('Automatic publishing '+(checkbox.checked?'enabled':'disabled')+' for '+app+
      (checkbox.checked&&used?' (workflow '+used+')':'')+'.','success');
  }catch(e){
    message('Could not configure automatic publishing for '+app+': '+e.message,'error');
  }finally{
    await loadManagedDeployerApps(true);
  }
});
els.deployerAppsList?.addEventListener('change',async event=>{
  const checkbox=event.target.closest('input[data-deployer-enabled]');
  if(!checkbox)return;
  const app=checkbox.dataset.deployerEnabled;
  checkbox.disabled=true;
  try{
    await j('/api/v1/deployer/apps/'+encodeURIComponent(app)+'/enabled',{
      method:'POST',headers:{'content-type':'application/json'},
      body:JSON.stringify({enabled:checkbox.checked})
    });
    message(app+(checkbox.checked?' enabled for redeployment.':' disabled for redeployment.'),'success');
  }catch(e){
    message('Could not update '+app+': '+e.message,'error');
  }finally{
    await loadManagedDeployerApps(true);
  }
});
els.deployerAppsList?.addEventListener('click',async event=>{
  const button=event.target.closest('button[data-deployer-redeploy]');
  if(!button)return;
  const app=button.dataset.deployerRedeploy;
  if(!confirm('Pull updated images and redeploy '+app+' on TrueNAS now?'))return;
  button.disabled=true;
  button.textContent='Deploying…';
  try{
    await j('/api/v1/deployer/apps/'+encodeURIComponent(app)+'/redeploy',{method:'POST'});
    message(app+' redeployed successfully.','success');
  }catch(e){
    message('Could not redeploy '+app+': '+e.message,'error');
  }finally{
    await loadManagedDeployerApps(true);
  }
});
els.deployerStatus?.addEventListener('click',event=>{
  const button=event.target.closest('button[data-maintenance-resume]');
  if(button)void resumeMaintenance(button);
});
bind('message-dismiss','click',()=>message(''));
bind('github-queue-refresh','click',()=>{void inspectGitHubQueues()});
bind('history-filter-form','input',markFoldedFilters);
bind('history-filter-form','submit',event=>{
  event.preventDefault();
  historyOffset=0;
  if(!historyDatesAreOrdered())return;
  writeHistoryFiltersToURL();loadHistory();
});
bind('history-reset','click',()=>{
  for(const [,id] of historyQueryFields)document.getElementById(id).value='';
  markFoldedFilters();
  historyOffset=0;writeHistoryFiltersToURL();loadHistory();
});
bind('history-prev','click',()=>{historyOffset=Math.max(0,historyOffset-20);writeHistoryFiltersToURL();loadHistory()});
bind('history-next','click',()=>{historyOffset+=20;writeHistoryFiltersToURL();loadHistory()});
bind('history-copy-link','click',async()=>{
  if(!historyDatesAreOrdered())return;
  writeHistoryFiltersToURL();
  // A share link intentionally contains ONLY history filters, never unrelated
  // URL parameters such as OAuth codes or third-party tracking credentials.
  const shared=new URLSearchParams();
  for(const [key,id] of historyQueryFields){
    const value=document.getElementById(id).value.trim();
    if(value)shared.set('h_'+key,value);
  }
  if(historyOffset)shared.set('h_offset',String(historyOffset));
  const link=location.origin+(location.pathname||'/')+(shared.toString()?'?'+shared:'')+'#activity';
  try{
    await navigator.clipboard.writeText(link);
    message('Investigation link copied. Opening it restores your filters and page.','success');
  }catch{
    message('Clipboard unavailable. No link was copied; enable clipboard access and retry. Do not share the address bar URL because it may contain unrelated sign-in parameters.','error');
  }
});
document.getElementById('smoke-workflow').value=smokeWorkflow;
document.getElementById('fleet-alerts')?.addEventListener('click',event=>{
  const serverButton=event.target.closest('button[data-fleet-alert-server-action]');
  if(serverButton){
    const id=serverButton.dataset.fleetAlertServerId;
    const action=serverButton.dataset.fleetAlertServerAction;
    if(!id||!['acknowledge','mute','unmute'].includes(action))return;
    serverButton.disabled=true;
    void j('/api/v1/fleet-alerts/'+encodeURIComponent(id)+'/'+action,{method:'POST'})
      .then(()=>refresh(true)).catch(error=>{serverButton.disabled=false;message(error.message,'error')});
    return;
  }
});
document.getElementById('alert-delivery')?.addEventListener('click',event=>{
  if(event.target.closest('button[data-alert-delivery-test]'))void sendAlertDeliveryTest();
});
bind('verify-smoke-job','click',verifySmokeJob);
bind('run-onboarding-preflight','click',()=>{void runOnboardingPreflight()});
bind('apply-preflight-pool','click',()=>{void applyOnboardingPreflightPool()});
bind('preflight-profile','change',applyOnboardingPreflightPreset);
for(const id of ['preflight-repo','preflight-label','preflight-isolation','preflight-tags','preflight-os','preflight-arch','preflight-cpu','preflight-memory','preflight-concurrency']){
  bind(id,'input',invalidateOnboardingPreflight);
  bind(id,'change',invalidateOnboardingPreflight);
}
document.getElementById('guided-onboarding-preflight')?.addEventListener('click',event=>{
  const runnerLabel=event.target.closest('button[data-copy-runner-label]');
  if(runnerLabel)copyRunnerLabel(runnerLabel);
});
bind('copy-smoke-workflow','click',copySmokeWorkflow);
const deployerEndpoint=document.getElementById('deployer-endpoint');
const deployerHealth=document.getElementById('deployer-health-url');
if(!deployerEndpoint.value&&location.hostname)deployerEndpoint.value='wss://'+location.hostname+'/api/current';
if(!deployerHealth.value)deployerHealth.value=location.origin.replace(/\/$/,'')+'/healthz';
els.logout.addEventListener('click',logout);
if(els.repoSearch)els.repoSearch.addEventListener('input',rerenderRepositories);
if(els.repoShowPublic){
  let saved=null;
  try{saved=localStorage.getItem('runnerhub-show-public-unsupported')}catch{}
  els.repoShowPublic.checked=saved===null?true:saved==='true';
  els.repoShowPublic.addEventListener('change',()=>{
    try{localStorage.setItem('runnerhub-show-public-unsupported',String(els.repoShowPublic.checked))}catch{}
    rerenderRepositories();
  });
}
els.pools.addEventListener('click',event=>{
  const edit=event.target.closest('button[data-warm-pool]');
  if(edit)editPoolWarmSettings(edit.dataset);
  const weight=event.target.closest('button[data-weight-pool]');
  if(weight)editPoolAdmissionWeight(weight.dataset);
});
els.activeRunners.addEventListener('click',event=>{
  const button=event.target.closest('button[data-worker-reconcile]');
  if(button)reconcileFinishedGitHubWorker(button);
});
bind('lost-release-form','submit',releaseLostWorker);
bind('lost-release-cancel','click',()=>document.getElementById('lost-release').close());
bind('lost-release','cancel',event=>{
  if(document.getElementById('lost-release-submit').disabled)event.preventDefault();
});
els.hosts.addEventListener('click',e=>{
  const release=e.target.closest('button[data-host-release]');
  if(release){reviewLostWorker(release);return}
  const scheduling=e.target.closest('button[data-host-scheduling-toggle]');
  if(scheduling){toggleHostScheduling(scheduling);return}
  const inspectUpdate=e.target.closest('button[data-host-update-status]');
  if(inspectUpdate){inspectHostAgentUpdateOperation(inspectUpdate);return}
  const forceUpdate=e.target.closest('button[data-host-update-force]');
  if(forceUpdate){forceHostAgentUpdate(forceUpdate);return}
  const startUpdate=e.target.closest('button[data-host-update-start]');
  if(startUpdate){startHostAgentUpdate(startUpdate);return}
  const update=e.target.closest('button[data-host-update-check]');
  if(update){checkHostAgentUpdate(update);return}
  const android=e.target.closest('button[data-host-android]');
  if(android){setupHostAndroid(android);return}
  const recover=e.target.closest('button[data-host-recover]');
  if(recover){recoverHost(recover);return}
  const sharedMachine=e.target.closest('button[data-host-shared-machine]');
  if(sharedMachine){assignSharedMachineDomain(sharedMachine);return}
  const archive=e.target.closest('button[data-host-archive]');
  if(archive){archiveOldHost(archive);return}
  const save=e.target.closest('button[data-host-tags]');
  if(save){saveHostTags(save);return}
  const overcommit=e.target.closest('button[data-host-cpu-overcommit]');
  if(overcommit){saveHostCPUOvercommit(overcommit);return}
  const availability=e.target.closest('button[data-host-availability-action]');
  if(availability){saveHostAvailability(availability);return}
  const wakeSettings=e.target.closest('button[data-host-wake-settings]');
  if(wakeSettings){saveHostWakeSettings(wakeSettings);return}
  const sleepSettings=e.target.closest('button[data-host-sleep-settings]');
  if(sleepSettings){saveHostIdleSleep(sleepSettings);return}
  const wake=e.target.closest('button[data-host-wake]');
  if(wake)wakeHost(wake);
});
els.hosts.addEventListener('input',e=>{
  const overcommit=e.target.closest('[data-host-cpu-overcommit-input]');
  if(overcommit){hostCPUOvercommitDrafts.set(overcommit.dataset.hostCpuOvercommitInput,overcommit.value);return}
  const availability=e.target.closest('[data-host-availability-field]');
  if(availability){
    const {hostAvailabilityId:id,hostAvailabilityField:name}=availability.dataset;
    hostAvailabilityDrafts.set(id,{...hostAvailabilityDrafts.get(id),[name]:availability.value});
    return;
  }
  const field=e.target.closest('[data-host-priority-input],[data-host-tag-input],[data-host-placement-domain-input]');
  if(!field)return;
  const id=field.dataset.hostPriorityInput||field.dataset.hostTagInput||field.dataset.hostPlacementDomainInput;
  const priority=els.hosts.querySelector('[data-host-priority-input="'+CSS.escape(id)+'"]');
  const tags=els.hosts.querySelector('[data-host-tag-input="'+CSS.escape(id)+'"]');
  const placementDomain=els.hosts.querySelector('[data-host-placement-domain-input="'+CSS.escape(id)+'"]');
  hostDrafts.set(id,{priority:priority?.value||'0',tags:tags?.value||'',placementDomain:placementDomain?.value||''});
  const save=els.hosts.querySelector('button[data-host-tags="'+CSS.escape(id)+'"]');
  if(save)save.textContent='Save changes';
});
els.activeRunnerFilter?.addEventListener('change',()=>{if(snapshot.workers)renderActiveRunners(snapshot.workers,
  new Map((snapshot.pools||[]).map(p=>[p.id,p])),new Map((snapshot.hosts||[]).map(h=>[h.id,h])),
  new Map((snapshot.progress||[]).map(p=>[p.workerId,p])));});
els.refreshNow?.addEventListener('click',()=>refresh(true));
els.repos.addEventListener('click',e=>{
  const learning=e.target.closest('button[data-learning-reset]');
  if(learning){resetPoolLearning(learning);return}
  const repoLearning=e.target.closest('button[data-repo-learning-reset]');
  if(repoLearning){resetRepositoryLearning(repoLearning);return}
  const vercelCopy=e.target.closest('button[data-vercel-copy]');
  if(vercelCopy){copyVercelWorkflow(vercelCopy);return}
  const vercel=e.target.closest('button[data-vercel-action]');
  if(vercel){saveVercelProfile(vercel);return}
  const emulatorPreset=e.target.closest('button[data-android-emulator-preset]');
  if(emulatorPreset){applyAndroidEmulatorPreset(emulatorPreset);return}
  const windowsPreset=e.target.closest('button[data-windows-native-preset]');
  if(windowsPreset){applyWindowsNativePreset(windowsPreset);return}
  const runnerLabel=e.target.closest('button[data-copy-runner-label]');
  if(runnerLabel){copyRunnerLabel(runnerLabel);return}
  if(e.target.closest('button[data-copy-smoke]')){void copySmokeWorkflow();return}
  const profile=e.target.closest('button[data-profile-action]');
  if(profile){saveRunnerProfile(profile);return}
  const publisher=e.target.closest('button[data-publisher-action]');
  if(publisher){savePublisher(publisher);return}
  const enable=e.target.closest('button[data-enable-runner]');
  if(enable){enableRepositoryRunner(enable);return}
  const button=e.target.closest('button[data-resource-action]');
  if(button)saveRepositoryResources(button);
});
els.repos.addEventListener('change',e=>{
  const bulk=e.target.closest('input[data-bulk-repo]');
  if(bulk){
    const name=bulk.dataset.bulkRepo.toLowerCase();
    if(bulk.checked)bulkSelected.add(name);else bulkSelected.delete(name);
    updateBulkCount();
    return;
  }
  const account=e.target.closest('input[data-repo-account-toggle]');
  if(!account)return;
  setRepoAccountVisibility(account.dataset.repoAccountToggle,account.checked);
  rerenderRepositories();
});
document.getElementById('org-pool-account')?.addEventListener('change',()=>{
  organizationPoolLoadedAccount='';
  if(lastRepoRenderArgs)renderOrganizationPoolSetup(lastRepoRenderArgs[0],lastRepoRenderArgs[1],lastRepoRenderArgs[2],lastRepoRenderArgs[5]);
});
document.getElementById('org-pool-save')?.addEventListener('click',()=>saveOrganizationPool(true));
// The class suggests a label, but never replaces one that somebody typed.
// Going back to "Keep current" brings back the label from before.
let organizationPoolLabelBefore=null;
document.getElementById('org-pool-name')?.addEventListener('change',()=>{organizationPoolLabelBefore=null});
document.getElementById('org-pool-isolation')?.addEventListener('change',e=>{
  const name=document.getElementById('org-pool-name');
  if(!name||!['runnerhub-org','runnerhub-publisher',''].includes(name.value.trim()))return;
  organizationPoolLabelBefore??=name.value;
  name.value=e.target.value?(e.target.value==='container-dind'?'runnerhub-publisher':'runnerhub-org'):organizationPoolLabelBefore;
  if(!e.target.value)organizationPoolLabelBefore=null;
});
for(const id of ['org-pool-account','org-pool-name','org-pool-isolation','org-pool-group','org-pool-concurrency','org-pool-workflows','org-pool-repositories','org-pool-egress']){
  document.getElementById(id)?.addEventListener('input',clearOrganizationMigration);
}
bind('org-pool-migrate-shared','click',()=>previewOrganizationMigration('to-shared'));
bind('org-pool-migrate-dedicated','click',()=>previewOrganizationMigration('to-dedicated'));
bind('org-pool-migration','click',e=>{
  const button=e.target.closest('button[data-org-pool-migrate-apply]');
  if(button)applyOrganizationMigration(button);
});
bind('org-pool-usage-load','click',loadOrganizationPoolUsage);
bind('onboarding-preflight-results','click',e=>{
  const button=e.target.closest('button[data-connection-kind]');
  if(button)chooseConnection(button.dataset.connectionKind);
});
document.getElementById('org-pool-existing')?.addEventListener('click',e=>{
  const button=e.target.closest('button[data-org-pool-toggle]');
  if(button)saveOrganizationPool(!organizationPoolRecords.get(button.dataset.orgPoolToggle)?.scaleSetDisabled,organizationPoolRecords.get(button.dataset.orgPoolToggle));
});

