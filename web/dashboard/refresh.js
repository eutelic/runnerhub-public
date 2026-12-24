// Dashboard refresh feature. Bundled into a private scope; see docs/DASHBOARD.md.
// Signed-out placeholders always offer the next step, not only a statement:
// the GitHub sign-in button otherwise lives only on the Repositories page.
function signInPrompt(text,prominent=false){
  const setup=!auth.enabled&&typeof auth.setupUrl==='string'&&auth.setupUrl.startsWith('/setup/');
  const action=auth.enabled
    ? '<a class="button'+(prominent?'':' secondary compact')+'" href="/auth/github/login">Sign in with GitHub</a>'
    : setup
    ? '<a class="button'+(prominent?'':' secondary compact')+'" href="'+esc(auth.setupUrl)+'">Connect GitHub</a>'
    : '<a class="button secondary'+(prominent?'':' compact')+'" href="#repositories-section">Use an API token</a>';
  return '<div class="sign-in-prompt"><span class="muted">'+esc(text)+'</span>'+action+'</div>';
}

// j() sends the bearer token whenever one is entered, even alongside a GitHub
// session, so the effective credential is both. Keying on both keeps cached
// sections from one credential out of another credential's dashboard.
function currentDashboardIdentity(){
  const parts=[];
  if(auth.authenticated)parts.push('github:'+String(auth.user||''));
  if(els.token.value)parts.push('token:'+els.token.value);
  return parts.length?parts.join('|'):'signed-out';
}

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

