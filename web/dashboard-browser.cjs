// Optional real-browser regression: invoked by TestDashboardBrowserSmoke.
const assert=require('node:assert/strict');
const fs=require('node:fs');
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
    '/api/v1/pools/recommendations':{p:{capacity:{activeWorkers:1,busyWorkers:1,additionalWorkers:3,bottleneck:'pool_concurrency',capacity:host.capacity,reserved:pool.resources}}},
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
  await page.locator('.page-nav [data-page="active"]').click();
  assert.match(await page.locator('#active-runners').innerText(),/Browser job/);
  await page.locator('#github-queue-refresh').click();
  await page.waitForFunction(()=>!document.getElementById('github-queue-refresh').disabled);
  assert.equal(requests.filter(x=>x.includes('/queued-jobs')).length,1);
  await page.locator('.page-nav [data-page="activity"]').click();
  await page.waitForFunction(()=>document.getElementById('history-results').textContent.includes('Browser job'));
  await page.locator('#history-search').fill('Browser job');
  await page.locator('#history-apply').click();
  await page.waitForFunction(()=>location.search.includes('Browser'));
  assert.equal(requests.filter(x=>x.includes('/queued-jobs')).length,1);
  assert.deepEqual(errors,[]);
  console.log(JSON.stringify({viewport,initialRenderMs,initialAPIReads,initialHostReads:1,manualRefreshHostReads:1,queueReads:1,timers:1,errors}));
  await context.close();
 }
 await browser.close();
})().catch(error=>{console.error(error);process.exit(1)});
