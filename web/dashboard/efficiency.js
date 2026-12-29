// Dashboard efficiency feature. Bundled into a private scope; see docs/DASHBOARD.md.
function fmtAgeBetween(start,end){
  if(isZeroTime(start)||isZeroTime(end))return '—';
  const ms=Date.parse(end)-Date.parse(start);
  if(!Number.isFinite(ms)||ms<0)return '—';
  const secs=Math.floor(ms/1000);
  if(secs<60)return secs+'s';
  const minutes=Math.floor(secs/60);
  if(minutes<60)return minutes+'m '+(secs%60)+'s';
  const hours=Math.floor(minutes/60);
  return hours+'h '+(minutes%60)+'m';
}

function efficiencyPercent(value){
  if(value===null||value===undefined)return '—';
  const n=Number(value);
  return Number.isFinite(n)?n.toFixed(1)+'%':'—';
}

function evidenceAwareWastePercent(value,coverage,analyzer,jobs){
  const n=Number(value);
  if(!Number.isFinite(n))return '—';
  // A positive result is evidence of an analyzed finding; a zero is only
  // meaningful when the analyzer covered the requested window.
  if(Number(jobs||0)===0)return '—';
  const blindGap=efficiencyBlockingGaps(coverage).some(gap=>(gap.affects||[]).includes('waste-findings'));
  if(n===0&&(!coverage?.analysisWindowComplete||analyzer?.state!=='healthy'||blindGap))return '—';
  return efficiencyPercent(value);
}

function efficiencyBlockingGaps(coverage){
  return (Array.isArray(coverage?.gaps)?coverage.gaps:[]).filter(gap=>gap?.severity==='blocking');
}

function renderEfficiencyGaps(coverage){
  const gaps=Array.isArray(coverage?.gaps)?coverage.gaps:[];
  if(!gaps.length)return '';
  return gaps.map(gap=>{
    const blocking=gap.severity==='blocking';
    const scope=[gap.runs?gap.runs+' run'+(gap.runs===1?'':'s'):'',gap.jobs?gap.jobs+' job'+(gap.jobs===1?'':'s'):''].filter(Boolean).join(' · ');
    return '<div class="resource-note'+(blocking?' warn':'')+'"><span class="badge'+(blocking?' warn':'')+'">'+esc(blocking?'blocking gap':'partial gap')+'</span> '+
      '<strong>'+esc(gap.code)+'</strong>'+(scope?' · <span class="small">'+esc(scope)+'</span>':'')+
      '<div class="muted small">'+esc(gap.detail||'')+'</div>'+
      ((gap.affects||[]).length?'<div class="muted small">Affects: '+(gap.affects||[]).map(esc).join(', ')+'</div>':'')+
      (gap.remediation?'<div class="small"><strong>Fix:</strong> '+esc(gap.remediation)+'</div>':'')+
      '</div>';
  }).join('');
}

function renderOptimizerCoverage(optimizer){
  const names=optimizer&&typeof optimizer==='object'&&!Array.isArray(optimizer)?Object.keys(optimizer).sort():[];
  if(!names.length)return '<div class="muted small">Optimizer coverage unavailable</div>';
  const count=value=>Number.isSafeInteger(value)&&value>=0?String(value):'—';
  return '<div class="resource-note"><strong>Optimizer coverage</strong>'+names.map(name=>{
    const entry=optimizer[name];
    const reason=entry?.insufficientReason;
    return '<div class="small">'+esc(name)+' · '+count(entry?.coveredJobs)+' of '+count(entry?.observedJobs)+
      (name==='job-classification'?' observed jobs classified · ':' observed jobs covered · ')+count(entry?.insufficientEvidenceJobs)+' with insufficient evidence'+
      (typeof reason==='string'&&reason?' · <span class="muted">'+esc(reason)+'</span>':'')+'</div>';
  }).join('')+'</div>';
}

