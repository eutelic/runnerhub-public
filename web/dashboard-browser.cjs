// Optional real-browser regression: invoked by TestDashboardBrowserSmoke.
const assert=require('node:assert/strict');
const fs=require('node:fs');
const http=require('node:http');
const {chromium}=require('playwright');
(async()=>{
 const browser=await chromium.launch({headless:true,args:['--no-sandbox']});
 const host={id:'h',name:'Browser host',provider:'docker',state:'online',lastSeenAt:new Date().toISOString(),
   tags:{'isolation.container-trusted':'true'},capacity:{cpuMillis:8000,memoryBytes:8*2**30},
   accounting:{capacity:{cpuMillis:8000,memoryBytes:8*2**30},reserved:{cpuMillis:2000,memoryBytes:2**30},activeWorkers:1,busyWorkers:1}};
 const pool={id:'p',name:'Browser pool',githubInstallationId:42,scaleSetName:'runnerhub',scope:{kind:'repository',owner:'example',repository:'private'},maxConcurrency:4,resources:{cpuMillis:2000,memoryBytes:2**30}};
 const worker={id:'w',poolId:'p',hostId:'h',state:'busy',jobName:'Browser job',resources:pool.resources,reservedResources:pool.resources,repository:'example/private',workflowRunId:123,createdAt:new Date().toISOString()};
 for(const viewport of [{width:1440,height:1000},{width:390,height:844}]){
  // The dashboard CSP forbids eval; Playwright's waitForFunction needs it in the test page only.
  delete host.availabilitySchedule;
  const context=await browser.newContext({viewport,bypassCSP:true});
  const page=await context.newPage();
  const errors=[],requests=[];
  page.on('pageerror',e=>errors.push(e.message));
  await page.addInitScript(()=>{
   window.__timers=[];
   const interval=window.setInterval.bind(window);
   window.setInterval=(callback,delay)=>{window.__timers.push(delay);return interval(callback,delay)};
  });
  await page.route('**/auth/github/status',route=>route.fulfill({json:{enabled:true,authenticated:true,user:'browser-test',csrf:'fixture'}}));
  await page.route('**/api/**',route=>{
   const url=new URL(route.request().url());requests.push(url.pathname+url.search);
   if(url.pathname==='/api/v1/hosts/h/availability-schedule'&&route.request().method()==='PUT'){
    host.availabilitySchedule=route.request().postDataJSON();
    return route.fulfill({json:host});
   }
   const data={
    '/api/v1/hosts':[host],'/api/v1/pools':[pool],'/api/v1/workers':[worker],
    '/api/v1/workers/history':{items:[worker],total:1,limit:20,offset:0},
    '/api/v1/runtime-health':[{poolId:'p',state:'active',activeWorkers:1}],
    '/api/v1/scalesets/status':[{poolId:'p',state:'ready'}],
    '/api/v1/pools/recommendations':{p:{capacity:{activeWorkers:1,busyWorkers:1,additionalWorkers:3,bottleneck:'no_compatible_host',reason:'No compatible host has enough free memory for one more runner',capacity:host.capacity,reserved:pool.resources},
     canEditWarmSettings:true,warmUsage:{servedWarm:12,servedCold:34,servedUnknown:0,idleRunnerMinutes:567,estimatedSecondsSaved:89}}},
    '/api/v1/deployer/status':{available:false},'/api/v1/maintenance':{paused:false},
    '/api/v1/github/connected-repositories':[{fullName:'example/private',private:true,installationId:42}],
    '/api/v1/github/installations':[{id:42,account:'example'}],
    '/api/v1/github/repositories/example/private/queued-jobs':{repository:'example/private',jobs:[],checkedRuns:0,truncated:false},
    '/api/v1/repositories/example/private/ci-efficiency':{},
    '/api/v1/latency':{pools:[]},
   }[url.pathname]??[];
   return route.fulfill({json:data});
  });
  if(process.env.RUNNERHUB_BASELINE_APP)await page.route('**/app.js',route=>route.fulfill({contentType:'text/javascript',body:fs.readFileSync(process.env.RUNNERHUB_BASELINE_APP,'utf8')}));
  const started=Date.now();
  await page.goto(process.env.RUNNERHUB_BROWSER_URL);
  await page.waitForFunction(()=>document.getElementById('data-freshness').textContent.startsWith('Updated'));
  const initialRenderMs=Date.now()-started;
  const initialAPIReads=requests.length;
  assert.match(await page.locator('#fleet-overview').innerText(),/Listeners ready/);
  assert.deepEqual(await page.evaluate(()=>window.__timers),[10000]);
  assert.equal(await page.evaluate(()=>typeof window.refresh),process.env.RUNNERHUB_BASELINE_APP?'function':'undefined');
  assert.equal(requests.filter(x=>x.includes('/queued-jobs')).length,0);
  assert.equal(requests.filter(x=>x==='/api/v1/hosts').length,1);
  await page.locator('.page-nav [data-page="compute"]').click();
  await page.locator('details[data-host-settings="h"] summary').click();
  const priority=page.locator('[data-host-priority-input="h"]');
  await priority.fill('37');
  const windows=page.locator('[data-host-availability-field="windows"]');
  await windows.fill('mon-tue 22:00-06:00');
  await page.locator('[data-host-availability-field="zone"]').fill('UTC');
  await page.locator('#refresh-now').click();
  await page.waitForFunction(()=>!document.getElementById('refresh-now').disabled);
  assert.equal(await priority.inputValue(),'37');
  assert.match(await page.locator('#hosts').innerText(),/2 \/ 8 cores/);
  assert.equal(requests.filter(x=>x==='/api/v1/hosts').length,2);
  assert.equal(await windows.inputValue(),'mon-tue 22:00-06:00');
  await page.locator('[data-host-availability-action="save-schedule"]').click();
  await page.locator('[data-host-availability-action="clear-schedule"]').waitFor();
  assert.deepEqual(host.availabilitySchedule,{timeZone:'UTC',windows:[{days:['mon','tue'],start:'22:00',end:'06:00'}]});
  assert.match(await page.locator('.pool-status-table .pool-warm').innerText(),/12 warm starts/);
  if(viewport.width===1440)assert.deepEqual(await page.locator('.pool-status-table').evaluate(el=>[el.clientWidth>0,el.scrollWidth-el.clientWidth]),
   [true,0],'the last pool column, Host diagnosis, must fit on a laptop screen');
  await page.locator('.page-nav [data-page="active"]').click();
  assert.match(await page.locator('#active-runners').innerText(),/Browser job/);
  if(viewport.width===390){
   assert.ok(await page.locator('#active-runners .table-wrap').evaluate(el=>
    el.scrollWidth===el.clientWidth&&document.documentElement.scrollWidth<=innerWidth));
   assert.equal(await page.locator('#active-runners td').first().evaluate(el=>getComputedStyle(el,'::before').content),'"Repository"');
  }
  await page.locator('#github-queue-refresh').click();
  await page.waitForFunction(()=>!document.getElementById('github-queue-refresh').disabled);
  assert.equal(requests.filter(x=>x.includes('/queued-jobs')).length,1);
  await page.locator('.page-nav [data-page="activity"]').click();
  await page.waitForFunction(()=>document.getElementById('history-results').textContent.includes('Browser job'));
  await page.locator('#history-search').fill('Browser job');
  await page.locator('#history-apply').click();
  await page.waitForFunction(()=>location.search.includes('Browser'));
  assert.equal(requests.filter(x=>x.includes('/queued-jobs')).length,1);
  // A sign-in proxy can send a name of any length.
  assert.equal(await page.evaluate(()=>{
    document.getElementById('account').textContent=document.getElementById('authstatus').textContent='x'.repeat(3000);
    return document.documentElement.scrollWidth>innerWidth;
  }),false,'a long account name widens the page');
  assert.deepEqual(errors,[]);
  console.log(JSON.stringify({viewport,initialRenderMs,initialAPIReads,initialHostReads:1,manualRefreshHostReads:1,queueReads:1,timers:1,errors}));
  await context.close();
 }
 await Promise.all([signingOutClearsThePage(browser,{host,pool,worker}),goingBackHidesThePage(host),releaseDialogOnAPhone(browser,host)]);
 await browser.close();
})().catch(error=>{console.error(error);process.exit(1)});

