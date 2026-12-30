// Dashboard repositories feature. Bundled into a private scope; see docs/DASHBOARD.md.
function loadHiddenRepoAccounts(){
  try{
    const value=JSON.parse(localStorage.getItem('runnerhub-hidden-repo-accounts')||'[]');
    return new Set((Array.isArray(value)?value:[]).map(x=>String(x).toLowerCase()).filter(Boolean));
  }catch{return new Set()}
}
function showAllRepoAccounts(){hiddenRepoAccounts.clear();try{localStorage.removeItem('runnerhub-hidden-repo-accounts')}catch{}}
function repoAccountVisible(account){return !hiddenRepoAccounts.has(String(account||'').toLowerCase())}
function setRepoAccountVisibility(account,visible){
  const key=String(account||'').toLowerCase();
  if(!key)return;
  if(visible)hiddenRepoAccounts.delete(key);else hiddenRepoAccounts.add(key);
  try{localStorage.setItem('runnerhub-hidden-repo-accounts',JSON.stringify([...hiddenRepoAccounts].sort()))}catch{}
}
function rerenderRepositories(){if(lastRepoRenderArgs)renderRepos(...lastRepoRenderArgs)}
function updateBulkCount(){
  const count=document.getElementById('bulk-count');
  const button=document.getElementById('bulk-connect');
  if(count)count.textContent=bulkSelected.size+' selected';
  if(button)button.disabled=bulkConnecting||bulkSelected.size===0;
  renderConnectAll();
}
// Network profile inputs shared by every pool form. keepLabel adds a choice for
// forms that do not show the pool they update.
function egressFields(pool,keepLabel='',disabled=''){
  const policy=poolEgressPolicy(pool);
  const allow=(pool?.egressAllow||[]).join(', ');
  const option=(value,label)=>'<option value="'+value+'"'+(!keepLabel&&value===policy?' selected':'')+'>'+esc(label)+'</option>';
  return '<div class="resource-grid" data-egress data-egress-policy="'+esc(keepLabel?'':policy)+'" data-egress-allow="'+esc(allow)+'">'+
      '<label>Network access (admin)<select data-egress-field="policy"'+disabled+'>'+(keepLabel?option('',keepLabel):'')+
        option('open','Open (LAN and internet)')+option('internet-only','Internet only')+'</select></label>'+
      '<label>Internet-only exceptions<input data-egress-field="allow" value="'+esc(allow)+'" placeholder="192.168.1.10:5000, 10.0.5.0/24"'+disabled+'></label>'+
    '</div>'+
    '<div class="resource-note muted">Internet only blocks private networks, the Docker host and all IPv6, except the listed IPv4 addresses, CIDRs or address:port pairs. It needs a Docker host that has verified enforcement and applies to newly created runners.</div>';
}

// Returns only a changed profile: the API reserves this setting for admins, so
// an operator must still be able to save the rest of the form.
function readEgress(panel){
  const box=panel?.querySelector('[data-egress]');
  if(!box)return {};
  const policy=box.querySelector('[data-egress-field="policy"]').value;
  const allow=box.querySelector('[data-egress-field="allow"]').value.split(',').map(x=>x.trim()).filter(Boolean);
  if(!policy)return {};
  if(policy===box.dataset.egressPolicy&&(policy==='open'||allow.join(', ')===box.dataset.egressAllow))return {};
  return policy==='open'?{egressPolicy:policy}:{egressPolicy:policy,egressAllow:allow};
}

// shared is set when an organization pool serves the repository; the form then
// edits that pool, not a dedicated pool that a move left disabled.
function resourceEditor(repo,pool,shared){
  pool=shared||pool;
  const connected=Boolean(pool);
  const cpu=pool?.resources?.cpuMillis?cpuCores(pool.resources.cpuMillis):2.5;
  const memory=pool?.resources?.memoryBytes?gib(pool.resources.memoryBytes):4;
  const max=pool?.maxConcurrency||2;
  const action=connected?'Update settings':'Connect runner';
  const poolAttr=pool?' data-pool-id="'+esc(pool.id)+'"':'';
  return '<details class="repo-config">'+
    '<summary>'+esc(shared?'Configure shared pool resources':connected?'Configure runner resources':'Connect standard runner')+'</summary>'+
    (shared?'<div class="resource-note">These settings belong to the shared pool @'+esc(shared.scope.owner)+' / '+esc(shared.scaleSetName||'runnerhub')+'. A change applies to all '+esc(orgPoolRepositories(shared).length)+' of its repositories and needs the RunnerHub owner.</div>':'')+
    '<div class="resource-grid">'+
      '<label>CPU / runner<input data-field="cpu" type="number" min="0.25" step="0.25" value="'+esc(cpu)+'"></label>'+
      '<label>RAM / runner (GiB)<input data-field="memory" type="number" min="1" step="0.5" value="'+esc(memory)+'"></label>'+
      '<label>Max concurrent<input data-field="concurrency" type="number" min="1" step="1" value="'+esc(max)+'"></label>'+
    '</div>'+
    '<label class="check-row"><input data-field="autotune" type="checkbox"'+(pool?.autoTuneResources?' checked':'')+'> Auto-size CPU/RAM from observed job usage</label>'+
    egressFields(pool)+
    '<div class="resource-note muted">CPU/RAM are worker limits. On verified aggregate-capable Docker hosts, DinD profiles use one total logical-worker budget across the runner, daemon, and nested containers. Unsupported hosts keep a conservative two-envelope fallback. Auto-size uses only compatible telemetry; manual CPU/RAM changes start a fresh learning window. Limits apply to newly created runners.</div>'+
    '<div class="publisher-actions"><button data-resource-action="'+(connected?'update':'connect')+'" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'"'+poolAttr+'>'+esc(action)+'</button>'+
      (connected?'<button class="secondary" data-learning-reset data-pool-id="'+esc(pool.id)+'" data-learning-label="'+(shared?'shared pool':'standard runner')+'">Reset learning</button>':'')+
    '</div>'+
  '</details>';
}

function publisherEditor(repo,pool,status,runtime,hostAvailable,standardConnected){
  const enabled=isPublisherEnabled(pool);
  const missingMapping=pool&&!enabled&&!pool.scaleSetDisabled;
  const cpu=pool?.resources?.cpuMillis?cpuCores(pool.resources.cpuMillis):2.5;
  const memory=pool?.resources?.memoryBytes?gib(pool.resources.memoryBytes):8;
  const disk=pool?.resources?.diskBytes?gib(pool.resources.diskBytes):40;
  const max=pool?.maxConcurrency||2;
  const listener=enabled?(status?.state||'pending'):'disabled';
  const runtimeState=enabled?(runtime?.state||'unknown'):'disabled';
  let badge='<span class="badge neutral">Publisher disabled</span>';
  if(enabled){
    const listenerClass=listener==='ready'?'':' warn';
    const runtimeClass=(runtimeState==='healthy'||runtimeState==='active')?'':' warn';
    badge='<span class="badge'+listenerClass+'">Publisher '+esc(listener)+'</span><span class="badge'+runtimeClass+'">Runtime '+esc(runtimeState)+'</span>';
  }else if(missingMapping){
    badge='<span class="badge warn">Publisher mapping missing</span>';
  }else if(!hostAvailable){
    badge='<span class="badge warn">Publisher unavailable</span>';
  }
  let note='Docker builds, container actions, services, and image publishing use <code>runs-on: runnerhub-publisher</code>. Publisher jobs get a private Docker-in-Docker daemon; the NAS Docker socket is not mounted into workflow jobs.';
  if(!standardConnected)note='Connect the standard runner first, then enable publisher runners for this repository.';
  else if(!hostAvailable&&!enabled)note+=' Enable privileged publisher support in the RunnerHub deployment first (<code>allow-privileged-workers: true</code>).';
  if(missingMapping)note='The publisher has no GitHub App installation mapping. Enable it to restore the mapping or disable it if it is no longer needed. '+note;
  const controls=standardConnected?(hostAvailable||enabled):false;
  const fields='<div class="resource-grid">'+
      '<label>Publisher CPU<input data-publisher-field="cpu" type="number" min="0.25" step="0.25" value="'+esc(cpu)+'"></label>'+
      '<label>Publisher RAM (GiB)<input data-publisher-field="memory" type="number" min="1" step="0.5" value="'+esc(memory)+'"></label>'+
      '<label>Publisher disk (GiB)<input data-publisher-field="disk" type="number" min="1" step="1" value="'+esc(disk)+'"></label>'+
      '<label>Max publishers<input data-publisher-field="concurrency" type="number" min="1" step="1" value="'+esc(max)+'"></label>'+
    '</div>'+
    '<label class="check-row"><input data-publisher-field="autotune" type="checkbox"'+(pool?.autoTuneResources?' checked':'')+'> Auto-size publisher CPU/RAM from observed jobs</label>'+
    egressFields(pool)+
    '<div class="resource-note muted">Max publishers is an upper bound, not a guarantee of runnable capacity. Publisher CPU/RAM is the total budget per logical worker on verified aggregate-capable hosts; unsupported hosts keep the conservative two-envelope reservation. Auto-size learns only from verified aggregate jobs, so legacy per-container samples are not mixed. Each publisher reserves the configured disk on one Docker-in-Docker capable host; set it from measured build usage and available host storage, not just concurrency.</div>';
  const disableButton='<button class="secondary" data-publisher-action="disable" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'">Disable publisher</button>';
  let buttons='';
  if(enabled){
    buttons='<div class="publisher-actions"><button data-publisher-action="update" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'">Save publisher settings</button><button class="secondary" data-learning-reset data-pool-id="'+esc(pool.id)+'" data-learning-label="publisher runner">Reset learning</button>'+disableButton+'</div>';
  }else{
    buttons='<button data-publisher-action="enable" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'"'+(controls?'':' disabled')+'>Enable publisher runner</button>';
    if(missingMapping)buttons='<div class="publisher-actions">'+buttons+disableButton+'</div>';
  }
  return '<details class="repo-config publisher-config">'+
    '<summary>Publisher runner'+(missingMapping?' · Mapping missing':'')+'</summary>'+
    '<div class="repo-status">'+badge+'</div>'+
    '<div class="resource-note">'+note+'</div>'+
    copyRunnerLabelButton('runnerhub-publisher')+fields+buttons+
  '</details>';
}

