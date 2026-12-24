/* Renders server-derived GitHub job timelines from
   GET /api/v1/workers/{id}/timeline and GET /api/v1/jobs/{jobId}/timeline.
   All stage times, outcomes and classifications come from the server; this
   module keeps no state and never infers missing stages. */
(function(scope){
  'use strict';
  const clean=value=>String(value??'').trim();
  const list=value=>Array.isArray(value)?value:[];
  const statusText={'recorded':'recorded (time unknown)','unknown':'unknown','not-reported':'not reported to RunnerHub'};
  const responsibleText={
    'github':'GitHub','host-agent':'host agent / provider','runnerhub-control':'RunnerHub control plane',
    'none':'nothing (finished)','unknown':'unknown'
  };
  const cleanupText={'already-gone':'already gone (not a cleanup failure)'};
  function validJobID(value){
    const id=clean(value);
    return id!=='.'&&id!=='..'&&/^[A-Za-z0-9._-]{1,128}$/.test(id);
  }
  function cleanupLine(timeline){
    const outcome=clean(timeline?.cleanupOutcome)||'unknown';
    const derived=clean(timeline?.cleanupOutcomeSource)==='derived'?' (derived from older audit evidence)':'';
    return (cleanupText[outcome]||outcome)+derived;
  }
  function identifierText(ids){
    if(!ids||typeof ids!=='object')return '';
    return [clean(ids.jobId)&&'job '+clean(ids.jobId),Number(ids.workflowRunId)>0&&'run '+Number(ids.workflowRunId),
      Number(ids.runnerRequestId)>0&&'runner request '+Number(ids.runnerRequestId),
      Number(ids.githubRunnerId)>0&&'GitHub runner '+Number(ids.githubRunnerId),
      clean(ids.runnerName)&&'runner '+clean(ids.runnerName),clean(ids.commandId)&&'command '+clean(ids.commandId)]
      .filter(Boolean).join(', ');
  }
  function stageLine(stage){
    const label=clean(stage?.label)||clean(stage?.stage)||'Unknown stage';
    const status=clean(stage?.status)||'unknown';
    const at=status==='recorded'?clean(stage?.at):'';
    const parts=[label,at||statusText[status]||status];
    if(clean(stage?.source))parts.push(clean(stage.source));
    if(clean(stage?.note))parts.push(clean(stage.note));
    return parts.join(' · ');
  }
  function eventLine(event){
    const ids=identifierText(event?.identifiers);
    return [clean(event?.at)||'time unknown',clean(event?.summary)||'Audit event recorded.',
      '['+(clean(event?.classification)||'other')+', audit #'+(Number(event?.auditId)||'?')+(ids?', '+ids:'')+']'].join(' · ');
  }
  function updateLine(value,now){
    const timestamp=clean(value);
    const at=Date.parse(timestamp);
    if(!Number.isFinite(at)||at<=0)return 'record update time unknown';
    const prefix='record updated '+timestamp;
    if(at>now)return prefix+' (age unknown)';
    const seconds=Math.floor((now-at)/1000);
    const age=seconds<60?seconds+'s':seconds<3600?Math.floor(seconds/60)+'m':
      seconds<86400?Math.floor(seconds/3600)+'h':Math.floor(seconds/86400)+'d';
    return prefix+' (age '+age+')';
  }
  function summarizeTimeline(timeline,now=Date.now()){
    const identity=[clean(timeline?.repository),clean(timeline?.jobName)||clean(timeline?.jobId),
      timeline?.workflowRunId?'run '+timeline.workflowRunId:''].filter(Boolean).join(' · ');
    const responsible=clean(timeline?.responsibleSystem)||'unknown';
    return {
      heading:[identity||'Worker '+clean(timeline?.workerId),clean(timeline?.workerState)||'unknown',
        clean(timeline?.runnerName)].filter(Boolean).join(' · '),
      outcome:'Job outcome: '+(clean(timeline?.jobOutcome)||'unknown')+
        ' · Cleanup outcome: '+cleanupLine(timeline),
      current:'Current stage: '+(clean(timeline?.currentStage)||'unknown')+
        ' · Waiting on: '+(responsibleText[responsible]||responsible),
      identity:['Worker '+clean(timeline?.workerId),clean(timeline?.hostId)&&'host '+clean(timeline.hostId),
        clean(timeline?.poolId)&&'pool '+clean(timeline.poolId),
        updateLine(timeline?.lastUpdatedAt,now)].filter(Boolean).join(' · '),
      stages:list(timeline?.stages).map(stageLine),
      events:list(timeline?.events).map(eventLine),
      truncated:Boolean(timeline?.eventsTruncated)
    };
  }
  const triggerText={
    'non-zero-exit':'runner container exited with an error','oom-killed':'out of memory',
    'dind-exited':'Docker-in-Docker sidecar stopped','job-process-crashed':'job process crashed',
    'runner-lost':'runner stopped without finishing or lost its connection to GitHub'
  };
  const droppedText={
    'redaction-failed':'redaction failed','logs-unreadable':'the logs could not be read',
    'logs-too-large':'the logs were too large to read','rejected-by-control-plane':'the control plane rejected them'
  };
  function containerLine(label,exit){
    if(!exit)return '';
    const parts=[label+': '+(clean(exit.status)||'unknown')];
    if(Number.isInteger(exit.exitCode))parts.push('exit code '+exit.exitCode);
    if(exit.oomKilled)parts.push('OOM killed');
    if(clean(exit.finishedAt)&&!clean(exit.finishedAt).startsWith('0001-'))parts.push('finished '+clean(exit.finishedAt));
    return parts.join(' · ');
  }
  /* The server sends jobDiagnostics only to operators and administrators. */
  function summarizeDiagnostics(d){
    if(!d||typeof d!=='object')return null;
    const lines=[containerLine('Runner container',d.runner),containerLine('Docker-in-Docker container',d.dind)].filter(Boolean);
    if(clean(d.capturedAt))lines.push('Recorded '+clean(d.capturedAt));
    if(clean(d.dropped))lines.push('Log tails were discarded: '+(droppedText[clean(d.dropped)]||clean(d.dropped))+'.');
    else lines.push('The log text was written inside the job\'s container, so the job could have changed it. Treat it as evidence, not proof. It was redacted automatically; check for remaining secrets before sharing.');
    return {
      heading:'Runner diagnostics: '+(triggerText[clean(d.trigger)]||clean(d.trigger)||'unknown failure')+(d.truncated?' (older lines omitted)':''),
      lines,
      logs:[['Runner log',d.runnerLog],['Job process log',d.workerLog]].filter(([,text])=>clean(text)).map(([label,text])=>({label,text:String(text)}))
    };
  }
  function renderDiagnostics(doc,diagnostics){
    const details=doc.createElement('details');
    const title=doc.createElement('summary');title.textContent=diagnostics.heading;
    details.append(title);
    function paragraph(text){
      const p=doc.createElement('p');p.className='muted small';p.textContent=text;details.append(p);
    }
    diagnostics.lines.forEach(paragraph);
    for(const log of diagnostics.logs){
      paragraph(log.label);
      const pre=doc.createElement('pre');pre.textContent=log.text;details.append(pre);
    }
    return details;
  }
  function render(doc,timeline,now){
    const summary=summarizeTimeline(timeline,now);
    const root=doc.createElement('div');
    root.className='job-timeline';
    const heading=doc.createElement('strong');heading.textContent=summary.heading;
    root.append(heading);
    function paragraph(text){
      const p=doc.createElement('p');p.className='muted small';p.textContent=text;root.append(p);
    }
    paragraph(summary.outcome);
    paragraph(summary.current);
    paragraph(summary.identity);
    if(summary.stages.length){
      paragraph('Stages in lifecycle order');
      const stages=doc.createElement('ol');stages.className='incident-timeline';
      for(const line of summary.stages){const li=doc.createElement('li');li.textContent=line;stages.append(li)}
      root.append(stages);
    }
    if(summary.events.length){
      const details=doc.createElement('details');
      const title=doc.createElement('summary');
      title.textContent='Recorded events ('+summary.events.length+(summary.truncated?', older events omitted':'')+')';
      const events=doc.createElement('ul');
      for(const line of summary.events){const li=doc.createElement('li');li.textContent=line;events.append(li)}
      details.append(title,events);root.append(details);
    }else if(summary.truncated){
      paragraph('Older audit events omitted. No events to display in the retained history.');
    }
    const diagnostics=summarizeDiagnostics(timeline?.jobDiagnostics);
    if(diagnostics)root.append(renderDiagnostics(doc,diagnostics));
    return root;
  }
  function renderJob(doc,response){
    const root=doc.createElement('div');
    const attempts=list(response?.attempts);
    const note=doc.createElement('p');note.className='muted small';
    note.textContent=attempts.length
      ?attempts.length+' RunnerHub worker '+(attempts.length===1?'attempt':'attempts')+
        ' shown for GitHub job '+clean(response?.jobId)+(attempts.length>1?', most recently updated first.':'.')
      :clean(response?.note)||'No RunnerHub worker is recorded for this job.';
    root.append(note);
    const generated=Date.parse(clean(response?.generatedAt));
    const now=generated>0?generated:Date.now();
    for(const attempt of attempts)root.append(render(doc,attempt,now));
    const uncorrelated=list(response?.uncorrelatedEvents).map(eventLine);
    if(uncorrelated.length){
      const details=doc.createElement('details');
      const title=doc.createElement('summary');
      title.textContent='Listener events for this job not matched to an attempt ('+uncorrelated.length+')';
      const events=doc.createElement('ul');
      for(const line of uncorrelated){const li=doc.createElement('li');li.textContent=line;events.append(li)}
      details.append(title,events);root.append(details);
    }
    return root;
  }
  const api={validJobID,stageLine,eventLine,identifierText,summarizeTimeline,summarizeDiagnostics,render,renderJob};
  scope.RunnerHubJobTimeline=api;
  if(typeof module!=='undefined'&&module.exports)module.exports=api;
})(typeof window!=='undefined'?window:globalThis);
