// Dashboard onboarding feature. Bundled into a private scope; see docs/DASHBOARD.md.
const ONBOARDING_PREFLIGHT_PRESETS={
  standard:{label:'runnerhub',isolation:'container-trusted',tags:'',os:'',arch:'',cpu:'2.5',memory:'4',concurrency:'2'},
  publisher:{label:'runnerhub-publisher',isolation:'container-dind',tags:'',os:'',arch:'',cpu:'2.5',memory:'8',concurrency:'2'},
  vercel:{label:'runnerhub-vercel',isolation:'container-trusted',tags:'vercel',os:'',arch:'',cpu:'2',memory:'4',concurrency:'1'},
  fast:{label:'runnerhub-fast',isolation:'container-trusted',tags:'fast',os:'',arch:'',cpu:'2.5',memory:'4',concurrency:'2'},
  'android-emulator':{label:'runnerhub-android-emulator',isolation:'host-persistent',tags:'android-emulator, hardware.kvm',os:'linux',arch:'amd64',cpu:'4',memory:'8',concurrency:'1'},
  windows:{label:'runnerhub-windows',isolation:'host-persistent',tags:'windows-msvc',os:'windows',arch:'amd64',cpu:'4',memory:'16',concurrency:'1'},
  custom:{label:'runnerhub-custom',isolation:'container-trusted',tags:'',os:'',arch:'',cpu:'2.5',memory:'4',concurrency:'2'}
};

let onboardingPreflightGeneration=0;
let lastOnboardingPreflight=null;
let lastOnboardingPreflightPayload=null;
let lastOnboardingChecklistArgs=null;
let verifiedSmokeJob=null;

function renderOnboardingChecklist(hosts,pools,statuses,installations,repos){
  lastOnboardingChecklistArgs=[hosts,pools,statuses,installations,repos];
  populatePreflightRepositories(repos,pools);
  const container=document.getElementById('repository-onboarding-checks');
  if(!container)return;
  const allHosts=(Array.isArray(hosts)?hosts:[]).filter(h=>String(h.state||'').toLowerCase()!=='archived');
  const allPools=Array.isArray(pools)?pools:[];
  const connected=allPools.filter(p=>!p.scaleSetDisabled&&Number(p.githubInstallationId)>0&&isStandardPool(p));
  const readyIDs=new Set((statuses||[]).filter(x=>x.state==='ready').map(x=>x.poolId));
  const online=allHosts.filter(h=>String(h.state||'').toLowerCase()==='online').length;
  const installationsCount=(installations||[]).length;
  const privateRepos=(repos||[]).filter(canConnectRepository).length;
  const checks=[
    {ok:auth.authenticated,title:'Signed in with GitHub',help:auth.authenticated?'Authenticated session active':'Use Sign in with GitHub',href:'#repositories-section'},
    {ok:installationsCount>0,title:'GitHub App installed',help:installationsCount+' account installation(s)',href:'/auth/github/install'},
    {ok:online>0,title:'Compute host online',help:online+' of '+allHosts.length+' host(s)',href:'#compute-section'},
    {ok:privateRepos>0,title:'Private repository available',help:privateRepos+' accessible trusted private repo(s)',href:'#repositories-section'},
    {ok:connected.length>0,title:'Standard runner connected',help:connected.length+' connected runner pool(s)',href:'#repositories-section'},
    {ok:connected.some(pool=>readyIDs.has(pool.id)),title:'Scale-set listener ready',help:connected.filter(pool=>readyIDs.has(pool.id)).length+' of '+connected.length+' ready',href:'/diagnostics.html'}
  ];
  // A null argument never loaded; say so instead of counting it as zero.
  // In the order of checks; the session is known either way.
  const unknown=[false,installations===null,hosts===null,repos===null,pools===null,pools===null||statuses===null];
  checks.forEach((item,i)=>{if(unknown[i]){item.ok=false;item.help='Could not be loaded'}});
  const count=checks.filter(item=>item.ok).length;
  const unchecked=unknown.filter(Boolean).length;
  const listenerReady=connected.some(pool=>readyIDs.has(pool.id));
  const stages=[
    {ok:connected.length>0,label:'1. Connection requested',detail:pools===null?'Unknown':connected.length>0?'Pool configured':'Not connected'},
    {ok:listenerReady,label:'2. Listener ready',detail:pools===null||statuses===null?'Unknown':listenerReady?'Scale-set online':'Waiting for listener'},
    {ok:Boolean(verifiedSmokeJob),label:'3. Smoke workflow succeeded',detail:verifiedSmokeJob?('Verified on '+verifiedSmokeJob.repository):'Not verified'}
  ];
  container.innerHTML='<div class="quickstart-summary">'+count+' / '+checks.length+' preflight checks passed'+(unchecked?' · '+unchecked+' could not be checked':'')+'</div>'+
    '<div class="quickstart-grid">'+checks.map(item=>
      '<a class="quickstart-item" href="'+item.href+'"><span class="'+(item.ok?'state-good':'state-warn')+'">'+
      (item.ok?'✓':'!')+'</span><span><strong>'+esc(item.title)+'</strong>'+
      '<span class="muted small">'+esc(item.help)+'</span></span></a>'
    ).join('')+'</div>'+
    '<div class="onboarding-stages">'+stages.map(stage=>
      '<div class="onboarding-stage"><span class="badge'+(stage.ok?'':' neutral')+'">'+esc(stage.label)+'</span>'+
      '<span class="muted small">'+esc(stage.detail)+'</span></div>'
    ).join('')+'</div>';
}