function vercelProfileEditor(repo,pool,status,runtime,hostAvailable,standardConnected){
  const enabled=Boolean(pool)&&Number(pool.githubInstallationId)>0;
  const listener=enabled?(status?.state||'pending'):'disabled';
  const runtimeState=enabled?(runtime?.state||'unknown'):'disabled';
  let badge='<span class="badge neutral">Vercel runner disabled</span>';
  if(enabled){
    const listenerClass=listener==='ready'?'':' warn';
    const runtimeClass=(runtimeState==='healthy'||runtimeState==='active')?'':' warn';
    badge='<span class="badge'+listenerClass+'">Vercel '+esc(listener)+'</span><span class="badge'+runtimeClass+'">Runtime '+esc(runtimeState)+'</span>';
  }else if(!hostAvailable){
    badge='<span class="badge warn">No online machine tagged '+esc(VERCEL_MACHINE_TAG)+'</span>';
  }
  let note='Runs Vercel CLI deployments on <code>runs-on: '+VERCEL_PROFILE_NAME+'</code> using standard <code>container-trusted</code> isolation. Jobs are restricted to machines tagged <code>'+VERCEL_MACHINE_TAG+'</code>; no Docker socket or privileged worker is used.';
  if(!standardConnected)note='Connect the standard runner first, then enable the Vercel deploy runner.';
  else if(!hostAvailable&&!enabled)note+=' Add the <code>'+VERCEL_MACHINE_TAG+'</code> tag to an online RunnerHub machine first.';
  const canEnable=standardConnected&&(hostAvailable||enabled);
  const required='<div class="resource-note muted"><strong>GitHub configuration:</strong> secret <code>VERCEL_TOKEN</code>; variables <code>VERCEL_ORG_ID</code> and <code>VERCEL_PROJECT_ID</code>. Prefer a protected <code>production</code> Environment. RunnerHub never stores the Vercel token. Vercel CLI is pinned to <code>'+esc(VERCEL_CLI_VERSION)+'</code>.</div>';
  const workflowBlock='<details class="workflow-template"><summary>Copy production workflow</summary>'+required+'<textarea readonly rows="20" spellcheck="false" aria-label="Production workflow">'+esc(vercelWorkflowTemplate)+'</textarea><button class="secondary compact" data-vercel-copy>Copy workflow</button></details>';
  const action=enabled
    ? '<div class="publisher-actions"><button data-vercel-action="enable" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'">Repair / reapply preset</button><button class="secondary" data-learning-reset data-pool-id="'+esc(pool.id)+'" data-learning-label="Vercel deploy runner">Reset learning</button><button class="secondary" data-vercel-action="disable" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'">Disable Vercel runner</button></div>'
    : '<button data-vercel-action="enable" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'"'+(canEnable?'':' disabled')+'>Enable Vercel deploy runner</button>';
  return '<details class="repo-config vercel-config"><summary>Vercel deploy runner</summary><div class="repo-status">'+badge+'</div><div class="resource-note">'+note+'</div><div class="resource-summary">2 CPU · 4 GiB RAM · max 1 · machine tag '+esc(VERCEL_MACHINE_TAG)+'</div>'+action+workflowBlock+'</details>';
}

function copyRunnerLabelButton(label){
  return '<button type="button" class="secondary compact" data-copy-runner-label="'+esc(label)+'">Copy runs-on YAML</button>';
}

async function copyRunnerLabel(button){
  const label=button.dataset.copyRunnerLabel;
  const yaml='runs-on: '+JSON.stringify(label);
  try{
    await navigator.clipboard.writeText(yaml);
    message('Copied '+yaml,'success');
  }catch{
    message('Clipboard unavailable. Copy '+yaml,'error');
  }
}

