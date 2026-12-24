// Dashboard api feature. Bundled into a private scope; see docs/DASHBOARD.md.
let defaultRequestTimeoutMs=15000;

async function fetchWithTimeout(path,opts={}){
  // Only reads get a default deadline: mutating actions (deployer install,
  // repairs, bootstrap) can legitimately run longer than a poll interval.
  const readOnly=['GET','HEAD'].includes(String(opts.method||'GET').toUpperCase());
  const {timeoutMs=readOnly?defaultRequestTimeoutMs:0,signal:callerSignal,...fetchOpts}=opts;
  const timeout=timeoutMs===null?0:Number(timeoutMs);
  const useAbort=typeof AbortController==='function'&&typeof setTimeout==='function'&&
    (Boolean(callerSignal)||(Number.isFinite(timeout)&&timeout>0));
  if(!useAbort){
    const r=await fetch(path,callerSignal?{...fetchOpts,signal:callerSignal}:fetchOpts);
    return {response:r,abortPromise:null,cleanup:()=>{}};
  }
  const controller=new AbortController();
  let timedOut=false;
  let timer;
  let onCallerAbort;
  const abortError=()=>timedOut?new Error('request timed out'):
    (callerSignal?.reason instanceof Error?callerSignal.reason:new Error(String(callerSignal?.reason||'request aborted')));
  if(callerSignal){
    if(callerSignal.aborted){
      controller.abort(callerSignal.reason);
      throw abortError();
    }
    onCallerAbort=()=>controller.abort(callerSignal.reason);
    callerSignal.addEventListener('abort',onCallerAbort,{once:true});
  }
  if(Number.isFinite(timeout)&&timeout>0){
    timer=setTimeout(()=>{
      timedOut=true;
      controller.abort(new Error('request timed out'));
    },timeout);
  }
  const cleanup=()=>{
    if(timer!==undefined)clearTimeout(timer);
    if(callerSignal&&onCallerAbort)callerSignal.removeEventListener('abort',onCallerAbort);
  };
  const abortPromise=new Promise((_,reject)=>{
    if(controller.signal.aborted){reject(abortError());return}
    controller.signal.addEventListener('abort',()=>reject(abortError()),{once:true});
  });
  const responsePromise=Promise.resolve().then(()=>fetch(path,{...fetchOpts,signal:controller.signal}));
  responsePromise.catch(()=>{});
  try{
    const r=await Promise.race([responsePromise,abortPromise]);
    return {response:r,abortPromise,cleanup};
  }catch(err){
    cleanup();
    throw err;
  }
}

async function readResponseWithTimeout(readPromiseFactory,abortPromise,cleanup){
  try{
    const promise=Promise.resolve().then(readPromiseFactory);
    promise.catch(()=>{});
    return abortPromise?await Promise.race([promise,abortPromise]):await promise;
  }finally{
    cleanup();
  }
}

async function j(path,opts={}){
  const headers={...(opts.headers||{})};
  if(els.token.value)headers.authorization='Bearer '+els.token.value;
  const method=(opts.method||'GET').toUpperCase();
  if(csrf&&!['GET','HEAD','OPTIONS'].includes(method))headers['X-RunnerHub-CSRF']=csrf;
  const {response:r,abortPromise,cleanup}=await fetchWithTimeout(path,{...opts,headers});
  const t=await readResponseWithTimeout(()=>r.text(),abortPromise,cleanup);
  let v;try{v=JSON.parse(t)}catch{v=t}
  if(!r.ok){
    const error=new Error(v&&typeof v==='object'?(v.detail||v.error):v);
    error.status=r.status;
    if(v&&typeof v==='object'&&typeof v.code==='string')error.code=v.code;
    if(v&&typeof v==='object'&&typeof v.requestId==='string')error.requestId=v.requestId.slice(0,80);
    if(Number.isSafeInteger(v?.installationId)&&v.installationId>0)error.installationId=v.installationId;
    if(v&&typeof v==='object'&&typeof v.retryAt==='string')error.retryAt=v.retryAt;
    if(Number.isSafeInteger(v?.suggestedPort)&&v.suggestedPort>0)error.suggestedPort=v.suggestedPort;
    throw error;
  }
  return v;
}

async function loadAuth(opts={}){
  try{
    const {response:r,abortPromise,cleanup}=await fetchWithTimeout('/auth/github/status',opts);
    auth=await readResponseWithTimeout(()=>r.json(),abortPromise,cleanup);
    authLoadedAt=Date.now();
    csrf=auth.csrf||'';
    const setupUrl=typeof auth.setupUrl==='string'&&auth.setupUrl.startsWith('/setup/')?auth.setupUrl:'';
    els.login.textContent=setupUrl&&!auth.enabled?'Connect GitHub':'Sign in with GitHub';
    els.login.href=setupUrl&&!auth.enabled?setupUrl:'/auth/github/login';
    if(!auth.enabled){
      els.authstatus.textContent=setupUrl
        ?'Connect GitHub to create RunnerHub\'s GitHub App. You will need this RunnerHub\'s admin key; the next page explains where to find it.'
        :'GitHub browser sign-in is not configured on this RunnerHub instance.';
      els.account.textContent='';
      show(els.login,!!setupUrl);show(els.install,false);show(els.logout,false);show(els.legacy,!setupUrl);
      return;
    }
    if(!auth.authenticated){
      els.authstatus.textContent='Sign in, then install RunnerHub on the repositories you want to use.';
      els.account.textContent='';
      show(els.login,true);show(els.install,false);show(els.logout,false);show(els.legacy,false);
      return;
    }
    const granted=isGrantedUser();
    els.authstatus.textContent=granted
      ?'You have '+auth.role+' access to this RunnerHub. Its owner manages who can sign in.'
      :'Connected repositories can run GitHub Actions on this RunnerHub fleet.';
    els.account.textContent='@'+auth.user+(granted?' · '+auth.role:'');
    show(els.login,false);show(els.install,!granted);show(els.logout,true);show(els.legacy,false);
  }catch(e){
    if(!opts.signal?.aborted)message(e.message,'error');
  }
}

async function logout(){
  try{
    await j('/auth/logout',{method:'POST'});
    csrf='';auth={enabled:true,authenticated:false};authLoadedAt=0;
    await refresh();
  }catch(e){message(e.message,'error')}
}

