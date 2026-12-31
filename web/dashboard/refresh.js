// Dashboard refresh feature. Bundled into a private scope; see docs/DASHBOARD.md.
// Signed-out placeholders always offer the next step, not only a statement:
// the GitHub sign-in button otherwise lives only on the Repositories page.
function needsGitHubSetup(){
  return !auth.enabled&&typeof auth.setupUrl==='string'&&auth.setupUrl.startsWith('/setup/');
}
function signInPrompt(text,prominent=false){
  const setup=needsGitHubSetup();
  const action=auth.expired
    ? '<a class="button'+(prominent?'':' secondary compact')+'" href="/">Reload</a>'
    : auth.enabled
    ? '<a class="button'+(prominent?'':' secondary compact')+'" href="/auth/github/login">Sign in with GitHub</a>'
    : setup
    ? '<a class="button'+(prominent?'':' secondary compact')+'" href="'+esc(auth.setupUrl)+'">Connect GitHub</a>'
    : '<a class="button secondary'+(prominent?'':' compact')+'" data-use-token href="#repositories-section">Use an API token</a>';
  return '<div class="sign-in-prompt"><span class="muted">'+esc(text)+'</span>'+action+'</div>';
}

// j() sends the bearer token whenever one is entered, even alongside a GitHub
// session, so the effective credential is both. Keying on both keeps cached
// sections from one credential out of another credential's dashboard.
// The person comes first and what they may see second: see dashboardPerson.
function currentDashboardIdentity(){
  if(!canUseAPI())return JSON.stringify(['signed-out']);
  const {via,user,role,owner}=auth.access||{};
  return JSON.stringify([['github',auth.authenticated&&auth.user,'token',apiKey(),'as',via,user].join(':'),role,owner]);
}
function dashboardPerson(identity){return identity&&JSON.parse(identity)[0]}