function renderEfficiencyHotspots(hotspots,repository=''){
  if(!Array.isArray(hotspots)||!hotspots.length)return '';
  const rows=hotspots.map(h=>{
    const failed=h.failedJobs?h.failedJobs+' ('+efficiencySeconds(h.failedRunnerSeconds)+')':'0';
    return '<tr><td>'+esc(h.workflow)+' · '+esc(h.jobName)+'</td><td>'+esc(String(h.jobs))+'</td><td>'+
      esc(efficiencySeconds(h.runnerSeconds))+' · '+esc(efficiencyPercent(h.sharePercent))+'</td><td>'+
      esc(efficiencySeconds(h.p50DurationSeconds))+' / '+esc(efficiencySeconds(h.p95DurationSeconds))+'</td><td>'+
      esc(failed)+'</td><td>'+esc(efficiencyPercent(h.cpuUtilizationPercent))+'</td></tr>';
  }).join('');
  return '<div class="resource-note"><strong>Runner-time hotspots</strong>'+
    '<div class="muted small">Where this repository spends runner time. A ranking of optimization targets, not a waste claim.</div>'+
    '<div class="table-wrap" tabindex="0" role="region" aria-label="'+esc('Jobs by runner time, '+repository)+'" data-focus-key="'+esc('table:jobs-by-runner-time:'+repository)+'"><table><thead><tr><th>Workflow · job</th><th>Jobs</th><th>Runner time · share</th><th>p50 / p95</th><th>Failed</th><th>CPU used</th></tr></thead><tbody>'+
    rows+'</tbody></table></div></div>';
}

function efficiencyHours(seconds){
  const n=Number(seconds);
  return Number.isFinite(n)&&n>=0?(n/3600).toFixed(1):'—';
}

function renderEfficiencyRightsizing(entries){
  if(!Array.isArray(entries)||!entries.length)return '';
  let html='<div class="resource-note"><strong>Allocation right-sizing</strong>'+
    '<div class="muted small">Reserved CPU/RAM against measured average use for this repository. Recommendations learn from every repository in the pool.</div>';
  for(const e of entries){
    const rec=e.recommendation||{};
    const allocated=cpuCores(e.allocated?.cpuMillis)+' cores / '+gib(e.allocated?.memoryBytes)+' GiB';
    const used='CPU '+efficiencyPercent(e.cpuUtilizationPercent)+' · RAM '+efficiencyPercent(e.memoryUtilizationPercent)+
      ' used ('+esc(String(e.sampledJobs||0))+'/'+esc(String(e.jobs||0))+' jobs sampled)';
    const recText=rec.ready
      ? 'recommended '+cpuCores(rec.recommended?.cpuMillis)+' cores / '+gib(rec.recommended?.memoryBytes)+' GiB ('+(rec.confidence||'unknown')+' confidence)'
      : 'recommendation '+(rec.reason||'not ready');
    const releasable=e.releasableAllocation
      ? ' · reserving the recommended size instead of the current one would have freed '+efficiencyHours(e.releasableAllocation.allocatedCpuSeconds)+' CPU-hours and '+
        efficiencyHours(e.releasableAllocation.allocatedRamGiBSeconds)+' GiB-hours for other jobs in this window'
      : '';
    html+='<div class="small">'+esc(e.runnerClass||e.poolId)+' · '+esc(allocated)+' reserved · '+used+'</div>'+
      '<div class="muted small">'+esc(recText+releasable)+(rec.ready&&e.releasableAllocation&&!e.autoTuneResources?esc(' · enable auto-tune resources on the pool to apply it'):'')+'</div>';
  }
  return html+'</div>';
}
function efficiencySeconds(value){
  if(value===null||value===undefined)return '—';
  const n=Number(value);
  if(!Number.isFinite(n)||n<0)return '—';
  if(n<1)return n.toFixed(2)+'s';
  if(n<60)return n.toFixed(n<10?1:0)+'s';
  if(n<3600)return (n/60).toFixed(n<600?1:0)+'m';
  return (n/3600).toFixed(n<36000?1:0)+'h';
}

function efficiencyCoverage(samples,total){
  const s=Number(samples||0);
  const t=Number(total||0);
  if(!Number.isFinite(t)||t<=0)return '—';
  return s+'/'+t+' · '+efficiencyPercent((s/t)*100);
}

function efficiencyAnalyzerLabel(analyzer){
  const state=String(analyzer?.state||'unavailable');
  if(state==='healthy')return 'Analyzer healthy';
  if(state==='degraded')return 'Analyzer degraded';
  if(state==='pending')return 'Analyzer pending';
  return 'Analyzer unavailable';
}