function populatePreflightRepositories(repos,pools){
  const list=document.getElementById('preflight-repo-options');
  const input=document.getElementById('preflight-repo');
  const names=[...new Set([
    ...(Array.isArray(repos)?repos:[]).map(r=>r?.fullName).filter(Boolean),
    ...(Array.isArray(pools)?pools:[]).filter(p=>p?.scope?.kind==='repository'&&p.scope.owner&&p.scope.repository)
      .map(p=>p.scope.owner+'/'+p.scope.repository)
  ])].sort((a,b)=>a.localeCompare(b));
  if(list)list.innerHTML=names.map(name=>'<option value="'+esc(name)+'"></option>').join('');
  if(input&&!String(input.value||'').trim()&&Array.isArray(repos)&&pools!==null){
    const connected=new Set((Array.isArray(pools)?pools:[])
      .filter(p=>p?.scope?.kind==='repository'&&Number(p.githubInstallationId)>0&&isStandardPool(p))
      .map(p=>(p.scope.owner+'/'+p.scope.repository).toLowerCase()));
    const preferred=repos.find(r=>canConnectRepository(r)&&!connected.has(String(r.fullName||'').toLowerCase()))
      ||repos.find(canConnectRepository)||repos.find(r=>!r?.archived);
    if(preferred?.fullName)input.value=preferred.fullName;
  }
}

function applyOnboardingPreflightPreset(){
  const profile=document.getElementById('preflight-profile')?.value||'standard';
  const preset=ONBOARDING_PREFLIGHT_PRESETS[profile]||ONBOARDING_PREFLIGHT_PRESETS.standard;
  const fields={
    'preflight-label':preset.label,
    'preflight-isolation':preset.isolation,
    'preflight-tags':preset.tags,
    'preflight-os':preset.os,
    'preflight-arch':preset.arch,
    'preflight-cpu':preset.cpu,
    'preflight-memory':preset.memory,
    'preflight-concurrency':preset.concurrency
  };
  for(const [id,val] of Object.entries(fields)){
    const el=document.getElementById(id);
    if(el)el.value=val;
  }
  invalidateOnboardingPreflight();
}

function updateOnboardingPreflightYamlPreview(){
  const profile=document.getElementById('preflight-profile')?.value||'standard';
  const preset=ONBOARDING_PREFLIGHT_PRESETS[profile]||ONBOARDING_PREFLIGHT_PRESETS.standard;
  const label=String(document.getElementById('preflight-label')?.value||'').trim()||preset.label||'runnerhub';
  const yaml='runs-on: '+JSON.stringify(label);
  const preview=document.getElementById('preflight-yaml-preview');
  const copyBtn=document.getElementById('copy-preflight-yaml');
  if(preview)preview.textContent=yaml;
  if(copyBtn&&copyBtn.dataset)copyBtn.dataset.copyRunnerLabel=label;
}

function invalidateOnboardingPreflight(){
  onboardingPreflightGeneration++;
  const run=document.getElementById('run-onboarding-preflight');
  if(run)run.disabled=false;
  lastOnboardingPreflight=null;
  lastOnboardingPreflightPayload=null;
  const apply=document.getElementById('apply-preflight-pool');
  if(apply)apply.disabled=true;
  updateOnboardingPreflightYamlPreview();
}