function renderSignedOutDashboard(){
  renderSourceLink(null);
  els.hosts.innerHTML=els.pools.innerHTML=els.activeRunners.innerHTML=els.workers.innerHTML=els.audit.innerHTML=els.ciEfficiency.innerHTML=signInPrompt('Sign in to view.');
  if(els.queueLatency)els.queueLatency.innerHTML=signInPrompt('Sign in to view.');
  els.fleetOverview.innerHTML='<div class="empty sign-in-empty">'+signInPrompt('Sign in to view your runner fleet.',true)+'</div>';
  const alerts=document.getElementById('fleet-alerts');
  if(alerts)alerts.innerHTML='';
  resetFleetAlertState();
  renderAlertDelivery(null);
  show(els.fleetWarning,false);
  els.deployerSummary.textContent='';
  show(els.repairDeployer,false);
  els.deployerStatus.innerHTML='<span class="muted">Sign in to view.</span>';
  if(els.deployerAppsList)els.deployerAppsList.textContent='Sign in to manage TrueNAS apps.';
  els.activeRunnerSummary.textContent='';
  els.workerSummary.textContent='';
  renderGitHubQueue();
  els.repos.innerHTML='';
  renderAccessGrants(null);
  els.dataFreshness.textContent='Sign in required';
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
  const cycleController=typeof AbortController==='function'?new AbortController():null;
  activeRefreshController=cycleController;
  if(els.refreshNow)els.refreshNow.disabled=true;
  if(els.dataFreshness)els.dataFreshness.textContent='Refreshing…';
  try{
    const requestOpts=cycleController?{signal:cycleController.signal}:{};
    if(!authLoadedAt||force||Date.now()-authLoadedAt>60000)await loadAuth(requestOpts);
    if(generation!==refreshGeneration)return;
    const canAPI=auth.authenticated||Boolean(els.token.value);
    const identity=currentDashboardIdentity();
    if(identity!==dashboardIdentity){
      dashboardIdentity=identity;
      clearDashboardSnapshot();
    }
    activeRefreshIdentity=identity;
    const cycleEpoch=snapshotGeneration;
    const isCurrent=()=>generation===refreshGeneration&&cycleEpoch===snapshotGeneration&&
      currentDashboardIdentity()===identity;
    if(!canAPI){
      renderSignedOutDashboard();
      clearDashboardSnapshot();
      return;
    }
    const coreErrors=[];
    const collect=async(key,url,fallback)=>{
      try{
        const data=await j(url,requestOpts);
        if(isCurrent())snapshot[key]=data;
        return data;
      }catch(e){
        if(e?.status===401)authLoadedAt=0;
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
    const deployerP=collect('deployer','/api/v1/deployer/status',{available:false,detail:'Not available'});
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
        fleetCoreData={h,p,w,progress,statuses,runtimeHealth};
        const poolByID=new Map((p||[]).map(x=>[x.id,x]));
        const hostByID=new Map((h||[]).map(x=>[x.id,x]));
        const progressByWorker=new Map((progress||[]).map(x=>[x.workerId,x]));
        renderFleetOverview(h,p,w,statuses,runtimeHealth,progress,recommendationCache.value);
        renderDeployerPortHosts(h);
        renderHosts(h,w,poolByID);
        renderPools(p,statuses,runtimeHealth,recommendationCache.value,h,w,progress);
        renderActiveRunners(w,poolByID,hostByID,progressByWorker);
        renderGitHubQueue();
        renderWorkers(w,poolByID);
        if(efficiencyCache.at)renderCIEfficiency(efficiencyCache.value);
        if(latencyCache.at)renderQueueLatency(latencyCache.value,latencyCache.error);
        return fleetCoreData;
      });

    const fleetAlertsDone=fleetAlertsP.then(fleetAlerts=>{
      if(!isCurrent())return;
      renderPersistentFleetAlerts(fleetAlerts);
    });

    const alertDeliveryDone=alertDeliveryP.then(status=>{if(isCurrent())renderAlertDelivery(status)});

    const auditDone=auditP.then(a=>{
      if(!isCurrent())return;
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

    const reposDone=Promise.all([hostsP,poolsP,scalesetsP,runtimeP,inventoryDone])
      .then(([h,p,statuses,runtimeHealth,[repos,installations]])=>{
        if(!isCurrent())return;
        renderOnboardingChecklist(h,p,statuses,installations,repos);
        // App discovery may have rendered before the repository inventory
        // arrived; refill its publishing-repository choices now.
        if(deployerAppsRenderedWithoutRepos&&deployerAppsLast&&snapshot.repos)
          renderManagedDeployerApps(deployerAppsLast);
        renderGitHubQueue();
        renderConnectAll();
        if(auth.authenticated&&!els.repos.querySelector('.repo-config[open]'))
          renderRepos(repos||[],p||[],statuses||[],runtimeHealth||[],h||[],installations||[]);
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
        if(fleetCoreData){
          renderFleetOverview(fleetCoreData.h,fleetCoreData.p,fleetCoreData.w,
            fleetCoreData.statuses,fleetCoreData.runtimeHealth,fleetCoreData.progress,recommendationCache.value);
          renderPools(fleetCoreData.p,fleetCoreData.statuses,fleetCoreData.runtimeHealth,
            recommendationCache.value,fleetCoreData.h,fleetCoreData.w,fleetCoreData.progress);
        }
      }
    });

    const efficiencyDone=poolsP.then(async p=>{
      if(!isCurrent())return;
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
          latencyCache={at:Date.now(),value:latencyCache.value,error:String(e.message||e)};
        }
      }
      if(isCurrent())renderQueueLatency(latencyCache.value,latencyCache.error);
    })();

    await Promise.all([
      fleetCoreDone,fleetAlertsDone,alertDeliveryDone,auditDone,deployerDone,reposDone,
      recommendationDone,efficiencyDone,latencyDone,accessDone
    ]);
    if(!isCurrent())return;
    const errors=[
      ...coreErrors,
      ...recommendationCache.errors,
      ...efficiencyCache.errors,
      ...(latencyCache.error?['queue latency unavailable']:[])
    ];
    if(errors.length){
      els.fleetWarning.textContent='Some data could not be refreshed ('+errors.join(' · ')+'). Last successful values are shown where available; check Diagnostics if this continues.';
      show(els.fleetWarning,true);
    }else show(els.fleetWarning,false);
    if(activityPageVisible()&&
      (force||Date.now()-historyLastUpdated>30000))void loadHistory();
    els.dataFreshness.textContent=(errors.length?'Partial update · ':'Updated · ')+
      new Date().toLocaleTimeString([],{hour:'numeric',minute:'2-digit',second:'2-digit'});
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

