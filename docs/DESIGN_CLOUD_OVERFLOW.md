# Design note: cloud overflow

**Status: deferred. Nothing here is built.** Written on December 22, 2026 and
checked against the code on December 26. Issue #529.

When every owned host is full, jobs wait. The idea is to run some of them on
cloud VMs, one short-lived VM per job, as an opt-in for each pool.

## Recommendation

Google Compute Engine first, run by a dedicated `gce` agent. Overflow opens for
a pool only after a sustained "no local fit". The deciding feature is that
Compute Engine can delete a VM at a deadline by itself, even if all of
RunnerHub is down.

## When to build it

Build it when RunnerHub's own reliability tests on real hosts pass, users ask
for one control plane across owned and cloud capacity, and queue data shows
repeated waits longer than the overflow threshold caused by full hosts. First
rule out:

- better cross-pool fairness (#209);
- warm capacity (#211);
- waking a sleeping host;
- another owned host; or
- moving those jobs to GitHub-hosted runners.

**Do not ship** without a passing test that kills both the control plane and the
agent during a job and finds no VM or disk left after the deadline.

## Where it runs

- Add `internal/providers/gce` behind the existing `provider.Provider`
  interface, wired in `cmd/runnerhub-agent` like `proxmox`. Proxmox already calls
  a remote API from its agent, so this reuses enrollment, durable commands and
  leases.
- **A dedicated agent, not the control plane.** Cloud credentials stay in that
  agent's environment, apart from the GitHub App key, and never reach a worker.
  Use a dedicated project and a narrow role. Worker VMs get **no service
  account**.
- An agent runs one create, stop or delete at a time, so `Create` should return
  once the insert is accepted, not after boot.
- **Isolation gap:** a pool has one isolation mode, so a `container-trusted`
  pool never matches a `vm-provider` host. Opting in needs an overflow profile
  (machine type, disk, image, isolation). Trusted pools only, enforced by
  `WorkerSpec.RequireTrusted`.

## When it overflows

A cloud host must be a separate class, not an ordinary host with a large
capacity. Otherwise `scheduler.SummarizeCapacity` advertises it at once, and
host ranking may prefer it for its free capacity.

- **Rule:** in `internal/api/pool_admission.go`, beside `selectAdmissionHost`.
  Try local hosts first, including waking a sleeping one
  (`internal/scheduler/wake.go`). Consider the cloud only after N continuous
  minutes of `eligible_compute_exhausted` or `higher_priority_reservation`, the
  wait reasons in `internal/scheduler/admission_diagnostics.go`. Pool limits,
  missing listeners and incompatible hosts never trigger spending.
- **Clock:** this needs new state. `WaitingSince` resets on every admission
  (`advanceAdmissionTurn`). Losing the clock on restart only delays spending.
- **Demand signal:** a full pool advertises only its active workers, so GitHub
  may not assign the backlog, which would leave `TotalAssignedJobs` blind to it.
  **Unconfirmed** from the SDK documentation. Use the age of queued jobs from
  `internal/githubqueue` (needs Actions: read) as the trigger, and test the
  behaviour first.
- **Advertising:** when the rule opens, add bounded cloud headroom to the
  capacity limit; withdraw it when local capacity returns or a cap is hit. The
  pool's `MaxConcurrency` still applies. This keeps the rule of the
  [queue and admission ADR](ADR_GITHUB_QUEUE_AND_ADMISSION.md): advertise only
  real capacity.
- GitHub picks the job, so the longest-waiting job may not be the one that gets
  the cloud VM.
- **Warm runners:** never in the cloud, and cloud headroom never counts towards
  `minIdle`. An unused cloud runner needs its own short idle limit.

The default is off.

## Spend and orphan controls

- **Limits:** global and per-pool caps on concurrent cloud workers, checked
  under the admission lock.
- **Budget:** a durable ledger reserves the worst case (rate × maximum lifetime,
  plus disk and IP address) with the worker, then settles on confirmed deletion.
  Refuse when settled + reserved + new exceeds the monthly cap. A missing price
  refuses the worker. Network egress is not covered.
- **Cloud-side deadline:** set `maxRunDuration` with
  `instanceTerminationAction=DELETE` and boot disk `autoDelete=true`.
  [Google documents](https://docs.cloud.google.com/compute/docs/instances/limit-vm-runtime)
  30 seconds to 120 days, with termination starting up to 30 seconds late. It
  also kills a running job, so job timeouts must be shorter.
- **Remaining gap:** stopping a VM clears that deadline, and its disk can keep
  billing. The agent therefore sweeps without depending on the control plane and
  deletes stopped or expired VMs.
- **Exact identity:** a VM name derived from a hash of the installation and
  worker IDs, matching labels, and a handle of project, zone, name and numeric
  instance ID. Retries reuse a deterministic `requestId`. Delete only when all of
  these match.
- **Reconciler:** add a maximum-lifetime check and compare the agent's VM list
  with worker records. A VM with no live record is deleted after a grace period
  that covers creates in flight. Today a lost host keeps its capacity reserved
  until an administrator resolves it (`internal/reconcile/host_lost.go`); cloud
  entries could resolve automatically once that exact instance is confirmed
  gone.

## Which cloud

Prices are on demand, for 2 vCPU and 8 GB.

| Option | Price | Fit |
| --- | --- | --- |
| Google | x86 `e2-standard-2` $0.067/h; Arm `n4a-standard-2` $0.077/h ([Google](https://cloud.google.com/products/compute/pricing/general-purpose)) | Billed per second, [1-minute minimum](https://cloud.google.com/compute/all-pricing); built-in deadline |
| AWS | Arm `t4g.large` $0.067/h ([tracker](https://www.devzero.io/instances/aws/t4g.large), us-east-1, read December 26) | [60-second minimum](https://aws.amazon.com/en/ec2/pricing/on-demand/); strong second choice, but no equivalent per-VM deadline is known to us |
| DigitalOcean | Not compared | Simple API, [billed per second](https://docs.digitalocean.com/products/droplets/details/pricing/), but powered-off Droplets still bill |
| Hetzner | Arm CAX21 about €0.017/h ([tracker](https://costgoat.com/pricing/hetzner)) | Cheapest, but bills whole hours; [reported stock shortages](https://cloudspend.xyz/article/hetzner-price-increase-2026/) |

A 10-minute x86 job on Google costs roughly **$0.013** with a 50 GB balanced
disk and an IPv4 address, before egress. The IPv4 rate is from a
[third party](https://leanopstech.com/blog/compute-engine-pricing/).

**Not confirmed:** prices came from search excerpts, not a live calculator or
API, and the Google billing-minimum page was an old cached copy. Quotas, Arm
stock and boot times are untested.
[Alert-only budgets do not cap spending](https://docs.cloud.google.com/billing/docs/how-to/budgets).
Google also offers spend caps for eligible services, but Compute Engine's
eligibility was not confirmed.

## Showing cost

`POST /api/v1/cost/estimate` is only a stateless calculator
(`telemetry.EstimateCost`), and no dashboard code calling it was found.
`telemetry.Metrics` lives in memory, so neither can enforce a budget. Add
`GET /api/v1/cost/summary`, backed by the ledger: settled and reserved for the
month, what remains under the cap, and cost per pool and job. Show owned-hardware
estimates beside it, labeled separately. Label cloud figures as estimates until
checked against an invoice.

## Size: large, about six pull requests

1. Demand-signal experiment and ADR update.
2. GCE provider with tests against a fake API.
3. VM image and bootstrap.
4. Overflow host class, rule and advertising.
5. Ledger, caps, sweeper and crash tests. The riskiest; needs independent review.
6. API, dashboard and documentation.

## Open questions

- Should offline local hosts also trigger overflow? Suggested: not in the first
  version.
- Should the VM run the pool's container image (closer to local behaviour) or a
  native runner image?
- Do jobs need services or caches on the private network? Those pools cannot
  overflow.
- What are the defaults for the wait threshold, VM lifetime and monthly cap?
  The threshold must also fit inside GitHub's assignment timeout, whose length
  was not found.