function resetOnboardingPreflight(){
  onboardingPreflightGeneration++;
  invalidateOnboardingPreflight();
  const results=document.getElementById('onboarding-preflight-results');
  const button=document.getElementById('run-onboarding-preflight');
  if(button)button.disabled=false;
  if(results)results.innerHTML='<div class="muted small">Choose a repository and profile, then run preflight before creating a pool.</div>';
}

function buildOnboardingPreflightPayload(){
  const repository=String(document.getElementById('preflight-repo')?.value||'').trim();
  if(!/^[A-Za-z0-9][A-Za-z0-9-]{0,38}\/[A-Za-z0-9_.-]{1,100}$/.test(repository)){
    throw new Error('Enter a repository in owner/repo format before running preflight.');
  }
  const profile=String(document.getElementById('preflight-profile')?.value||'standard').trim();
  const scaleSetName=String(document.getElementById('preflight-label')?.value||'').trim();
  const isolation=String(document.getElementById('preflight-isolation')?.value||'').trim();
  const tags=String(document.getElementById('preflight-tags')?.value||'').split(',').map(x=>x.trim()).filter(Boolean);
  const os=String(document.getElementById('preflight-os')?.value||'').trim();
  const arch=String(document.getElementById('preflight-arch')?.value||'').trim();
  const cpu=Number(document.getElementById('preflight-cpu')?.value);
  const memory=Number(document.getElementById('preflight-memory')?.value);
  const maxConcurrency=Number(document.getElementById('preflight-concurrency')?.value);
  if(!Number.isFinite(cpu)||cpu<=0)throw new Error('CPU per runner must be greater than 0.');
  if(!Number.isFinite(memory)||memory<=0)throw new Error('RAM per runner must be greater than 0.');
  if(!Number.isInteger(maxConcurrency)||maxConcurrency<1)throw new Error('Max concurrent runners must be at least 1.');
  const payload={
    repository,
    profile,
    maxConcurrency,
    resources:{
      cpuMillis:Math.round(cpu*1000),
      memoryBytes:Math.round(memory*1073741824),
      diskBytes:isolation==='container-dind'?42949672960:21474836480
    }
  };
  if(scaleSetName)payload.scaleSetName=scaleSetName;
  if(isolation)payload.isolation=isolation;
  if(tags.length)payload.tags=tags;
  if(os)payload.os=os;
  if(arch)payload.arch=arch;
  const knownRepo=(snapshot.repos||[]).find(r=>String(r?.fullName||'').toLowerCase()===repository.toLowerCase());
  if(Number.isSafeInteger(Number(knownRepo?.installationId))&&Number(knownRepo.installationId)>0){
    payload.installationId=Number(knownRepo.installationId);
  }
  return payload;
}

function preflightStatusBadge(status){
  const norm=String(status||'unknown').toLowerCase();
  const cls=norm==='ready'?'':(norm==='unknown'?' neutral':' warn');
  return '<span class="badge'+cls+'">'+esc(norm)+'</span>';
}

function safePreflightHref(href){
  const raw=String(href||'').trim();
  if(raw.startsWith('#')||(raw.startsWith('/')&&!raw.startsWith('//')&&!raw.includes('\\')))return raw;
  return '';
}

