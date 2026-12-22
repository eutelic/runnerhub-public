# RunnerHub diagnostics

RunnerHub can retain bounded, redacted startup evidence for Docker workers that exit before GitHub reaches a runnable/job-started state.

## Enable startup diagnostics

Set this on the RunnerHub **agent** service:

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

## Copy a support bundle

Open:

```text
/diagnostics.html
```

or use the **Diagnostics** button on the dashboard.

The page gathers the authenticated RunnerHub API state needed for troubleshooting:

- hosts;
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

- private repositories with no standard `runnerhub` pool;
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

From the repository onboarding audit, click **Inspect pending GitHub jobs**
for an installed private repository. RunnerHub performs an authenticated,
read-only inspection of GitHub's latest queued and in-progress workflow
runs. Requests are on-demand, not part of the periodic dashboard refresh.

The inspection reads up to 5 runs in each state and up to 100 jobs per run;
results are marked incomplete when GitHub reports more data than was
retrieved. Each matching pending job shows its GitHub job link, requested
`runs-on` labels and a conservative current-state explanation:

- `not-connected` — no enabled repository pool or matching organization pool that allows this repository;
- `wrong-label` — pool exists but not for the requested scale-set label;
- `unsupported-label-combination` — requested multiple labels instead of one scale-set label;
- `listener-not-ready` / `listener-failure` / `jit-failure` — known listener/registration problem;
- `no-compatible-host` / `host-capacity` / `capacity` — host eligibility, resource limits or occupied concurrency,
- `capacity-unverified` — missing live host eligibility, worker counts or concurrency limits prevent confirming free slots,
- `worker-failure` — worker startup failure reported in health evidence;
- `runtime-unverified` / `unknown` — evidence is not sufficient to diagnose the queue.

These are best-effort classifications from observed state, not declarations
of GitHub's root cause. GitHub may expose job labels only after a workflow
run is planned; jobs without a RunnerHub label are not listed in this panel.
Inspect the linked GitHub job and live scale-set logs when the code is
`unknown`. A queued job is not proof that RunnerHub is broken.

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

## CI Efficiency optimizer evidence

Set `RUNNERHUB_CI_EVIDENCE_DIR` on the control plane to a read-only directory
maintained by a trusted evidence producer. Transferring output from an
untrusted workflow into this directory without verification can corrupt
savings estimates. The control plane reads evidence locally. It does not
collect build receipts or dependency graphs from GitHub.

Use lowercase `owner/repo` directory names. Write complete, immutable files
atomically using these paths relative to the evidence directory.

- `owner/repo/commits/<head-sha>/<repository-relative-path>` holds files from
  the exact default checkout at a push workflow's head commit. Include the
  workflow YAML and any local composite metadata files. The control plane
  compares the local workflow with GitHub's workflow copy when already fetched.
  It expands local actions after a pinned default checkout, up to four nested
  actions and 64 KiB per action file. Missing, unsupported, or oversized
  composites leave the workflow purpose unknown. Other events may use a
  different checkout commit and remain unresolved.
- `owner/repo/jobs/<run-id>/<attempt>/<github-job-id>.json` holds a receipt
  for a successful job. Use `version: 1`, `headSha` and `replaceable: true`.
  The latter attests that the job has no separate effects, outputs, or freshness
  obligations that would prevent skipping the entire execution. Add
  `dependency`, `artifact`, or both as appropriate.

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
for which the comparison found no savings. Existing optimizer receipts do
not measure realized savings.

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
