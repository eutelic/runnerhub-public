#!/usr/bin/env node
// Render the self-contained SVGs in docs/assets. See docs/MEDIA.md.
const {chromium}=require('playwright');
const {execFileSync}=require('node:child_process');
const {pathToFileURL}=require('node:url');
const fs=require('node:fs'),os=require('node:os'),path=require('node:path');

async function renderGif(output,fps,record){
  const frames=fs.mkdtempSync(path.join(os.tmpdir(),'runnerhub-gif-'));
  try{
    const browser=await chromium.launch({headless:true});
    try{
      let index=0;
      const next=()=>path.join(frames,String(index++).padStart(5,'0')+'.png');
      await record(browser,async (page,hold=1)=>{
        const frame=next();
        await page.screenshot({path:frame});
        // Hold a still without recapturing the page or duplicating the PNG.
        for(let i=1;i<hold;i++)fs.linkSync(frame,next());
      });
    }finally{await browser.close();}
    execFileSync('ffmpeg',['-loglevel','error','-y','-framerate',String(fps),'-i',path.join(frames,'%05d.png'),
      '-filter_complex','split[a][b];[a]palettegen=stats_mode=diff[p];[b][p]paletteuse=dither=none:diff_mode=rectangle',
      '-loop','0',output],{stdio:'inherit'});
  }finally{fs.rmSync(frames,{recursive:true,force:true});}
}

async function renderSVG(){
  const [input,output,seconds,fps='12',still]=process.argv.slice(2);
  const count=Math.round(Number(seconds)*Number(fps));
  if(!input||!output||!(Number(seconds)>0)||!(Number(fps)>0)||!Number.isSafeInteger(count)||count<1){
    console.error('usage: render-animation-gif.cjs IN.svg OUT.gif SECONDS [FPS [STILL.png]]');
    process.exitCode=2;
    return;
  }
  await renderGif(output,fps,async (browser,capture)=>{
    const page=await browser.newPage({reducedMotion:'no-preference',offline:true});
    await page.goto(pathToFileURL(input).href);
    const box=await page.evaluate(()=>{
      const v=document.documentElement.viewBox.baseVal;
      return {width:v.width,height:v.height};
    });
    await page.setViewportSize(box);
    await page.evaluate(()=>document.fonts.ready);
    for(let i=0;i<count;i++){
      // Step both clocks by hand, so every frame is exact however slow the capture is.
      await page.evaluate(ms=>{
        const svg=document.documentElement;
        svg.pauseAnimations();
        svg.setCurrentTime(ms/1000);
        for(const a of document.getAnimations()){a.pause();a.currentTime=ms;}
      },i*1000/Number(fps));
      await capture(page);
    }
    if(still){
      await page.emulateMedia({reducedMotion:'reduce'});
      await page.setViewportSize({width:1280,height:Math.round(1280*box.height/box.width)});
      await page.screenshot({path:still,type:'png'});
    }
  });
}

module.exports={renderGif};
if(require.main===module)renderSVG().catch(error=>{console.error(error);process.exitCode=1;});