function renderOnboardingPreflightResults(result){
  const container=document.getElementById('onboarding-preflight-results');
  if(!container)return;
  const gh=result?.github||{};
  const labelRoutes=Array.isArray(result?.labelRoutes)?result.labelRoutes:[];
  const profiles=Array.isArray(result?.profiles)?result.profiles:[];
  const hosts=Array.isArray(result?.hostChecks)?result.hostChecks:[];
  const fixes=Array.isArray(result?.fixes)?result.fixes:[];
  const targetLabel=(result?.targetLabels||[])[0]||'runnerhub';

  const summary='<div class="preflight-banner">'+
    '<div><strong>'+esc(result?.repository||'')+'</strong> · '+preflightStatusBadge(result?.status||'unknown')+
    ' <span class="muted small">'+esc(Number(result?.eligibleHostCount||0))+' eligible host(s)</span></div>'+
    '<div class="actions"><code>'+esc(result?.runsOnYaml||('runs-on: '+JSON.stringify(targetLabel)))+'</code>'+
    copyRunnerLabelButton(targetLabel)+'</div></div>';

  const ghBlock='<div class="preflight-block"><h4>GitHub App &amp; permissions</h4>'+
    '<div class="muted small">Status: '+preflightStatusBadge(gh.status||'unverified')+
    ' · Visibility: <strong>'+esc(gh.private===true?'Private':gh.private===false?'Public (unsupported)':'Unknown')+'</strong>'+
    ' · Installation: <strong>'+esc(gh.installationId?String(gh.installationId):'Missing')+'</strong>'+
    ' · Actions: <strong>'+esc(gh.permissionsKnown?(gh.actionsPermission||'none'):'unverified')+'</strong></div>'+
    ((gh.blockers||[]).length?'<ul class="preflight-list">'+(gh.blockers||[]).map(b=>'<li>'+esc(b)+'</li>').join('')+'</ul>':'')+
    ((gh.warnings||[]).length?'<ul class="preflight-list muted small">'+(gh.warnings||[]).map(w=>'<li>'+esc(w)+'</li>').join('')+'</ul>':'')+
    '</div>';

  const routesHtml=labelRoutes.length
    ? '<div class="table-wrap"><table><thead><tr><th>runs-on label</th><th>Pool</th><th>Listener</th><th>Hosts</th><th>Status</th><th>YAML</th></tr></thead><tbody>'+
      labelRoutes.map(route=>'<tr><td><code>'+esc(route.label)+'</code></td><td>'+esc(route.poolName||route.scopeKind||'—')+'</td>'+
        '<td>'+esc(route.listenerState||'—')+'</td><td>'+esc(route.eligibleHostCount??0)+'</td>'+
        '<td>'+preflightStatusBadge(route.status)+(route.detail?' <span class="muted small">'+esc(route.detail)+'</span>':'')+'</td>'+
        '<td>'+copyRunnerLabelButton(route.label)+'</td></tr>').join('')+'</tbody></table></div>'
    : '<div class="muted small">No existing pools serve this repository yet.</div>';

  const profilesHtml=profiles.length
    ? '<div class="preflight-profiles">'+profiles.map(p=>'<div class="preflight-profile-card">'+
        '<div class="preflight-profile-head"><strong>'+esc(p.profile)+'</strong> '+preflightStatusBadge(p.status)+'</div>'+
        '<div class="muted small"><code>'+esc(p.runsOnYaml)+'</code> · '+esc(p.isolation)+' · '+esc(p.eligibleHostCount)+' host(s)</div>'+
        ((p.blockers||[]).length?'<div class="muted small">'+esc(p.blockers.join('; '))+'</div>':'')+
        copyRunnerLabelButton(p.label)+'</div>').join('')+'</div>'
    : '';

  const hostsHtml=hosts.length
    ? '<div class="table-wrap"><table><thead><tr><th>Host</th><th>Provider</th><th>OS / Arch</th><th>State</th><th>Compatibility</th></tr></thead><tbody>'+
      hosts.map(h=>'<tr><td>'+esc(h.hostName||h.hostId)+hostAvailabilityNote(h)+'</td><td>'+esc(h.provider)+'</td>'+
        '<td>'+esc((h.os||'unknown')+' / '+(h.architecture||'unknown'))+'</td><td>'+esc(h.state)+'</td>'+
        '<td>'+(h.eligible?'<span class="badge">eligible</span>':'<span class="badge warn">'+esc((h.mismatches||['blocked']).join(', '))+'</span> <span class="muted small">'+esc(h.reason||'')+'</span>')+'</td></tr>').join('')+'</tbody></table></div>'
    : '<div class="muted small">No active compute hosts enrolled.</div>';

  const fixesHtml=fixes.length
    ? '<div class="preflight-block"><h4>Actionable fixes</h4><ul class="preflight-fixes">'+
      fixes.map(fix=>{
        const safeHref=safePreflightHref(fix.href);
        return '<li><strong>'+esc(fix.title)+'</strong>: '+esc(fix.detail)+
          (safeHref?' <a href="'+esc(safeHref)+'">Open</a>':'')+'</li>';
      }).join('')+'</ul></div>'
    : '<div class="preflight-block"><div class="muted small">No blockers detected. Ready to create or connect this pool.</div></div>';

  const limitations=Array.isArray(result?.limitations)?result.limitations:[];
  const limitationsHtml=limitations.length
    ? '<div class="preflight-block"><div class="muted small">'+limitations.map(item=>esc(item)).join(' ')+'</div></div>'
    : '';

  container.innerHTML=summary+ghBlock+renderConnectionOptions(result)+
    '<div class="preflight-block"><h4>Label routing for '+esc(result?.repository||'')+'</h4>'+routesHtml+'</div>'+
    (profilesHtml?'<div class="preflight-block"><h4>Preset capabilities</h4>'+profilesHtml+'</div>':'')+
    '<div class="preflight-block"><h4>Host capability checks</h4>'+hostsHtml+'</div>'+
    fixesHtml+limitationsHtml;
}

