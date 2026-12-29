// Dashboard history feature. Bundled into a private scope; see docs/DASHBOARD.md.
const historyQueryFields=[
  ['repository','history-repo'],['state','history-state'],
  ['search','history-search'],['pool','history-pool'],['host','history-host'],
  ['from','history-from'],['to','history-to']
];
function updateHistoryFilterSuggestions(){
  const hosts=(snapshot.hosts||[]).filter(h=>h&&h.id);
  const pools=(snapshot.pools||[]).filter(p=>p&&p.id);
  const render=(id,items)=> {
    const el=document.getElementById(id);
    if(!el)return;
    const markup=items.map(item=>'<option value="'+esc(item.value)+'" label="'+esc(item.label)+'"></option>').join('');
    if(el.innerHTML!==markup)el.innerHTML=markup;
  };
  render('history-host-options',hosts.map(h=>({value:h.id,label:(h.name||h.id)+' ('+(h.state||'unknown')+')'})));
  render('history-pool-options',pools.map(p=>({value:p.id,label:(p.scaleSetName||p.name||p.id)+' ('+repoName(p)+')'})));
}
function historyDatesAreOrdered(){
  const from=document.getElementById('history-from').value;
  const to=document.getElementById('history-to').value;
  if(from&&to&&from>to){
    message('History start date must not be after the end date (UTC).','error');
    document.getElementById('history-more').open=true;
    return false;
  }
  return true;
}
const foldedFilterIDs=['history-pool','history-host','history-from','history-to'];
function foldedFiltersUsed(){return foldedFilterIDs.some(id=>document.getElementById(id).value.trim())}
function markFoldedFilters(){document.getElementById('history-more-used').hidden=!foldedFiltersUsed()}
function restoreHistoryFiltersFromURL(){
  const params=new URLSearchParams(location.search||'');
  for(const [key,id] of historyQueryFields){
    document.getElementById(id).value=params.get('h_'+key)||'';
  }
  // A shared search must show every filter it uses.
  if(foldedFiltersUsed())document.getElementById('history-more').open=true;
  const raw=params.get('h_offset')||'0';
  const n=Number(raw);
  historyOffset=Number.isSafeInteger(n)&&n>=0&&n<=100000&&n%20===0?n:0;
}
function writeHistoryFiltersToURL(hash='#activity'){
  const params=new URLSearchParams(location.search||'');
  for(const [key,id] of historyQueryFields){
    params.delete('h_'+key);
    const value=document.getElementById(id).value.trim();
    if(value)params.set('h_'+key,value);
  }
  params.delete('h_offset');
  if(historyOffset)params.set('h_offset',String(historyOffset));
  const query=params.toString();
  history.replaceState({visit:visit.id},'',(location.pathname||'/')+(query?'?'+query:'')+hash);
}

async function loadHistory(){
  updateHistoryFilterSuggestions();
  const button=document.getElementById('history-apply');
  const previous=document.getElementById('history-prev');
  const next=document.getElementById('history-next');
  const count=document.getElementById('history-count');
  const container=document.getElementById('history-results');
  if(!container||!canUseAPI())return;
  markFoldedFilters();
  if(!historyDatesAreOrdered()){
    if(!historyLastUpdated)container.innerHTML='<div class="empty">Correct the dates, then select Find workers.</div>';
    return;
  }
  const sequence=++historyRequestSequence;
  button.disabled=true;
  const priorPrev=previous.disabled,priorNext=next.disabled;
  previous.disabled=next.disabled=true;
  count.textContent='Loading worker history…';
  const params=new URLSearchParams({
    limit:'20',offset:String(historyOffset),
    repository:document.getElementById('history-repo').value.trim(),
    state:document.getElementById('history-state').value,
    search:document.getElementById('history-search').value.trim()
  });
  for(const key of ['pool','host','from','to']){
    const value=document.getElementById('history-'+key).value.trim();
    if(value)params.set(key,value);
  }
  try{
    const page=await j('/api/v1/workers/history?'+params);
    if(sequence!==historyRequestSequence)return;
    const workers=Array.isArray(page.items)?page.items:[];
    if(page.retentionDays>0)document.getElementById('history-retention').textContent=
      'Finished workers, operations, alerts and CI records older than '+Number(page.retentionDays)+
      (page.retentionHeldBack
        ?' days are due for deletion, but nothing is deleted at the moment: the control plane must first run for 20 hours without a break or a clock change. Deleting can\'t be undone, so make a backup before then.'
        :' days are deleted automatically. This can\'t be undone; only a backup made earlier still has them.');
    const total=Number(page.total)||0;
    if(historyOffset>=total&&historyOffset>0){
      historyOffset=Math.max(0,Math.floor((total-1)/20)*20);
      writeHistoryFiltersToURL();
      return void loadHistory();
    }
    const byPool=new Map((snapshot.pools||[]).map(pool=>[pool.id,pool]));
    if(!workers.length){
      container.innerHTML='<div class="empty">No workers matched these filters. Change the query or reset filters.</div>';
    }else{
      renderPreservingTableScroll(container,tab(workers,[
        // Time, result and reason come first, so a phone shows them without scrolling far.
        ['Updated',x=>fmtTime(workerTimestamp(x))],
        ['State',x=>x.jobResult||x.failureReason&&x.state==='deleted'?statePill(workerDisplayState(x)):workerStatePill(x),true],
        ['Job',workerJobLabel],
        ['Failure',x=>x.failureReason||'—'],
        ['GitHub',x=>githubRunLink(x,byPool.get(x.poolId)),true],
        ['Repository',x=>x.repository||repoName(byPool.get(x.poolId))||'—'],
        ['Class',x=>runnerClass(byPool.get(x.poolId))],
        ['Duration',x=>x.startedAt&&x.completedAt?
          (x.startedAtEstimated?'about ':'')+fmtAgeBetween(x.startedAt,x.completedAt):'—'],
        ['CPU peak',x=>x.usage?.samples?usageCPU(x.usage.peakCpuMillis):'—'],
        ['RAM peak',x=>x.usage?.samples?usageRAM(x.usage.peakMemoryBytes):'—']
      ]));
    }
    count.textContent=(total?String(historyOffset+1)+'–'+String(historyOffset+workers.length):'0')+
      ' of '+total+' records';
    previous.disabled=historyOffset===0;
    next.disabled=!page.hasMore;
    historyLastUpdated=Date.now();
  }catch(error){
    if(sequence!==historyRequestSequence)return;
    container.innerHTML='<div class="empty">Worker history unavailable. Check the API connection and try again.</div>';
    count.textContent=String(error?.message||error);
    previous.disabled=priorPrev;
    next.disabled=priorNext;
  }finally{
    if(sequence===historyRequestSequence)button.disabled=false;
  }
}
