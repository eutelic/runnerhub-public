#!/usr/bin/env node
// Render an animated SVG from docs/assets as a GIF, for places that show no
// SVG animation (forum posts, chat, slides). Needs playwright and ffmpeg.
// Usage: node scripts/render-animation-gif.cjs IN.svg OUT.gif SECONDS [FPS]
const {chromium}=require('playwright');
const {execFileSync}=require('child_process');
const fs=require('fs'),os=require('os'),path=require('path');

(async()=>{
  const [input,output,seconds,fps='12']=process.argv.slice(2);
  if(!input||!output||!(Number(seconds)>0)){console.error('usage: render-animation-gif.cjs IN.svg OUT.gif SECONDS [FPS]');process.exit(2);}
  const frames=fs.mkdtempSync(path.join(os.tmpdir(),'runnerhub-gif-'));
  process.on('exit',()=>fs.rmSync(frames,{recursive:true,force:true}));
  const browser=await chromium.launch({headless:true,args:['--no-sandbox']});
  try{
    const page=await browser.newPage();
    await page.goto('file://'+path.resolve(input));
    const box=await page.evaluate(()=>{const v=document.documentElement.viewBox.baseVal;return {width:v.width,height:v.height};});
    await page.setViewportSize(box);
    const count=Math.round(Number(seconds)*Number(fps));
    for(let i=0;i<count;i++){
      // Step both clocks by hand, so every frame is exact however slow the capture is.
      await page.evaluate(ms=>{
        const svg=document.documentElement;svg.pauseAnimations();svg.setCurrentTime(ms/1000);
        document.getAnimations().forEach(a=>{a.pause();a.currentTime=ms;});
      },i*1000/Number(fps));
      await page.screenshot({path:path.join(frames,String(i).padStart(5,'0')+'.png')});
    }
  }finally{await browser.close();}
  execFileSync('ffmpeg',['-loglevel','error','-y','-framerate',fps,'-i',path.join(frames,'%05d.png'),
    '-filter_complex','split[a][b];[a]palettegen=max_colors=96:stats_mode=diff[p];[b][p]paletteuse=dither=none:diff_mode=rectangle',
    '-loop','0',output],{stdio:'inherit'});
})().catch(error=>{console.error(error);process.exit(1);});