const CONNECTION_KINDS=['shared-standard','shared-publisher','dedicated'];

function renderConnectionOptions(result){
  const options=(Array.isArray(result?.connectionOptions)?result.connectionOptions:[]).filter(o=>CONNECTION_KINDS.includes(o?.kind));
  if(!options.length)return '';
  return '<div class="preflight-block"><h4>How to connect this repository</h4><div class="preflight-profiles">'+options.map(o=>{
    const badge=o.connected?'<span class="badge">connected</span>':o.recommended?'<span class="badge">recommended</span>'
      :o.available?'<span class="badge neutral">available</span>':'<span class="badge warn">not available</span>';
    return '<div class="preflight-profile-card"><div class="preflight-profile-head"><strong>'+esc(o.title)+'</strong> '+badge+'</div>'+
      '<div class="muted small"><code>'+esc('runs-on: '+JSON.stringify(o.label))+'</code>'+(o.poolName?' · '+esc(o.poolName):'')+'</div>'+
      '<div class="muted small">'+esc(o.detail)+'</div>'+
      (o.available&&!o.connected?'<button type="button" class="secondary compact" data-connection-kind="'+esc(o.kind)+'">Choose</button>':'')+'</div>';
  }).join('')+'</div></div>';
}

// Choosing only fills in the matching form; nothing is saved here.
function chooseConnection(kind){
  const option=(lastOnboardingPreflight?.connectionOptions||[]).find(o=>o.kind===kind&&o.available);
  if(!option)return;
  if(kind==='dedicated'){
    document.getElementById('preflight-profile').value='standard';
    applyOnboardingPreflightPreset();
    message('Dedicated repository pool selected. Run the preflight check again, then create the pool.');
    return;
  }
  prefillOrganizationPool(lastOnboardingPreflight.repository,option);
}

async function runOnboardingPreflight(){
  const button=document.getElementById('run-onboarding-preflight');
  const apply=document.getElementById('apply-preflight-pool');
  const container=document.getElementById('onboarding-preflight-results');
  let payload;
  try{
    payload=buildOnboardingPreflightPayload();
  }catch(e){
    message(e.message,'error');
    return;
  }
  const generation=++onboardingPreflightGeneration;
  if(button)button.disabled=true;
  if(apply)apply.disabled=true;
  if(container)container.innerHTML='<div class="muted small">Running repository and host capability preflight…</div>';
  try{
    const result=await j('/api/v1/onboarding/preflight',{
      method:'POST',
      headers:{'content-type':'application/json'},
      body:JSON.stringify(payload)
    });
    if(generation!==onboardingPreflightGeneration)return;
    lastOnboardingPreflight=result;
    lastOnboardingPreflightPayload=payload;
    renderOnboardingPreflightResults(result);
    const canApply=Boolean(result?.ready)&&Number(result?.github?.installationId)>0;
    if(apply)apply.disabled=!canApply;
  }catch(e){
    if(generation!==onboardingPreflightGeneration)return;
    lastOnboardingPreflight=null;
    lastOnboardingPreflightPayload=null;
    if(container)container.innerHTML='<div class="status-message error">'+esc(e.message||'Preflight check failed.')+'</div>';
    message(e.message||'Preflight check failed.','error');
  }finally{
    if(generation===onboardingPreflightGeneration&&button)button.disabled=false;
  }
}

