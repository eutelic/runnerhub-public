# RunnerHub MCP

The MCP server runs on the machine that launches it for Codex. It uses stdio
locally and connects to the existing RunnerHub API. For Codex on a remote
executor, install it on that executor and open the printed approval link in a
browser that can reach RunnerHub.

## Connect Codex

1. Update the RunnerHub control plane to the release that includes device
   approval. Keep the existing data volume mounted so RunnerHub can retain
   approved devices alongside its database.
2. On the machine running Codex, download the installer from the
   [RunnerHub release](https://github.com/eutelic/runnerhub-public/releases) and run:

   ```bash
   bash install-codex-mcp.sh https://runnerhub.example.net
   ```

   The installer verifies and installs the release binary for Linux or macOS
   on amd64 or arm64, with its licence and third-party notices beside it in
   `~/.local/share/runnerhub-mcp/`. Use `--version vX.Y.Z` to select a release. To build
   from a checkout with the repository's Go toolchain, run
   `bash scripts/install-codex-mcp.sh https://runnerhub.example.net --from-source`.
   If your TrueNAS dashboard uses HTTP on a trusted LAN, explicitly pass
   `--allow-http`. HTTPS protects the credential in transit.
3. The installer opens the approval link and prints it for use on another
   device. Set `RUNNERHUB_MCP_NO_BROWSER=true` to print the link only. Sign in
   as the RunnerHub administrator if prompted. Match the device code and click **Allow read-only
   access**. The installer detects approval and registers `runnerhub` with
   Codex. Ask Codex to run `runnerhub_diagnose` once it sees the registration.

Approved devices can reconnect after either machine restarts. Run the installer
again to update the binary or use `~/.local/bin/runnerhub-mcp login` to recover
access. Use `~/.local/bin/runnerhub-mcp doctor` to check the API, pairing
protocol, grant status, and Codex registration. In the dashboard, open **MCP
connections** to deny a pending request or revoke an approved device.

The client stores a mode-0600 credential per RunnerHub URL in
`runnerhub-mcp/` under the OS user config directory. The usual paths are
`~/.config/runnerhub-mcp/` on Linux and
`~/Library/Application Support/runnerhub-mcp/` on macOS. RunnerHub persists the
credential's hash in `mcp_access.json` beside its database. Existing paired
clients retain their approvals. RunnerHub checks revocation whenever the
client calls the API.

## Diagnostics

| Tool | Use |
| --- | --- |
| `runnerhub_overview` | Fleet health, component versions, hosts, workers, listeners, and maintenance. |
| `runnerhub_diagnose` | Evidence from several RunnerHub sources at once, optionally focused on one pool. Look at the source statuses and observation times when data is partial. |
| `runnerhub_list_pools`, `runnerhub_list_hosts` | Configured pools and labels, host state, and capacity. |
| `runnerhub_pool_health` | Eligible capacity, scheduler blockers, and measured seven-day queue delays, with sample coverage. |
| `runnerhub_scale_sets` | Listener state, last heartbeat, and heartbeat freshness. |
| `runnerhub_list_workers` | Paginated history filtered by repository, pool, host, state, or UTC date range. |
| `runnerhub_get_worker` | Exact worker lookup, lifecycle timestamps, GitHub links, and sanitized startup signals. With operator access, also [job failure diagnostics](DIAGNOSTICS.md#job-failure-diagnostics) if the host keeps them. |
| `runnerhub_check_github_access` | Check repository access and each pool’s configured GitHub App installation for Actions:read, with pagination. |
| `runnerhub_get_job_diagnostics` | Match one worker to its exact GitHub job and failed steps; includes bounded, redacted pre-job provider evidence. Workflow logs are not fetched. |
| `runnerhub_get_host_diagnostics` | Inspect provider capabilities, fixed GitHub/GHCR TCP checks, capacity accounting, recent startup failures, and pool fit for a host. |
| `runnerhub_host_resource_audit` | Read the latest Docker inventory and cleanup verdict per host. Pass `host` to select a host ID or exact name. |
| `runnerhub_validate_pool` | Check pool configuration and host eligibility, optionally requiring capabilities such as GPU, KVM, or microVM. |
| `runnerhub_ci_efficiency` | CI runtime, resource usage and waste findings, queue delay, and coverage for a repository over 7, 30, or 90 days. `coverage.gaps` lists each blind spot (blocking first) with its fix, `criticalPath` reports the [execution critical path effect](DIAGNOSTICS.md#ci-efficiency-compute-and-pipeline-savings) of provably avoidable work apart from its compute savings, `hotspots` ranks workflow jobs by runner time, `advisories` can carry a [patch to review](DIAGNOSTICS.md#suggested-workflow-patches), `realizedSavings` compares runs before and after a fix, and `rightsizing` compares reserved CPU/RAM with measured use. |
| `runnerhub_latency` | Queue-to-start latency p50/p90/p95/p99 per pool and repository over 7, 30 and 90 days, split into lifecycle stages, with evidence coverage and the top bottleneck stage. Pass `poolId`, `repository`, or `window` to narrow it. |
| `runnerhub_deployer_status` | Read the standalone TrueNAS deployer URL, bootstrap status, outdated reasons, locally inferred capabilities, and recent deployment results when available. |
| `runnerhub_live_queue` | Sample live GitHub Actions jobs, requested labels, matching pool candidates, and observed listener or capacity blockers. |

If some sources fail, `runnerhub_overview` and `runnerhub_diagnose` still return
the available data. Check `sources` for each failed check and when it ran.
If every source fails, the tool returns an error with the runtime health
check’s failure.

By default the live queue covers all repository pools and the repositories
allowed by shared organization pools. Pass `repository` to narrow it to one
configured `owner/repo`. Follow `nextCursor` to cover the remaining repositories
on larger fleets. Each repository shows its observation time, checked runs,
whether results were truncated, and any permission or rate-limit error. An
empty result from a partial scan leaves queue state unknown. Candidate pools
are based on configured labels and repository scope. GitHub determines actual
assignment.

Live queue inspection uses the existing RunnerHub GitHub App. Its installation
needs repository access and **Actions: read**. If GitHub reports a permission
error, update the app and approve its installation permission change. The
MCP client uses only its RunnerHub device credential.

`runnerhub_deployer_status` is available to viewer devices. Health reflects
the standalone service's anonymous health check. The two capability flags are
inferred from RunnerHub's local bootstrap policy and maintenance credential.
Use the authenticated publishing preflight to verify the running deployer's
capabilities. When RunnerHub can read the shared deployment audit file, the
tool returns up to 10 terminal outcomes, most recent first. See
[standalone deployer recovery](SELF_REDEPLOY_RECOVERY.md).

## Queue-to-start latency

`runnerhub_latency` reads `GET /api/v1/latency` (optional `pool`,
`repository=owner/repo`, and `window=7d|30d|90d` query parameters). It is
computed from persisted worker records, not from process-local counters, so it
survives controller restarts. Each job whose recorded start falls in a window is
counted once in `startedJobs`, the denominator for every coverage figure.

| Stage | From | To |
| --- | --- | --- |
| `queued_to_acquired` | GitHub `queueTime` | GitHub `scaleSetAssignTime`, reported by the scale-set listener |
| `acquired_to_created` | `scaleSetAssignTime` | RunnerHub worker admission, including capacity wait and JIT generation |
| `created_to_registered` | Worker admission | First RunnerHub observation of the runner online, before any job |
| `registered_to_started` | Runner registration | The listener's job-started event |

Each stage and the overall `queueToStart` report `samples`, `coveragePercent`,
and `p50Seconds`/`p90Seconds`/`p95Seconds`/`p99Seconds` (nearest rank). Percentiles are
`null` when no sample exists; a measured zero stays zero. A stage is measured
only when its boundary and every earlier boundary are recorded. Boundaries are
applied in order, so a worker created or registered before its job was acquired
(`warmWorkerJobs`) adds zero wait rather than a negative or double-counted delay.

`completeJobs` and `coveragePercent` count jobs with every boundary recorded.
`missing` counts each unrecorded boundary. `invalidJobs` counts jobs whose
GitHub queued time is after the start, which indicates clock skew. `bottleneck`
names the stage with the largest share of summed queue-to-start time across
complete jobs, or is `null` when no job is complete.

If RunnerHub only [estimated a job's start](ARCHITECTURE.md), the job counts in
`startedJobs` and its `job_started` boundary is reported as missing. It has no
`queueToStart` or `registered_to_started` sample.

The acquisition time and the registration-observed flag are recorded from this
release onward. Older worker records report those boundaries as missing rather
than guessing them. A registration time that RunnerHub only backfilled when the
job started is also reported as missing. Registration is observed by polling
GitHub, so `created_to_registered` is an upper bound limited by the poll
interval. Pools and repositories are each capped at 200 groups, ordered by job
count; `truncated` is true when more exist.

## Docker resource audits

Viewer and operator credentials can call `runnerhub_host_resource_audit`.
With no arguments it includes all non-archived enrollments. An exact host ID
takes precedence over a name. Names are matched case-insensitively and may
return several active enrollments. Use a host ID to inspect one enrollment.

Docker agents sample the local Unix-socket daemon at most every three minutes and send
the latest bounded snapshot in a heartbeat. The tool and `GET /api/v1/hosts`
read the persisted snapshot. They report these verdicts:

- **clean** means the available inventory checks completed and found zero
  dangling volumes, stopped RunnerHub containers, empty RunnerHub networks,
  and DinD sidecars without a live runner.
- **leaks suspected** means the snapshot contains one or more of those
  findings. Dangling volumes are host-wide and their ownership is unknown.
  A single snapshot can also catch resources during ordinary worker cleanup.
- **stale or unavailable** means the host is offline, the heartbeat or audit
  is stale, or an inventory check failed without other positive findings.
  Audits expire after ten minutes. Older agents and other providers can
  appear with no Docker snapshot.

Counts cover the inventory observed by the audit, while each sample is
limited to 20 entries. Worker labels identify owned resources. The audit also
recognizes legacy `runnerhub-worker-` container names and `runnerhub-` network
names. Unavailable checks are listed in the snapshot. An
absent byte total means Docker did not provide it within the audit's budget.
The host-wide build cache size excludes shared image layers and is
informational. Collection uses read-only Docker queries.

## Worker starts

To enable `runnerhub_request_worker` for a paired device, choose **Approve operator**
during pairing. When called on a paired device, the tool asks the user to confirm
the specific request through MCP form elicitation and then requests a single-use
server-side approval from RunnerHub (returning `pending_approval` with an
`approval_url` and `code` until approved in **MCP connections**; once approved,
call `runnerhub_request_worker` again with the same arguments). (Direct API-token
and loopback local-admin callers do not use the paired-device approval flow;
configure your client to prompt for the tool when using an API token.) If a
paired client cannot show a confirmation form, start the worker from the
RunnerHub dashboard. RunnerHub checks the device role, scheduling, concurrency,
and pool policy before starting one ephemeral worker. The worker can pick up an
already queued GitHub Actions job.

### Approving a worker start

The `approval_url` opens **MCP connections** at
`/mcp/connections?worker_approval=<id>`. Sign in as the RunnerHub owner (if
you are signed out and GitHub sign-in is enabled, opening the link redirects
through GitHub sign-in and back to that request).
The page shows the device, pool, repository, workflow, whether the repository is
public, the request code, when it was requested and when it expires (two
minutes). Check that the code matches the one the agent showed you, then choose
**Approve worker start** or **Deny**. The forms use the same same-origin and
CSRF checks as device pairing, and every value is HTML-escaped. An approval works
once for exactly those values. If the link says the approval is no longer
pending, ask the agent to request it again.

Administrators also see all pending worker approvals at the top of
`/mcp/connections`. Operators and administrators using a non-MCP credential can
list them with `GET /api/v1/mcp/worker-approvals` (device, pool, repository,
workflow, `public`, code, created and expiry; never a token) and decide with
`POST /api/v1/mcp/worker-approvals/{id}/decide`.

Each paired device can hold 4 pending approvals, and the server holds 64 in
total, so one device cannot block the others. Repeating an identical request
reuses the pending approval. Beyond the limit, `POST /api/v1/mcp/worker-approvals`
returns HTTP 429.

## Pairing rate limits and reverse proxies

`POST /api/v1/mcp/pair/request` needs no credential, so RunnerHub limits it by
source address: 8 requests per 5 minutes per source, and 64 per 5 minutes across
all sources. Requests that are refused do not spend the shared budget, so a
single source cannot use more than its own 8. Refused requests receive HTTP 429
with `Retry-After`, and `runnerhub-mcp login` reports that pairing is rate
limited. A full pending-device table returns HTTP 503. IPv6 sources count by
their /64. RunnerHub forgets idle sources after 5 minutes and tracks at most 256
at once.

By default the source is the TCP peer (or `@` when forwarded over
`RUNNERHUB_OIDC_PROXY_UNIX_SOCKET`). Behind a reverse proxy every client then
looks like the proxy, so they share one 8-request bucket. Set
`RUNNERHUB_TRUSTED_PROXY_CIDRS` to a comma-separated list of the proxy's IP
addresses or CIDRs, for example `127.0.0.1,172.18.0.0/16`. RunnerHub then reads
`X-Forwarded-For` only when the connection comes from one of those addresses (or
over `RUNNERHUB_OIDC_PROXY_UNIX_SOCKET` when `RUNNERHUB_TRUSTED_PROXY_CIDRS` is
non-empty). It parses hops from right to left and takes the right-most entry
that is not itself a trusted proxy, ignoring client-supplied entries to its
left. Make sure the proxy overwrites or appends to that header. Connections from
any other address—or when `RUNNERHUB_TRUSTED_PROXY_CIDRS` is unset—never have
the header honored.

## Manual stdio configuration

Clients other than Codex can launch the same binary using its absolute path
as the stdio command. Set `RUNNERHUB_URL` and `RUNNERHUB_MCP_PAIR=true` in
the client environment and run `runnerhub-mcp login` once with the same URL.

Existing installations can supply `RUNNERHUB_API_TOKEN` through the client's
secret store instead of enabling pairing. Viewer keys cover diagnostics and
operator keys can request workers. Configure the client to prompt for the
worker-start tool when using an API token. Loopback local-admin mode can also
run the adapter without a token when RunnerHub itself has no configured
authentication.