// Browser Back must not leave an invisible modal over the page, and the result
// of a release must be on screen.
async function releaseDialogOnAPhone(browser,fixture){
 const host={...fixture,pendingLostCleanup:['one','two'].map(workerId=>({workerId,providerId:'docker',providerHandle:'c-'+workerId}))};
 const context=await browser.newContext({viewport:{width:390,height:844},bypassCSP:true});
 const page=await context.newPage();
 page.setDefaultTimeout(10000);
 await page.route('**/auth/github/status',route=>route.fulfill({json:{enabled:false,access:{via:'proxy',user:'a',role:'admin',owner:true}}}));
 await page.route('**/api/**',route=>{
  const path=new URL(route.request().url()).pathname;
  if(path.endsWith('/lost-cleanup/one/resolve')){
   const [resolved]=host.pendingLostCleanup.splice(0,1);
   return route.fulfill({json:{resolved}});
  }
  return route.fulfill({json:{'/api/v1/hosts':[host],'/api/v1/deployer/status':{available:false},'/api/v1/maintenance':{paused:false},
   '/api/v1/pools/recommendations':{},'/api/v1/latency':{pools:[]}}[path]??[]});
 });
 await page.goto(process.env.RUNNERHUB_BROWSER_URL);
 await page.locator('.page-nav [data-page="compute"]').click();
 await page.locator('[data-host-release][data-worker-id="one"]').click();
 await page.goBack();
 assert.equal(await page.locator('#lost-release').evaluate(el=>el.open),false);
 await page.locator('.page-nav [data-page="compute"]').click();
 await page.locator('[data-host-release][data-worker-id="one"]').click();
 await page.locator('#lost-release-note').fill('Container removed');
 await page.locator('#lost-release-verified').check();
 await page.locator('#lost-release-submit').click();
 await page.locator('[data-host-release][data-worker-id="one"]').waitFor({state:'detached'});
 assert.deepEqual(await page.locator('#msg').evaluate(el=>{
  const {top,bottom}=el.getBoundingClientRect();
  return [el.textContent.startsWith('Released'),top>=0&&bottom<=innerHeight,document.activeElement===el];
 }),[true,true,true]);
 await context.close();
}