async function applyOnboardingPreflightPool(){
  if(!lastOnboardingPreflight?.ready||!lastOnboardingPreflightPayload)return;
  const installationId=Number(lastOnboardingPreflight?.github?.installationId||lastOnboardingPreflightPayload.installationId);
  if(!Number.isSafeInteger(installationId)||installationId<=0){
    message('A verified GitHub App installation ID is required before connecting.','error');
    return;
  }
  const apply=document.getElementById('apply-preflight-pool');
  if(apply)apply.disabled=true;
  const payload=lastOnboardingPreflightPayload;
  const label=(lastOnboardingPreflight.targetLabels||[payload.scaleSetName||'runnerhub'])[0];
  let saved;
  try{
    if(label==='runnerhub'&&payload.isolation==='container-trusted'&&!(payload.tags||[]).length){
      saved=await j('/api/v1/github/connect',{
        method:'POST',
        headers:{'content-type':'application/json'},
        body:JSON.stringify({
          installationId,
          repository:lastOnboardingPreflight.repository,
          scaleSetName:'runnerhub',
          maxConcurrency:payload.maxConcurrency,
          isolation:payload.isolation,
          resources:payload.resources
        })
      });
    }else if(label==='runnerhub-publisher'){
      saved=await j('/api/v1/github/publisher',{
        method:'POST',
        headers:{'content-type':'application/json'},
        body:JSON.stringify({
          installationId,
          repository:lastOnboardingPreflight.repository,
          enabled:true,
          maxConcurrency:payload.maxConcurrency,
          resources:payload.resources
        })
      });
    }else{
      saved=await j('/api/v1/github/profile',{
        method:'POST',
        headers:{'content-type':'application/json'},
        body:JSON.stringify({
          installationId,
          repository:lastOnboardingPreflight.repository,
          name:label,
          enabled:true,
          tags:payload.tags||[],
          isolation:payload.isolation||'container-trusted',
          maxConcurrency:payload.maxConcurrency,
          resources:payload.resources
        })
      });
    }
    const repo=lastOnboardingPreflight.repository;
    message('Pool '+label+' configured for '+repo+'. '+(saved?.notice?saved.notice+'. ':'')+'Wait for listener readiness, then run a smoke workflow.','success');
    const epoch=pageEpoch;
    await refresh();
    if(epoch!==pageEpoch)return; // Someone else may be looking now.
    const container=document.getElementById('onboarding-preflight-results');
    if(container){
      const notice='<div class="status-message success"><strong>Connection requested:</strong> Pool <code>'+esc(label)+
        '</code> configured for <strong>'+esc(repo)+'</strong>. '+
        'Wait for listener readiness, then run a smoke workflow with <code>'+esc('runs-on: '+JSON.stringify(label))+'</code>. '+
        copyRunnerLabelButton(label)+'</div>';
      container.innerHTML=notice+container.innerHTML;
    }
  }catch(e){
    message(e.message||'Could not create pool.','error');
    if(apply)apply.disabled=false;
  }
}

async function copySmokeWorkflow(){
  try{
    await navigator.clipboard.writeText(smokeWorkflow);
    message('Smoke workflow copied. Add it to a trusted private repo as .github/workflows/runnerhub-smoke.yml and run it manually.','success');
  }catch{
    // Repository cards offer copying too; the manual fallback must be visible.
    const quickstart=document.getElementById('repository-quickstart');
    if(quickstart)quickstart.open=true;
    const textarea=document.getElementById('smoke-workflow');
    textarea.focus();textarea.select();
    message('Clipboard unavailable. The workflow is selected for manual copy.','error');
  }
}

let smokeVerificationGeneration=0;

function renderSmokeJobSuccess(state){
  const el=document.getElementById('smoke-job-success');
  if(!el)return;
  if(!state){
    if(el.classList)el.classList.toggle('hidden',true);
    el.innerHTML='';
    return;
  }
  if(el.classList)el.classList.toggle('hidden',false);
  el.innerHTML='<span class="badge">Smoke verified</span> <strong>'+esc(state.repository)+'</strong> · run <code>#'+esc(state.runId)+'</code> · job <code>#'+esc(state.jobId)+'</code>';
}

function resetSmokeVerification(){
  smokeVerificationGeneration++;
  verifiedSmokeJob=null;
  const input=document.getElementById('smoke-job-url');
  const button=document.getElementById('verify-smoke-job');
  const status=document.getElementById('smoke-job-status');
  if(input)input.value='';
  if(button)button.disabled=false;
  if(status){
    status.className='';
    status.textContent='After the workflow finishes, paste the link to its smoke job.';
  }
  renderSmokeJobSuccess(null);
  if(lastOnboardingChecklistArgs)renderOnboardingChecklist(...lastOnboardingChecklistArgs);
}

