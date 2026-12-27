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

// RunnerHub answers these requests itself, so a redirect or a web page comes
// from a sign-in proxy that wants the person to sign in again.
function signInExpiredText(status){
  // An API key takes the place of the header a browser sends for Basic sign-in.
  return 'Your sign-in may have expired. Reload the page to sign in again.'+(status===401&&apiKey()?
    ' If that does not help, clear the API key under Repositories, because it replaces the sign-in your browser sends to the proxy.':'');
}
function isWebPage(r){return /^text\/html/i.test(r.headers?.get('content-type')||'')}
function signInExpired(r){
  return r.type==='opaqueredirect'||(r.ok||r.status===401)&&isWebPage(r);
}

// The key counts once it is complete, not while someone is still typing it.
let appliedKey='';
let keyEditing=false;
function apiKey(){return keyEditing?appliedKey:els.token.value}
function applyAPIKey(){
  keyEditing=false;
  if(els.token.value===appliedKey)return;
  appliedKey=els.token.value;
  try{sessionStorage.setItem('runnerhub-token',appliedKey)}catch{}
  authLoadedAt=0;
  void refresh();
}

// Asks who is looking, without waiting for the next refresh. A refusal can mean
// that the sign-in ended, or only that a proxy blocks one address, so this
// happens at most every 10 seconds.
let signInCheckedAt=0;
async function checkSignIn(){
  authLoadedAt=0;
  // The first refresh, and one that has to show a hidden page, ask anyway.
  if(!dashboardIdentity||pageHidden||Date.now()-signInCheckedAt<10000)return;
  signInCheckedAt=Date.now();
  await loadAuth();
  renderAccess();
  if(currentDashboardIdentity()!==dashboardIdentity)await refresh();
}

// Every feature asks the API through j. An answer for someone who has since
// signed out must not reach the page.
async function j(path,opts={}){
  if(signedOut){tidySignedOutPage();throw new Error(signedOutText)}
  const epoch=pageEpoch;
  let value,failure;
  try{value=await requestJSON(path,opts)}catch(e){failure=e}
  if(epoch!==pageEpoch){
    // Even an error would let the caller write a name into someone else's page.
    // So it never hears back. Only a refresh, which has a signal, must end.
    if(!opts.signal)return new Promise(()=>{});
    throw new Error(signedOutText);
  }
  if(failure){
    if(failure.status===401||failure.askWhoIsLooking)void checkSignIn();
    throw failure;
  }
  pageHasData=true;
  return value;
}