function runnerProfileEditor(repo,profiles,standardConnected){
  profiles=(profiles||[]).filter(p=>!isVercelProfile(p));
  const active=profiles.filter(p=>Number(p.githubInstallationId)>0);
  const existing=(profiles||[]).map(p=>{
    const tags=Object.keys(p.hostSelector||{}).join(', ')||'—';
    const enabled=Number(p.githubInstallationId)>0;
    const mode=p.isolation==='container-dind'?'Docker-capable':p.isolation==='host-persistent'?'Native host (trusted)':'standard';
    return '<div class="profile-row"><div><code>runs-on: '+esc(p.scaleSetName)+'</code><div class="muted small">machines: '+esc(tags)+' · '+esc(mode)+' · '+esc(cpuCores(p.resources?.cpuMillis))+' CPU · '+esc(gib(p.resources?.memoryBytes))+' GiB · network: '+esc(poolEgressText(p))+'</div></div>'+
      '<div class="publisher-actions">'+copyRunnerLabelButton(p.scaleSetName)+
      (enabled?'<button class="secondary compact" data-learning-reset data-pool-id="'+esc(p.id)+'" data-learning-label="'+esc(p.scaleSetName)+'">Reset learning</button><button class="secondary compact" data-profile-action="disable" data-profile-name="'+esc(p.scaleSetName)+'" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'">Disable</button>':'<span class="badge neutral">disabled</span>')+'</div>'+
    '</div>';
  }).join('');
  const disabled=standardConnected?'':' disabled';
  return '<details class="repo-config profile-config">'+
    '<summary>Custom runner profiles'+(active.length?' ('+active.length+')':'')+'</summary>'+
    '<div class="resource-note muted">Native profiles run workflow code on the host. They are only for trusted private repositories and require a dedicated non-admin agent account. Windows jobs are pinned to system-reported Windows amd64 hosts; this does not provide VM isolation or make public/fork workflows safe.</div>'+
    '<button type="button" class="secondary compact" data-android-emulator-preset'+disabled+'>Fill Android emulator profile</button>'+
    '<button type="button" class="secondary compact" data-windows-native-preset'+disabled+'>Fill Windows MSVC profile</button>'+
    '<div class="resource-note muted">Tags are hard placement constraints. Use host priority for normal scheduling preference; use a custom profile when a workflow must explicitly target a machine class such as <code>runnerhub-fast</code>. Verified aggregate-capable hosts enforce one total CPU/RAM budget per DinD worker; unsupported hosts keep conservative two-envelope reservations. DinD auto-sizing uses only verified aggregate samples.</div>'+
    (existing?'<div class="profile-list">'+existing+'</div>':'')+
    '<div class="resource-grid">'+
      '<label>Profile name<input data-profile-field="name" placeholder="fast"'+disabled+'></label>'+
      '<label>Required machine tags<input data-profile-field="tags" placeholder="fast"'+disabled+'></label>'+
      '<label>Mode<select data-profile-field="isolation"'+disabled+'><option value="container-trusted">Standard</option><option value="container-dind">Docker-capable</option><option value="host-persistent">Native host (trusted only)</option></select></label>'+
      '<label>CPU / runner<input data-profile-field="cpu" type="number" min="0.25" step="0.25" value="2.5"'+disabled+'></label>'+
      '<label>RAM / runner (GiB)<input data-profile-field="memory" type="number" min="1" step="0.5" value="4"'+disabled+'></label>'+
      '<label>Max concurrent<input data-profile-field="concurrency" type="number" min="1" step="1" value="2"'+disabled+'></label>'+
    '</div>'+
    '<label class="check-row"><input data-profile-field="autotune" type="checkbox"'+disabled+'> Auto-size CPU/RAM from observed jobs</label>'+
    egressFields(null,'Keep current (new profile: open)',disabled)+
    '<button data-profile-action="enable" data-repo="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'"'+disabled+'>Create / update profile</button>'+
  '</details>';
}

function canConnectRepository(repo){
  return repo?.private&&!repo.archived&&Number(repo.installationId)>0;
}

// GitHub leaves out repositories that the App or the signed-in person cannot
// reach. An enabled pool for one waits for jobs that never come.
function unreachableRepositories(repos,pools){
  const listed=new Set(repos.map(r=>r.fullName.toLowerCase()));
  const missing=new Map();
  for(const p of pools||[]){
    if(p.scope?.kind!=='repository'||p.scaleSetDisabled)continue;
    const fullName=p.scope.owner+'/'+p.scope.repository;
    if(!listed.has(fullName.toLowerCase()))missing.set(fullName.toLowerCase(),{fullName,private:true,account:p.scope.owner});
  }
  return [...missing.values()];
}

function renderRepos(repos,pools,statuses,runtimeHealth,hosts,installations){
  lastRepoRenderArgs=[repos,pools,statuses,runtimeHealth,hosts,installations];
  renderOrganizationPoolSetup(repos,pools,statuses,installations);
  repos=[...repos,...unreachableRepositories(repos,pools)];
  const poolsByRepo=new Map();
  (pools||[]).filter(p=>p.scope?.kind==='repository').forEach(p=>{
    const key=(p.scope.owner+'/'+p.scope.repository).toLowerCase();
    const entry=poolsByRepo.get(key)||{standard:null,publisher:null,profiles:[]};
    if(isPublisherPool(p))entry.publisher=p;
    else if(isStandardPool(p))entry.standard=p;
    else entry.profiles.push(p);
    poolsByRepo.set(key,entry);
  });
  // null statuses, hosts or installations never loaded: claim nothing about them.
  const statusByPool=statuses===null?{get:()=>({state:'unknown'})}:new Map((statuses||[]).map(s=>[s.poolId,s]));
  const runtimeByPool=new Map((runtimeHealth||[]).map(s=>[s.poolId,s]));
  const publisherHostAvailable=hosts===null||(hosts||[]).some(h=>h.state==='online'&&h.tags?.['isolation.container-dind']==='true');
  const vercelHostAvailable=hosts===null||(hosts||[]).some(h=>h.state==='online'&&String((h.tags||{})[VERCEL_MACHINE_TAG]||'').toLowerCase()==='true');
  const installationByAccount=new Map((installations||[]).map(x=>[String(x.account||'').toLowerCase(),x]));
  const hasPersonalInstallation=(installations||[]).some(x=>String(x.accountType||'').toLowerCase()==='user');
  const installedAccountText=installations===null?'Account list could not be loaded':(installations||[]).length
    ? (installations||[]).map(x=>'@'+String(x.account||'')+' · '+(String(x.accountType||'').toLowerCase()==='user'?'personal':'organization')).join(' · ')
    : 'No GitHub App installations detected.';
  const accountNames=[...new Set([
    ...(installations||[]).map(x=>String(x.account||'')).filter(Boolean),
    ...(repos||[]).map(x=>String(x.account||x.fullName?.split('/')[0]||'')).filter(Boolean)
  ])].sort((a,b)=>a.toLowerCase().localeCompare(b.toLowerCase()));
  const accountToggles=accountNames.length
    ? '<div class="repo-account-filters"><span class="muted small">Visible accounts</span>'+accountNames.map(account=>
        '<label class="repo-filter-chip"><input type="checkbox" data-repo-account-toggle="'+esc(account)+'"'+(repoAccountVisible(account)?' checked':'')+'> @'+esc(account)+'</label>'
      ).join('')+'</div>'
    : '';
  const accountHint='<div class="repo-account-summary"><div><strong>GitHub App accounts</strong><div class="muted small">'+esc(installedAccountText)+'</div>'+accountToggles+'</div>'+
    (installations!==null&&!hasPersonalInstallation?'<a class="button secondary compact" href="/auth/github/install">Add personal account</a>':'')+
    '</div>';

  if(!repos.length){
    els.repos.innerHTML=accountHint+'<div class="empty">No repositories are available through the installed GitHub App accounts. Use <strong>Add / manage accounts</strong> to install RunnerHub on your personal account or grant repository access.</div>';
    return;
  }

  const sorted=[...repos].sort((a,b)=>{
    const aa=String(a.account||a.fullName?.split('/')[0]||'').toLowerCase();
    const ba=String(b.account||b.fullName?.split('/')[0]||'').toLowerCase();
    if(aa!==ba)return aa.localeCompare(ba);
    const ac=poolsByRepo.get(a.fullName.toLowerCase())?.standard?1:0;
    const bc=poolsByRepo.get(b.fullName.toLowerCase())?.standard?1:0;
    if(ac!==bc)return bc-ac;
    return a.fullName.localeCompare(b.fullName);
  });
  const search=String(els.repoSearch?.value||'').trim().toLowerCase();
  const showPublicUnsupported=els.repoShowPublic?.checked??true;
  const visibleRepos=sorted.filter(repo=>{
    const account=String(repo.account||repo.fullName?.split('/')[0]||'unknown');
    if(!repoAccountVisible(account))return false;
    const entry=poolsByRepo.get(repo.fullName.toLowerCase())||{standard:null};
    if(!showPublicUnsupported&&!repo.private&&!entry.standard)return false;
    if(!search)return true;
    const disabled=entry.standard?.scaleSetDisabled&&!orgPoolCovering(repo,pools);
    const haystack=[
      repo.fullName,account,repo.defaultBranch,
      repo.private?'private':'public',
      repo.archived?'archived':repo.private&&!canConnectRepository(repo)?'not listed':disabled?'disabled':entry.standard?'connected':(!repo.private?'unsupported':'not connected')
    ].join(' ').toLowerCase();
    return haystack.includes(search);
  });

  function renderRepoCard(repo){
    const entry=poolsByRepo.get(repo.fullName.toLowerCase())||{standard:null,publisher:null,profiles:[]};
    const pool=entry.standard;
    const publisher=entry.publisher;
    const vercelProfile=entry.profiles.find(isVercelProfile)||null;
    const status=pool?statusByPool.get(pool.id):null;
    const runtime=pool?runtimeByPool.get(pool.id):null;
    const publisherStatus=publisher?statusByPool.get(publisher.id):null;
    const publisherRuntime=publisher?runtimeByPool.get(publisher.id):null;
    const vercelStatus=vercelProfile?statusByPool.get(vercelProfile.id):null;
    const vercelRuntime=vercelProfile?runtimeByPool.get(vercelProfile.id):null;
    const privacy=repo.private?'Private':'Public';
    const canConnect=canConnectRepository(repo);
    const learningPoolIds=[pool,publisher,...entry.profiles].filter(Boolean).map(p=>p.id);
    let statusHtml='';
    let detail=pool?'<div class="resource-summary">'+esc(cpuCores(pool.resources?.cpuMillis))+' CPU · '+esc(gib(pool.resources?.memoryBytes))+' GiB RAM · max '+esc(pool.maxConcurrency)+'</div>':'';

    const covering=orgPoolCovering(repo,pools);
    const shared=covering&&(!pool||pool.scaleSetDisabled)?covering:null;
    const sharedPublisher=!publisher||publisher.scaleSetDisabled?(pools||[]).find(p=>p?.scope?.kind==='organization'&&!p.scaleSetDisabled&&isPublisherPool(p)&&
      orgPoolRepositories(p).some(x=>x.toLowerCase()===String(repo.fullName).toLowerCase())):null;
    if(repo.private&&!repo.archived&&!canConnect){
      // GitHub answers for the App and the signed-in person together. A ready
      // listener shows that the App still reaches the repository.
      const working=[pool,publisher,...entry.profiles].some(p=>p&&!p.scaleSetDisabled&&statusByPool.get(p.id)?.state==='ready');
      return '<article class="repo" aria-label="'+esc(repo.fullName)+'"><div class="repo-row">'+
        '<div class="repo-title"><div class="repo-name">'+esc(repo.fullName)+'</div></div>'+
        '<div class="repo-status"><span class="badge '+(working||statuses===null?'neutral':'warn')+'">Not listed by GitHub</span></div>'+detail+
        '<div class="resource-note muted">'+(working
          ?'Your GitHub account may not have access to this repository. Its runners are connected and can still take jobs.'
          :'Your GitHub account may not have access to this repository, or it was removed from the GitHub App, renamed or deleted. If it should run jobs here, use <strong>Add / manage accounts</strong> to check the App\'s access.')+'</div>'+
        '</div></article>';
    }
    if(repo.archived){
      statusHtml='<div class="repo-status"><span class="badge neutral">Archived</span></div>'+
        '<div class="resource-note muted">Unarchive this repository on GitHub to run workflows.</div>';
    }else if(shared){
      const listener=statusByPool.get(shared.id)?.state||'pending';
      statusHtml='<div class="repo-status"><span class="badge'+(listener==='ready'?'':' warn')+'">Shared pool · listener '+esc(listener)+'</span></div>';
      detail='<div class="resource-summary">Served by @'+esc(shared.scope.owner)+' / '+esc(shared.scaleSetName)+'</div>';
    }else if(pool?.scaleSetDisabled){
      statusHtml='<div class="repo-status"><span class="badge warn">Standard runner disabled</span>'+
        (canConnect
          ?'<button type="button" class="secondary compact" data-enable-runner="'+esc(repo.fullName)+'" data-installation="'+esc(repo.installationId)+'">Enable runner</button>'
          :'')+'</div>';
    }else if(pool){
      const listener=status?.state||'pending';
      const runtimeState=runtime?.state||'unknown';
      const listenerClass=listener==='ready'?'':' warn';
      const listenerText=listener==='ready'?'Listener ready':'Listener '+listener;
      let runtimeClass=' warn';
      let runtimeText='Runtime unverified';
      if(runtimeState==='healthy'){runtimeClass='';runtimeText='Runtime healthy'}
      else if(runtimeState==='active'){runtimeClass='';runtimeText='Runtime active'}
      else if(runtimeState==='degraded'){runtimeClass=' warn';runtimeText='Runtime degraded'}
      statusHtml='<div class="repo-status"><span class="badge'+listenerClass+'">'+esc(listenerText)+'</span><span class="badge'+runtimeClass+'">'+esc(runtimeText)+'</span></div>';
      if(status?.detail&&listener!=='ready')detail+='<div class="runtime-detail muted">'+esc(status.detail)+'</div>';
      if(runtimeState==='degraded'&&runtime?.lastFailureReason)detail+='<div class="runtime-detail muted">Last failure: '+esc(runtime.lastFailureReason)+'</div>';
    }else if(!repo.private){
      statusHtml='<div class="repo-status"><span class="badge warn">Public unsupported</span></div>';
    }else{
      statusHtml='<div class="repo-status"><span class="badge neutral">Not connected</span></div>';
    }

    const connected=canConnect&&(shared||pool&&!pool.scaleSetDisabled);
    return '<article class="repo'+(connected?' connected':'')+'" aria-label="'+esc(repo.fullName)+'">'+
      '<div class="repo-row">'+
        '<div class="repo-title"><div><div class="repo-name">'+esc(repo.fullName)+'</div><div class="repo-meta muted">'+esc(privacy)+' · '+esc(repo.defaultBranch||'')+'</div></div>'+
        (canConnect?'<label class="check-row repo-bulk-select" title="Select for bulk onboarding"><input type="checkbox" data-bulk-repo="'+esc(repo.fullName)+'" aria-label="Select '+esc(repo.fullName)+' for bulk onboarding"'+(bulkSelected.has(repo.fullName.toLowerCase())?' checked':'')+'> Select</label>':'')+
        '</div>'+
        statusHtml+detail+
        (smokeWorkflowReady(repo,pools)?'<div class="repo-next-step">'+addSmokeWorkflowLink(repo,'card')+
          '<button type="button" class="secondary compact" data-copy-smoke data-focus-key="'+esc('copy:'+repo.fullName)+'">Copy smoke workflow</button>'+
          '<div class="muted small">'+(smokeWorkflowURL(repo)
            ?'Commit the file on GitHub to '+esc(repo.defaultBranch)+', then run it from the Actions tab.'
            :'Default branch unknown. Copy the workflow and add it on GitHub as .github/workflows/runnerhub-smoke.yml.')+'</div></div>':'')+
      '</div>'+
      (canConnect?resourceEditor(repo,pool,shared):'')+
      // Every additional runner class requires the standard runner first. Show
      // them once it exists (or when one is already configured) rather than as
      // a stack of disabled panels on a not-yet-connected repository.
      (repo.private&&sharedPublisher?'<div class="resource-note">Publisher jobs use the shared pool @'+esc(sharedPublisher.scope.owner)+' / '+esc(sharedPublisher.scaleSetName)+'. Change it under <strong>Shared organization runner pool</strong>. The CPU, RAM and disk of an existing shared publisher can only be changed through the API.</div>'
        :repo.private&&(pool||publisher)?publisherEditor(repo,publisher,publisherStatus,publisherRuntime,publisherHostAvailable,Boolean(pool)):'')+
      (repo.private&&(pool||entry.profiles.some(p=>!isVercelProfile(p)))?runnerProfileEditor(repo,entry.profiles,Boolean(pool)):'')+
      (repo.private&&(pool||vercelProfile)?vercelProfileEditor(repo,vercelProfile,vercelStatus,vercelRuntime,vercelHostAvailable,Boolean(pool)):'')+
      (canConnect&&!pool?'<div class="resource-note muted">Publisher, Vercel and custom runner profiles become available after the standard runner is connected.</div>':'')+
      // Resetting learned sizing is maintenance, not the card's main action.
      (learningPoolIds.length?'<div class="repo-maintenance"><button class="secondary compact" data-repo-learning-reset="'+esc(learningPoolIds.join(','))+'" data-repo-name="'+esc(repo.fullName)+'">Reset all learning</button></div>':'')+
      '</article>';
  }

  const grouped=new Map();
  for(const repo of visibleRepos){
    const account=String(repo.account||repo.fullName?.split('/')[0]||'unknown');
    const key=account.toLowerCase();
    const group=grouped.get(key)||{account,repos:[]};
    group.repos.push(repo);
    grouped.set(key,group);
  }

  const groups=[...grouped.values()].map(group=>{
    const installation=installationByAccount.get(group.account.toLowerCase());
    const accountType=String(installation?.accountType||group.repos[0]?.accountType||'').toLowerCase();
    const label=accountType==='user'?'Personal account':accountType==='organization'?'Organization':'GitHub account';
    return '<section class="repo-account-group">'+
      '<div class="repo-account-head"><div><h3>@'+esc(group.account)+'</h3><div class="muted small">'+esc(label)+' · '+group.repos.length+' visible repositor'+(group.repos.length===1?'y':'ies')+'</div></div></div>'+
      '<div class="repo-account-grid">'+group.repos.map(renderRepoCard).join('')+'</div>'+
      '</section>';
  }).join('');

  const count='<div class="repo-filter-summary muted small">Showing '+visibleRepos.length+' of '+repos.length+' repositories</div>';
  const empty=visibleRepos.length?'':'<div class="empty">No repositories match the current search and visibility filters.</div>';
  replacePreservingFocus(els.repos,accountHint+count+groups+empty);
  updateBulkCount();
}

function renderOrganizationPoolSetup(repos,pools,statuses,installations){
  const accountSelect=document.getElementById('org-pool-account');
  const groupSelect=document.getElementById('org-pool-group');
  const repoSelect=document.getElementById('org-pool-repositories');
  const existing=document.getElementById('org-pool-existing');
  if(!accountSelect||!groupSelect||!repoSelect||!existing)return;
  organizationPoolInstallations=(installations||[]).filter(x=>String(x.accountType||'').toLowerCase()==='organization');
  organizationPoolRepositories=(repos||[]).filter(x=>String(x.accountType||'').toLowerCase()==='organization'&&x.private);
  const egress=document.getElementById('org-pool-egress');
  if(egress&&!egress.innerHTML)egress.innerHTML=egressFields(null,'Keep current (new pool: open)');
  organizationPoolRecords=new Map((pools||[]).filter(p=>p.scope?.kind==='organization').map(p=>[p.id,p]));
  const selected=accountSelect.value||organizationPoolInstallations[0]?.account||'';
  accountSelect.innerHTML=organizationPoolInstallations.map(x=>'<option value="'+esc(x.account)+'" data-installation="'+esc(x.id)+'">@'+esc(x.account)+'</option>').join('');
  if(organizationPoolInstallations.some(x=>String(x.account).toLowerCase()===String(selected).toLowerCase()))accountSelect.value=selected;
  else accountSelect.selectedIndex=0;
  const org=accountSelect.value;
  const installation=organizationPoolInstallations.find(x=>String(x.account).toLowerCase()===String(org).toLowerCase());
  const allowed=organizationPoolRepositories.filter(x=>String(x.account||x.fullName?.split('/')[0]||'').toLowerCase()===String(org).toLowerCase()&&Number(x.installationId)===Number(installation?.id));
  const prior=new Set([...(repoSelect.selectedOptions||[])].map(x=>x.value.toLowerCase()));
  repoSelect.innerHTML=allowed.map(x=>'<option value="'+esc(x.fullName)+'"'+(prior.has(String(x.fullName).toLowerCase())?' selected':'')+'>'+esc(x.fullName)+'</option>').join('');
  if(!allowed.length)repoSelect.innerHTML='<option disabled>No private repositories are available in this installation</option>';
  if(!organizationPoolLoadedAccount||organizationPoolLoadedAccount.toLowerCase()!==String(org).toLowerCase()){
    organizationPoolLoadedAccount=String(org||'');
    groupSelect.disabled=true;
    groupSelect.innerHTML='<option value="">Loading restricted groups…</option>';
    if(org)loadOrganizationRunnerGroups();
    else groupSelect.innerHTML='<option value="">Install RunnerHub on an organization first</option>';
  }
  const statusByPool=new Map((statuses||[]).map(s=>[s.poolId,s]));
  const configured=[...organizationPoolRecords.values()].map(p=>{
    const status=statusByPool.get(p.id)?.state||'unknown';
    const action=p.scaleSetDisabled?'Enable':'Disable';
    return '<div class="profile-row"><div><strong>@'+esc(p.scope.owner)+' / '+esc(p.scaleSetName||'runnerhub')+'</strong><div class="muted small">'+esc((p.allowedRepositories||[]).length)+' private repositories · group '+esc(p.runnerGroupId)+' · network: '+esc(poolEgressText(p))+' · '+esc(status)+'</div></div><button type="button" class="secondary compact" data-org-pool-toggle="'+esc(p.id)+'">'+action+'</button></div>';
  }).join('');
  existing.innerHTML=configured||'<div class="muted small">No shared organization pools configured.</div>';
}

async function loadOrganizationRunnerGroups(){
  const account=document.getElementById('org-pool-account')?.value||'';
  const select=document.getElementById('org-pool-group');
  if(!select)return;
  if(!account){select.disabled=true;select.innerHTML='<option value="">Choose an organization first</option>';return}
  select.disabled=true;
  try{
    const groups=await j('/api/v1/github/runner-groups?org='+encodeURIComponent(account));
    const safe=(groups||[]).filter(g=>String(g.visibility).toLowerCase()==='selected'&&!g.allows_public_repositories);
    // Nothing is preselected: saving an existing pool must not move it to another group.
    select.innerHTML=safe.length?'<option value="">Keep current (new pool: choose one)</option>'+
      safe.map(g=>'<option value="'+esc(g.id)+'">'+esc(g.name)+' · selected repositories only</option>').join('')
      :'<option value="">No restricted runner groups available</option>';
    select.disabled=!safe.length;
  }catch(e){if(String(organizationPoolLoadedAccount).toLowerCase()===String(account).toLowerCase())organizationPoolLoadedAccount='';select.innerHTML='<option value="">Could not verify organization runner groups</option>';message(e.message,'error')}
}

function organizationPoolByLabel(account,label){
  return [...organizationPoolRecords.values()].find(p=>String(p.scope.owner).toLowerCase()===String(account||'').toLowerCase()&&
    String(p.scaleSetName||'').toLowerCase()===String(label).toLowerCase());
}

async function saveOrganizationPool(enabled,pool){
  const status=document.getElementById('org-pool-status');
  const account=document.getElementById('org-pool-account');
  const installation=organizationPoolInstallations.find(x=>String(x.account).toLowerCase()===String(account?.value||'').toLowerCase());
  const repositories=pool?(pool.allowedRepositories||[]):[...document.getElementById('org-pool-repositories').selectedOptions].filter(x=>!x.disabled&&x.value).map(x=>x.value);
  const label=pool?.scaleSetName||document.getElementById('org-pool-name').value.trim()||'runnerhub-org';
  // Everything that is left out keeps its value. A page that is out of date must
  // not undo other changes, so enabling and disabling send no settings at all.
  const body={
    organization:pool?.scope?.owner||account?.value||'',
    installationId:Number(pool?.githubInstallationId||installation?.id),
    scaleSetName:label,
    allowedRepositories:repositories,
    enabled
  };
  if(!pool){
    const workflows=document.getElementById('org-pool-workflows').value.split(',').map(x=>x.trim()).filter(Boolean);
    const concurrency=Number(document.getElementById('org-pool-concurrency').value);
    const runnerGroupId=Number(document.getElementById('org-pool-group').value);
    if(workflows.length)body.allowedWorkflows=workflows;
    if(concurrency)body.maxConcurrency=concurrency;
    if(runnerGroupId)body.runnerGroupId=runnerGroupId;
    const isolation=document.getElementById('org-pool-isolation').value;
    if(isolation)body.isolation=isolation;
    Object.assign(body,readEgress(document.getElementById('org-pool-egress')));
  }
  const known=pool||organizationPoolByLabel(account?.value,label);
  if(!body.organization||!body.installationId||!(known||body.runnerGroupId)||!body.allowedRepositories.length){
    if(status)status.textContent='Choose an organization, restricted runner group, and at least one private repository.';
    return;
  }
  const button=document.getElementById('org-pool-save');if(button)button.disabled=true;
  try{
    const saved=await j('/api/v1/github/organization-pools',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    const kept=!pool&&!body.allowedWorkflows&&saved?.allowedWorkflows?.length;
    if(status)status.textContent=enabled?'Shared organization pool saved. Wait for listener readiness, then run a real smoke workflow.'+
      (kept?' The pool is still limited to '+kept+' workflow(s), because a blank field keeps the limit.':'')+(saved?.notice?' '+saved.notice+'.':''):'Shared organization listener disabled; active jobs can drain.';
    await refresh();
  }catch(e){if(status)status.textContent=e.message}
  finally{if(button)button.disabled=false}
}
// Fills in the shared pool form for a repository chosen in the preflight.
function prefillOrganizationPool(repository,option){
  const setup=document.getElementById('organization-pool-setup');
  const account=document.getElementById('org-pool-account');
  const owner=String(repository||'').split('/')[0].toLowerCase();
  const installation=organizationPoolInstallations.find(x=>String(x.account).toLowerCase()===owner);
  if(!installation)return message('Install the RunnerHub GitHub App on the organization first.','error');
  if(String(account.value).toLowerCase()!==owner){
    account.value=installation.account;
    organizationPoolLoadedAccount='';
    if(lastRepoRenderArgs)renderOrganizationPoolSetup(lastRepoRenderArgs[0],lastRepoRenderArgs[1],lastRepoRenderArgs[2],lastRepoRenderArgs[5]);
  }
  document.getElementById('org-pool-isolation').value=option.poolId?'':option.kind==='shared-publisher'?'container-dind':'container-trusted';
  document.getElementById('org-pool-name').value=option.label;
  organizationPoolLabelBefore=null;
  for(const entry of document.getElementById('org-pool-repositories').options||[]){
    entry.selected=entry.value.toLowerCase()===String(repository).toLowerCase();
  }
  clearOrganizationMigration();
  if(setup)setup.open=true;
  setup?.scrollIntoView?.({block:'start'});
  message(option.poolId?'Shared pool '+option.poolName+' selected. Preview the move to add '+repository+'.'
    :'Choose a runner group, then preview the move to create the shared pool.');
}

function selectedOrganizationRepositories(){
  return [...(document.getElementById('org-pool-repositories').selectedOptions||[])].filter(x=>!x.disabled&&x.value).map(x=>x.value);
}

let organizationMigration=null;
let organizationMigrationGeneration=0;
function clearOrganizationMigration(){
  organizationMigration=null;
  organizationMigrationGeneration++;
  const output=document.getElementById('org-pool-migration');
  if(output)output.innerHTML='';
}

// An existing pool is named by ID and keeps its own settings; the form's
// settings apply only when the migration creates the pool.
function organizationMigrationRequest(direction){
  const account=String(document.getElementById('org-pool-account').value||'');
  const label=document.getElementById('org-pool-name').value.trim()||'runnerhub-org';
  const repositories=selectedOrganizationRepositories();
  if(!account||!repositories.length)throw new Error('Choose an organization and at least one private repository.');
  const existing=organizationPoolByLabel(account,label);
  if(existing)return {direction,poolId:existing.id,repositories};
  if(direction!=='to-shared')throw new Error('No shared pool with this label exists in @'+account+'.');
  const installation=organizationPoolInstallations.find(x=>String(x.account).toLowerCase()===account.toLowerCase());
  const runnerGroupId=Number(document.getElementById('org-pool-group').value);
  if(!runnerGroupId)throw new Error('Choose a restricted runner group for the new shared pool.');
  return {direction,repositories,pool:{
    organization:account,installationId:Number(installation?.id),runnerGroupId,scaleSetName:label,allowedRepositories:repositories,
    allowedWorkflows:document.getElementById('org-pool-workflows').value.split(',').map(x=>x.trim()).filter(Boolean),
    maxConcurrency:Number(document.getElementById('org-pool-concurrency').value||2),
    isolation:document.getElementById('org-pool-isolation').value||'container-trusted',
    ...readEgress(document.getElementById('org-pool-egress'))
  }};
}

// Lists the settings the shared pool really uses. For an existing pool the
// form's values are not applied, so each one that differs is marked.
// allowed is the workflow limit in effect, which GitHub's runner group can set
// without the pool listing it; null means unknown.
function organizationMigrationSettings(pool,allowed,existing){
  const value=id=>document.getElementById(id)?.value||'';
  const network=readEgress(document.getElementById('org-pool-egress'));
  const groups=[...(document.getElementById('org-pool-group')?.options||[])];
  const group=id=>groups.find(x=>String(x.value)===String(id))?.textContent||(Number(id)?'group '+id:'none');
  const workflows=list=>[...(list||[])].map(x=>x.toLowerCase()).sort().join(', ')||'all';
  // The form sets the pool's own list, not the one on GitHub. Blank keeps it.
  const listed=value('org-pool-workflows').split(',').map(x=>x.trim()).filter(Boolean);
  const isolation=x=>x==='container-dind'?'Restricted shared publisher':x==='container-trusted'?'Shared standard':x;
  const rows=[
    ['Network access',poolEgressText(pool),network.egressPolicy?poolEgressText(network):null],
    ['Max concurrent runners',String(pool.maxConcurrency),value('org-pool-concurrency')],
    ['Allowed workflows',!allowed?'unknown, GitHub could not be checked':workflows(allowed)+(allowed.length&&!pool.allowedWorkflows?.length?' (set on the GitHub runner group)':''),
      !listed.length||workflows(listed)===workflows(pool.allowedWorkflows)?null:workflows(listed)],
    ['Runner group',group(pool.runnerGroupId),value('org-pool-group')?group(value('org-pool-group')):null],
    ['Workload class',isolation(pool.isolation),isolation(value('org-pool-isolation'))],
    ['Size per runner',cpuCores(pool.resources?.cpuMillis)+' CPU · '+gib(pool.resources?.memoryBytes)+' GiB RAM · '+
      (pool.resources?.diskBytes?gib(pool.resources.diskBytes)+' GiB disk':'no disk limit')+(pool.resources?.gpus?' · '+pool.resources.gpus+' GPU':'')+(pool.autoTuneResources?' · sized automatically':''),null],
    ['Warm runners',pool.minIdle||pool.adaptiveWarmMax?(pool.adaptiveWarmMax?'adaptive, 0 to '+pool.adaptiveWarmMax+' (minimum idle '+pool.minIdle+')':pool.minIdle)+' for up to '+(pool.maxIdleAgeSeconds||1800)+' s':'none',null],
    ['Runners per turn',String(pool.admissionWeight||1),null],
    ['Runner image',pool.image||'chosen by the host',null],
    ['Required machine tags',Object.entries(pool.hostSelector||{}).map(x=>x.join('=')).sort().join(', ')||'none',null]
  ];
  let differs=false;
  const items=rows.map(([name,actual,form])=>{
    const other=existing&&form!==null&&form!==''&&form!==actual;
    differs=differs||other;
    return '<li>'+esc(name)+': <strong>'+esc(actual)+'</strong>'+(other?' <span class="state-warn">· the form says '+esc(form)+', which is not used</span>':'')+'</li>';
  }).join('');
  return '<div><strong>Settings of the shared pool</strong><ul class="preflight-list">'+items+'</ul>'+
    (differs?'<div class="runner-conflict">A move never changes an existing pool\'s settings. To use the values in the form, save them with <strong>Create / update shared pool</strong> first, with all of the pool\'s repositories selected.</div>':'')+'</div>';
}

function renderOrganizationMigration(plan,existing){
  const list=items=>'<ul class="preflight-list">'+items.map(x=>'<li>'+x+'</li>').join('')+'</ul>';
  const blockers=plan.blockers||[],confirmations=plan.confirmations||[],notes=plan.notes||[],changes=plan.changes||[];
  document.getElementById('org-pool-migration').innerHTML='<div class="preflight-block"><h4>'+
    (plan.direction==='to-shared'?'Move to the shared pool':'Move back to dedicated pools')+' · <code>'+esc('runs-on: '+JSON.stringify(plan.label))+'</code></h4>'+
    (changes.length?list(changes.map(c=>'<strong>'+esc(c.action)+'</strong> '+esc(c.poolName)+' ('+esc(c.scope)+', max '+esc(c.maxConcurrency)+'): '+esc(c.detail))):'')+
    (plan.sharedPool?organizationMigrationSettings(plan.sharedPool,plan.allowedWorkflows,existing):'')+
    '<div class="muted small">'+esc(plan.runningJobs||0)+' running job(s) will finish on their current runners.</div>'+
    (notes.length?list(notes.map(esc)):'')+
    (blockers.length?'<div class="runner-conflict"><strong>Cannot migrate yet</strong>'+list(blockers.map(x=>esc(x.detail)))+'</div>':'')+
    (confirmations.length?'<div><strong>Check before you apply</strong>'+list(confirmations.map(x=>esc(x.detail)))+'</div>':'')+
    (plan.ready?'<button type="button" data-org-pool-migrate-apply>Apply this migration</button>':'')+'</div>';
}

async function previewOrganizationMigration(direction){
  clearOrganizationMigration();
  const generation=organizationMigrationGeneration;
  const output=document.getElementById('org-pool-migration');
  try{
    const request=organizationMigrationRequest(direction);
    output.innerHTML='<div class="muted small">Checking pools and GitHub…</div>';
    const plan=await j('/api/v1/github/organization-pools/migration',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(request)});
    if(generation!==organizationMigrationGeneration)return;
    organizationMigration={request,plan};
    renderOrganizationMigration(plan,Boolean(request.poolId));
  }catch(e){if(generation===organizationMigrationGeneration)output.innerHTML='<div class="status-message error">'+esc(e.message)+'</div>'}
}

async function applyOrganizationMigration(button){
  if(!organizationMigration?.plan?.ready)return;
  const {request,plan}=organizationMigration;
  const confirmations=plan.confirmations||[];
  if(!window.confirm('Apply this migration for '+plan.repositories.join(', ')+'?'+
    (confirmations.length?'\n\n'+confirmations.map(x=>'- '+x.detail).join('\n'):'')))return;
  button.disabled=true;
  const output=document.getElementById('org-pool-migration');
  try{
    await j('/api/v1/github/organization-pools/migration',{method:'POST',headers:{'content-type':'application/json'},
      body:JSON.stringify({...request,apply:true,previewId:plan.previewId,acknowledge:confirmations.map(x=>x.id)})});
    clearOrganizationMigration();
    output.innerHTML='<div class="status-message success">Migration saved. Wait until the new listener is ready, then run a job. To undo it, move the same repositories the other way.</div>';
    await refresh();
  }catch(e){
    clearOrganizationMigration();
    output.innerHTML='<div class="status-message error">'+esc(e.message)+'</div>';
  }
}

function renderOrganizationPoolUsage(usage){
  const wait=x=>{
    const q=x?.queueWait;
    return (q?.samples?efficiencySeconds(q.p50Seconds)+' / '+efficiencySeconds(q.p95Seconds):'—')+' · '+(q?.samples||0)+'/'+(x?.startedJobs||0);
  };
  const row=(name,running,before,after,since)=>'<tr><td>'+name+'</td><td>'+esc(running)+'</td><td>'+esc(wait(before))+'</td><td>'+esc(wait(after))+'</td><td>'+esc(since)+'</td></tr>';
  const pools=(usage?.pools||[]).map(p=>'<h5>@'+esc(p.organization)+' / '+esc(p.label)+(p.disabled?' (disabled)':'')+'</h5>'+
    '<div class="muted small">'+esc(p.eligibleRepositories)+' eligible repositories · '+esc(p.demand?.runningJobs??'—')+' of '+esc(p.maxConcurrency)+' running · '+
      esc(p.demand?.startingRunners??'—')+' starting · '+esc(p.demand?.availableJobs??'unknown')+' waiting on GitHub</div>'+
    '<div class="table-wrap"><table><thead><tr><th>Repository</th><th>Running</th><th>Dedicated wait p50 / p95 · samples</th><th>Shared wait p50 / p95 · samples</th><th>Shared since</th></tr></thead><tbody>'+
    row('<strong>All</strong>',p.demand?.runningJobs??'—',p.before,p.after,'')+
    (p.repositories||[]).map(r=>row(esc(r.repository),r.runningJobs,r.before,r.after,r.sharedSince?fmtTime(r.sharedSince):'no job yet')).join('')+'</tbody></table></div>').join('');
  document.getElementById('org-pool-usage').innerHTML=(pools||'<div class="muted small">No shared organization pools configured.</div>')+
    '<div class="muted small">'+(usage?.limitations||[]).map(esc).join(' ')+'</div>';
}

async function loadOrganizationPoolUsage(){
  const output=document.getElementById('org-pool-usage');
  const button=document.getElementById('org-pool-usage-load');
  button.disabled=true;
  try{
    renderOrganizationPoolUsage(await j('/api/v1/github/organization-pools/usage?window='+encodeURIComponent(document.getElementById('org-pool-usage-window').value||'7d')));
  }catch(e){output.innerHTML='<div class="status-message error">'+esc(e.message)+'</div>'}
  finally{button.disabled=false}
}

async function resetPoolLearning(button){
  const poolId=button.dataset.poolId;
  if(!poolId)return;
  const label=button.dataset.learningLabel||'runner';
  button.disabled=true;
  try{
    await j('/api/v1/pools/'+encodeURIComponent(poolId)+'/learning/reset',{method:'POST'});
    message('Reset learning for '+label+'. Historical job records were kept; sizing will wait for new valid samples.','success');
    await refresh();
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}

async function resetRepositoryLearning(button){
  const ids=String(button.dataset.repoLearningReset||'').split(',').map(x=>x.trim()).filter(Boolean);
  if(!ids.length)return;
  const repo=button.dataset.repoName||'repository';
  button.disabled=true;
  try{
    await Promise.all(ids.map(id=>j('/api/v1/pools/'+encodeURIComponent(id)+'/learning/reset',{method:'POST'})));
    message('Reset resource learning for all '+ids.length+' runner class'+(ids.length===1?'':'es')+' in '+repo+'. Historical jobs were kept.','success');
    await refresh();
  }catch(e){message(e.message,'error')}finally{button.disabled=false}
}

async function copyVercelWorkflow(button){
  try{
    await navigator.clipboard.writeText(vercelWorkflowTemplate);
    message('Vercel deployment workflow copied.','success');
  }catch{
    const panel=button.closest('.vercel-config');
    const area=panel?panel.querySelector('textarea'):null;
    if(area){area.focus();area.select()}
    message('Could not access the clipboard. The workflow is selected for manual copy.','error');
  }
}

async function saveVercelProfile(button){
  const enabled=button.dataset.vercelAction!=='disable';
  const body={installationId:Number(button.dataset.installation),repository:button.dataset.repo,name:VERCEL_PROFILE_NAME,enabled};
  if(enabled){
    body.tags=[VERCEL_MACHINE_TAG];
    body.isolation='container-trusted';
    body.maxConcurrency=1;
    body.resources={cpuMillis:2000,memoryBytes:4294967296,diskBytes:21474836480};
    body.autoTuneResources=false;
  }
  button.disabled=true;
  try{
    message((enabled?'Configuring ':'Disabling ')+button.dataset.repo+' Vercel deploy runner…');
    const saved=await j('/api/v1/github/profile',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    message(enabled?'Vercel deploy runner configured. Use runs-on: '+VERCEL_PROFILE_NAME+'.'+(saved?.notice?' '+saved.notice:''):'Vercel deploy runner disabled.','success');
    const panel=button.closest('.vercel-config');if(panel)panel.open=false;
    await refresh();
  }catch(e){message(e.message,'error');button.disabled=false}
}

function applyAndroidEmulatorPreset(button) {
  const panel=button.closest('.profile-config');
  if(!panel)return;
  const fields={
    name:'android-emulator',
    tags:'android-emulator, hardware.kvm',
    isolation:'host-persistent',
    cpu:'4',
    memory:'8',
    concurrency:'1',
  };
  for(const [key,value] of Object.entries(fields)){
    const el=panel.querySelector('[data-profile-field="'+key+'"]');
    if(el)el.value=value;
  }
  const auto=panel.querySelector('[data-profile-field="autotune"]');
  if(auto)auto.checked=false;
  message('Dedicated Android emulator profile filled. Connect a native KVM host before enabling it.','info');
}

function applyWindowsNativePreset(button) {
  const panel=button.closest('.profile-config');
  if(!panel)return;
  const fields={
    name:'windows',
    tags:'windows-msvc',
    isolation:'host-persistent',
    cpu:'4',
    memory:'16',
    concurrency:'1',
  };
  for(const [key,value] of Object.entries(fields)){
    const el=panel.querySelector('[data-profile-field="'+key+'"]');
    if(el)el.value=value;
  }
  const auto=panel.querySelector('[data-profile-field="autotune"]');
  if(auto)auto.checked=false;
  message('Windows MSVC profile filled. It targets system-reported Windows amd64 hosts and runs with the enrolled agent account.','info');
}

async function saveRunnerProfile(button){
  const panel=button.closest('.profile-config');
  const enabled=button.dataset.profileAction!=='disable';
  const body={installationId:Number(button.dataset.installation),repository:button.dataset.repo,enabled};
  if(enabled){
    body.name=panel.querySelector('[data-profile-field="name"]').value.trim();
    body.tags=panel.querySelector('[data-profile-field="tags"]').value.split(',').map(x=>x.trim()).filter(Boolean);
    body.isolation=panel.querySelector('[data-profile-field="isolation"]').value;
    const cpu=Number(panel.querySelector('[data-profile-field="cpu"]').value);
    const memory=Number(panel.querySelector('[data-profile-field="memory"]').value);
    const concurrency=Number(panel.querySelector('[data-profile-field="concurrency"]').value);
    if(!body.name)return message('Profile name is required.','error');
    if(!body.tags.length)return message('At least one required machine tag is required.','error');
    if(!Number.isFinite(cpu)||cpu<=0||!Number.isFinite(memory)||memory<=0||!Number.isInteger(concurrency)||concurrency<1)return message('Profile CPU, RAM, and concurrency must be valid.','error');
    body.resources={cpuMillis:Math.round(cpu*1000),memoryBytes:Math.round(memory*1073741824),diskBytes:body.isolation==='container-dind'?42949672960:21474836480};
    body.maxConcurrency=concurrency;
    body.autoTuneResources=panel.querySelector('[data-profile-field="autotune"]').checked;
    Object.assign(body,readEgress(panel));
  }else{
    body.name=button.dataset.profileName;
  }
  button.disabled=true;
  try{
    if(enabled){
      message('Checking GitHub access, permissions, and compatible online hosts…');
      const preflight=await j('/api/v1/github/profile',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify({...body,validateOnly:true})});
      if(!preflight?.valid)throw new Error(preflight?.reason||'Runner profile preflight did not pass.');
      message('Preflight passed on '+Number(preflight.eligibleHostCount||0)+' eligible host(s). Saving profile…','info');
    }
    const saved=await j('/api/v1/github/profile',{method:'POST',headers:{'content-type':'application/json'},body:JSON.stringify(body)});
    const name=String(body.name).startsWith('runnerhub-')?body.name:'runnerhub-'+body.name;
    message(enabled?'Profile '+name+' configured. Use runs-on: '+name+'.'+(saved?.notice?' '+saved.notice:''):'Profile '+name+' disabled.','success');
    panel.open=false;
    await refresh();
  }catch(e){message(e.message,'error');button.disabled=false}
}


// A browser cuts its open requests when the machine's networks change, as they
// do when a container starts or stops beside it. createOnly requests are safe to
// repeat; "already connected" then means that the first one arrived.
async function sendOnboardingOperation(operation){
  const epoch=pageEpoch;
  const send=()=>j(operation.endpoint,{method:'POST',headers:{'content-type':'application/json'},
    body:JSON.stringify(operation.payload)});
  try{return await send()}catch(error){
    if(error?.name!=='TypeError'||!operation.payload?.createOnly)throw error;
  }
  await new Promise(resolve=>setTimeout(resolve,1000));
  if(epoch!==pageEpoch)return new Promise(()=>{}); // like j(): not for the next person
  try{return await send()}catch(error){
    if(!/already connected/.test(error?.message))throw error;
  }
}

// Applies planned onboarding operations in order. Both bulk paths use it. A
// repository's later operations are skipped after one fails, and nothing more
// is sent once the signed-in identity changes.
async function runOnboardingOperations(operations,onStart){
  const epoch=pageEpoch;
  const results=[];
  const failed=new Set();
  for(const [index,operation] of operations.entries()){
    if(epoch!==pageEpoch)break;
    const key=operation.repository.toLowerCase();
    if(failed.has(key)){results.push({operation,skipped:true});continue}
    onStart(operation,index);
    try{
      await sendOnboardingOperation(operation);
      results.push({operation,ok:true});
    }catch(error){
      results.push({operation,ok:false,error:String(error?.message||error)});
      failed.add(key);
    }
  }
  return results;
}

async function bulkConnectRepositories(){
  if(bulkConnecting||!lastRepoRenderArgs||!bulkSelected.size)return;
  const [repos,pools,, ,hosts]=lastRepoRenderArgs;
  const options={
    publisher:document.getElementById('bulk-publisher').checked,
    fast:document.getElementById('bulk-fast').checked
  };
  const plan=window.RunnerHubQueueDiagnostics.planOnboarding(
    [...bulkSelected],repos,pools,hosts,options);
  const output=document.getElementById('bulk-results');
  if(!plan.operations.length){
    output.textContent='Nothing to change. '+plan.skipped.map(x=>x.repository+': '+x.reason).join('; ');
    return;
  }
  const summary=plan.operations.map(o=>o.repository+' · '+o.kind).join('\n');
  if(!window.confirm('Connect '+plan.operations.length+' repository-scoped runner pools?\n\n'+summary+
    '\n\nNo public or unselected repository will be changed.'))return;
  bulkConnecting=true;
  updateBulkCount();
  try{
    const results=await runOnboardingOperations(plan.operations,operation=>{
      output.textContent='Applying '+operation.repository+' · '+operation.kind+'…';
    });
    const failedRepos=new Set();
    const outcomes=results.map(({operation,ok,skipped,error})=>{
      const prefix=operation.repository+' '+operation.kind;
      if(skipped)return prefix+': skipped because an earlier operation failed.';
      if(ok)return prefix+': configuration accepted; listener readiness pending.';
      failedRepos.add(operation.repository.toLowerCase());
      return prefix+': FAILED — '+error;
    });
    for(const item of plan.skipped)outcomes.push(item.repository+': skipped — '+item.reason);
    for(const repo of bulkSelected){
      if(!failedRepos.has(repo)&&!plan.skipped.some(x=>x.repository.toLowerCase()===repo))bulkSelected.delete(repo);
    }
    output.textContent=outcomes.join('\n')+
      '\nRefresh the Diagnostics page for actual listener and host readiness. Configuration is not job acceptance.';
    message('Bulk onboarding finished. Check the per-repository results and listener status.',failedRepos.size?'error':'success');
  }finally{
    bulkConnecting=false;
    updateBulkCount();
    await refresh();
  }
}

// An enabled organization pool that already serves this repository on
// non-privileged capacity.
function orgPoolCovering(repo,pools){
  const name=String(repo?.fullName||'').toLowerCase();
  return (pools||[]).find(p=>p?.scope?.kind==='organization'&&Number(p.githubInstallationId)>0&&
    isSmokeStandardPool(p)&&orgPoolRepositories(p).some(x=>x.toLowerCase()===name));
}

// The smoke workflow asks for runs-on: runnerhub, so only offer it where an
// enabled pool answers that exact label.
function smokeWorkflowReady(repo,pools){
  if(!canConnectRepository(repo))return false;
  const name=String(repo.fullName||'').toLowerCase();
  return (pools||[]).some(p=>!p.scaleSetDisabled&&Number(p.githubInstallationId)>0&&
    String(p.scaleSetName||'runnerhub').toLowerCase()==='runnerhub'&&
    (p.scope?.kind==='repository'?repoName(p).toLowerCase()===name
      :isSmokeStandardPool(p)&&orgPoolRepositories(p).some(x=>x.toLowerCase()===name)));
}

// GitHub's new-file page, prefilled with the same text "Copy smoke workflow"
// yields. The user still reviews and commits it on GitHub. Branch slashes stay
// path separators; every other character is encoded.
function smokeWorkflowURL(repo){
  const full=String(repo?.fullName||'');
  const branch=String(repo?.defaultBranch||'');
  if(!branch||!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(full))return '';
  return 'https://github.com/'+full.split('/').map(encodeURIComponent).join('/')+
    '/new/'+branch.split('/').map(encodeURIComponent).join('/')+
    '?filename='+encodeURIComponent('.github/workflows/runnerhub-smoke.yml')+
    '&value='+encodeURIComponent(smokeWorkflow);
}

function addSmokeWorkflowLink(repo,place,withName=false){
  const url=smokeWorkflowURL(repo);
  if(!url)return '';
  return '<a class="button secondary compact" href="'+esc(url)+'" target="_blank" rel="noopener noreferrer"'+
    ' data-focus-key="'+esc(place+':'+repo.fullName)+'">Add test workflow'+(withName?' to '+esc(repo.fullName):'')+
    '<span class="sr-only">'+(withName?'':' to '+esc(repo.fullName))+' (opens GitHub in a new tab)</span></a>';
}

function replacePreservingFocus(container,html){
  if(!container||container.innerHTML===html)return;
  const focus=captureFocus(container);
  container.innerHTML=html;
  restoreFocus(container,focus);
}

// Whether the repository's standard pool exists but was disabled. A disabled
// publisher or other extra pool says nothing about the repository itself.
function repositoryPaused(key,pools){
  return pools.some(p=>p?.scaleSetDisabled&&p.scope?.kind==='repository'&&
    String(p.scaleSetName||'runnerhub').toLowerCase()==='runnerhub'&&repoName(p).toLowerCase()===key);
}

// Splits the inventory into what "Connect all" may connect and why the rest is
// left out. planOnboarding stays the authority on what needs a standard pool.
function connectAllPlan(repos,pools){
  const planner=window.RunnerHubQueueDiagnostics;
  const left={connected:0,organization:0,paused:0,archived:0,public:0,unavailable:0,hidden:0};
  const operations=[];
  for(const repo of repos){
    const key=String(repo.fullName||'').toLowerCase();
    const operation=planner.planOnboarding([key],repos,pools,[],{}).operations[0];
    const covered=orgPoolCovering(repo,pools);
    if(connectAllResults.get(key)?.ok)continue; // listed right below
    else if(repo.archived)left.archived++;
    else if(!repo.private){
      if(smokeWorkflowReady({...repo,private:true},pools))left.connected++;else left.public++;
    }else if(covered)left.organization++;
    else if(!operation){
      if(Number(repo.installationId)>0)left.connected++;else left.unavailable++;
    // Someone turned this repository off; only an explicit choice turns it on.
    }else if(repositoryPaused(key,pools))left.paused++;
    else if(!repoAccountVisible(repo.account||repo.fullName.split('/')[0]))left.hidden++;
    else operations.push(operation);
  }
  return {operations,left};
}

function connectAllLeftOutText(left){
  const count=(n,one,many)=>n+' '+(n===1?one:many);
  const parts=[];
  if(left.connected)parts.push(count(left.connected,'is','are')+' already connected');
  if(left.organization)parts.push(count(left.organization,'is','are')+' already covered by a shared organization pool');
  if(left.paused)parts.push(count(left.paused,'is','are')+' disabled in RunnerHub (choose Enable runner on a repository card)');
  if(left.archived)parts.push(count(left.archived,'is','are')+' archived on GitHub');
  if(left.public)parts.push(count(left.public,'is public (trusted runners need a private repository)','are public (trusted runners need private repositories)'));
  if(left.hidden)parts.push(count(left.hidden,'belongs','belong')+' to a hidden account');
  if(left.unavailable)parts.push(count(left.unavailable,'has','have')+' no usable GitHub App installation');
  const total=Object.values(left).reduce((sum,n)=>sum+n,0);
  return total?'Left out '+count(total,'repository','repositories')+': '+parts.join('; ')+'.':'';
}

function renderSmokeWorkflowLinks(repos,pools){
  replacePreservingFocus(document.getElementById('smoke-workflow-links'),
    repos.filter(repo=>smokeWorkflowReady(repo,pools))
      .map(repo=>addSmokeWorkflowLink(repo,'quickstart',true)).join(''));
}

function renderConnectAll(){
  const panel=document.getElementById('connect-all');
  if(!panel)return;
  const repos=snapshot.repos;
  const pools=snapshot.pools;
  // Without a loaded pool list every repository would look unconnected.
  const known=auth.authenticated&&Array.isArray(repos)&&Array.isArray(pools)&&
    Boolean(window.RunnerHubQueueDiagnostics);
  renderSmokeWorkflowLinks(known?repos:[],known?pools:[]);
  const results=document.getElementById('connect-all-results');
  if(!known){replacePreservingFocus(results,'');show(panel,false);return}
  // A new result can arrive before its pool. Once seen, that pool alone
  // owns the progress, even if a replacement uses the same repository name.
  let changed=false;
  for(const [key,result] of connectAllResults){
    const repo=repos.find(r=>String(r.fullName).toLowerCase()===key);
    const pool=connectedRepositoryPool(result,pools);
    const disconnected=result.poolId?pool?.id!==result.poolId:repositoryPaused(key,pools);
    // Even a failed request may have reached the server.
    if(!canConnectRepository(repo)||(result.ok?disconnected:smokeWorkflowReady(repo,pools))){
      connectAllResults.delete(key);
      changed=true;
    }else if(result.ok&&pool?.id&&!result.poolId){
      result.poolId=pool.id;
      changed=true;
    }
  }
  if(changed)saveConnected();
  const {operations,left}=connectAllPlan(repos,pools);
  const button=document.getElementById('connect-all-button');
  const count=operations.length;
  const retry=count>0&&operations.every(o=>connectAllResults.get(o.repository.toLowerCase())?.ok===false);
  const single=count===1?operations[0].repository:'';
  const accepted=[...connectAllResults.values()].filter(x=>x.ok);
  const nothingConnected=repos.length>0&&!left.connected&&!left.organization&&!left.paused;
  show(panel,count>0||connectAllResults.size>0||nothingConnected);
  show(button,count>0||Boolean(connectAllProgress));
  button.disabled=bulkConnecting||count===0;
  button.textContent=connectAllProgress||(retry
    ?'Retry '+(single||count+' failed repositories')
    :'Connect '+(single||'all '+count+' repositories'));
  document.getElementById('connect-all-title').textContent=count
    ?'Step 1 of 2: connect '+(single?'your repository':'your repositories')
    :accepted.length?(accepted.every(x=>x.job)?'All set':'Step 2 of 2: add the test workflow'):'No repositories can be connected yet';
  document.getElementById('connect-all-left-out').textContent=connectAllLeftOutText(left);
  replacePreservingFocus(results,
    [...connectAllResults.values()].map(result=>{
      const repo=repos.find(r=>String(r.fullName).toLowerCase()===result.repository.toLowerCase());
      return '<li class="'+(result.ok?'ok':'failed')+'"><span><strong>'+esc(result.repository)+'</strong>: '+
        (result.ok?connectedRepositoryText(result,pools):'failed. '+esc(result.error))+'</span>'+
        (result.ok&&!result.job&&repo?addSmokeWorkflowLink(repo,'result'):'')+'</li>';
    }).join(''));
}

// The standard pool that a "Connect all" result created.
function connectedRepositoryPool(result,pools){
  const key=result.repository.toLowerCase();
  return (pools||[]).find(p=>isStandardPool(p)&&!p.scaleSetDisabled&&p.scope?.kind==='repository'&&
    repoName(p).toLowerCase()===key);
}

function connectedRepositoryText(result,pools){
  if(result.job)return 'its first job passed. <a href="'+esc('https://github.com/'+result.repository.split('/').map(encodeURIComponent).join('/')+'/actions/runs/'+result.job)+'" target="_blank" rel="noopener noreferrer">View the run<span class="sr-only"> (opens GitHub in a new tab)</span></a>';
  const pool=connectedRepositoryPool(result,pools);
  const state=(snapshot.scalesets||[]).find(x=>x.poolId===pool?.id)?.state;
  if(state==='ready')return 'ready for jobs.';
  if(state==='error'||state==='backing_off')return 'connected, but its GitHub listener has a problem. <a href="/diagnostics.html">Open Diagnostics</a>';
  return 'connected. Its GitHub listener is starting…';
}

// Looks for the first job that passed in each newly connected repository. The
// refresh loop calls it; it asks nothing once every one of them has passed.
async function findFirstJobs(opts){
  const waiting=[...connectAllResults.values()].filter(x=>x.ok&&!x.job);
  if(!waiting.length||!Array.isArray(snapshot.pools))return;
  const epoch=snapshotGeneration;
  let page;
  try{page=await j('/api/v1/workers/history?limit=100',opts)}catch{return} // The next refresh tries again.
  if(epoch!==snapshotGeneration)return;
  let found=false;
  for(const result of waiting){
    // The pool is new, so an earlier connection's jobs cannot count.
    const pool=connectedRepositoryPool(result,snapshot.pools);
    const worker=pool&&(page?.items||[]).find(w=>w.poolId===pool.id&&/^[1-9][0-9]*$/.test(String(w.workflowRunId||''))&&
      ['success','succeeded'].includes(String(w.jobResult||'').trim().toLowerCase()));
    if(!worker)continue;
    result.job=String(worker.workflowRunId);
    found=true;
  }
  if(!found)return;
  saveConnected();
  renderConnectAll();
  message('RunnerHub works: a job passed on your own machine.','success');
}

// Adding the test workflow often leaves or reloads this page. The newly
// connected repositories stay listed for the rest of the visit.
const CONNECTED_KEY='runnerhub-connected';
function saveConnected(){
  const repositories=[...connectAllResults.values()].filter(x=>x.ok).map(({repository,poolId,job})=>({repository,poolId,job}));
  try{sessionStorage.setItem(CONNECTED_KEY,JSON.stringify({visit:visit.id,repositories}))}catch{}
}
function restoreConnected(){
  if(connectedRestored||!auth.authenticated||!Array.isArray(snapshot.pools))return;
  connectedRestored=true;
  let saved;
  try{saved=JSON.parse(sessionStorage.getItem(CONNECTED_KEY)||'null')}catch{}
  if(saved?.visit!==visit.id||!Array.isArray(saved.repositories))return;
  for(const {repository,poolId,job} of saved.repositories){
    const result={repository:String(repository),ok:true,...(/^[1-9][0-9]*$/.test(job||'')&&{job})};
    // It may have been disconnected since.
    const pool=connectedRepositoryPool(result,snapshot.pools);
    if(pool&&(!poolId||pool.id===poolId))connectAllResults.set(result.repository.toLowerCase(),{...result,poolId});
  }
}

function resetConnectAll(){
  connectAllResults.clear();
  connectAllProgress='';
  firstConnectAsked=false;
  renderConnectAll();
}

async function connectAllRepositories(){
  if(bulkConnecting||!Array.isArray(snapshot.repos)||!Array.isArray(snapshot.pools))return;
  const {operations}=connectAllPlan(snapshot.repos,snapshot.pools);
  if(!operations.length)return;
  const count=operations.length;
  const subject=count===1?operations[0].repository:count+' repositories';
  // The warning comes first so a long list can never push it out of view.
  if(!window.confirm('Connect '+subject+' to this RunnerHub?\n\n'+
    'If another RunnerHub already serves any of them, the two will compete for the same jobs.\n\n'+
    operations.map(o=>o.repository).join('\n')))return;
  await connectOperations(operations);
}

// Right after setup, the repositories picked on GitHub connect without another
// click; the setup page said so. The server decides which ones, and answers
// only once. If anything goes wrong, "Connect all" is still there.
async function connectPickedRepositories(){
  if(firstConnectAsked||!auth.firstConnect||bulkConnecting||
    !Array.isArray(snapshot.repos)||!Array.isArray(snapshot.pools))return;
  if(!connectAllPlan(snapshot.repos,snapshot.pools).operations.length)return;
  firstConnectAsked=true;
  const epoch=snapshotGeneration;
  let picked;
  try{
    picked=await j('/api/v1/github/first-connect',{method:'POST',headers:{'content-type':'application/json'},body:'{}'});
  }catch(e){
    message('Could not connect your repositories automatically: '+e.message,'error');
    return;
  }
  if(epoch!==snapshotGeneration||bulkConnecting)return;
  auth.firstConnect=false;
  const names=new Set((picked?.repositories||[]).map(name=>String(name).toLowerCase()));
  // Plan again: the lists may have changed while the server answered.
  const operations=connectAllPlan(snapshot.repos||[],snapshot.pools||[]).operations
    .filter(o=>names.has(o.repository.toLowerCase()));
  if(operations.length)await connectOperations(operations);
}

async function connectOperations(operations){
  const count=operations.length;
  const subject=count===1?operations[0].repository:count+' repositories';
  const button=document.getElementById('connect-all-button');
  const hadFocus=document.activeElement===button;
  const epoch=snapshotGeneration;
  bulkConnecting=true;
  connectAllProgress='Connecting '+subject+'…';
  updateBulkCount();
  let results=[];
  try{
    results=await runOnboardingOperations(operations,(operation,index)=>{
      connectAllProgress='Connecting '+(count===1?operation.repository:(index+1)+' of '+count)+'…';
      renderConnectAll();
    });
    if(epoch!==snapshotGeneration)return;
    for(const {operation,ok,error} of results){
      connectAllResults.set(operation.repository.toLowerCase(),{repository:operation.repository,ok:Boolean(ok),error});
    }
    saveConnected();
    const failed=results.filter(x=>!x.ok).length;
    message(failed?failed+' of '+count+' connections failed. See the per-repository results, then retry.'
      :'Connected '+subject+'. Next, add the test workflow.',failed?'error':'success');
  }finally{
    bulkConnecting=false;
    connectAllProgress='';
    updateBulkCount();
    // Disabling the button dropped keyboard focus; put it somewhere useful.
    if(hadFocus&&epoch===snapshotGeneration){
      (button.disabled?document.getElementById('connect-all-results'):button)?.focus();
    }
    await refresh();
  }
}

async function enableRepositoryRunner(button){
  const repository=button.dataset.enableRunner;
  button.disabled=true;
  try{
    const saved=await sendOnboardingOperation({endpoint:'/api/v1/github/connect',
      payload:{repository,installationId:Number(button.dataset.installation),createOnly:true}});
    message('Runner enabled for '+repository+'. Check the listener status on its repository card.'+(saved?.notice?' '+saved.notice+'.':''),'success');
    await refresh(true);
  }catch(e){
    button.disabled=false;
    message(e.status===403&&String(e.message).trim()==='forbidden'
      ?'Your RunnerHub role cannot enable the runner for '+repository+'. Ask an administrator.'
      :'Could not enable the runner for '+repository+'. Refresh the repository list and try again. '+e.message,'error');
  }
}

async function saveRepositoryResources(button){
  const panel=button.closest('.repo-config');
  const cpu=Number(panel.querySelector('[data-field="cpu"]').value);
  const memory=Number(panel.querySelector('[data-field="memory"]').value);
  const concurrency=Number(panel.querySelector('[data-field="concurrency"]').value);
  const isolation='container-trusted';
  if(!Number.isFinite(cpu)||cpu<=0)return message('CPU must be greater than 0.','error');
  if(!Number.isFinite(memory)||memory<=0)return message('RAM must be greater than 0.','error');
  if(!Number.isInteger(concurrency)||concurrency<1)return message('Max concurrent runners must be at least 1.','error');
  button.disabled=true;
  const resources={cpuMillis:Math.round(cpu*1000),memoryBytes:Math.round(memory*1073741824)};
  const autoTuneResources=panel.querySelector('[data-field="autotune"]').checked;
  const egress=readEgress(panel);
  try{
    if(button.dataset.resourceAction==='update'){
      message('Updating '+button.dataset.repo+' runner resources…');
      const saved=await j('/api/v1/pools/'+encodeURIComponent(button.dataset.poolId)+'/resources',{
        method:'PATCH',
        headers:{'content-type':'application/json'},
        body:JSON.stringify({resources,maxConcurrency:concurrency,isolation,autoTuneResources,...egress})
      });
      message(button.dataset.repo+' runner settings updated. New runners will use the new limits.'+(saved?.notice?' '+saved.notice+'.':''),'success');
    }else{
      message('Connecting '+button.dataset.repo+'…');
      const saved=await j('/api/v1/github/connect',{
        method:'POST',
        headers:{'content-type':'application/json'},
        body:JSON.stringify({installationId:Number(button.dataset.installation),repository:button.dataset.repo,scaleSetName:'runnerhub',maxConcurrency:concurrency,isolation,resources,autoTuneResources,createOnly:true,...egress})
      });
      message(button.dataset.repo+' connection requested. Waiting for the GitHub scale-set listener to become ready.'+(saved?.notice?' '+saved.notice+'.':''),'success');
    }
    panel.open=false;
    await refresh();
  }catch(e){message(e.message,'error');button.disabled=false}
}

async function savePublisher(button){
  const panel=button.closest('.publisher-config');
  const enabled=button.dataset.publisherAction!=='disable';
  const body={installationId:Number(button.dataset.installation),repository:button.dataset.repo,enabled};
  if(enabled){
    const cpu=Number(panel.querySelector('[data-publisher-field="cpu"]').value);
    const memory=Number(panel.querySelector('[data-publisher-field="memory"]').value);
    const disk=Number(panel.querySelector('[data-publisher-field="disk"]').value);
    const concurrency=Number(panel.querySelector('[data-publisher-field="concurrency"]').value);
    if(!Number.isFinite(cpu)||cpu<=0)return message('Publisher CPU must be greater than 0.','error');
    if(!Number.isFinite(memory)||memory<=0)return message('Publisher RAM must be greater than 0.','error');
    if(!Number.isFinite(disk)||disk<1||!Number.isSafeInteger(Math.round(disk*1073741824)))return message('Publisher disk must be at least 1 GiB and a valid number.','error');
    if(!Number.isInteger(concurrency)||concurrency<1)return message('Publisher concurrency must be at least 1.','error');
    body.resources={cpuMillis:Math.round(cpu*1000),memoryBytes:Math.round(memory*1073741824),diskBytes:Math.round(disk*1073741824)};
    body.maxConcurrency=concurrency;
    body.autoTuneResources=panel.querySelector('[data-publisher-field="autotune"]').checked;
    Object.assign(body,readEgress(panel));
  }
  button.disabled=true;
  try{
    message((enabled?'Configuring ':'Disabling ')+button.dataset.repo+' publisher runner…');
    const saved=await j('/api/v1/github/publisher',{
      method:'POST',
      headers:{'content-type':'application/json'},
      body:JSON.stringify(body)
    });
    message(button.dataset.repo+(enabled?' publisher runner configured. Use runs-on: runnerhub-publisher for Docker/image jobs.'+(saved?.notice?' '+saved.notice+'.':''):' publisher runner disabled.'),'success');
    panel.open=false;
    await refresh();
  }catch(e){message(e.message,'error');button.disabled=false}
}