// Smoke jobs run on standard (non-privileged) capacity: a repository's
// default pool, or a shared organization pool of the standard workload class
// whatever its label (the setup form defaults it to runnerhub-org).
function isSmokeStandardPool(pool){
  if(pool?.scope?.kind==='organization')return String(pool.isolation||'').toLowerCase()==='container-trusted';
  return isStandardPool(pool);
}
async function verifySmokeJob(){
  const input=document.getElementById('smoke-job-url');
  const button=document.getElementById('verify-smoke-job');
  const status=document.getElementById('smoke-job-status');
  let url;
  try{url=new URL(input.value.trim())}catch{}
  const match=url?.pathname.match(/^\/([^/]+)\/([^/]+)\/actions\/runs\/([1-9][0-9]*)\/job\/([1-9][0-9]*)\/?$/);
  if(url?.origin!=='https://github.com'||!match){
    verifiedSmokeJob=null;
    status.className='status-message error';
    status.textContent='Paste the GitHub URL for the smoke job.';
    renderSmokeJobSuccess(null);
    if(lastOnboardingChecklistArgs)renderOnboardingChecklist(...lastOnboardingChecklistArgs);
    return;
  }
  const [,owner,name,runId,jobId]=match;
  const repository=owner+'/'+name;
  const compareRepo=value=>String(value||'').toLowerCase()===repository.toLowerCase();
  const eligiblePools=()=>{
    if(!auth.authenticated||!(snapshot.repos||[]).some(repo=>repo.private&&compareRepo(repo.fullName)))return [];
    return (snapshot.pools||[]).filter(pool=>isSmokeStandardPool(pool)&&Number(pool.githubInstallationId)>0&&
      !pool.scaleSetDisabled&&(compareRepo(repoName(pool))||orgPoolRepositories(pool).some(compareRepo)));
  };
  if(!eligiblePools().length){
    verifiedSmokeJob=null;
    status.className='status-message error';
    status.textContent='Sign in and connect the standard runner for this private repository first.';
    renderSmokeJobSuccess(null);
    if(lastOnboardingChecklistArgs)renderOnboardingChecklist(...lastOnboardingChecklistArgs);
    return;
  }
  const generation=++smokeVerificationGeneration;
  status.className='status-message';
  status.textContent='Checking RunnerHub worker history…';
  button.disabled=true;
  try{
    const query=new URLSearchParams({repository,jobId,limit:'100'});
    const page=await j('/api/v1/workers/history?'+query);
    if(generation!==smokeVerificationGeneration)return;
    const poolIDs=new Set(eligiblePools().map(pool=>pool.id));
    const matched=(page.items||[]).filter(worker=>compareRepo(worker.repository||repoName(worker))&&
      String(worker.githubJobId||worker.jobId)===jobId&&String(worker.workflowRunId)===runId&&poolIDs.has(worker.poolId)&&
      String(worker.jobName||'').trim().toLowerCase()==='smoke');
    const passed=matched.some(worker=>['completed','cleanup_pending','deleting','deleted'].includes(worker.state)&&
      ['success','succeeded'].includes(String(worker.jobResult||'').trim().toLowerCase()));
    verifiedSmokeJob=passed?{repository,runId,jobId,url:url.href}:null;
    status.className='status-message '+(passed?'success':'error');
    status.textContent=passed?'Smoke job passed on the standard runner for '+repository+'.':
      'A successful smoke job could not be verified in RunnerHub worker history.';
    renderSmokeJobSuccess(verifiedSmokeJob);
    if(lastOnboardingChecklistArgs)renderOnboardingChecklist(...lastOnboardingChecklistArgs);
  }catch{
    if(generation===smokeVerificationGeneration){
      verifiedSmokeJob=null;
      status.className='status-message error';
      status.textContent='RunnerHub worker history is unavailable. Try again after refreshing.';
      renderSmokeJobSuccess(null);
      if(lastOnboardingChecklistArgs)renderOnboardingChecklist(...lastOnboardingChecklistArgs);
    }
  }finally{
    if(generation===smokeVerificationGeneration)button.disabled=false;
  }
}