async function requestJSON(path,opts={}){
  const headers={...(opts.headers||{})};
  if(apiKey())headers.authorization='Bearer '+apiKey();
  const method=(opts.method||'GET').toUpperCase();
  if(csrf&&!['GET','HEAD','OPTIONS'].includes(method))headers['X-RunnerHub-CSRF']=csrf;
  const {response:r,abortPromise,cleanup}=await fetchWithTimeout(path,{...opts,headers,redirect:'manual'});
  const t=await readResponseWithTimeout(()=>r.text(),abortPromise,cleanup);
  if(signInExpired(r)){
    throw Object.assign(new Error(signInExpiredText(r.status)),{status:401});
  }
  // This refusal is not RunnerHub's, so callers must not take it for one.
  if(r.status===403&&isWebPage(r)){
    throw Object.assign(new Error('A proxy in front of RunnerHub refused this (HTTP 403).'),{askWhoIsLooking:true});
  }
  let v;try{v=JSON.parse(t)}catch{v=t}
  if(!r.ok){
    const error=new Error(v&&typeof v==='object'?(v.detail||v.error):
      // A proxy in front of RunnerHub answers with an HTML error page.
      !v||/^\s*</.test(v)?'HTTP '+r.status:v);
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
  // The token goes along so that auth.access describes what the API will use.
  const token=apiKey();
  opts={...opts,redirect:'manual',headers:token?{authorization:'Bearer '+token}:{}};
  try{
    const {response:r,abortPromise,cleanup}=await fetchWithTimeout('/auth/github/status',opts);
    // Everyone may ask RunnerHub for the status, so a 401 or 403 is the proxy's.
    if(signInExpired(r)||r.status===401||r.status===403){
      cleanup();
      auth={enabled:false,authenticated:false,expired:signInExpiredText(r.status)};
      authKnown=true;
      csrf='';authLoadedAt=0;
      clearAuthError();
      renderEnrollmentPolicy();
      show(els.login,false);show(els.install,false);show(els.logout,false);
      return;
    }
    // A proxy error must not replace a known sign-in with "signed out".
    const status=await readResponseWithTimeout(async()=>{
      const body=r.ok===false?null:await r.json().catch(()=>null);
      if(typeof body?.enabled!=='boolean')throw new Error('RunnerHub or the proxy in front of it is unavailable (HTTP '+r.status+').');
      return body;
    },abortPromise,cleanup);
    auth=status;
    authToken=token;
    authKnown=true;
    clearAuthError();
    authLoadedAt=Date.now();
    renderEnrollmentPolicy();
    csrf=auth.csrf||'';
    const setupUrl=typeof auth.setupUrl==='string'&&auth.setupUrl.startsWith('/setup/')?auth.setupUrl:'';
    els.login.textContent=setupUrl&&!auth.enabled?'Connect GitHub':'Sign in with GitHub';
    els.login.href=setupUrl&&!auth.enabled?setupUrl:'/auth/github/login';
    if(!auth.enabled){
      els.authstatus.textContent=setupUrl
        ?'Connect GitHub to create RunnerHub\'s GitHub App. You will need this RunnerHub\'s admin key; the next page explains where to find it.'
        :'GitHub browser sign-in is not configured on this RunnerHub instance.';
      els.account.textContent='';
      show(els.login,!!setupUrl);show(els.install,false);show(els.logout,false);show(els.legacy,!setupUrl||apiTokenRejected);
      return;
    }
    if(!auth.authenticated){
      els.authstatus.textContent='Sign in, then install RunnerHub on the repositories you want to use.';
      els.account.textContent='';
      show(els.login,true);show(els.install,false);show(els.logout,false);show(els.legacy,apiTokenRejected);
      return;
    }
    const granted=isGrantedUser();
    els.authstatus.textContent=granted
      ?'You have '+auth.role+' access to this RunnerHub. Its owner manages who can sign in.'
      :'Connected repositories can run GitHub Actions on this RunnerHub fleet.';
    els.account.textContent='@'+auth.user+(granted?' · '+auth.role:'');
    show(els.login,false);show(els.install,!granted);show(els.logout,true);show(els.legacy,apiTokenRejected);
  }catch(e){
    if(!opts.signal?.aborted){
      authLoadedAt=0; // Ask again on the next refresh.
      authErrorText='Sign-in status could not be checked: '+e.message;
      message(authErrorText,'error');
    }
  }
}

function clearAuthError(){
  if(authErrorText&&els.msg.textContent===authErrorText)message('');
  authErrorText='';
}

// auth.access is the server's answer to who the API takes this browser for: a
// GitHub session, an API key, a sign-in proxy, or anyone in keyless mode.
function canUseAPI(){return !auth.expired&&Boolean(auth.authenticated||auth.access||apiKey())}

// loadAuth describes the GitHub sign-in; this adds any other way in.
function renderAccess(){
  describeAccess();
  els.account.title=els.account.textContent; // The header cuts a long name.
}

function describeAccess(){
  const {via,user='',role=''}=auth.access||{};
  const setup=!auth.enabled&&auth.setupUrl;
  // The API looks at an API key first, and never past one it refuses.
  const session=auth.authenticated?' You are also signed in with GitHub as @'+auth.user+', which RunnerHub uses only for GitHub features such as the repository list.':'';
  if(auth.expired){
    els.authstatus.textContent=auth.expired;
    els.account.textContent='';
    return;
  }
  if(!via&&apiKey()&&authToken===apiKey()){
    els.authstatus.textContent='RunnerHub does not accept the API key entered below. Correct it or clear the field.'+session;
    els.account.textContent='API key not accepted';
    show(els.legacy,true);
    return;
  }
  if(!via){
    if(!auth.enabled&&!setup)els.authstatus.textContent='GitHub browser sign-in is not configured on this RunnerHub instance. Use an API key below. If you run this RunnerHub and set up no way to sign in, its log says what to do.';
    return;
  }
  if(via==='github')return;
  const names={proxy:user,key:'API key '+user,device:'MCP device '+user,local:'No sign-in'};
  els.account.textContent=(names[via]||user)+' · '+role;
  if(setup)return;
  const text={
    proxy:'Your sign-in proxy signed you in as '+user+' with '+role+' access.',
    key:'You are using the API key "'+user+'" with '+role+' access.',
    local:'No way to sign in is set up, so every program on this machine has admin access. Set RUNNERHUB_API_KEYS before anyone else can reach this RunnerHub.'
  }[via]||'You have '+role+' access.';
  els.authstatus.textContent=text+(session||(auth.enabled?' Sign in with GitHub to manage repositories.':''));
}

async function logout(){
  try{
    await j('/auth/logout',{method:'POST'});
    csrf='';auth={enabled:true,authenticated:false};authLoadedAt=0;authToken=null;
    await refresh();
  }catch(e){message(e.message,'error')}
}

