#!/usr/bin/env node
// Record the real dashboard offline with invented data. No server or account required.
const assert=require('node:assert/strict');
const path=require('node:path');
const {dashboardSource}=require('../web/dashboard-source.cjs');
const {renderGif}=require('./render-animation-gif.cjs');

const now=new Date('2026-12-12T10:46:00Z');
const when=seconds=>new Date(now.getTime()-seconds*1000).toISOString();
const gib=2**30,resources={cpuMillis:2000,memoryBytes:2*gib,diskBytes:10*gib};
const pools=['api','web'].map((repo,i)=>({
  id:'pool-'+i,name:repo,githubInstallationId:42,scaleSetName:'runnerhub',
  scope:{kind:'repository',owner:'example',repository:repo},maxConcurrency:6,resources,
}));
const hosts=['nas','workstation','mini-pc'].map((name,i)=>{
  const capacity={cpuMillis:[8000,12000,4000][i],memoryBytes:[32,64,16][i]*gib,diskBytes:256*gib};
  return {id:'host-'+i,name,provider:'docker',state:'online',lastSeenAt:when(1),
    tags:{'isolation.container-trusted':'true'},capacity,accounting:{capacity,reserved:resources,activeWorkers:1,busyWorkers:1}};
});
const workers=['Unit tests','Build site','Lint'].map((jobName,i)=>({
  id:'job-'+i,hostId:hosts[i].id,poolId:pools[i%2].id,jobName,state:'busy',resources,reservedResources:resources,
  repository:'example/'+pools[i%2].name,workflowRunId:128+i,createdAt:when(37-5*i),startedAt:when(30-5*i),
  usage:{samples:4,updatedAt:when(2),peakCpuMillis:1800-i*240,currentCpuMillis:1320-i*180,
    peakMemoryBytes:(1.5-.3*i)*gib,currentMemoryBytes:(1.1-.2*i)*gib},
}));
function fixture(done=false){
  const active=done?[]:workers;
  const history=done?workers.map(w=>({
    ...w,state:'deleted',jobResult:'succeeded',completedAt:when(2),deletedAt:when(1),updatedAt:when(1),
  })):[];
  const fleet=done?hosts.map(h=>({...h,accounting:{capacity:h.capacity,activeWorkers:0,busyWorkers:0,reserved:{}}})):hosts;
  return {
    '/auth/github/status':{enabled:true,authenticated:true,user:'demo',role:'viewer'},
    '/api/v1/hosts':fleet,'/api/v1/pools':pools,'/api/v1/workers':active,
    '/api/v1/workers/history':{items:history,total:history.length,limit:20,offset:0},
    '/api/v1/workers/progress':active.map((w,i)=>({workerId:w.id,available:true,status:'in_progress',totalSteps:5,completedSteps:i+2,percent:(i+2)*20,currentStep:['Test','Bundle','Lint'][i]})),
    '/api/v1/runtime-health':pools.map(p=>({poolId:p.id,state:done?'healthy':'active',activeWorkers:active.filter(w=>w.poolId===p.id).length})),
    '/api/v1/scalesets/status':pools.map(p=>({poolId:p.id,state:'ready'})),
    '/api/v1/pools/recommendations':Object.fromEntries(pools.map((p,i)=>{
     const busy=active.filter(w=>w.poolId===p.id).length;
     return [p.id,{capacity:{activeWorkers:busy,busyWorkers:busy,additionalWorkers:6-busy,
       bottleneck:'pool_concurrency',capacity:fleet[i].capacity,reserved:fleet[i].accounting.reserved}}];
    })),
    '/api/v1/deployer/status':{available:false},'/api/v1/maintenance':{paused:false},
    '/api/v1/github/connected-repositories':pools.map(p=>({fullName:'example/'+p.name,private:true,installationId:42})),
    '/api/v1/github/installations':[{id:42,account:'example'}],
    '/api/v1/latency':{pools:[]},'/api/v1/operations':[],'/api/v1/audit':[],
    '/api/v1/fleet-alert-delivery':{},'/api/v1/fleet-alerts':[],'/api/v1/fleet/versions':{},
    '/api/v1/repositories/example/api/ci-efficiency':{},'/api/v1/repositories/example/web/ci-efficiency':{},
  };
}

