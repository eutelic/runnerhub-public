#!/usr/bin/env node
// Browser smoke test for docs/index.html and its artwork. See docs/MEDIA.md.
const assert=require('node:assert/strict');
const path=require('node:path');
const {pathToFileURL}=require('node:url');
const {chromium}=require('playwright');
const local=file=>pathToFileURL(path.join(__dirname,'../docs',file)).href;

async function checkPage(browser,width){
  const page=await browser.newPage({
    viewport:{width,height:850},offline:true,reducedMotion:'reduce',
  });
  const errors=[];
  page.on('pageerror',e=>errors.push(e.message));
  page.on('requestfailed',r=>errors.push(r.url()));
  page.on('request',r=>{if(!r.url().startsWith('file:'))errors.push(r.url());});
  await page.clock.install({time:new Date('2026-01-01T00:00:00Z')});
  await page.clock.pauseAt(new Date('2026-01-01T00:00:01Z'));
  await page.goto(local('index.html'));
  const counts=()=>page.locator('.counts b').evaluateAll(nodes=>nodes.map(n=>Number(n.textContent)));
  assert.deepEqual(await counts(),[0,0,0]);
  await page.locator('#q5').click();
  assert.deepEqual(await counts(),[0,5,0]);
  assert.equal(await page.locator('.worker[data-host=truenas]').count(),4);
  assert.equal(await page.locator('.worker[data-host=workstation]').count(),1);
  const drain=page.locator('[data-key=drain-workstation]');
  await drain.click();
  await page.locator('#qg').click();
  assert.deepEqual(await counts(),[1,5,0]);
  assert.equal(await page.locator('#queue .job.gpu').count(),1);
  await drain.click();
  assert.deepEqual(await counts(),[0,6,0]);
  assert.equal(await page.locator('.worker.gpu[data-host=workstation]').count(),1);
  await page.clock.runFor(9200);
  assert.deepEqual(await counts(),[0,0,6]);
  await page.locator('#reset').click();
  assert.deepEqual(await counts(),[0,0,0]);

  const next=page.locator('#next');
  const steps=await page.locator('#steplist button').count();
  for(let i=1;i<steps;i++)await next.click();
  assert.match(await page.locator('#actors').innerText(),/Deleted/);
  await next.click();
  assert.equal(await page.locator('#prev').isDisabled(),true);
  for(const panel of await page.locator('details.example').all()){
    await panel.locator('summary').click();
    await panel.locator('img').scrollIntoViewIfNeeded();
    await panel.locator('img').evaluate(img=>img.decode());
  }
  assert.equal(await page.evaluate(()=>document.documentElement.scrollWidth),width);
  assert.equal(await page.evaluate(()=>[...document.images].every(img=>img.naturalWidth>0&&img.hasAttribute('alt'))),true);
  const missing=await page.evaluate(()=>[...document.querySelectorAll('a[href^="#"]')]
    .map(a=>a.hash.slice(1)).filter(id=>!document.getElementById(id)));
  assert.deepEqual(missing,[]);
  assert.deepEqual(errors,[]);
  await page.close();
}

async function checkMotion(browser){
  const page=await browser.newPage({offline:true,reducedMotion:'reduce'});
  for(const name of ['runnerhub','fleet-routing','job-lifecycle','truenas-install']){
    await page.goto(local('assets/'+name+'.svg'));
    assert.equal(await page.evaluate(()=>document.documentElement.localName),'svg',name);
    assert.equal(await page.evaluate(()=>document.getAnimations().length),0,name);
    await page.emulateMedia({reducedMotion:'no-preference'});
    assert.ok(await page.evaluate(()=>document.getAnimations().length>0),name);
    await page.emulateMedia({reducedMotion:'reduce'});
  }
  await page.close();
}

(async()=>{
  const browser=await chromium.launch({headless:true});
  try{
    for(const width of [320,390,820,941,1440])await checkPage(browser,width);
    await checkMotion(browser);
    console.log('Public page passed at five widths. All four SVGs respect reduced motion.');
  }finally{await browser.close();}
})().catch(error=>{console.error(error);process.exitCode=1;});
