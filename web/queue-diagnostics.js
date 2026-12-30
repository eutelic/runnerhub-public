/* Read-only diagnosis from existing RunnerHub API state, not GitHub queue claims. */
(function (scope) {
  'use strict';

  function list(value) { return Array.isArray(value) ? value : []; }
  function scaleSetName(pool) { return String(pool.scaleSetName || '').trim() || 'runnerhub'; }
  function number(value) { return Number.isFinite(Number(value)) ? Number(value) : 0; }
  const listenerStatusFreshnessMs = 2 * 60 * 1000;

  const poolConcurrencyExhaustedPattern = /^pool concurrency exhausted \(\d+\/\d+\)$/;

  function hasLiveHealth(health) {
    return typeof health?.healthy === 'boolean' &&
      Number.isSafeInteger(health.onlineHosts) && health.onlineHosts >= 0;
  }

  function isPoolConcurrencyOnlyExhausted(health) {
    if (!health || health.onlineHosts <= 0) return false;
    const reasons = list(health.reasons).map(String).filter(Boolean);
    return reasons.length > 0 && reasons.every(reason => poolConcurrencyExhaustedPattern.test(reason));
  }

  function listenerState(pool, status, now) {
    if (pool.scaleSetDisabled === true) return 'disabled';
    const state = String(status?.state || 'unknown').toLowerCase();
    if (state === 'ready') {
      const updatedAt = Date.parse(status.updatedAt);
      if (!Number.isFinite(updatedAt) || updatedAt - now > 30000 || now - updatedAt > listenerStatusFreshnessMs) return 'stale';
    }
    return state;
  }

  function label(pool) {
    const source = pool?.scope || {};
    const repo = source.owner && source.repository
      ? source.owner + '/' + source.repository : (source.owner || '');
    return [repo, pool?.scaleSetName || pool?.name || pool?.id, pool?.id ? 'pool '+pool.id : ''].filter(Boolean).join(' — ');
  }

  function admissionSummary(admission, healthy) {
    if (!admission) return null;
    const {target, unmet, workers, waitReason, waitDetail} = admission;
    const reported = Number.isSafeInteger(target) && target >= 0 &&
      Number.isSafeInteger(unmet) && unmet >= 0 && unmet <= target;
    const messages = {
      pool_concurrency: 'Waiting for a worker to leave the pool. All concurrency slots are occupied.',
      eligible_compute_exhausted: 'Compatible machines are short of free resources. Running, starting or cleaning up workers may still hold capacity.',
      higher_priority_reservation: 'An older request from another pool has priority on the available machines.',
      missing_listener: 'The scale-set listener has no recent ready heartbeat. Check its status before retrying.',
      host_unavailable: 'Every compatible host is draining, disabled for scheduling, outside its availability schedule or in a maintenance window. Check the hosts, or wait for a window to open.',
      runner_start_retry: 'Runners keep failing to start on the matching host. RunnerHub tries again within about a minute. If this continues, see the Failure column under Activity.',
      host_incompatible: 'No recently online host can run this worker even when empty. Check host selectors, isolation and resource requirements.',
    };
    // Jobs that wait for a sleeping host are often not in the listener target.
    const wakeMessages = {
      host_waking: 'Queued jobs are waiting for a sleeping host that is being woken.',
      wake_blocked: 'A sleeping host could run queued jobs, but RunnerHub cannot wake it now.',
    };
    const wake = Object.hasOwn(wakeMessages, waitReason);
    const blocked = wake || (reported && unmet > 0 && waitReason !== 'none');
    const warning = wake ? [wakeMessages[waitReason], waitDetail].filter(Boolean).join(' ') : blocked ? (Object.hasOwn(messages, waitReason) ? messages[waitReason] :
      'The reason for the admission delay is unavailable.') : '';
    let demand = reported ? 'Listener target '+target+' · '+unmet+' more '+(unmet === 1 ? 'worker' : 'workers')+' needed' :
      'No current listener target reported';
    if (healthy && reported && unmet > 0 && !blocked) demand += ' · No scheduling blocker found for the next worker';
    const breakdown = workers ? [
      workers.running+' running', workers.ready+' ready', workers.starting+' starting',
      workers.cleanupReserved+' holding resources during cleanup',
    ].join(' · ') : '';
    const gib = bytes => (number(bytes) / (1024 ** 3)).toFixed(2);
    const domains = list(admission.eligibleDomains).map(({domain, residual}) =>
      domain+' — '+number(residual?.cpuMillis)+' mCPU, '+gib(residual?.memoryBytes)+' GiB RAM, '+
      gib(residual?.diskBytes)+' GiB disk, '+number(residual?.gpus)+(residual?.gpus === 1 ? ' GPU free' : ' GPUs free'));
    return {demand, breakdown, warning, domains};
  }

  function summarize(pools, statuses, runtime, now = Date.now()) {
    const byStatus = new Map(list(statuses).map(row => [String(row.poolId), row]));
    const byHealth = new Map(list(runtime).map(row => [String(row.poolId), row]));
    return list(pools).filter(pool => pool?.id).map(pool => {
      const status = byStatus.get(String(pool.id));
      const sample = byHealth.get(String(pool.id));
      const health = hasLiveHealth(sample) ? sample : null;
      const state = listenerState(pool, status, now);
      const warnings = [];
      const installation = number(pool.githubInstallationId ?? pool.githubInstallationID ?? pool.GitHubInstallationID);
      const capacity = number(pool.maxConcurrency);
      const active = health?.activeWorkers;
      const busy = health?.busyWorkers;
      if (!installation) {
        warnings.push('No GitHub App installation attached to this pool.');
      }
      if (state === 'error') {
        warnings.push('Scale-set listener reports an error.');
      } else if (state === 'backing_off') {
        const failure = String(status?.detail || '');
        if (/scale-set worker not found/i.test(failure)) {
          warnings.push('Listener is retrying a started-job event for an unknown worker (HTTP 404). Inspect worker cleanup and the scale-set callback logs; this does not indicate CPU exhaustion or GitHub API throttling.');
        } else if (/RunnerHub (?:scale-event conflict|\/api\/v1\/scale-events returned).*\b409\b/i.test(failure)) {
          warnings.push('RunnerHub rejected a scale-set callback (HTTP 409). Inspect the worker and job identity in the scale-set callback logs.');
        } else if (/RunnerHub control-plane conflict.*\b409\b/i.test(failure)) {
          warnings.push('Listener is retrying a RunnerHub control-plane conflict (HTTP 409).');
        } else if (/\b409\b|message session.*conflict/i.test(failure)) {
          warnings.push('Listener is retrying a GitHub message-session conflict. Check for duplicate listener owners or overlapping restarts.');
        } else if (/^waiting for its turn/i.test(failure) && /\b429\b|rate.limit|\b403\b/i.test(failure)) {
          warnings.push('GitHub rate limited or refused the listener earlier. It will try again when its turn comes. If this repeats, check the GitHub App permissions.');
        } else if (/\b429\b|rate.limit|\b403\b/i.test(failure)) {
          warnings.push('Listener may be blocked by GitHub API throttling or authorization; inspect the reported status and retry time.');
        } else if (/^waiting for its turn/i.test(failure)) {
          warnings.push('The listener failed earlier and will try again when its turn comes. RunnerHub starts one listener at a time.');
        } else {
          warnings.push('Scale-set listener reports backoff; GitHub API throttling or an upstream error may be involved.');
        }
      } else if (state === 'pending' && /^waiting for its turn/i.test(String(status?.detail || ''))) {
        warnings.push('The listener is waiting for its turn to connect to GitHub. This normally takes seconds, or up to 10 seconds for each pool ahead of it that fails. No action is needed.');
      } else if (state === 'starting' || state === 'pending') {
        warnings.push('Scale-set listener is initializing; jobs may have to wait.');
      } else if (state === 'disabled') {
        warnings.push('Scale-set listener is disabled.');
      } else if (state === 'stale') {
        warnings.push('The listener has not reported readiness in the last two minutes.');
      } else if (state === 'unknown') {
        warnings.push('No listener status has been reported to RunnerHub.');
      }
      if (health && (!health.healthy || health.onlineHosts === 0) && !isPoolConcurrencyOnlyExhausted(health)) {
        const reasons = list(health.reasons);
        warnings.push(reasons.length
          ? 'Host eligibility: ' + reasons.join('; ')
          : 'Runtime health reports a degraded pool.');
      }
      const paused = list(health?.hostNotes);
      if (paused.length) warnings.push('One or more hosts of this pool are paused. ' + paused.join('; '));
      const admission = pool.scaleSetDisabled ? null : admissionSummary(health?.admission, health?.healthy);
      if (admission?.warning) {
        warnings.unshift(admission.warning);
      } else if (capacity > 0 && active >= capacity && busy > 0) {
        warnings.push('Configured concurrency is occupied; additional jobs can wait for capacity.');
      }
      const severity = warnings.length ? 'attention' : (state === 'ready' && health ? 'ready' : 'unknown');
      let explanation = 'Not enough status data to infer readiness.';
      if (warnings.length) explanation = warnings.join(' ');
      else if (state === 'ready') explanation = health
        ? 'Listener reports ready and runtime health reports no known blockers.'
        : 'Listener ready, but host eligibility data is unavailable.';
      return {
        poolId: String(pool.id),
        label: label(pool) || String(pool.id),
        listener: state,
        detail: String(status?.detail || ''),
        onlineHosts: health?.onlineHosts ?? null,
        active: active ?? 'unknown',
        busy: busy ?? 'unknown',
        capacity,
        updatedAt: String(status?.updatedAt || ''),
        severity, explanation, admission,
      };
    });
  }

  function summarizeListenerReadiness(pools, statuses, now = Date.now()) {
    const byStatus = new Map(list(statuses).map(row => [String(row.poolId), row]));
    const connected = list(pools).filter(pool => {
      if (!pool?.id || pool.scaleSetDisabled === true) return false;
      if (pool.scope?.kind !== 'repository' && pool.scope?.kind !== 'organization') return false;
      const status = byStatus.get(String(pool.id));
      return number(pool.githubInstallationId ?? pool.githubInstallationID ?? pool.GitHubInstallationID) > 0 ||
        String(status?.state || '').toLowerCase() === 'error';
    });
    const rows = connected.map(pool => {
      const status = byStatus.get(String(pool.id));
      return {
        poolId: String(pool.id),
        state: listenerState(pool, status, now),
        detail: String(status?.detail || '')
      };
    });
    return {
      ready: rows.filter(row => row.state === 'ready').length,
      total: rows.length,
      unavailable: rows.filter(row => row.state !== 'ready')
    };
  }


  // Inventory only: reports installed repositories and configured pools. It does
  // not infer which labels live GitHub jobs request or claim any job is queued.
  function auditRepositories(repositories, pools, statuses, runtime, now = Date.now()) {
    const statusByPool = new Map(list(statuses).map(s => [String(s.poolId), s]));
    const healthByPool = new Map(list(runtime).map(h => [String(h.poolId), h]));
    const allPools = list(pools);
    return list(repositories).filter(r => typeof r?.fullName === 'string' && r.fullName.includes('/')).map(repo => {
      const name = repo.fullName;
      const matched = allPools.filter(p => servesRepository(p, name.toLowerCase()));
      const labels = [...new Set(matched.flatMap(p =>
        [scaleSetName(p), ...list(p.labels)].map(x => String(x || '').trim()).filter(Boolean)))].sort();
      const standard = matched.find(p => !p.scaleSetDisabled && scaleSetName(p).toLowerCase() === 'runnerhub') ||
        matched.find(p => scaleSetName(p).toLowerCase() === 'runnerhub');
      let code, explanation;
      if (!repo.private) {
        code = 'public-unsupported';
        explanation = 'Trusted runners cannot serve public repositories. Use a GitHub-hosted runner.';
      } else if (!standard) {
        code = 'no-standard-pool';
        explanation = matched.length
          ? 'No standard runnerhub pool. Other labels are configured, but the standard label is unavailable.'
          : 'No pool covers this repository. Connect this private repository in the dashboard.';
      } else {
        const status = statusByPool.get(String(standard.id));
        const health = healthByPool.get(String(standard.id));
        const listener = listenerState(standard, status, now);
        if (listener === 'error' || listener === 'backing_off' || listener === 'disabled') {
          code = 'listener-blocked';
          explanation = 'Standard listener: ' + listener + '. Inspect listener detail and GitHub App permissions.';
        } else if (listener !== 'ready') {
          code = 'listener-not-ready';
          explanation = 'Standard listener: ' + listener + '. GitHub job assignment is not yet verified.';
        } else if (!hasLiveHealth(health)) {
          code = 'runtime-unverified';
          explanation = 'Listener ready, but host eligibility data is unavailable.';
        } else if (!health.healthy || health.onlineHosts === 0) {
          if (isPoolConcurrencyOnlyExhausted(health)) {
            code = 'ready';
            explanation = 'The pool is at its concurrency limit. New runners must wait for a free slot.';
          } else {
            code = 'host-ineligible';
            const reasons = list(health.reasons).map(String).filter(Boolean);
            explanation = reasons.length
              ? 'No confirmed eligible capacity: ' + reasons.join('; ')
              : 'Listener ready, but runtime health reports no confirmed eligible capacity.';
          }
        } else {
          code = 'ready';
          explanation = 'Standard listener ready and runtime health reports no known blockers; no claim about GitHub job queue state.';
        }
      }
      return {name, private: Boolean(repo.private), code, explanation, labels, standardPoolId: standard?.id || null};
    }).sort((a, b) => {
      const rank = {'no-standard-pool': 0, 'listener-blocked': 1, 'listener-not-ready': 2,
        'host-ineligible': 3, 'runtime-unverified': 4, 'ready': 5, 'public-unsupported': 6};
      return rank[a.code] - rank[b.code] || a.name.localeCompare(b.name);
    });
  }


  function planOnboarding(selected, repositories, pools, hosts, options) {
    const requested = [...new Set(list(selected).map(x => String(x).toLowerCase()))];
    const repoByName = new Map(list(repositories).map(r => [String(r?.fullName || '').toLowerCase(), r]));
    const configured = list(pools);
    // Without a host list, say that availability is unknown rather than absent.
    const hostsKnown = Array.isArray(hosts);
    const unknownHosts = 'The host list could not be loaded, so publisher and fast host availability is unknown.';
    const online = list(hosts).filter(h => h?.state === 'online');
    const publisherAvailable = online.some(h => h?.tags?.['isolation.container-dind'] === 'true');
    const fastAvailable = online.some(h => h?.tags?.fast === 'true');
    const operations = [];
    const skipped = [];
    for(const key of requested) {
      const repo = repoByName.get(key);
      if (repo?.archived) {
        skipped.push({repository:key,reason:'Archived on GitHub. Unarchive the repository before connecting it.'});
        continue;
      }
      if (!repo || !repo.private || !Number.isSafeInteger(Number(repo.installationId)) ||
          Number(repo.installationId) <= 0) {
        skipped.push({repository: key, reason:'Not an eligible, installed private repository.'});
        continue;
      }
      const name = repo.fullName;
      const matched = configured.filter(p =>
        p?.scope?.kind === 'repository' &&
        (String(p.scope.owner)+'/'+String(p.scope.repository)).toLowerCase() === key);
      const enabled = label => matched.some(p => !p.scaleSetDisabled &&
        number(p.githubInstallationId) > 0 && scaleSetName(p).toLowerCase() === label);
      const base = {installationId:Number(repo.installationId),repository:name};
      if(!enabled('runnerhub')) {
        operations.push({kind:'standard', repository:name, endpoint:'/api/v1/github/connect',
          payload:{...base,scaleSetName:'runnerhub',isolation:'container-trusted',createOnly:true,
            maxConcurrency:2,resources:{cpuMillis:2500,memoryBytes:4294967296,diskBytes:21474836480}}});
      }
      if(options?.publisher && !enabled('runnerhub-publisher')) {
        if(!publisherAvailable) skipped.push({repository:name,reason:hostsKnown?'No online Docker-capable publisher host.':unknownHosts});
        else operations.push({kind:'publisher',repository:name,endpoint:'/api/v1/github/publisher',
          payload:{...base,enabled:true,maxConcurrency:1,
            resources:{cpuMillis:2500,memoryBytes:8589934592,diskBytes:42949672960}}});
      }
      if(options?.fast && !enabled('runnerhub-fast')) {
        if(!fastAvailable) skipped.push({repository:name,reason:hostsKnown?'No online host tagged fast.':unknownHosts});
        else operations.push({kind:'fast',repository:name,endpoint:'/api/v1/github/profile',
          payload:{...base,enabled:true,name:'fast',tags:['fast'],isolation:'container-trusted',
            maxConcurrency:2,resources:{cpuMillis:2500,memoryBytes:4294967296,diskBytes:21474836480}}});
      }
    }
    return {operations,skipped};
  }

  function servesRepository(pool, repo) {
    const owner=String(pool.scope?.owner||'').toLowerCase();
    if(pool.scope?.kind==='repository')return owner+'/'+String(pool.scope.repository).toLowerCase()===repo;
    return pool.scope?.kind==='organization'&&repo.split('/')[0]===owner&&
      list(pool.allowedRepositories).some(name=>String(name).trim().toLowerCase()===repo);
  }

  function installationWarnings(installations, pools) {
    if(!Array.isArray(installations))return [];
    const messages=[];
    for(const app of installations){
      if(app.suspended)messages.push('The GitHub App is suspended for '+app.account+'. Ask the account owner to resume it in GitHub.');
      else if(app.permissionsKnown&&!['read','write'].includes(app.actionsPermission)){
        messages.push('The GitHub App cannot read Actions for '+app.account+'. Approve Actions read access in GitHub to inspect jobs.');
      }
    }
    if(list(pools).some(p=>!p.scaleSetDisabled && p.githubInstallationId>0 &&
        !installations.some(app=>app.id===p.githubInstallationId))){
      messages.push('Some pools use an installation this login cannot see. Access is unknown. Check that the GitHub App is still installed and includes the repository.');
    }
    return messages;
  }

  // Causes that keep every matching host from starting a runner, even if the
  // pool still counts runners there as ready or busy.
  const lostWorkerStep='See the host card under Compute → Hosts. An administrator must check the machine before releasing capacity.';
  const closedHostSteps = {
    'runner-start-retry':'Runners keep failing to start on the matching host. RunnerHub tries again within about a minute. If this continues, see the Failure column under Activity.',
    'no-hosts':'No host is connected yet. Add one under Compute → Hosts.',
    sleeping:'The matching host is asleep. RunnerHub wakes it only if automatic wake is on. You can also wake it under Compute → Hosts.',
    offline:'A host that can run this job is offline. Check its agent under Compute → Hosts.',
    draining:'A compatible host is draining. Check when it can resume under Compute → Hosts.',
    scheduled:'The matching host is outside its availability schedule or in a maintenance window. Wait for it to open, or change it under Compute → Hosts.',
    disabled:'The matching host is disabled for scheduling. Enable it under Compute → Hosts.',
    'cleanup-full':'The matching host has too many lost workers waiting for cleanup. '+lostWorkerStep,
    'runner-refused':'GitHub refuses this runner version because it is too old. Update RunnerHub or the pool’s runner image. The pool warning above names the version.',
    incompatible:'No host can run this pool’s jobs. Check the pool’s host requirements and isolation mode.',
  };

  // GitHub may hold a workflow before it asks for a runner. A local limit
  // only describes new workers, never the assignment of a particular job.
  function diagnoseQueuedJob(job, repository, pools, statuses, runtime, workers) {
    if(job?.status==='waiting'||job?.status==='pending')return {code:'workflow-wait',
      detail:'GitHub reports “'+job.status+'”. The reason is unknown. Open the run to check approvals, environment rules and concurrency groups.'};
    if(job?.runnerName)return {code:'assigned',detail:'GitHub already names a runner. Open the job to check its progress.'};
    const labels=list(job?.labels).map(String).filter(Boolean);
    if(!labels.length)return {code:'labels-unavailable',detail:'Requested labels are unknown. Check runs-on in the workflow.'};
    const repo=String(repository).toLowerCase();
    const local=list(pools).filter(p=>servesRepository(p,repo));
    const matches=p=>labels.every(label=>[scaleSetName(p),...list(p.labels)].some(value=>String(value).toLowerCase()===label.toLowerCase()));
    const configured=local.filter(matches);
    const enabled=configured.filter(p=>!p.scaleSetDisabled);
    if(configured.length&&!enabled.length)return {code:'listener-disabled',detail:'The matching pool is disabled. Check its settings in Repositories.'};
    if(enabled.length&&!enabled.some(p=>p.githubInstallationId>0))return {code:'installation-missing',detail:'The pool has no GitHub App installation. Reconnect this repository in the dashboard.'};
    const candidates=enabled.filter(p=>p.githubInstallationId>0);
    if(!candidates.length){
      const elsewhere=list(pools).some(p=>!servesRepository(p,repo)&&!p.scaleSetDisabled&&p.githubInstallationId>0&&matches(p));
      const scope=elsewhere?'A pool matches these labels outside this repository. ':'';
      // Mixed with other labels, or misspelled, it is a mistake in runs-on.
      const hosted=labels.length===1&&/^(ubuntu-(latest|slim|\d\d\.\d\d)|(windows|macos)-(latest|\d+))(-[a-z0-9]+)*$/i.test(labels[0])&&labels[0];
      if(hosted&&!elsewhere)return {code:'github-hosted',detail:'“'+hosted+'” is a GitHub-hosted runner, so RunnerHub is not involved. Check GitHub’s status and your Actions usage limits.'};
      if(!local.length)return {code:'not-connected',detail:scope+'No pool covers this repository. To use RunnerHub, connect it in the dashboard.'};
      const names=[...new Set(local.filter(p=>!p.scaleSetDisabled&&p.githubInstallationId>0).flatMap(p=>[scaleSetName(p),...list(p.labels)]))];
      const step=names.length?'Check runs-on against this repository’s labels ('+names.slice(0,5).join(', ')+(names.length>5?', …':'')+').':'Check the pool settings in Repositories.';
      return {code:labels.length>1?'unsupported-label-combination':'wrong-label',
        detail:scope+'No local pool matches '+(labels.length>1?'all these labels. ':'this label. ')+step+' If the job is meant for another runner, RunnerHub is not involved.'};
    }
    if(candidates.length>1)return {code:'ambiguous-routing',detail:'Multiple pools match. Check which runner group can use this workflow.'};
    const pool=candidates[0];
    const status=list(statuses).find(s=>s.poolId===pool.id);
    const health=list(runtime).find(h=>h.poolId===pool.id);
    const state=listenerState(pool,status,Date.now());
    if(!Array.isArray(statuses))return {code:'listener-not-ready',detail:'The listener status could not be loaded. Refresh and check again.'};
    if(health?.maintenancePaused)return {code:'maintenance',detail:'Maintenance has paused new runners. Wait for maintenance to finish.'};
    if(state==='disabled')return {code:'listener-disabled',detail:'The listener is disabled. Check the pool settings in Repositories.'};
    if((state==='error'||state==='backing_off')&&status.updatedAt&&
        (!observedTimestamp(status.updatedAt,Date.now())||Date.now()-Date.parse(status.updatedAt)>listenerStatusFreshnessMs)){
      return {code:'listener-not-ready',detail:'The listener reported a problem earlier and nothing since, so its status is unknown. Check that the listener is running for this pool.'};
    }
    if(state==='error'||state==='backing_off'){
      const failure=String(status?.detail||'');
      if(/runner group/i.test(failure))return {code:'runner-group',detail:'The listener reported a runner group problem. Check the group’s repository and workflow access on GitHub.'};
      if(/jit|runner registration|registration token/i.test(failure))return {code:'jit-failure',detail:'The listener reported a registration problem. Check the GitHub App permissions.'};
      return {code:'listener-failure',detail:state==='backing_off'?'The listener is backing off. Wait for its next retry, then check listener details above.':'The listener reported an error. Check its details above.'};
    }
    if(state!=='ready')return {code:'listener-not-ready',detail:'No recent ready signal. Check that the listener is running for this pool.'};
    if(!hasLiveHealth(health))return {code:'capacity-unverified',detail:'Host capacity is unknown. Refresh the support bundle.'};
    const {maxConcurrency}=pool;
    const {activeWorkers}=health;
    const knownConcurrency=Number.isSafeInteger(maxConcurrency)&&maxConcurrency>=0&&Number.isSafeInteger(activeWorkers)&&activeWorkers>=0;
    const wake=health.admission?.waitReason;
    if(wake==='host_waking')return {code:'host-waking',detail:'A sleeping host is being woken for queued jobs. This can take a few minutes.'};
    if(wake==='wake_blocked')return {code:'wake-blocked',detail:['A sleeping host could run queued jobs, but RunnerHub cannot wake it now.',health.admission.waitDetail].filter(Boolean).join(' ')};
    if(Object.hasOwn(closedHostSteps,health.hostBlocker))return {code:health.hostBlocker==='incompatible'?'no-compatible-host':health.hostBlocker,detail:closedHostSteps[health.hostBlocker]};
    if(health.readyIdleWorkers>0)return {code:'unknown',detail:'A runner is ready. Assignment is unknown. Check runner group access and the job on GitHub.'};
    if(knownConcurrency&&maxConcurrency>0&&activeWorkers>=maxConcurrency)return {code:'capacity',
      detail:'The pool is at its limit ('+activeWorkers+'/'+maxConcurrency+'). Wait for a runner to become free.'};
    if(health.hostBlocker==='too-large')return {code:'too-large',detail:'No compatible online host can fit this runner even when empty. Check the pool’s resource request.'};
    if(health.hostBlocker==='lost-worker')return {code:'lost-worker',detail:'RunnerHub is holding resources for lost workers. '+lostWorkerStep};
    if(health.hostBlocker==='full')return {code:'host-capacity',detail:'Compatible hosts have too little room for another runner. Wait for resources to be released.'};
    if(!health.healthy||health.onlineHosts===0){
      const resources=list(health.reasons).some(r=>/(cpu|memory|disk|gpu) exhausted/i.test(r));
      return {code:resources?'host-capacity':'no-compatible-host',detail:'No new slot confirmed. Check host requirements and pool warnings above.'};
    }
    if(!knownConcurrency)return {code:'capacity-unverified',detail:'Pool concurrency is unknown. Refresh the support bundle.'};
    const now=Date.now();
    if(list(workers).some(w=>w.poolId===pool.id&&!w.jobId&&!w.githubJobId&&!observedTimestamp(w.startedAt,now)&&
        now-Date.parse(w.failedAt)>=0&&now-Date.parse(w.failedAt)<10*60*1000&&
        /pull access denied|failed to pull|manifest unknown|runner image was not found|refused the runner image|could not pull the runner image|image registry (is rate limiting|took too long)|could not reach the image registry/i.test(w.failureReason))){
      return {code:'image-pull',detail:'Pickup is unknown. A recent startup in this pool reported an image pull problem. Check the image name and registry access.'};
    }
    return {code:'unknown',detail:'The listener and a compatible host look ready. Pickup is unknown. Check runner group access for this repository and workflow on GitHub.'};
  }

  function lifecycleEvidence(job, repository, workers, now = Date.now()) {
    const repo = String(repository || '').toLowerCase();
    const jobID = String(job?.id || '');
    const runID = String(job?.runId || '');
    const matches = repo && jobID && runID ? list(workers).filter(worker =>
      String(worker?.repository || '').toLowerCase() === repo &&
      String(worker?.jobId || '') === jobID && String(worker?.workflowRunId || '') === runID
    ) : [];
    const worker = matches.length === 1 ? matches[0] : null;
    const workerSource = 'RunnerHub worker record';
    const stages = [
      ['GitHub job created', job?.createdAt, 'GitHub Actions Jobs API'],
      ['Job queued', worker?.queuedAt, workerSource],
      ['RunnerHub worker created', worker?.createdAt, workerSource],
      ['Runner registration started', worker?.registrationStartedAt, workerSource],
      ['Runner registered', worker?.registeredAt, workerSource],
      ['Job execution started' + (worker?.startedAtEstimated ? ' (estimated)' : ''), worker?.startedAt, workerSource],
      ['Job completed', worker?.completedAt, workerSource]
    ].map(([label, raw, source]) => ({
      label, timestamp: observedTimestamp(raw, now), source
    }));
    const created = stages[0].timestamp;
    return {
      workerId: worker?.id || '',
      poolId: worker?.poolId || '',
      hostId: worker?.hostId || '',
      workerUpdatedAt: observedTimestamp(worker?.updatedAt, now),
      ambiguous: matches.length > 1,
      stages,
      jobAgeSeconds: created ? Math.floor((now - Date.parse(created)) / 1000) : null
    };
  }

  function observedTimestamp(raw, now) {
    if (typeof raw !== 'string' || raw.startsWith('0001-')) return '';
    const timestamp = Date.parse(raw);
    return Number.isFinite(timestamp) && timestamp <= now ? raw : '';
  }

  // Turns GET /api/v1/stuck-jobs into display text. Events are newest first.
  function describeStuckJobs(data) {
    return describeWatchdog(data, {
      off: 'The watchdog is off.',
      'dry-run': 'The watchdog is in dry-run mode: it reports stuck jobs and never acts.',
      retry: 'The watchdog is in retry mode: it may refresh listener sessions, and re-run runs in allowed repositories.'
    });
  }

  // The same for GET /api/v1/infra-retries.
  function describeInfraRetries(data) {
    return describeWatchdog(data, {
      off: 'Infrastructure retries are off.',
      'dry-run': 'Infrastructure retries are in dry-run mode: they report lost jobs and never re-run one.',
      retry: 'Infrastructure retries are on: a lost job in an allowed repository may be re-run once.'
    });
  }

  function describeWatchdog(data, modes) {
    if (!data || !Array.isArray(data.events)) return {summary: 'Watchdog history is unavailable.', rows: []};
    const summary = (modes[data.mode] || 'Unknown watchdog mode: ' + data.mode + '.') + (data.events.length ? '' : ' Nothing is recorded.');
    const rows = data.events.slice(0, 20).map(event =>
      [event.createdAt, event.action + ' (' + event.result + ')', event.resourceId, event.safeDetail].filter(Boolean).join(' · '));
    return {summary, rows};
  }

  // One row per physical capacity budget, from GET /api/v1/hosts. Agents that
  // share a domain report the same totals there, so they must not be added up.
  // Rows identify hosts by ID only: no names, addresses or fingerprints.
  function summarizePlacementDomains(hosts) {
    const rows = new Map();
    for (const host of Array.isArray(hosts) ? hosts : []) {
      const account = host.accounting;
      if (!account?.domain || host.state === 'archived') continue;
      if (!rows.has(account.domain)) rows.set(account.domain, {
        domain: account.domain, domainSource: account.domainSource, hosts: [],
        capacity: account.capacity, effectiveCpuMillis: account.effectiveCpuMillis,
        capacityFrom: {source: 'agent heartbeat', rule: account.capacityHostIds?.length > 1 ? 'lowest value of all agents' : 'single agent', hostIds: account.capacityHostIds},
        reserved: account.reserved, activeWorkers: account.activeWorkers, likelySameMachineAs: []
      });
      const row = rows.get(account.domain);
      row.hosts.push({id: host.id, provider: host.provider, state: host.state});
      if (host.sharedMachine?.mismatched) {
        for (const domain of host.sharedMachine.placementDomainKeys || []) {
          if (domain !== row.domain && !row.likelySameMachineAs.includes(domain)) row.likelySameMachineAs.push(domain);
        }
      }
    }
    return [...rows.values()].sort((a, b) => a.domain < b.domain ? -1 : 1);
  }

  const api = {summarizePlacementDomains, describeStuckJobs, describeInfraRetries, summarize, summarizeListenerReadiness, auditRepositories, installationWarnings, planOnboarding, diagnoseQueuedJob, lifecycleEvidence};
  scope.RunnerHubQueueDiagnostics = api;
  if (typeof module !== 'undefined' && module.exports) module.exports = api;
})(typeof window !== 'undefined' ? window : globalThis);