async function record(browser,capture){
  const page=await browser.newPage({
    viewport:{width:1100,height:744},reducedMotion:'reduce',locale:'en-US',timezoneId:'UTC',
    serviceWorkers:'block',offline:true,
  });
  const errors=[];
  page.on('pageerror',e=>errors.push(e.message));
  await page.clock.setFixedTime(now);
  const assets={
    '/':'index.html','/runnerhub-logo.png':'runnerhub-logo.png',
    '/style.css':'style.css','/queue-diagnostics.js':'queue-diagnostics.js',
  };
  const app='(function () {\n"use strict";\n'+dashboardSource()+'\n})();';
  let data=fixture();
  await page.route('**/*',route=>{
    const {origin,pathname}=new URL(route.request().url());
    if(origin==='https://runnerhub.invalid'&&route.request().method()==='GET'){
      if(Object.hasOwn(assets,pathname))return route.fulfill({path:path.join(__dirname,'../web',assets[pathname])});
      if(pathname==='/app.js')return route.fulfill({contentType:'text/javascript',body:app});
      if(Object.hasOwn(data,pathname))return route.fulfill({json:data[pathname]});
    }
    errors.push('Unexpected request '+pathname);
    return route.abort();
  });
  await page.goto('https://runnerhub.invalid/');
  await page.locator('#fleet-overview .fleet-health-ok').waitFor();
  await page.evaluate(()=>document.fonts.ready);

  // Recording captions and pointer are separate from the dashboard itself.
  await page.evaluate(()=>{
    const caption=document.createElement('div');
    caption.id='tour';
    caption.style.cssText='position:fixed;inset:auto 0 0;height:84px;display:flex;align-items:center;gap:24px;padding:0 32px;background:#102437;color:#f2f7fc;border-top:2px solid #376352;font:600 22px system-ui;z-index:1000';
    caption.innerHTML='<span style="color:#58f2b3;font:700 19px monospace"></span><span></span><span style="margin-left:auto;font:15px monospace;color:#b1c3d3">SAMPLE DATA</span>';
    const pointer=document.createElement('div');
    pointer.id='pointer';
    pointer.style.cssText='position:fixed;top:0;left:0;z-index:1001;pointer-events:none;display:none';
    pointer.innerHTML='<svg width="36" height="40" viewBox="0 0 36 40"><path d="M3 2L30 21L17 22L10 34Z" fill="#58f2b3" stroke="#031b1b" stroke-width="2" stroke-linejoin="round"/></svg>';
    document.body.append(caption,pointer);
  });
  async function label(index,text){
    await page.evaluate(([index,text])=>{
      const [number,title]=document.getElementById('tour').children;
      number.textContent='0'+index+' / 03';
      title.textContent=text;
    },[index,text]);
  }
  async function navigate(view){
    const tab=page.locator('.page-nav a[data-page="'+view+'"]');
    const box=await tab.boundingBox();
    for(let i=0;i<16;i++){
      const t=(1-Math.cos(Math.PI*i/15))/2;
      await page.evaluate(([x,y,t])=>{
        const pointer=document.getElementById('pointer');
        pointer.style.display='block';
        pointer.style.transform='translate('+x+'px,'+y+'px)';
        pointer.style.opacity=Math.min(1,t*6);
      },[box.x+box.width*.65+94*(1-t),box.y+box.height*.65+96*(1-t),t]);
      await capture(page);
    }
    // Change the sample only after the last Active runners frame is recorded.
    if(view==='activity')data=fixture(true);
    await tab.click();
    await page.evaluate(()=>{document.getElementById('pointer').style.display='none';});
  }

  await label(1,'Check your hosts and runner capacity.');
  await capture(page,64);
  await navigate('active');
  assert.equal(await page.locator('#active-runners .state-live').count(),3);
  await label(2,'See which jobs are running on each machine.');
  await capture(page,64);
  await navigate('activity');
  await page.locator('#refresh-now').click();
  await page.waitForFunction(()=>!document.querySelector('#refresh-now').disabled);
  await page.locator('#history-results .state-good').first().waitFor();
  assert.equal(await page.locator('#history-results .state-good').count(),3);
  await page.evaluate(()=>{
    const history=document.querySelector('#worker-history-section');
    window.scrollBy(0,history.getBoundingClientRect().top-document.querySelector('.app-header').offsetHeight-14);
  });
  await label(3,'Review completed jobs in Worker history.');
  await capture(page,80);
  assert.deepEqual(errors,[]);
}

if(process.argv.length!==3){
  console.error('usage: render-dashboard-tour.cjs OUT.gif');
  process.exitCode=2;
}else{
  renderGif(process.argv[2],20,record).catch(error=>{console.error(error);process.exitCode=1;});
}