// Fills every element of the page, not a list of known areas, so that a new area
// cannot be forgotten. Then ends the sign-in in each possible way.
async function signingOutClearsThePage(browser,fixture){
 const M='MARKER';
 const mark=x=>JSON.parse(JSON.stringify(x).replaceAll('Browser',M).replaceAll('example',M));
 const {host,pool,worker}=mark(fixture);
 const access={via:'proxy',user:M,role:'admin',owner:true};
 const github={enabled:true,authenticated:true,csrf:'c',user:M,owner:true,role:'admin',access:{...access,via:'github'}};
 const html={status:401,contentType:'text/html',body:'<h1>login</h1>'};
 const ways={
  'proxy answers 401':{after:html},
  'proxy answers 403':{after:{...html,status:403}},
  'proxy refuses a request with 403':{after:{...html,status:403},click:'#history-apply',refuse:true},
  'noticed without auto-refresh':{after:html,wait:true},
  'proxy answers a login page':{after:{...html,status:200}},
  'proxy redirects':{after:{status:302,headers:{location:'/oauth2/start'}}},
  'status without access':{after:{json:{enabled:false}}},
  'GitHub sign-out':{before:github,after:{json:{enabled:true,authenticated:false}},click:'#logout'},
  'API key cleared':{before:{enabled:false,access:{...access,via:'key'}},after:{json:{enabled:false}},key:'secret'}
 };
 await Promise.all(Object.entries(ways).map(async([way,{before={enabled:false,access},after,click,key,refuse,wait}])=>{
  const context=await browser.newContext({bypassCSP:true});
  const page=await context.newPage();
  const errors=[],late=[];
  let status={json:before},hold=false,refused=false;
  page.on('pageerror',e=>errors.push(e.message));
  if(key)await page.addInitScript(value=>sessionStorage.setItem('runnerhub-token',value),key);
  await page.addInitScript(name=>sessionStorage.setItem('runnerhub-machine-bootstrap-v1',JSON.stringify({state:'working',name,operationId:'o'})),M);
  await page.route('**/oauth2/start',route=>route.fulfill(html));
  await page.route('**/auth/github/status',route=>route.fulfill(status));
  await page.route('**/auth/logout',route=>{status=after;return route.fulfill({json:{}})});
  await page.route('**/api/**',route=>{
   const path=new URL(route.request().url()).pathname;
   if(refused)return route.fulfill({...html,status:403});
   const json={'/api/v1/hosts':[host],'/api/v1/pools':[pool],'/api/v1/workers':[worker],
    '/api/v1/workers/history':{items:[worker],total:1},'/api/v1/deployer/status':{available:false,disabled:true},
    '/api/v1/maintenance':{paused:false},'/api/v1/pools/recommendations':{},'/api/v1/latency':{pools:[]},
    '/api/v1/operations':[{id:'o',target:M,state:'working'}],'/api/v1/operations/o':{id:'o',target:M,state:'working'},
    '/api/v1/github/connected-repositories':[{fullName:M+'/private',private:true,installationId:42}],
    '/api/v1/github/installations':[{id:42,account:M}]}[path]??[];
   if(!hold)return route.fulfill({json});
   late.push(()=>route.fulfill(route.request().method()==='GET'?{json}:{status:500,json:{detail:M+' failed'}}));
  });
  const left=()=>page.evaluate(marker=>[...document.querySelectorAll('*')].filter(e=>
   [e.value,...[...e.attributes].map(a=>a.value),...[...e.childNodes].map(n=>n.data)].some(x=>String(x??'').includes(marker)))
   .map(e=>e.tagName+'#'+(e.id||e.closest('[id]')?.id)),M);
  const freshness=text=>page.waitForFunction(x=>document.getElementById('data-freshness').textContent.startsWith(x),text);
  if(wait)await page.clock.install();
  await page.goto(process.env.RUNNERHUB_BROWSER_URL+'/?h_repository='+M+'#activity');
  await freshness('Updated');
  await page.waitForFunction(marker=>document.getElementById('history-results').textContent.includes(marker),M);
  // The redeployer is turned off for this person, which hides its page. That goes back too.
  const deploymentsHidden=()=>page.evaluate(()=>document.getElementById('deployments-link').classList.contains('hidden'));
  await page.waitForFunction(()=>document.getElementById('deployments-link').classList.contains('hidden'));
  const real=await left();
  for(const id of ['hosts','history-results','history-repo','machine-operations','preflight-repo-options','history-host-options','machine-bootstrap-status'])
   assert.ok(real.some(x=>x.endsWith('#'+id)),way+': the fixture does not fill '+id);
  // Requests that are answered only after the sign-out: a list and a refused change.
  hold=true;
  await page.evaluate(()=>{
   document.getElementById('history-apply').click();
   document.querySelector('[data-host-scheduling-toggle]').click();
  });
  while(late.length<2)await page.waitForTimeout(10);
  await page.evaluate(marker=>{
   // Only fixed labels of the sign-in controls and the key itself are left alone.
   const fixed='#apitoken,#login,#install,#logout,#legacy-auth,#refresh-now,#auto-refresh,#repo-show-public';
   for(const e of document.body.querySelectorAll('*')){
    if(e.matches(fixed+',script'))continue;
    // The sign-in status is rewritten on each refresh: its text and one title.
    if(!e.matches('#authstatus,#data-freshness'))e.title=marker;
    if(!e.matches('#account,#authstatus,#data-freshness'))e.dataset.new=marker;
    if(e.matches('input:not([type=checkbox],[type=number]),textarea'))e.value=marker;
    else if(e.matches('select'))e.add(new Option(marker,marker,true,true));
    else if(!e.matches('input'))e.append(e.firstElementChild?Object.assign(document.createElement('i'),{textContent:marker}):marker);
   }
  },M);
  assert.ok((await left()).length>200,way);
  if(!click||refuse)status=after;
  refused=refuse;
  if(key)await page.evaluate(()=>{const e=document.getElementById('apitoken');e.value='';e.dispatchEvent(new Event('input'));e.dispatchEvent(new Event('change'))});
  else if(wait){
   await page.evaluate(()=>{document.getElementById('auto-refresh').checked=false});
   await page.clock.fastForward(75000);
  }else await page.evaluate(id=>document.querySelector(id).click(),click||'#refresh-now');
  await freshness('Sign in required');
  assert.deepEqual(await left(),[],way);
  assert.equal(await deploymentsHidden(),false,way);
  assert.doesNotMatch(page.url(),/MARKER/,way);
  for(const answer of late.splice(0))await answer();
  if(wait)await page.clock.runFor(100);
  await new Promise(resolve=>setTimeout(resolve,100));
  assert.deepEqual(await left(),[],way+', after late answers');
  // The page still works: its own controls kept their handlers.
  hold=refused=false;status={json:{enabled:false,access}};
  await page.evaluate(()=>document.getElementById('refresh-now').click());
  await freshness('Updated');
  await page.waitForFunction(marker=>document.getElementById('machine-operations').textContent.includes(marker),M);
  await page.evaluate(()=>{document.getElementById('history-results').textContent='';document.getElementById('history-apply').click()});
  await page.waitForFunction(marker=>document.getElementById('history-results').textContent.includes(marker),M);
  await page.waitForFunction(()=>document.getElementById('deployments-link').classList.contains('hidden'));
  assert.deepEqual(errors,[],way);
  await context.close();
 }));
 console.log('signing out clears the page: '+Object.keys(ways).length+' ways');
}