function efficiencyExclusionLabel(reason){
  const labels={
    'missing-workflow-metadata':'Missing workflow/job metadata',
    'unsupported-isolation':'Unsupported runner isolation',
    'unpinned-runner-image':'Runner image is not pinned',
    'missing-host-context':'Missing host architecture/context',
    'invalid-repository':'Invalid repository identity',
    'workflow-parse':'Workflow could not be parsed safely',
    'runtime-environment':'Reads opaque runtime environment',
    'mutable-action':'Uses a mutable action reference',
    'opaque-action':'Uses an action RunnerHub cannot model yet',
    'unresolved-context':'Referenced GitHub context is unavailable',
    'workflow-not-classified':'Workflow semantics are not classified',
    'side-effecting-workflow':'Publish/deploy workflow is not reusable validation',
    'unverified-checkout-tree':'Cannot verify which code this event checked out',
    'movable-checkout-ref':'Checks out a ref or repository that can move'
  };
  return labels[reason]||reason;
}

function efficiencyLink(url,label){
  const href=String(url||'');
  if(!/^https:\/\/github\.com\//.test(href))return '';
  return ' · <a href="'+esc(href)+'" target="_blank" rel="noopener noreferrer">'+esc(label)+'</a>';
}

function efficiencySavingsText(item){
  if(item?.estimatedSavings)return (item.savingsKind==='potential'?'potential ':'')+efficiencySeconds(item.estimatedSavings.runnerSeconds)+' runner time';
  if(item?.measuredSavings)return efficiencySeconds(item.measuredSavings.runnerSeconds)+' measured runner time';
  return 'savings unavailable';
}

const efficiencyLatencyReasons={
  'finding-covers-part-of-job':'only part of the job is avoidable',
  'obsolete-run':'nobody waits on an obsolete run',
  'workflow-run-not-recorded':'the workflow run is not recorded',
  'no-verified-needs-graph':'no verified job graph for this run',
  'incomplete-job-timing':'job timing is incomplete'
};

function efficiencyLatencyReason(reason){
  return Object.prototype.hasOwnProperty.call(efficiencyLatencyReasons,reason)?efficiencyLatencyReasons[reason]:String(reason);
}

const efficiencyOffCriticalPath='not on the execution critical path';
const efficiencyQueueUnmeasured='queue effects not measured';

// Execution critical path effect of one finding, never folded into its compute
// savings. Queueing is excluded, so zero is not proof that the run
// would not finish sooner.
function efficiencyLatencyText(finding){
  const saved=finding?.criticalPathSavingsSeconds;
  if(saved!==undefined&&saved!==null){
    return Number(saved)===0
      ? efficiencyOffCriticalPath+'; '+efficiencyQueueUnmeasured
      : 'execution critical path '+efficiencySeconds(saved)+' shorter on its own, queueing excluded';
  }
  return finding?.criticalPathUnavailable?'execution critical path effect unknown: '+efficiencyLatencyReason(finding.criticalPathUnavailable):'';
}

function renderEfficiencyCriticalPath(path,waste){
  if(!path||!Number(path.findings))return '';
  const measured=path.savingsSeconds!==undefined&&path.savingsSeconds!==null;
  const unmeasured=Object.entries(path.unmeasured||{}).sort((a,b)=>Number(b[1])-Number(a[1]));
  return '<div class="resource-note"><strong>Runner time and run duration that could be saved</strong>'+
    '<div class="small">Compute: '+esc(efficiencySeconds(waste?.provablyAvoidable?.runnerSeconds))+' runner time</div>'+
    '<div class="small">Execution critical path: '+(measured
      ? (Number(path.savingsSeconds)===0
          ? 'avoidable work '+efficiencyOffCriticalPath+'; '+efficiencyQueueUnmeasured+', in '
          : esc(efficiencySeconds(path.savingsSeconds))+' shorter, summed over ')+
        esc(String(path.measuredRuns))+' of '+esc(String(path.runs))+' runs'+
        (Number(path.savingsSeconds)===0?'':' (queueing excluded)')
      : 'not measured for any of '+esc(String(path.runs))+' runs')+'</div>'+
    '<div class="muted small">'+esc(String(path.measuredFindings))+' of '+esc(String(path.findings))+' findings measured. Queue effects are not measured.'+
    (unmeasured.length?' Not measured: '+unmeasured.map(([reason,count])=>esc(String(count))+' '+esc(efficiencyLatencyReason(reason))).join(' · '):'')+
    '</div></div>';
}

function renderEfficiencyPatch(finding,kind){
  if(finding.patch?.diff){
    return '<details><summary class="small">Suggested patch for lines '+esc(String(finding.patch.startLine))+'–'+esc(String(finding.patch.endLine))+
      ' (not applied, review it first)</summary><pre>'+esc(finding.patch.diff)+'</pre></details>';
  }
  if(finding.patchAdvisoryId)return '<div class="small">Suggested patch: see '+esc(finding.patchAdvisoryId)+'</div>';
  // Most runtime findings have no patch by type. Only say so where one is possible.
  return finding.patchUnavailable&&(kind==='advisory'||finding.detectorId==='superseded-validation')
    ? '<div class="muted small">No patch: '+esc(finding.patchUnavailable)+'</div>'
    : '';
}

function renderEfficiencyRealized(entries){
  if(!Array.isArray(entries)||!entries.length)return '';
  const group=g=>esc(String(g?.runs||0))+' runs, '+esc(String(g?.supersededRuns||0))+' superseded, '+
    esc(efficiencySeconds(g?.obsoleteRunnerSeconds))+' obsolete runner time';
  return '<div class="resource-note"><strong>Realized savings</strong>'+
    '<div class="muted small">Pull request runs with the old workflow file against runs with the fixed one, in this window. A difference between two groups, not proof of the cause.</div>'+
    entries.map(e=>'<div class="small">'+esc(e.workflowPath)+' · '+(e.savingsPerRunSeconds===undefined||e.savingsPerRunSeconds===null
      ? 'no claim: '+esc(e.unavailable||'not measured')
      : esc(efficiencySeconds(e.savingsPerRunSeconds))+' less obsolete runner time per run ('+
        esc(String(Number((100*Number(e.chance)).toFixed(2))))+'% of random splits of these runs show as much)')+
      '<div class="muted small">Before: '+group(e.before)+' · After: '+group(e.after)+'</div></div>').join('')+
    '</div>';
}

function renderEfficiencyFinding(finding,kind){
  const savings=efficiencySavingsText(finding);
  const reason=finding.savingsBasis||finding.savingsUnavailable||'';
  const latency=efficiencyLatencyText(finding);
  const scope=kind==='advisory'
    ? (finding.workflowPath?' · '+esc(finding.workflowPath):'')+(finding.jobId?' · job '+esc(finding.jobId):'')
    : (finding.workflowRunId?' · run '+esc(finding.workflowRunId):'');
  return '<div class="resource-note"><span class="badge">'+esc(finding.severity||'info')+'</span> <strong>'+esc(finding.detectorId)+'</strong> · '+esc(finding.class)+scope+
    ' · <span class="small">'+esc(savings)+(latency?' · '+esc(latency):'')+'</span>'+
    efficiencyLink(finding.evidenceUrl,kind==='advisory'?'workflow':'evidence')+
    '<div class="muted small">'+(finding.evidence||[]).map(esc).join(' · ')+'</div>'+
    (reason?'<div class="muted small">'+esc(reason)+'</div>':'')+
    (finding.suggestedFix?'<div class="small"><strong>Fix:</strong> '+esc(finding.suggestedFix)+'</div>':'')+
    renderEfficiencyPatch(finding,kind)+
    (finding.id?'<div class="muted small">'+esc(finding.id)+'</div>':'')+
    '</div>';
}

function renderEfficiencyWorkflows(workflows,advisories){
  if(!workflows)return '<div class="muted small">Static workflow analysis is unavailable for this store.</div>';
  let html='<div class="resource-note"><strong>Workflow semantics</strong><div class="muted small">'+
    esc(String(workflows.analyzedWorkflows||0))+' of '+esc(String(workflows.observedWorkflows||0))+' observed workflows analyzed'+
    (workflows.detail?' · '+esc(workflows.detail):'')+'</div>';
  for(const wf of workflows.workflows||[]){
    const expanded=wf.expandedJobs===undefined||wf.expandedJobs===null?'unknown':String(wf.expandedJobs);
    html+='<div class="small">'+esc(wf.path)+' · '+esc(String(wf.jobs))+' jobs → '+esc(expanded)+' executions · '+
      esc(String(wf.matrixJobs||0))+' matrix'+(wf.dynamicMatrixJobs?' ('+esc(String(wf.dynamicMatrixJobs))+' dynamic)':'')+
      ' · needs depth '+esc(String(wf.needsDepth||0))+
      ((wf.reusableWorkflowCalls||[]).length?' · '+esc(String(wf.reusableWorkflowCalls.length))+' reusable call(s)':'')+
      ' · critical path '+(wf.criticalPathModelled?'modelled':'not modelled')+
      efficiencyLink(wf.evidenceUrl,'source')+'</div>';
  }
  html+='</div>';
  for(const advisory of advisories||[])html+=renderEfficiencyFinding(advisory,'advisory');
  return html;
}

function renderCIEfficiency(items){
  if(!els.ciEfficiency)return;
  if(!items.length){
    els.ciEfficiency.innerHTML='<div class="empty">Connect a repository to collect CI efficiency evidence.</div>';
    return;
  }
  const rows=items.map(item=>{
    if(item.error)return [item.repository,'—','—','—','—','—','error'];
    const d=item.data||{};
    const coverage=d.coverage||{};
    const jobs=Number(d.jobs||0);
    const validationCoverage=efficiencyCoverage(coverage.validationIdentityJobs,jobs);
    const queueSamples=Number(d.queue?.overall?.samples||0);
    const queueText=queueSamples
      ? efficiencySeconds(d.queue?.overall?.p95Seconds)+' · '+queueSamples+'/'+jobs
      : '— · 0/'+jobs;
    return [
      item.repository,
      String(jobs),
      validationCoverage,
      evidenceAwareWastePercent(d.waste?.provablyAvoidablePercent,coverage,d.analyzer,jobs),
      evidenceAwareWastePercent(d.waste?.confirmedPercent,coverage,d.analyzer,jobs),
      evidenceAwareWastePercent(d.waste?.potentialSavingsPercent,coverage,d.analyzer,jobs),
      queueText
    ];
  });
  let html='<div class="table-wrap" tabindex="0" role="region" aria-label="CI efficiency by repository" data-focus-key="table:ci-efficiency-by-repository"><table><thead><tr><th>Repository</th><th>Jobs</th><th>Jobs with comparable inputs</th><th>Avoidable runner time</th><th>Confirmed waste</th><th>Potential</th><th>Queue p95 · samples</th></tr></thead><tbody>'+
    rows.map(([name,...cells])=>'<tr><td><div class="cell-wrap">'+esc(name)+'</div></td>'+
      cells.map(cell=>'<td>'+esc(cell)+'</td>').join('')+'</tr>').join('')+
    '</tbody></table></div>';
  for(const item of items){
    if(item.error){
      html+='<div class="resource-note muted">'+esc(item.repository)+': '+esc(item.error)+'</div>';
      continue;
    }
    const d=item.data||{};
    const coverage=d.coverage||{};
    const analyzer=d.analyzer||{};
    const findings=Array.isArray(d.findings)?d.findings:[];
    const jobs=Number(d.jobs||0);
    const analyzerClass=analyzer.state==='degraded'?' warn':'';
    const windowText=coverage.analysisWindowComplete
      ? 'findings window covers selected period'
      : 'findings window does not fully cover selected period';
    const blockingGaps=efficiencyBlockingGaps(coverage).length;
    html+='<details class="advanced-details"><summary>'+esc(item.repository)+' evidence · '+findings.length+' finding'+(findings.length===1?'':'s')+
      (blockingGaps?' · '+blockingGaps+' blocking gap'+(blockingGaps===1?'':'s'):'')+'</summary><div class="advanced-body">';
    html+=renderEfficiencyGaps(coverage);
    html+='<div class="resource-note"><span class="badge'+analyzerClass+'">'+esc(efficiencyAnalyzerLabel(analyzer))+'</span>'+
      '<div class="muted small">'+
      'Queue timing '+esc(efficiencyCoverage(coverage.queueSamples,jobs))+
      ' · jobs with comparable inputs '+esc(efficiencyCoverage(coverage.validationIdentityJobs,jobs))+
      ' · '+esc(windowText)+
      (analyzer.lastSuccessAt?' · last success '+esc(fmtTime(analyzer.lastSuccessAt)):'')+
      '</div>'+
      (analyzer.lastError?'<div class="small"><strong>Analyzer:</strong> '+esc(analyzer.lastError)+'</div>':'')+
      '</div>';
    html+=renderOptimizerCoverage(coverage.optimizer);
    const execution=d.executionPaths;
    if(execution){
      html+='<div class="resource-note"><strong>Execution critical path</strong>'+
        '<div class="muted small">'+esc(String(execution.measuredAttempts))+' of '+
        esc(String(execution.observedAttempts))+' observed workflow attempts measured. Execution time excludes queue and waiting time.</div>';
      for(const path of execution.recent||[]){
        const partly=(path.partlyAvoidableJobIds||[]).join(', ');
        const without=[(path.avoidableJobIds||[]).join(', '),partly&&'the avoidable matrix legs of '+partly]
          .filter(Boolean).join(' and ')||'the avoidable matrix legs';
        const saved=path.criticalPathSavingsSeconds===undefined||path.criticalPathSavingsSeconds===null
          ? ''
          : Number(path.criticalPathSavingsSeconds)===0
            ? ' · '+efficiencyOffCriticalPath+' without '+without+'; '+efficiencyQueueUnmeasured
            : ' · execution critical path '+efficiencySeconds(path.criticalPathSavingsSeconds)+' shorter without '+without;
        html+='<div>Run '+esc(String(path.runId))+' · '+esc(String(path.seconds))+' s · '+
          esc((path.jobIds||[]).join(' → '))+esc(saved)+efficiencyLink(path.evidenceUrl,'run')+'</div>';
      }
      html+='</div>';
    }
    const exclusions=Object.entries(coverage.validationExclusions||{}).sort((a,b)=>Number(b[1])-Number(a[1]));
    if(exclusions.length||Number(coverage.validationPendingJobs||0)>0){
      html+='<div class="resource-note"><strong>Which jobs can be compared for duplicate work?</strong>'+
        '<div class="muted small">'+esc(String(coverage.validationIdentityJobs||0))+' comparable jobs · '+
        esc(String(coverage.validationExcludedJobs||0))+' excluded · '+
        esc(String(coverage.validationPendingJobs||0))+' not analyzed yet</div>';
      if(exclusions.length){
        html+='<div class="small">'+exclusions.map(([reason,count])=>esc(String(count))+' '+esc(efficiencyExclusionLabel(reason))).join(' · ')+'</div>';
      }
      html+='</div>';
    }
    html+=renderEfficiencyCriticalPath(d.criticalPath,d.waste);
    if(!findings.length){
      html+='<div class="muted small">'+esc(coverage.detail||'No deterministic findings in this window.')+'</div>';
    }else{
      for(const finding of findings)html+=renderEfficiencyFinding(finding,'finding');
    }
    html+=renderEfficiencyRealized(d.realizedSavings);
    html+=renderEfficiencyHotspots(d.hotspots,item.repository);
    html+=renderEfficiencyRightsizing(d.rightsizing);
    html+=renderEfficiencyWorkflows(d.workflows,d.advisories);
    html+='</div></details>';
  }
  renderPreservingTableScroll(els.ciEfficiency,html);
}


const queueLatencyStageLabels={
  queued_to_acquired:'GitHub queued → acquired',
  acquired_to_created:'Acquired → worker created',
  created_to_registered:'Created → registered',
  registered_to_started:'Registered → started'
};

function queueLatencyPercentiles(stat){
  if(!stat||!Number(stat.samples))return '—';
  return [stat.p50Seconds,stat.p90Seconds,stat.p95Seconds,stat.p99Seconds].map(efficiencySeconds).join(' / ');
}

function queueLatencyBottleneck(summary){
  const b=summary?.bottleneck;
  if(!b)return '—';
  return (queueLatencyStageLabels[b.stage]||b.stage)+' · '+efficiencyPercent(b.sharePercent);
}

function renderQueueLatency(data,error){
  if(!els.queueLatency)return;
  const groups=Array.isArray(data?.pools)?data.pools:[];
  let html='';
  if(error)html+='<div class="resource-note muted">'+esc(error)+'</div>';
  if(!groups.length){
    if(!error)html+='<div class="empty">No started jobs in the last 30 days.</div>';
    renderPreservingTableScroll(els.queueLatency,html);
    return;
  }
  const rows=groups.map(group=>{
    const summary=group.windows?.['30d']||{};
    const started=Number(summary.startedJobs||0);
    return [
      group.poolName||group.poolId,
      String(started),
      efficiencyCoverage(summary.completeJobs,started),
      queueLatencyPercentiles(summary.queueToStart)+' · '+Number(summary.queueToStart?.samples||0)+'/'+started,
      queueLatencyBottleneck(summary)
    ];
  });
  html+='<div class="table-wrap" tabindex="0" role="region" aria-label="Queue latency by pool" data-focus-key="table:queue-latency-by-pool"><table><thead><tr><th>Pool</th><th>Jobs</th><th>Complete evidence</th><th>Queue → start p50 / p90 / p95 / p99 · samples</th><th>Top bottleneck</th></tr></thead><tbody>'+
    rows.map(row=>'<tr>'+row.map(cell=>'<td>'+esc(cell)+'</td>').join('')+'</tr>').join('')+
    '</tbody></table></div>'+
    '<div class="muted small">Stages without recorded evidence are unavailable, not zero. Use runnerhub_latency or GET /api/v1/latency for per-stage and per-repository detail.</div>';
  renderPreservingTableScroll(els.queueLatency,html);
}
