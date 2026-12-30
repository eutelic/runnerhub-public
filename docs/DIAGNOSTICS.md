# RunnerHub diagnostics

- **Job still queued?** Open **Diagnostics → Repository onboarding audit** and choose **Inspect pending GitHub jobs** under the repository. [Check the labels and next step](#inspect-a-specific-queued-github-actions-job).
- **Worker failed?** Open **Activity → Worker history** and read the **Failure** column. [Check startup failures](#a-worker-failed-before-registration) or [job failures](#job-failure-diagnostics).
- **Host paused after failed starts?** [See when it retries](#runners-keep-failing-to-start).

## A worker failed before registration

Open the worker's timeline and check **Worker failed**. The dashboard and `runnerhub_get_worker` show a short reason (`failureReason`) even when no container log was saved. For example, a registry timeout is different from a full disk. The reason uses fixed text and stays on the worker after cleanup. In MCP, `diagnosticsRetained` still refers only to saved container output.

A [runner image download](providers/docker.md#runner-image-refresh) can take several minutes after an upgrade. A temporary registry failure gets an automatic retry when the image is missing. If workers keep failing, check the host's connection to the registry. The download and retry were tested with Docker and a local test registry, without a live GitHub job or a TrueNAS deployment.

If the registration token expired, the next worker gets fresh credentials. If this keeps happening, check the time between worker admission and registration on the timeline. The Docker agent recognizes an explicit expiration, a missing or invalid runner configuration, or a Docker-in-Docker readiness failure in a complete startup log up to 256 KiB. It sends a fixed explanation instead of those log lines. These messages were tested with simulated runner output.

## Enable startup diagnostics

For the release bundle, add this line under `services.agent.environment` in `compose.yaml`, then run `docker compose up -d` in the bundle folder. Setting it in `.env` alone has no effect.

```yaml
RUNNERHUB_DIAGNOSTICS_ENABLED: "true"
```

The TrueNAS template exposes the same value through:

```yaml
x-runnerhub-config:
  diagnostics-enabled: &diagnostics-enabled "true"
```

When enabled, clean Docker exits that the provider reports as completed can be supplemented with the last 200 container log lines. The control plane only persists those diagnostics while the worker is still pre-job.

Diagnostics are bounded and redact common authorization headers, GitHub tokens, JWTs, token/secret/password/JIT-style assignments, and long opaque token-like strings. Collection stops when markers associated with normal job execution appear so workflow output is not intentionally retained.

## Job failure diagnostics

The startup diagnostics above stop once a worker has a job. To keep evidence for workers that fail during a job, set this on the RunnerHub **agent** service:

```yaml
RUNNERHUB_JOB_DIAGNOSTICS_ENABLED: "true"
```

It is off by default, applies to each agent separately, and works only with the Docker provider. In the TrueNAS template, set `job-diagnostics-enabled` to `"true"`. Update the control plane before the agents: an agent captures nothing until the control plane says it accepts captures.

> **Read this first:** redaction cannot recognize every secret. See [what is retained](SECURITY.md#job-failure-diagnostics) before you turn this on.

### What triggers a capture

The runner must have started a job, and one of these must be true:

| Trigger | Meaning |
| --- | --- |
| `non-zero-exit` | The runner container exited with an error. |
| `oom-killed` | Docker or the worker's cgroup reported an out-of-memory kill. |
| `dind-exited` | An inspection found the runner still running after its Docker-in-Docker sidecar had stopped or disappeared. |
| `job-process-crashed` | The runner reported that its job process crashed, for example after an out-of-memory kill. |
| `runner-lost` | The runner stopped without finishing normally, or gave up the job after losing GitHub. |

Docker does not always report an out-of-memory kill. A `non-zero-exit` capture with exit code 137 can also be one.

The runner's start script exits with code 0 after most crashes, so the agent also checks the end of the runner's log. A job that fails normally, such as a failing test, is not captured.

The agent captures when an inspection finds that the worker ended. If that sent nothing, it checks again just before deleting the worker, for up to 5 seconds, because GitHub can report a crashed job before the next inspection. That check never counts a missing sidecar as a failure, since deleting a worker removes the sidecar first. If a delete has to be retried, the result of the first check stands.

### What is kept

- The container's status, exit code, out-of-memory flag, and start and finish times. For Docker-in-Docker workers, the same for the sidecar.
- The end of the `_diag/Runner_*.log` and `_diag/Worker_*.log` that the runner created, up to 8 KiB each after filtering and redaction. [Security](SECURITY.md#job-failure-diagnostics) lists what is left out.

If the logs cannot be read or redacted, they are discarded. The timeline then shows the exit details and the reason.

The log text is written inside the job's container, so a job can fake it, hide it or prevent a capture. Treat it as evidence, not proof.

### Where to find it

Operators and administrators see **Runner diagnostics** on the worker's lifecycle timeline on this page, and as `jobDiagnostics` from the `runnerhub_get_worker` MCP tool. An MCP device needs operator access. Viewers see nothing. Captures are not in worker lists, history or the support bundle.

Captures are cleared after 14 days, and only the newest 500 are kept. After a break or a clock change, the 14 days [apply again 6 hours later](SELF_HOSTING.md#deletion-and-the-clock). Change the age with `RUNNERHUB_JOB_DIAGNOSTICS_RETENTION_DAYS` on the control plane.

### When there is no capture

- The host went offline or the container was removed before the agent could read it.
- The worker does not use the Docker provider.
- The check before the first delete attempt failed or took more than 5 seconds. A retry then captures nothing, because it cannot tell a failed job from a half-finished delete. The agent log says `check-failed`.
- The first delete attempt came before the agent knew that the control plane accepts captures.
- The sidecar failed, and GitHub ended the job before the next inspection.
- A custom runner image keeps the runner somewhere other than `/home/runner`.

## Runners keep failing to start

RunnerHub waits **one minute after the last failed start** before trying that host again. You don't need to restart anything. Another eligible host can take the job during the pause.

After about ten minutes of repeated pauses on the same host and pool, a fleet alert names both, shows the latest known cause and says whether another host can take jobs. A successful registration starts the usual five-minute recovery check.

Choose **Investigate** on the alert or go to **Activity → Worker history → Failure**. Check the host for a full disk or a Docker error, or [check the runner image](providers/docker.md#runner-image-refresh). If the reason is missing, check the control plane log.

**What triggers a pause?**

- Three failed starts in ten minutes. Failures within five seconds of the first in a group count once.
- A single download of a digest-pinned image that hits the eight-minute limit.

A failed start means the host couldn't create the worker, or the Docker runner exited within a minute of starting registration, even with exit code 0. Out-of-memory kills and exit codes 130, 137 and 143 don't count as early exits. Very short jobs can look like early exits until GitHub reports them.

The pause affects only that host, pool, image and isolation mode. A successful registration clears earlier failures. The pool health API lists the host under `hostNotes` if another host can take work, or `reasons` if none can.

The retry delay and alert were tested with simulated failures, without a live GitHub job.

## Workers exit at once because the runner version is too old

**What you see:** jobs stay queued. Workers register, then fail within seconds with "runner version 2.337.0 is deprecated". A critical alert says "GitHub refuses runner version 2.337.0". The runner's own log says `Runner version v2.337.0 is deprecated and cannot receive messages`.

**Why:** GitHub gives no jobs to runner versions it no longer supports.

**What to do:** [update the runner image](SELF_HOSTING.md#updating-the-runner-image). For the built-in image, upgrade RunnerHub: the control plane and the agents.

**What RunnerHub does meanwhile:**

- After three refusals in a row it stops creating workers for that image. Other images are not affected.
- Where the host supplies the runner (native, Firecracker), it skips only that host. The pool's other hosts keep working.
- It tries one worker again every 30 minutes. If GitHub accepts it, everything returns to normal.
- Jobs stay queued on GitHub, for up to its limit of 24 hours. They start once the pool has an image that GitHub accepts, which takes effect at once.
- Stuck-job detection leaves these jobs alone, and no host is woken for them.

RunnerHub keeps only the reason and the version, not the log line. This works without the diagnostics settings above.

**Limits:**

- The agent recognizes the message, so the host's agent must be new enough. An older one can report a normal exit. The short delay above can still apply.
- Hosts that use the same image share one record of refusals. If you update some agents before the control plane, they already use the newer built-in runner while the pool still names the old image. Refusals on the old hosts then also hold new workers on the updated ones, for up to 30 minutes at a time. Update the control plane first, or all of them together.
- It works for Docker and native hosts, and for Firecracker if the VM writes the runner's output to its console. RunnerHub cannot see the runner's output on Proxmox or through the TrueNAS provider.
- RunnerHub searches a worker's log only if the whole log is at most 256 KiB, so that a job's own text cannot pass for the message. The log of a refused runner is about 17 KiB.
- The message was tested with lines from a real refused worker's log. The hold and the retry were tested only with a fake runner.

## Copy a support bundle

Open:

```text
/diagnostics.html
```

or use the **Diagnostics** button on the dashboard.

The page gathers the authenticated RunnerHub API state needed for troubleshooting:

- placement domains: one row per machine budget with its effective domain ID,
  whether that ID was configured, its capacity, which agents' heartbeats supplied
  it, and the total reserved by all agents in the domain. `likelySameMachineAs`
  names other domains whose agents report a matching machine fingerprint. Rows
  hold host IDs, not host names or fingerprints. A configured domain ID appears
  as typed;
- hosts, including their names;
- pools;
- up to 100 most recent workers, including retained startup diagnostics;
- 200 recent audit events;
- scale-set listener status;
- runtime health;
- fleet/image versions;
- metrics.

Use **Copy bundle** to copy the JSON into an issue or diagnostic session. Review the bundle before sharing it outside the trusted RunnerHub environment.

## Explain waiting jobs

The **Diagnostics** page includes a read-only **Why are jobs waiting?** view.
It uses the same authenticated API data already present in the support bundle:

- GitHub App installation configured for each pool;
- scale-set listener state (ready, starting, backing off, error, disabled,
  or not reported);
- eligible hosts and specific host-rejection reasons;
- active/busy workers relative to the configured per-pool concurrency.

The page differentiates *reported facts* from possible bottlenecks. For
example, "concurrency is occupied" means a new job may wait, not that
GitHub has definitely queued a job. A listener's last reported timestamp is
not itself a liveness proof; do not treat an old timestamp as definitive
outage evidence.

Use **Refresh bundle** to refresh readiness and the full incident bundle.
No GitHub API tokens, incoming events, or runner settings are changed by
this panel.

## Diagnose a listener stuck closing its GitHub session

If a pool reports `backing_off` while closing its previous message session,
check the `scaleset` service logs for the pool ID. The retry warning reports
`closePhase`, `closeElapsedMs`, and `closeHTTPStatus` when GitHub sent a
response. It also shows the next attempt time and delay. These fields omit
request URLs, credentials, and response bodies.

A failure during credential preparation points to the GitHub requests needed
before RunnerHub can send the session DELETE. A DELETE deadline means cleanup
reached that request, which may still be waiting on a shared rate-limit
cooldown. Exhausting the `actions_runner_registration` quota delays new
listeners and registration token requests. Existing sessions can keep polling,
acquiring jobs and closing with valid credentials. An explicit `Retry-After`
or an exhausted unknown quota still pauses all requests for that installation.
An installation authentication error and a rate limit require
different follow-up. Adding worker capacity does not clear a session that
still needs cleanup.

## Repository onboarding audit

Below the pool readiness panel, Diagnostics audits repositories visible to the
signed-in identity through the installed GitHub App. It explicitly reports:

- private repositories with no standard `runnerhub` pool, including shared
  organization pools that explicitly allow the repository;
- suspensions and missing Actions read access reported by GitHub. If a pool's
  installation is invisible to your login, check the App's repository access.
  Missing access alone cannot confirm an uninstall;
- repositories with only custom/publisher labels (not silently treated as standard-connected);
- scale-set listeners that are starting, missing, backing off or errored;
- known host-eligibility and capacity blockers;
- configured labels and a link to the repository's GitHub Actions page;
- public repositories as unsupported by the trusted-worker isolation model.

This is a **read-only inventory**. It does not connect repositories, create
trusted pools, inspect GitHub's current queued workflow jobs, or assert that a
particular job requested an available label. A user must explicitly connect
eligible repositories from the dashboard; publisher/fast profiles require
separate, deliberate configuration. An installation may omit repositories, so
the inventory covers only repositories the active GitHub App identity can see.
The repository inventory request may fail separately from the local pool APIs;
the panel shows that limitation instead of presenting a false all-clear.


## GitHub queue snapshot on the Active runners page

The **Active runners** page shows only workers RunnerHub has already created.
It cannot independently report all queued GitHub Actions jobs: GitHub may hold
a job while no RunnerHub worker exists. An empty Active runners table is not
evidence that GitHub has no waiting jobs.

For a read-only per-repository snapshot, click **Check GitHub queues** on
the Active runners page. This inspects only **connected private repositories**
visible to the signed-in GitHub user. RunnerHub verifies current access with
the user's OAuth token, then reads Actions using an Actions:read token scoped
to that repository and its installation. Active runners and Diagnostics use
the same bounded `/api/v1/github/repositories/{owner}/{repo}/queued-jobs` endpoint.

The table reports, separately for each repository:

- observed queued jobs requesting a `runnerhub`-prefixed label;
- counts by requested label, the oldest known job age since GitHub creation
  at inspection, and a link to that job when its IDs are available;
- candidate repository and allowlisted organization pools, listener state
  and recent scheduler capacity. Spare slots do not establish assignment.
  Missing timestamps are excluded from age comparisons;
- distinct workflow runs containing those observed queued jobs;
- observed `waiting` or `pending` jobs on RunnerHub labels;
- other or unknown-label pending jobs (not assumed to require RunnerHub);
- coverage and any per-repository inspection failures.

One scan reads at most two repositories concurrently and runs **only on
request**, not on the ordinary dashboard refresh timer. GitHub may report
additional runs or jobs beyond the bounded inspection; such results show
a **lower-bound** count. Failed inspections show **Unavailable**, never zero.
A completed snapshot retains its timestamp and is marked stale after two
minutes, rather than silently claiming to reflect a live queue.

If the scan identifies an installation that lacks Actions access, set the App's
**Repository permissions → Actions: Read-only** and approve the update on that
installation. RunnerHub summarizes the confirmed permission failure once per
installation and skips its remaining repositories. A repository-specific denial
leaves the rest of that installation eligible for inspection. The response uses
sanitized error codes and may include a GitHub request ID and accepted
permissions for an upstream read failure.

A GitHub rate limit or expired user session pauses the remaining scan. The
dashboard shows skipped or failed queue depths as **Unavailable**. Click
**Check GitHub queues** after approving permissions, signing in again, or
waiting out the reported cooldown.

A count of workflow runs containing queued jobs is **not** a GitHub
queue-position or chronological scheduling estimate. Jobs may be waiting on
environment approvals, dependencies, incompatible labels, eligible hosts,
GitHub capacity, or listener readiness. For a specific job's diagnosis,
use the existing **Inspect pending GitHub jobs** action on Diagnostics.

## Inspect a specific queued GitHub Actions job

Open **Diagnostics** and click **Inspect pending GitHub jobs** under your
private repository. If it is missing, check the GitHub App installation and
the repositories your GitHub login can see. Use a GitHub-hosted runner for
public repositories.

**If GitHub has not created any jobs**, RunnerHub has nothing to start.
Wait a few minutes and check again. Diagnostics, **Check GitHub queues**
and MCP `runnerhub_live_queue` show this for first attempts still queued
at least three minutes after creation, only when GitHub returns both zero
jobs and an empty list. A retry keeps the original creation time, so the
same test would be misleading. This check needs no extra requests.

**If GitHub says waiting or pending**, open the run to check for approval,
environment rules and concurrency groups. GitHub may not say which applies.
RunnerHub does not treat these states as proof of a runner shortage.

**If a job is queued**, look at its requested labels and the next step.

- All labels must match one pool for this repository. The inspection also
  shows other runners' jobs so a typo in `runs-on` stays visible.
- Check listener errors and runner group access on GitHub. A ready listener
  cannot prove that GitHub has assigned a particular job.
- A full pool or host may have room when work finishes. Compare ages on
  **Active runners**. They start at GitHub job creation and cannot tell
  you the order in which jobs will start.
- If a runner cannot fit even on an empty host, check the pool's resource
  request.
- If every matching host is offline, asleep, draining, disabled or outside its
  schedule, the message names that cause, even if the pool still lists runners
  there. Fix it under **Compute → Hosts**. Maintenance pauses new runners until
  it ends.
- If lost workers hold the space a job needs or the host has too many waiting
  for cleanup, open **Compute → Hosts**. Find **Capacity held** on the host
  card. An administrator must [check the machine](HOST_HISTORY_MERGE.md#find-quarantined-workers)
  before choosing **Release** for a worker that is gone.
- A job that asks only for a label such as `ubuntu-latest` runs on a
  GitHub-hosted runner. RunnerHub is not involved. Together with one of your
  own labels, no runner matches, so remove one of them from `runs-on`.
- An image pull warning comes from a failed startup in the same pool in
  the last ten minutes. It may belong to a different job. Refresh the
  support bundle to update the worker records.

The check refreshes pool and listener status. It reads up to five runs
per state and 100 jobs per run. **Active runners** samples queued and
in-progress runs (up to 12 Actions requests per repository). A single
repository inspection and MCP also sample waiting and pending runs (up
to 24). These limits exclude authentication and repository discovery.
Truncated samples are marked. The check changes no settings and never
retries a run. Tested with fake GitHub responses and simulated hosts,
without live GitHub or physical host tests.

## Scale-set message-session conflict (HTTP 409)

A `GitHub message session conflict (409)` is a conflict opening or reconnecting
to the GitHub scale-set message session. It is distinct from GitHub API rate
limits (429 or rate-limit 403), worker startup errors, and late job events
(404). A single 409 during listener handoff does not establish that a pool is
unavailable or that a workflow failed.

The managed scale-set supervisor allows only one listener owner per pool. On
configuration change or shutdown it waits for the old listener to return and
close its session before starting a replacement. When a listener exits with a
409, it reports `backing_off`, retains the sanitized failure and retry
sequence, then retries with bounded jitter. A later successful start reports
`ready` with a recovery duration. If closing the old session fails, replacement
is blocked and the pool reports `error`; do not manually start another
listener for the same scale set while the old owner may still be active.

To investigate a recurrence, correlate entries by pool ID and UTC time across
the control-plane and scale-set logs. Record the container/process restart or
configuration change, shutdown request, old listener exit/session-close
result, each sanitized 409 retry attempt and retry timestamp, recovery-to-ready
time, and whether a harmless workflow was accepted and completed afterward.
Compare those timestamps with the GitHub request IDs in the authenticated
support bundle. Preserve the original sanitized events even when recovery
succeeds; a `ready` state means the listener recovered, not that a job has
already run. If conflicts repeat without reaching `ready`, or a real queued job
cannot be accepted, escalate with the per-pool timeline. A different pool
readiness error (such as missing installation mapping) must be diagnosed
separately.

Transient 409 conflicts followed by broad readiness do not identify which
restart or session handoff caused them, nor prove that a later workflow was
accepted. Close the investigation only after correlating restart/session
ownership logs and completing a controlled rolling-restart job acceptance.

## Bulk onboarding

On the dashboard's **Repositories** page, open **Bulk connect selected
private repositories**. Select the exact repositories to configure. The
preview requires explicit confirmation and only uses existing
repository-scoped connect/profile/publisher endpoints.

The default is standard `runnerhub` pools. Optional checkboxes request
`runnerhub-publisher` (privileged DinD, requires an eligible online host)
or `runnerhub-fast` (restricted to online hosts with `fast=true`).
No public repositories are allowed, missing host classes are skipped, and
existing enabled pools are left unchanged. The sequence stops dependent
operations for a repository if its earlier operation fails; other
repositories can continue.

Successful configuration is reported as **pending listener readiness**, not
as a completed GitHub job. Recheck this Diagnostics page and execute a real
workflow as a separate verification step. Bulk onboarding does not
automatically grant or widen GitHub App repository access.

## CI Efficiency compute and pipeline savings

Runner time and the execution critical path are reported separately. A finding's
`estimatedSavings` is the runner time and resources its job used.
`criticalPathSavingsSeconds` is how much shorter that run attempt's execution
critical path would be without that execution alone, assuming its dependents
still run. It describes a change in the execution critical path with queueing
excluded, not a prediction of when the run would finish. Zero means the execution is not on the
execution critical path; queue effects are not measured, and a freed runner can
still let a queued job start sooner. A matrix job lasts as long as its slowest
remaining leg.

The response's `criticalPath` object covers every provably avoidable finding in
the window:

- `findings` and `runs` are the denominators. `measuredFindings` and
  `measuredRuns` are the parts with usable timing.
- `savingsSeconds` removes all measured avoidable executions of each attempt
  together and sums the attempts. Per-finding values do not add up to it. It is
  absent, not zero, when nothing was measured.
- `unmeasured` counts findings by reason.

Each recent execution path lists `avoidableJobIds` (jobs with no execution left)
and `partlyAvoidableJobIds` (matrix jobs with some avoidable legs).

| Reason | Meaning |
|---|---|
| `finding-covers-part-of-job` | Only part of the execution is avoidable. |
| `obsolete-run` | The run attempt has post-merge or superseded work. Cancelling it frees runners, but nobody waits for that pipeline, so no finding on the attempt counts. |
| `workflow-run-not-recorded` | No stored metadata for the run attempt. |
| `no-verified-needs-graph` | No stored job graph or path. Today only first-attempt push runs have one. Pull request runs execute the merge commit's workflow, which RunnerHub does not read. Dynamic matrices, `max-parallel` below the matrix size and reusable workflow calls have no static graph. |
| `incomplete-job-timing` | A job ran elsewhere or lacks timing, or the job ledger no longer matches the stored path. |

Queue and waiting time are excluded, as are effects from freed runner capacity.

## Suggested workflow patches

A `workflow-concurrency-missing` advisory can carry a `patch`: a unified diff for
the workflow file that you can review and apply with `git apply`. RunnerHub never
applies a patch and never opens a pull request. `blobSha` is the git blob ID of
the exact file the diff was made from, at the advisory's `headSha`, and
`startLine` and `endLine` are the lines of that file it covers. A
`superseded-validation` finding on a pull request run names the advisory with its
patch in `patchAdvisoryId`.

The patch adds one `concurrency` setting. A newer run of the same workflow file
and pull request cancels the older one. Runs for other events are never cancelled
and never wait. GitHub goes by the time a run starts, not by its commit: when you
re-run an older run of a pull request, it cancels a newer run that is still in
progress, because both are in the same group. It is offered only when all of
these hold:

- the file's blob ID is the one GitHub reported;
- the workflow and its jobs have no concurrency setting yet;
- it runs only for `pull_request` (`opened`, `synchronize`, `reopened`), `push`,
  `merge_group`, `schedule` and `workflow_dispatch`;
- every job is classified as validation or build, so a cancelled run leaves
  nothing half done;
- every command is a compiler, linter, test runner or image build from a fixed
  list. Commands whose work is written in a file that RunnerHub does not read,
  such as `make`, `npm`, `yarn`, `pnpm`, `cargo` and `dotnet`, get no patch;
- the patched file parses with actionlint and differs from the original in the
  new setting only.

Otherwise `patchUnavailable` gives the reason. The other finding types have no
patch: whether to skip a job, reuse a result or turn on a cache depends on
things the workflow file does not show, such as required status checks.

## Realized savings

When the newest analyzed workflow file no longer has the
`workflow-concurrency-missing` advisory but earlier runs in the window did,
`realizedSavings` compares the two groups. Each pull request run is placed by the
workflow file at its own commit, so any equal change counts, not only the
suggested patch, and a branch that still has the old file counts as before.

The measure is obsolete runner time per run: the time a run's jobs kept a runner
after a newer run of the same pull request had started. Only runs with recorded
jobs that the `superseded-validation` detector could evaluate are counted. Both
groups always show `runs`, `supersededRuns` and `obsoleteRunnerSeconds`.

`savingsPerRunSeconds` appears only with at least 20 runs in each group, 5
superseded runs before the change, and a fall that chance rarely explains.
Otherwise `unavailable` says why. For the last check RunnerHub splits the same
runs at random into two groups, 9,999 times or less often for very many runs,
but at least 999 times. `chance` is the share of splits with at least the
measured fall, and a claim needs 0.025 or less. So approximately 2.5% of
comparisons without a real change would lead to a claim. This also holds for
small and unequal groups and when superseded runs are rare. Runs of one branch
stay together, because they are not independent. The comparison does not control
for other changes made at the same time. A fix older than the window has no
earlier runs to compare with, so it is not listed.

## Equivalent validation

An `equivalent-validation` finding means a successful job with the same
definition, input tree and context had already completed when this one started,
and this one succeeded too. If it failed or has no result, the two jobs may not
have been equal, so it gets no finding.
The input is the tree of the run's head commit, so only `push`, `merge_group`,
`workflow_dispatch` and `schedule` runs are compared: their default checkout gets
that commit.

Only a result that GitHub stated counts as successful: `succeeded` from the runner
or `success` from the API. A job without a result, which RunnerHub stores as
`completed`, is never earlier proof, and gets no optimizer finding.

A job whose start RunnerHub only [estimated](ARCHITECTURE.md) gets neither kind
of finding, because the time saved would be too long. It can still be the earlier
proof for a later job. Findings that an earlier release stored stay in the report
until they are older than its window.

Releases before this rule accepted only `success`, so they missed most jobs. The
first analysis after an upgrade covers the whole lookback. These findings and the
optimizer findings can then rise for days that you have already looked at. They
only appear in the CI Efficiency report. RunnerHub does not skip a job, cancel a
run or change a workflow because of them.

Scheduled and manual runs count: one that repeats the same tree is reported as
avoidable and adds to the totals, even when you want its fresh result.

Pull request runs are not compared. A `pull_request` or `pull_request_review` run
checks out a merge of the head with the base branch, and `pull_request_target`
checks out the base branch. RunnerHub records neither tree. A branch behind its
base can have the same head tree as a push run while testing different code.
Neither these jobs nor jobs of any other event receive an `equivalent-validation`
finding or count as earlier proof for another job. `validationExclusions` counts
them as `unverified-checkout-tree`, unless an earlier check already excluded the
job, for example as `missing-workflow-metadata` or `workflow-not-classified`.

A job is also not compared when an `actions/checkout` step names a `ref` or
`repository` that can move, such as a branch or tag. Another job could then have
tested different code under the same identity. `validationExclusions` counts these
jobs as `movable-checkout-ref`. A full commit SHA, `${{ github.sha }}` and
`${{ github.repository }}` are fixed and stay eligible.

`container-dind` jobs are not compared and count as `unsupported-isolation`. The
agent reports the host's OS and architecture and its cgroup version and driver.
It does not report the Docker-in-Docker image digest (`RUNNERHUB_DIND_IMAGE`) or
the Docker Engine version, and no worker record keeps what applied when the job
ran. Without these, two jobs with the same definition may have used different
Docker engines.

Analyzer `ci-efficiency-v5` introduced the checkout rule. Findings, cached
identities and workflow classifications from earlier analyzers are no longer used
and are recomputed after an upgrade.

## Composite actions and reusable workflows

RunnerHub expands local composite actions (`uses: ./path`) for push runs, after
a pinned default checkout, up to four nested actions and 64 KiB per action file.
It reads them from the optional evidence snapshot below when that snapshot's
workflow matches GitHub's copy. Otherwise it reads them from GitHub at the run's
head commit.

A default checkout of a `pull_request` run gets a merge commit that GitHub does
not report for the run. Local composites of these runs are expanded only when the
job's first step is a pinned checkout with
`ref: ${{ github.event.pull_request.head.sha }}`. Local composites of other events
stay unresolved.

For every event, RunnerHub also expands these files of other repositories when
they are pinned to a full commit SHA:

- composite actions (`uses: owner/repo/path@<sha>`);
- reusable workflows (`uses: owner/repo/.github/workflows/file.yml@<sha>`), up to
  512 KiB. A call that passes or inherits secrets, a nested call and a local
  `./.github/workflows/` call stay unresolved.

These reads use the token of the calling repository, which sees that repository
and public ones. Private actions of other repositories stay unresolved. Expanding a
file only decides a workflow's purpose: jobs that use it still receive no
`equivalent-validation` identity. GitHub names the jobs of a called workflow
`caller / job`. When a workflow calls any reusable workflow, RunnerHub refuses an
identity to every job with ` / ` in its name (`workflow-parse`), because such a
name could also match an ordinary job. The same applies to an ordinary job whose
name a job with a computed name could also produce. For example, no ordinary job
gets an identity in a workflow that also has a job named `${{ matrix.task }}`.

One classification reads at most 16 files, including probes for `action.yml`
before `action.yaml`. Missing, unsupported, oversized, or over-budget files leave
the workflow purpose unknown. A rate limit, failed installation token (whatever
its HTTP status), denied read of the calling repository, HTTP 408, server error or
network failure leaves the run unclassified until a later pass. HTTP 404, 422 and
other client errors for the file itself are permanent.

A classification stored by the current analyzer version is not recomputed from
GitHub, so a run recorded as unknown stays unknown until the analyzer version
changes. None of this has been tried against live GitHub data yet.

## GitHub request limits of the analyzer

The analyzer shares each App installation's hourly request quota with runner
registration and the scale-set listeners. To protect them, it:

- sends at most 60 repository file requests per account and pass. The next pass
  starts a minute after the previous one ends. Waiting jobs count as
  `validationPendingJobs`, and waiting is not an analyzer error;
- stops all its GitHub reads for an account when GitHub's rate-limit headers show
  that a fifth or less of the hourly quota is left. It reports this as an analyzer
  error and backs off like after a rate limit;
- remembers a missing file (HTTP 404) for 6 hours, and a workflow file that does
  not parse for as long as its run is in the lookback. A control plane restart
  clears both;
- does not read a workflow file again for a job whose exclusion follows from that
  file: `workflow-parse`, `runtime-environment`, `mutable-action`,
  `opaque-action`, `movable-checkout-ref` and `unresolved-context`. Other
  exclusions, such as `missing-host-context`, are checked again on every pass.

A run needs one request for its workflow file and up to 16 for the actions and
reusable workflows it uses. The first analysis of 1,000 runs of one account thus
takes at least 17 passes (about 17 minutes) without such files. If every run needs
all 17 requests, it takes over 330 passes, or more than 5 hours. A job that
finishes after its run was classified needs one more request. Reaching the quota
reserve, a rate limit or another GitHub failure adds waiting time.

## CI Efficiency optimizer evidence

Set `RUNNERHUB_CI_EVIDENCE_DIR` on the control plane to a read-only directory
maintained by a trusted evidence producer. Transferring output from an
untrusted workflow into this directory without verification can corrupt
savings estimates. The control plane reads evidence locally. It does not
collect build receipts or dependency graphs from GitHub.

[`runnerhub-ci-evidence`](CI_EVIDENCE.md) writes receipts for Go and Docker jobs
from the job ledger and a local clone. The rest of this section is the format,
for operators who write their own receipts.

Use lowercase `owner/repo` directory names. Write complete, immutable files
atomically using these paths relative to the evidence directory.

- `owner/repo/commits/<head-sha>/<repository-relative-path>` holds files from
  the exact default checkout at a push workflow's head commit. Include the
  workflow YAML and any local composite metadata files. This is optional: see
  [Composite actions and reusable workflows](#composite-actions-and-reusable-workflows).
- `owner/repo/jobs/<run-id>/<attempt>/<github-job-id>.json` holds a receipt
  for a successful job. Use `version: 1`, `headSha` and `replaceable: true`.
  The latter attests that the job has no separate effects, outputs, or freshness
  obligations that would prevent skipping the entire execution. Add
  `dependency`, `artifact`, or both as appropriate. A job that must run, such as
  an image publication, can write `replaceable: false` with an `artifact`
  record. It never receives a finding or counts as covered, but it can be the
  earlier build that a later replaceable job duplicates. RunnerHub also treats
  the artifact record of a job whose workflow has side effects or an unknown
  purpose this way.

A `dependency` record supplies `kind` (`go`, `nx`, or `docker`), `target`,
`baseSha`, `changedPaths`, `sharedInputs`, `graphComplete: true`, and
`baseGraph` and `headGraph` strings. The producer verifies the exact base and
head and provides the full path diff, including both paths of a rename. The
completion flag attests that each graph describes the job's actual target
under its recorded execution context, with any inputs outside the graph
enumerated in `sharedInputs`. Include workflow-adjacent scripts, workspace
configuration, Dockerfile-specific ignore files, and other shared inputs when
the graphs do not model them. Omit the dependency record if concurrent
changes or external inputs make the comparison incomplete.

- Go uses the `go list -deps -test -json` output for the actual package
  patterns, platform, build tags, and module context. Include the absolute
  module directory as `moduleRoot`. The module root must be the repository
  root in both snapshots. List inputs read during tests or generation in
  `sharedInputs` if the Go package graph does not capture them.
- Nx uses exported project graph JSON for both commits. The target is the
  project name. Unowned changed paths make the comparison insufficient.
- Docker uses both Dockerfiles as text for a repository-root build context.
  The target is the named stage. Supply all relevant Dockerfile and ignore
  file paths in `sharedInputs`. The graph models simple COPY instructions and
  local stage ancestry. Unsupported syntax, including ADD and RUN mounts,
  makes the comparison insufficient.

An `artifact` record uses `definitionHash`, `inputHash`, `contextHash`,
`artifactDigest`, and, as applicable, `target`, `platforms`, and
`buildArgs`. These describe the verified job's complete semantic build
identity and a consumer-accessible OCI artifact with a full SHA-256 digest.
The comparison requires an earlier successful execution in the same
repository with matching identity and digest. RunnerHub uses job ledger
timestamps to confirm that the earlier build finished before the later one
started.

The CI Efficiency API reports observed jobs, covered jobs, and jobs with
insufficient evidence per analyzer. Coverage counts include evaluated jobs
for which the comparison found no savings. Receipts do not measure
[realized savings](#realized-savings). Go and Docker coverage stays at zero until you run
the [evidence producer](CI_EVIDENCE.md). Nx and duplicate-build coverage needs
receipts from your own source.

## Scale-set job identities

A scale-set callback can carry a UUID in `jobId`. RunnerHub keeps that ID for
callback matching. Once GitHub confirms the assignment, the worker can also
have a numeric `githubJobId` for the GitHub Actions job URL. Workers that
already have a numeric `jobId` keep using it.

The job timeline shows the age of the worker record at the time of the
snapshot. A long interval since the last update does not establish a stalled
job. The operations page also shows when its snapshot loaded. Expand an
operation for recorded events and use **Refresh operations** to check for
new progress.

Search worker history or the job timeline with either recorded ID. If the
numeric ID is missing, use the workflow run link and check the assigned
runner. A repeated job name alone cannot establish identity. When the run
attempt is unknown, recovery checks assignments across attempts and leaves
ambiguous workers unchanged.