// The public source of the running version. Published images report the full
// commit ID, which the public export tags as source-<commit>. Any other version
// keeps the repository link that index.html already has.
const SOURCE_REPOSITORY_URL='https://github.com/eutelic/runnerhub-public';
function sourceURL(version){
  if(typeof version==='string'){
    if(/^[0-9a-f]{40}$/.test(version))return SOURCE_REPOSITORY_URL+'/tree/source-'+version;
    if(/^v\d+\.\d+\.\d+(?:-[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$/.test(version))return SOURCE_REPOSITORY_URL+'/tree/'+version;
  }
  return SOURCE_REPOSITORY_URL;
}
function renderSourceLink(versions){
  if(els.sourceLink)els.sourceLink.href=sourceURL(versions?.agents?.controlPlaneRevision);
}

// Nothing is known about the sign-in yet, which is not the same as signed out.
function renderUnknownDashboard(){
  // Start from the signed-out page, which holds no fetched data.
  renderSignedOutDashboard();
  els.deployerStatus.innerHTML=unavailable('Deployer status');
  if(els.deployerAppsList)els.deployerAppsList.textContent='';
  els.fleetOverview.innerHTML=unavailable('Fleet health');
  els.hosts.innerHTML=unavailable('Hosts');
  els.pools.innerHTML=unavailable('Pools');
  els.activeRunners.innerHTML=unavailable('Runners');
  if(els.historyResults)els.historyResults.innerHTML=unavailable('Worker history');
  els.audit.innerHTML=unavailable('Audit events');
  els.ciEfficiency.innerHTML=unavailable('CI efficiency');
  if(els.queueLatency)els.queueLatency.innerHTML=unavailable('Queue latency');
  els.authstatus.textContent='Sign-in status could not be checked.';
  els.dataFreshness.textContent='Refresh failed';
}

function fmtClock(at){
  return new Date(at).toLocaleTimeString([],{hour:'numeric',minute:'2-digit',second:'2-digit'});
}

// The header's claim about age must hold for the oldest list still on screen.
function freshnessText(failedReads,partial,now=Date.now()){
  const core=['hosts','pools','workers'];
  const stale=core.filter(key=>failedReads.has(key)&&loaded(key)).map(key=>snapshotAt[key]);
  const from=stale.length?'data from '+fmtClock(Math.min(...stale)):'';
  if(core.every(key=>failedReads.has(key)))return 'Refresh failed'+(from?' · '+from:'');
  return (partial?'Partial update · ':'Updated · ')+(from||fmtClock(now));
}

function renderSignedOutDashboard(){
  renderSourceLink(null);
  const view=needsGitHubSetup()?'Connect GitHub to see this.':'Sign in to view.';
  els.hosts.innerHTML=els.pools.innerHTML=els.activeRunners.innerHTML=els.audit.innerHTML=els.ciEfficiency.innerHTML=signInPrompt(view);
  if(els.queueLatency)els.queueLatency.innerHTML=signInPrompt(view);
  if(els.historyResults)els.historyResults.innerHTML=signInPrompt(view);
  els.fleetOverview.innerHTML='<div class="empty sign-in-empty">'+signInPrompt(auth.expired||(needsGitHubSetup()?'RunnerHub is running. Connect it to GitHub to finish the setup.':'Sign in to view your runner fleet.'),true)+'</div>';
  const alerts=document.getElementById('fleet-alerts');
  if(alerts)alerts.innerHTML='';
  resetFleetAlertState();
  renderAlertDelivery(null);
  show(els.fleetWarning,false);
  els.deployerSummary.textContent='';
  show(els.repairDeployer,false);
  els.deployerStatus.innerHTML='<span class="muted">'+view+'</span>';
  if(els.deployerAppsList)els.deployerAppsList.textContent=needsGitHubSetup()?'Connect GitHub to manage TrueNAS apps.':'Sign in to manage TrueNAS apps.';
  els.activeRunnerSummary.textContent='';
  renderGitHubQueue();
  els.repos.innerHTML='';
  renderAccessGrants(null);
  renderMachineBootstrap();
  els.dataFreshness.textContent=needsGitHubSetup()?'Not set up yet':'Sign in required';
}

// A list that never loaded is unknown, not empty.
function loaded(...keys){return keys.every(key=>Object.hasOwn(snapshot,key))}
function unavailable(what){
  return '<div class="empty">'+esc(what)+' could not be loaded. RunnerHub retries while Auto-refresh is on.</div>';
}

// "hosts, pools: Failed to fetch" rather than the same message once per list.
function refreshErrorText(errors){
  const groups=new Map();
  for(const error of errors){
    const [,key='',reason=error]=/^([A-Za-z]+): ([\s\S]*)$/.exec(error)||[];
    groups.set(reason,[...(groups.get(reason)||[]),key]);
  }
  return [...groups].map(([reason,keys])=>{
    const names=keys.filter(Boolean).join(', ');
    return (names?names+': ':'')+reason.slice(0,200);
  }).join(' · ');
}

async function refresh(force=false){
  if(refreshInFlight){
    refreshPending=true;
    refreshPendingForce=refreshPendingForce||force;
    if(activeRefreshController&&currentDashboardIdentity()!==activeRefreshIdentity){
      activeRefreshController.abort(new Error('identity changed'));
    }
    return;
  }
  refreshInFlight=true;
  const generation=++refreshGeneration;
  const hides=pageHides;
  const cycleController=typeof AbortController==='function'?new AbortController():null;
  activeRefreshController=cycleController;
  if(els.refreshNow)els.refreshNow.disabled=true;
  if(els.dataFreshness)els.dataFreshness.textContent='Refreshing…';
  try{
    const requestOpts=cycleController?{signal:cycleController.signal}:{};
    if(!authLoadedAt||force||Date.now()-authLoadedAt>60000)await loadAuth(requestOpts);
    if(generation!==refreshGeneration)return;
    const known=Boolean(authLoadedAt||auth.expired);
    if(pageHidden&&(hides!==pageHides||!known)){
      if(authErrorText)explainHiddenPage('This page stays hidden until your sign-in can be checked. '+authErrorText+' Trying again every 10 seconds.');
      if(els.dataFreshness)els.dataFreshness.textContent='Refresh failed';
      return;
    }
    renderAccess();
    const canAPI=canUseAPI();
    const identity=currentDashboardIdentity();
    signedOut=!canAPI;
    if(identity!==dashboardIdentity){
      const first=!dashboardIdentity;
      const samePerson=dashboardPerson(identity)===dashboardPerson(dashboardIdentity);
      dashboardIdentity=identity;
      if(samePerson){
        // Another role. Everything is read again, and refused if it has to be.
        clearDashboardData();
        document.getElementById('history-results').innerHTML='';
        document.getElementById('history-count').textContent='';
        updateHistoryFilterSuggestions();
      // Data that arrived before the first status is this visitor's own.
      }else if(pageHasData&&(signedOut||!first))forgetPage();
      else clearDashboardSnapshot();
      if(known){
        const {via,user}=auth.access||{};
        updateVisit(!canAPI?'':via?via+':'+user:auth.authenticated?'github:'+auth.user:'');
      }
      if(signedOut)tidySignedOutPage();
      else{
        renderMachineBootstrap();
        void refreshMachineOperation();
        void refreshRecentOperations();
      }
    }
    if(pageHidden)showPage();
    activeRefreshIdentity=identity;
    const cycleEpoch=snapshotGeneration;
    const isCurrent=()=>generation===refreshGeneration&&cycleEpoch===snapshotGeneration&&
      currentDashboardIdentity()===identity;
    if(!canAPI){
      // Clear first: it also writes loading texts, which would stay.
      clearDashboardSnapshot();
      if(authKnown)renderSignedOutDashboard();
      else renderUnknownDashboard();
      return;
    }
    const coreErrors=[];
    let tokenRejected=false;
    const failedReads=new Set();
    const collect=async(key,url,fallback)=>{
      try{
        let data=await j(url,requestOpts);
        // The server can answer null for an empty list; null otherwise means never loaded.
        if(data===null&&Array.isArray(fallback))data=[];
        if(isCurrent()){snapshot[key]=data;snapshotAt[key]=Date.now()}
        return data;
      }catch(e){
        // Viewers and operators are refused this one by design.
        if(key==='deployer'&&e?.status===403&&/is turned off/.test(e.message)){
          const off={available:false,disabled:true,detail:String(e.message)};
          // Kept, so that a later failed read does not bring the page back.
          if(isCurrent())snapshot[key]=off;
          return off;
        }
        if(key==='deployer'&&e?.status===403&&/requires admin access/.test(e.message)){
          if(isCurrent())delete snapshot[key];
          return {available:false,adminOnly:true,detail:'Deployer configuration requires admin access.'};
        }
        if(e?.status===401)authLoadedAt=0;
        // These two are answered for the GitHub session, not for the token.
        if(e?.status===401&&apiKey()&&key!=='repos'&&key!=='installations')tokenRejected=true;
        failedReads.add(key);
        if(isCurrent())coreErrors.push(key+': '+String(e.message||e));
        // A denied read must not keep showing data fetched with other access.
        if(e?.status===401||e?.status===403){
          if(isCurrent())delete snapshot[key];
          return fallback;
        }
        return Object.hasOwn(snapshot,key)?snapshot[key]:fallback;
      }
    };
    const hostsP=collect('hosts','/api/v1/hosts',[]);
    const poolsP=collect('pools','/api/v1/pools',[]);
    const workersP=collect('workers','/api/v1/workers?excludeDeleted=true',[]);
    const progressP=collect('progress','/api/v1/workers/progress',[]);
    const auditP=collect('audit','/api/v1/audit?limit=12',[]);
    const scalesetsP=collect('scalesets','/api/v1/scalesets/status',[]);
    const runtimeP=collect('runtime','/api/v1/runtime-health',[]);
    const fleetAlertsP=collect('fleetAlerts','/api/v1/fleet-alerts',[]);
    const alertDeliveryP=collect('alertDelivery','/api/v1/fleet-alert-delivery',null);
    const deployerP=collect('deployer','/api/v1/deployer/status',{available:false,detail:'Deployer status could not be loaded.'});
    const maintenanceP=collect('maintenance','/api/v1/maintenance',{paused:false,activeWorkers:0,phase:'unknown'});
    const versionsP=collect('versions','/api/v1/fleet/versions',null);

    const inventoryDue=auth.authenticated&&(force||!snapshot.repos||!snapshot.installations||
      Date.now()-repositoryInventoryAt>60000);
    const reposP=auth.authenticated
      ?(inventoryDue?collect('repos','/api/v1/github/connected-repositories',[]):Promise.resolve(snapshot.repos))
      :Promise.resolve([]);
    const installationsP=auth.authenticated
      ?(inventoryDue?collect('installations','/api/v1/github/installations',[]):Promise.resolve(snapshot.installations))
      :Promise.resolve([]);
    const inventoryDone=auth.authenticated&&inventoryDue
      ?Promise.all([reposP,installationsP]).then(res=>{if(isCurrent())repositoryInventoryAt=Date.now();return res})
      :Promise.all([reposP,installationsP]);

    const accessDone=!auth.authenticated||inventoryDue?loadAccessGrants(requestOpts,isCurrent):null;

    let fleetCoreData=null;
    const fleetCoreDone=Promise.all([hostsP,poolsP,workersP,progressP,scalesetsP,runtimeP,versionsP])
      .then(([h,p,w,progress,statuses,runtimeHealth,versions])=>{
        if(!isCurrent())return;
        renderSourceLink(versions);
        if(!loaded('scalesets'))statuses=null;
        if(!loaded('runtime'))runtimeHealth=null;
        fleetCoreData={h,p,w,progress,statuses,runtimeHealth};
        const poolByID=new Map((p||[]).map(x=>[x.id,x]));
        const hostByID=new Map((h||[]).map(x=>[x.id,x]));
        const progressByWorker=new Map((progress||[]).map(x=>[x.workerId,x]));
        if(loaded('hosts','pools','workers'))renderFleetOverview(h,p,w,statuses,runtimeHealth,progress,recommendationCache.value);
        else els.fleetOverview.innerHTML=unavailable('Fleet health');
        if(loaded('hosts'))renderHosts(h,w,poolByID);
        else els.hosts.innerHTML=unavailable('Hosts');
        if(loaded('pools'))renderPools(p,statuses,runtimeHealth,recommendationCache.value,h,w,progress);
        else els.pools.innerHTML=unavailable('Pools');
        renderGitHubQueue();
        if(loaded('workers')){
          renderActiveRunners(w,poolByID,hostByID,progressByWorker);
        }else{
          els.activeRunners.innerHTML=unavailable('Runners');
          els.activeRunnerSummary.textContent='';
        }
        if(efficiencyCache.at&&loaded('pools'))renderCIEfficiency(efficiencyCache.value);
        if(latencyCache.at)renderQueueLatency(latencyCache.value,latencyCache.error);
        return fleetCoreData;
      });

    const fleetAlertsDone=fleetAlertsP.then(fleetAlerts=>{
      if(!isCurrent())return;
      // Without a first successful read, "no alerts" would be a guess.
      if(loaded('fleetAlerts')){renderPersistentFleetAlerts(fleetAlerts);return}
      // Never loaded, or access was refused: old alerts and their buttons must go.
      const alerts=document.getElementById('fleet-alerts');
      if(alerts)alerts.innerHTML='';
      resetFleetAlertState();
    });

    const alertDeliveryDone=alertDeliveryP.then(status=>{if(isCurrent())renderAlertDelivery(status)});

    const auditDone=auditP.then(a=>{
      if(!isCurrent())return;
      if(!loaded('audit')){els.audit.innerHTML=unavailable('Audit events');return}
      renderPreservingTableScroll(els.audit,tab(a,[
        ['When',x=>fmtTime(x.createdAt)],
        ['Who',x=>x.actor||''],
        ['Action',x=>x.action],
        ['Result',x=>x.result],
        ['Detail',x=>x.safeDetail||'']
      ]));
    });

    const deployerDone=Promise.all([deployerP,maintenanceP]).then(([deployer,maintenance])=>{
      if(!isCurrent())return;
      renderDeployerStatus(deployer,maintenance);
    });

    // Choosing a host starts a port check on it, so wait until the feature is known to be on.
    const portHostsDone=Promise.all([hostsP,deployerP]).then(([h,deployer])=>{
      if(isCurrent()&&loaded('deployer')&&!deployer?.disabled)renderDeployerPortHosts(h);
    });

    const reposDone=Promise.all([hostsP,poolsP,scalesetsP,runtimeP,inventoryDone])
      .then(([h,p,statuses,runtimeHealth,[repos,installations]])=>{
        if(!isCurrent())return;
        // null marks a list that never loaded, so it is not counted as zero.
        const known=(key,value)=>loaded(key)?value:null;
        const inventory=(key,value)=>auth.authenticated?known(key,value):value;
        h=known('hosts',h);
        statuses=known('scalesets',statuses);
        renderOnboardingChecklist(h,known('pools',p),statuses,
          inventory('installations',installations),inventory('repos',repos));
        // App discovery may have rendered before the repository inventory
        // arrived; refill its publishing-repository choices now.
        if(deployerAppsRenderedWithoutRepos&&deployerAppsLast&&snapshot.repos)
          renderManagedDeployerApps(deployerAppsLast);
        renderGitHubQueue();
        restoreConnected();
        renderConnectAll();
        void connectPickedRepositories();
        void findFirstJobs(requestOpts);
        // An open form stays, unless a list it was made from was refused.
        if(auth.authenticated&&(!loaded('repos','pools')||!els.repos.querySelector('.repo-config[open]'))){
          // Without the pool list every repository would offer Connect.
          if(!loaded('repos','pools')){
            lastRepoRenderArgs=null;
            els.repos.innerHTML=unavailable(loaded('repos')?'Runner pools':'Connected repositories');
          }else renderRepos(repos||[],p||[],statuses,runtimeHealth||[],h,inventory('installations',installations));
        }
      });

    const recommendationDone=poolsP.then(async p=>{
      if(!isCurrent())return;
      const now=Date.now();
      const poolList=p||[];
      const poolKey=poolList.map(pool=>String(pool.id)).sort().join(',');
      if(force||poolKey!==recommendationCache.key||now-recommendationCache.at>30000){
        const failures=[];
        let pairs;
        try{
          const all=await j('/api/v1/pools/recommendations',requestOpts)||{};
          pairs=poolList.map(pool=>[pool.id,Object.hasOwn(all,pool.id)?all[pool.id]:null]);
        }catch(e){
          if(e?.status===401)authLoadedAt=0;
          failures.push('recommendations: '+String(e.message||e));
          pairs=poolList.map(pool=>[pool.id,recommendationCache.value.get(pool.id)||null]);
        }
        if(!isCurrent())return;
        recommendationCache={key:poolKey,at:Date.now(),value:new Map(pairs),errors:failures};
        if(fleetCoreData&&loaded('hosts','pools','workers')){
          renderFleetOverview(fleetCoreData.h,fleetCoreData.p,fleetCoreData.w,
            fleetCoreData.statuses,fleetCoreData.runtimeHealth,fleetCoreData.progress,recommendationCache.value);
        }
        if(fleetCoreData&&loaded('pools')){
          renderPools(fleetCoreData.p,fleetCoreData.statuses,fleetCoreData.runtimeHealth,
            recommendationCache.value,fleetCoreData.h,fleetCoreData.w,fleetCoreData.progress);
        }
      }
    });

    const efficiencyDone=poolsP.then(async p=>{
      if(!isCurrent())return;
      if(!loaded('pools')){els.ciEfficiency.innerHTML=unavailable('CI efficiency');return}
      const now=Date.now();
      const connectedRepoNames=[...new Set((p||[])
        .filter(pool=>pool.scope?.kind==='repository'&&pool.scope.owner&&pool.scope.repository)
        .map(pool=>pool.scope.owner+'/'+pool.scope.repository))];
      const efficiencyKey=[...connectedRepoNames].sort().join(',');
      if(force||efficiencyKey!==efficiencyCache.key||now-efficiencyCache.at>60000){
        const entries=await Promise.all(connectedRepoNames.map(async repository=>{
          const [owner,name]=repository.split('/');
          try{return {repository,data:await j('/api/v1/repositories/'+encodeURIComponent(owner)+'/'+encodeURIComponent(name)+'/ci-efficiency?window=30d',requestOpts)}}
          catch(e){
            if(e?.status===401)authLoadedAt=0;
            return {repository,error:String(e.message||e)};
          }
        }));
        if(!isCurrent())return;
        const failures=entries.filter(item=>item.error);
        efficiencyCache={key:efficiencyKey,at:Date.now(),value:entries,
          errors:failures.length?[failures.length+' CI efficiency result(s) unavailable']:[]};
      }
      if(isCurrent())renderCIEfficiency(efficiencyCache.value);
    });

    const latencyDone=(async()=>{
      if(!isCurrent())return;
      const now=Date.now();
      if(force||now-latencyCache.at>60000){
        try{
          const data=await j('/api/v1/latency?window=30d',requestOpts);
          if(!isCurrent())return;
          latencyCache={at:Date.now(),value:data,error:''};
        }catch(e){
          if(e?.status===401)authLoadedAt=0;
          if(!isCurrent())return;
          latencyCache={at:Date.now(),value:e?.status===401||e?.status===403?null:latencyCache.value,error:String(e.message||e)};
        }
      }
      if(isCurrent())renderQueueLatency(latencyCache.value,latencyCache.error);
    })();

    await Promise.all([
      fleetCoreDone,fleetAlertsDone,alertDeliveryDone,auditDone,deployerDone,portHostsDone,reposDone,
      recommendationDone,efficiencyDone,latencyDone,accessDone
    ]);
    if(!isCurrent())return;
    const errors=[
      ...coreErrors,
      ...recommendationCache.errors,
      ...efficiencyCache.errors,
      ...(latencyCache.error?['queue latency unavailable']:[])
    ];
    apiTokenRejected=tokenRejected;
    if(tokenRejected)show(els.legacy,true);
    if(errors.length){
      els.fleetWarning.textContent=(tokenRejected?'The API token was not accepted. Check it under Repositories, Advanced: API token. ':'')+
        'Some data could not be refreshed ('+refreshErrorText(errors)+'). Last successful values are shown where available; check Diagnostics if this continues.';
      show(els.fleetWarning,true);
    }else show(els.fleetWarning,false);
    if(activityPageVisible()&&
      (force||Date.now()-historyLastUpdated>30000))void loadHistory();
    els.dataFreshness.textContent=freshnessText(failedReads,errors.length>0);
  }catch(e){
    if(generation===refreshGeneration){
      if(els.fleetWarning){
        els.fleetWarning.textContent='Refresh failed: '+String(e.message||e)+'. Previously loaded data may be stale.';
        show(els.fleetWarning,true);
      }
      if(els.dataFreshness)els.dataFreshness.textContent='Refresh failed';
    }
  }finally{
    if(generation===refreshGeneration){
      activeRefreshController=null;
      activeRefreshIdentity='';
      refreshInFlight=false;
      if(els.refreshNow)els.refreshNow.disabled=false;
      if(refreshPending){
        const pendingForce=refreshPendingForce;
        refreshPending=false;refreshPendingForce=false;
        void refresh(pendingForce);
      }
    }
  }
}