// Only the full Chromium keeps pages in memory, without the flag that Playwright
// sets and without intercepted requests, so this has a server of its own.
async function goingBackHidesThePage(host){
 const app=new URL(process.env.RUNNERHUB_BROWSER_URL);
 const alice={enabled:false,access:{via:'proxy',user:'alice',role:'admin',owner:true}};
 let status,release,hosts,refused=false;
 const json=(res,value)=>{res.setHeader('content-type','application/json');res.end(JSON.stringify(value))};
 const server=http.createServer(async(req,res)=>{
  const path=new URL(req.url,app).pathname;
  if(path==='/signed-out'){res.setHeader('content-type','text/html');return res.end('<h1>Signed out</h1>')}
  if(path==='/auth/github/status'){
   res.setHeader('cache-control','no-store');
   if(release)await release;
   if(typeof status!=='number')return json(res,status);
   res.statusCode=status;res.setHeader('content-type','text/html');return res.end('<h1>proxy</h1>');
  }
  if(refused&&path.startsWith('/api/')){res.statusCode=403;return res.end('<h1>proxy</h1>')}
  if(path.startsWith('/api/'))return json(res,{'/api/v1/operations':[{id:'o',target:host.name,state:'working'}],'/api/v1/hosts':hosts,'/api/v1/deployer/status':{available:false},
   '/api/v1/maintenance':{paused:false},'/api/v1/pools/recommendations':{},'/api/v1/latency':{pools:[]},
   '/api/v1/workers/history':{items:[],total:0}}[path]??[]);
  http.get(app.origin+req.url,answer=>{res.writeHead(answer.statusCode,answer.headers);answer.pipe(res)});
 });
 await new Promise(resolve=>server.listen(0,'127.0.0.1',resolve));
 const url='http://127.0.0.1:'+server.address().port;
 for(const inMemory of [true,false]){
  // Fields of a host change how Chromium matches the values it restores.
  hosts=inMemory?[host]:[];
  const browser=await chromium.launch({channel:'chromium',headless:true,args:['--no-sandbox'],ignoreDefaultArgs:inMemory?['--disable-back-forward-cache']:[]});
  for(const [after,expected] of [[alice,'same'],[{...alice,access:{...alice.access,user:'bob'}},'other'],[403,'out'],[{enabled:false},'out'],[502,'hidden']]){
   const context=await browser.newContext({bypassCSP:true});
   const page=await context.newPage();
   const until=async(what,check)=>{
    for(let i=0;i<300;i++){
     if(await page.evaluate(check).catch(()=>false))return;
     await new Promise(resolve=>setTimeout(resolve,20));
    }
    assert.fail('timed out: '+what+' ('+JSON.stringify(after)+', in memory: '+inMemory+')');
   };
   const look=()=>page.evaluate(()=>({
    hosts:document.getElementById('hosts').textContent,
    visible:getComputedStyle(document.querySelector('#hosts')).visibility==='visible'&&getComputedStyle(document.getElementById('account')).visibility==='visible',
    key:document.getElementById('machine-private-key').value,password:document.getElementById('machine-password').value,
    text:document.getElementById('sign-in-check').innerText,kept:window.keptInMemory===true}));
   status=alice;release=null;
   await page.goto(url);
   await until('first load',()=>document.getElementById('data-freshness').textContent.startsWith('Updated'));
   await page.evaluate(()=>{
    window.keptInMemory=true;
    document.getElementById('auto-refresh').checked=false;
    location.hash='#compute-section';
    for(const details of document.querySelectorAll('details'))details.open=true;
   });
   await page.locator('#machine-private-key').fill('typed key');
   await page.locator('#machine-password').fill('typed password');
   await page.goto(url+'/signed-out');
   status=after;
   let answer;
   release=new Promise(resolve=>{answer=resolve});
   await page.evaluate(()=>{setTimeout(()=>history.back())});
   await until('back',()=>Boolean(document.getElementById('hosts')));
   let seen=await look();
   assert.equal(seen.kept,inMemory);
   if(inMemory){
    assert.match(seen.hosts,/Browser host/);
    assert.equal(seen.visible,false);
    assert.match(seen.text,/Checking your sign-in/);
   }
   answer();
   if(expected==='hidden'&&inMemory){
    await until('the reason',()=>document.getElementById('sign-in-check').innerText.includes('HTTP 502'));
    assert.equal((await look()).visible,false);
    status=alice;release=null;
    await page.evaluate(()=>document.getElementById('refresh-now').click());
   }
   if(expected==='out')await until('signed out',()=>document.getElementById('data-freshness').textContent==='Sign in required');
   else if(inMemory||expected!=='hidden')await until('the data',()=>document.getElementById('data-freshness').textContent.startsWith('Updated'));
   seen=await look();
   assert.equal(seen.visible,true);
   assert.equal(seen.text,'');
   const same=inMemory&&(expected==='same'||expected==='hidden');
   assert.equal(seen.key,same?'typed key':'',JSON.stringify(after));
   assert.equal(seen.password,same?'typed password':'');
   if(expected==='out')assert.doesNotMatch(seen.hosts,/Browser host/);
   if(expected==='same'&&inMemory){
    // The API key counts when it is submitted. Both ways need a real key press.
    await page.evaluate(()=>{location.hash='#repositories-section';document.getElementById('legacy-auth').classList.remove('hidden');document.getElementById('legacy-auth').open=true});
    const key=page.locator('#apitoken');
    await key.click();
    await key.pressSequentially('abc');
    assert.equal(await page.evaluate(()=>sessionStorage.getItem('runnerhub-token')),null);
    assert.equal((await look()).password,'typed password');
    await key.press('Enter');
    assert.equal(await page.evaluate(()=>sessionStorage.getItem('runnerhub-token')),'abc');
   }
   await context.close();
  }
  // The two pages that are not part of the dashboard load themselves again.
  if(inMemory)for(const path of ['/operations.html','/diagnostics.html']){
   const page=await browser.newPage();
   const shows=()=>page.evaluate(name=>document.body.innerText.includes(name)||[...document.querySelectorAll('textarea')].some(e=>e.value.includes(name)),host.name).catch(()=>undefined);
   const wait=async want=>{for(let i=0;i<300&&await shows()!==want;i++)await new Promise(resolve=>setTimeout(resolve,20));assert.equal(await shows(),want,path)};
   await page.goto(url+path);
   await wait(true);
   await page.goto(url+'/signed-out');
   refused=true;
   await page.evaluate(()=>{setTimeout(()=>history.back())});
   await page.waitForURL(url+path);
   await wait(false);
   refused=false;
  }
  await browser.close();
 }
 server.close();
 console.log('going back hides the page until the sign-in is checked');
}
