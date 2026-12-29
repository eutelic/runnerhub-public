// Dashboard format feature. Bundled into a private scope; see docs/DASHBOARD.md.
function esc(value){return String(value??'').replace(/[&<>"']/g,ch=>({'&':'&amp;','<':'&lt;','>':'&gt;','"':'&quot;',"'":'&#39;'}[ch]))}
function gib(bytes){return bytes?Number((bytes/1073741824).toFixed(2)):0}
function cpuCores(millis){return millis?Number((millis/1000).toFixed(2)):0}
function usageCPU(millis){return Number.isFinite(Number(millis))&&Number(millis)>=0?cpuCores(Number(millis))+' cores':'—'}
function usageRAM(bytes){return Number.isFinite(Number(bytes))&&Number(bytes)>=0?gib(Number(bytes))+' GiB':'—'}
function usageIsFresh(usage,now=Date.now()){
  if(!Number(usage?.samples)||isZeroTime(usage?.updatedAt))return false;
  const stamp=Date.parse(usage.updatedAt);
  if(!Number.isFinite(stamp))return false;
  const age=now-stamp;
  // Do not label a last-known value "now" after an agent stalls. Allow
  // small clock skew and the normal interval between heartbeat samples.
  return age>=-30000&&age<=120000;
}
function currentUsage(usage,field){
  if(!Number(usage?.samples))return '—';
  if(!usageIsFresh(usage))return 'stale';
  return field==='cpu'?usageCPU(usage.currentCpuMillis):usageRAM(usage.currentMemoryBytes);
}
function sizingText(rec){const s=rec?.resourceSizing;if(!s?.ready)return s?.jobs?('learning ('+s.jobs+' jobs)'):'learning';return cpuCores(s.recommended?.cpuMillis)+' cores / '+gib(s.recommended?.memoryBytes)+' GiB'}
function observedText(rec){const s=rec?.resourceSizing;if(!s?.ready)return s?.jobs?('learning ('+s.jobs+' jobs)'):'—';const maxCpu=Number(s.cpuPeakMaxMillis||s.cpuPeakP95Millis);return cpuCores(s.cpuPeakP95Millis)+' cores p95 / '+cpuCores(maxCpu)+' max / '+gib(s.memoryPeakMaxBytes||s.memoryPeakP95Bytes)+' GiB'}
function learningText(rec){
  const s=rec?.resourceSizing;
  if(!s)return '—';
  let text=(s.jobs||0)+' valid job'+((s.jobs||0)===1?'':'s')+' · '+(s.confidence||'collecting');
  if(s.wellSampledJobs)text+=' · '+s.wellSampledJobs+' well-sampled';
  if(s.rejectedJobs)text+=' · '+s.rejectedJobs+' incompatible ignored';
  if(s.staleJobs)text+=' · '+s.staleJobs+' stale ignored';
  if(s.resetAt)text+=' · reset '+fmtTime(s.resetAt);
  return text;
}
function fmtDuration(value){return value&&value!=='0s'?value:'—'}
function bottleneckLabel(value){return ({pool_concurrency:'pool limit',host_resources:'host resources',no_compatible_host:'no compatible host'})[value]||value||'—'}
function reservedCPU(capacity){const used=cpuCores(capacity?.reserved?.cpuMillis);const total=cpuCores(capacity?.capacity?.cpuMillis);const effective=cpuCores(capacity?.effectiveCpuMillis);return total?used+' / '+total+' cores'+(effective>total?' ('+effective+' with overcommit)':''):'—'}
function reservedRAM(capacity){const used=gib(capacity?.reserved?.memoryBytes);const total=gib(capacity?.capacity?.memoryBytes);return total?used+' / '+total+' GiB':'—'}
function repoName(pool){return pool?.scope?.repository?pool.scope.owner+'/'+pool.scope.repository:pool?.scope?.owner||''}
// Organization pools only cover their explicit allowlist; an empty or malformed
// allowlist yields no repositories (fail closed, never "all repos in the org").
function orgPoolRepositories(pool){
  return pool?.scaleSetDisabled?[]:orgPoolAllowlist(pool);
}
function orgPoolAllowlist(pool){
  if(pool?.scope?.kind!=='organization')return [];
  const owner=String(pool.scope.owner||'').toLowerCase();
  return [...new Set((pool.allowedRepositories||[]).map(name=>String(name||'').trim())
    .filter(name=>/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(name)&&name.split('/')[0].toLowerCase()===owner))];
}
function isPublisherPool(pool){return Boolean(pool)&&(String(pool.scaleSetName||'').toLowerCase()==='runnerhub-publisher'||(pool.labels||[]).some(x=>String(x).toLowerCase()==='runnerhub-publisher'))}
function isVercelProfile(pool){return Boolean(pool)&&String(pool.scaleSetName||'').toLowerCase()===VERCEL_PROFILE_NAME}
function isStandardPool(pool){const name=String(pool?.scaleSetName||'').toLowerCase();return Boolean(pool)&&(name===''||name==='runnerhub')}
function runnerClass(pool){if(!pool)return 'standard';if(isPublisherPool(pool))return 'publisher';if(isStandardPool(pool))return 'standard';return pool.scaleSetName||'custom'}
function aggregateBudgetEnabled(worker,pool){
  return String(worker?.isolation||pool?.isolation||'').toLowerCase()==='container-dind'&&worker?.aggregateResources===true;
}
function allocatedResourceText(worker,pool,field,format,unit){
  const configured=Number(worker?.resources?.[field]||0);
  if(!configured)return '—';
  if(aggregateBudgetEnabled(worker,pool))return format(configured)+unit+' total budget';
  const reserved=worker?.reservedResources?.[field];
  if(reserved===undefined)return format(configured)+unit+' configured · reserve unknown';
  return Number(reserved)!==configured?format(configured)+unit+' each · '+format(reserved)+unit+' host reserve':format(configured)+unit;
}
function allocatedCPUText(worker,pool){return allocatedResourceText(worker,pool,'cpuMillis',cpuCores,' cores')}
function allocatedRAMText(worker,pool){return allocatedResourceText(worker,pool,'memoryBytes',gib,' GiB')}
function isPublisherEnabled(pool){return Boolean(pool)&&Number(pool.githubInstallationId)>0}
function isZeroTime(value){return !value||String(value).startsWith('0001-01-01')}
function fmtTime(value){
  if(isZeroTime(value))return '—';
  const d=new Date(value);
  if(Number.isNaN(d.getTime()))return String(value);
  return d.toLocaleString([],{month:'short',day:'numeric',hour:'numeric',minute:'2-digit'});
}
function workerTimestamp(worker){return worker.updatedAt||worker.failedAt||worker.completedAt||worker.startedAt||worker.registeredAt||worker.createdAt||''}
function fmtAge(value){
  if(isZeroTime(value))return '—';
  const started=new Date(value).getTime();
  if(!Number.isFinite(started))return '—';
  const seconds=Math.max(0,Math.floor((Date.now()-started)/1000));
  if(seconds<60)return seconds+'s';
  const minutes=Math.floor(seconds/60);
  if(minutes<60)return minutes+'m';
  const hours=Math.floor(minutes/60);
  if(hours<24)return hours+'h '+(minutes%60)+'m';
  const days=Math.floor(hours/24);
  return days+'d '+(hours%24)+'h';
}
// GitHub sends a job's name a few seconds after the job has started.
function workerJobLabel(worker){
  const state=String(worker.state||'').toLowerCase();
  if(worker.jobName)return worker.jobName;
  const hadJob=worker.workflowRunId||(worker.jobResult&&worker.jobResult!=='idle-removed');
  if(['failed','completed','deleted'].includes(state))return hadJob?'name not received':'no job';
  return ({ready:'idle / waiting',busy:'name not received yet'}[state]||'startup');
}
function workerDisplayState(worker){
  if(worker.jobResult){
    const r=String(worker.jobResult).toLowerCase();
    if(r==='succeeded'||r==='success')return 'succeeded';
    if(r==='failed'||r==='failure')return 'failed';
    return r;
  }
  // Cleanup follows a failed start within seconds and must not hide it.
  if(worker.failureReason&&String(worker.state||'').toLowerCase()==='deleted')return 'failed';
  return worker.state||'unknown';
}
// Every healthy job passes through these, so they get plain words and no warning
// colour. The raw state stays in the tooltip.
const ROUTINE_STATES=new Map([['requested','waiting to start'],['provisioning','starting'],['starting','starting'],
  ['registering','connecting to GitHub'],['cleanup_pending','cleaning up'],['deleting','cleaning up'],['deleted','cleaned up'],['idle-removed','removed while idle']]);
// Colour-coded state for table cells. The state is always written out, so
// colour is never the only signal (WCAG 1.4.1).
function statePill(state){
  const value=String(state||'unknown');
  const key=value.toLowerCase();
  const tone=['succeeded','success','ready','online','healthy','active'].includes(key)?'good':
    ['busy','running','in_progress'].includes(key)?'live':
    ['failed','failure','error','offline'].includes(key)?'bad':
    ['draining','backoff','stale','pending','queued','waiting'].includes(key)?'warn':'neutral';
  const label=ROUTINE_STATES.get(key);
  return '<span class="state-pill state-'+tone+'"'+(label?' title="'+esc(value)+'"':'')+'>'+esc(label||value)+'</span>';
}
// A cleanup that failed or could not be confirmed needs attention.
function workerStatePill(worker){
  const problem={failed:'cleanup failing, retrying',unverified:'cleanup not confirmed'}[worker.cleanupOutcome];
  if(problem&&String(worker.state||'').toLowerCase()==='cleanup_pending')
    return '<span class="state-pill state-warn" title="cleanup_pending">'+problem+'</span>';
  return statePill(worker.state);
}

function githubRunLink(worker,pool,progress){
  const name=worker.repository||repoName(pool);
  const id=Number(worker.workflowRunId);
  if(!/^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/.test(String(name||''))||
      !Number.isSafeInteger(id)||id<=0)return '—';
  const [owner,repo]=name.split('/');
  const jobID=Number(progress?.githubJobId ?? worker.githubJobId ?? worker.jobId);
  const specific=Number.isSafeInteger(jobID)&&jobID>0;
  return '<a href="https://github.com/'+encodeURIComponent(owner)+'/'+encodeURIComponent(repo)+
    '/actions/runs/'+id+(specific?'/job/'+jobID:'')+
    '" target="_blank" rel="noopener noreferrer">'+(specific?'View job':'View run')+'</a>';
}
// Free-text columns wrap, so one long name cannot push the others out of view.
const WRAPPED_COLUMNS=new Set(['Repository','Job','Current step','Failure','Detail']);
function tab(rows,cols,{stackOnPhone=false}={}){
  if(!Array.isArray(rows)||!rows.length)return '<span class="muted">None</span>';
  // Focusable so a keyboard can scroll a wide table.
  const names=cols.map(c=>c[0]).filter(Boolean).join(', ');
  return '<div class="table-wrap" tabindex="0" role="region" aria-label="'+esc('Table: '+names)+'" data-focus-key="'+esc('table:'+names)+'"><table><tr>'+cols.map(c=>'<th>'+esc(c[0])+'</th>').join('')+'</tr>'+
    rows.map(r=>'<tr>'+cols.map(c=>{
      const value=c[2]===true?c[1](r):esc(c[1](r));
      const cell=WRAPPED_COLUMNS.has(c[0])?'<div class="cell-wrap">'+value+'</div>':value;
      // A stacked row is long already, so phones leave out fields without a value.
      return stackOnPhone?'<td data-label="'+esc(c[0])+'"'+(value==='—'?' class="empty-cell"':'')+'><div>'+cell+'</div></td>':'<td>'+cell+'</td>';
    }).join('')+'</tr>').join('')+'</table></div>';
}

