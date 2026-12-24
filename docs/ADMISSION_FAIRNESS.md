# Cross-pool admission fairness

RunnerHub can arbitrate physical runner capacity across repository and
organization scale-set pools in a single controller. GitHub owns job assignment,
cancelation, delivery and acknowledgment. RunnerHub uses the listener's latest
target count, derived from GitHub-assigned demand.

Enable the allocator with `RUNNERHUB_ADMISSION_FAIRNESS=true` in the controller
environment after upgrading the controller and participating scale-set
listeners:

- **Docker Compose:** set it in `.env`, then run `docker compose ... up -d`.
- **TrueNAS Custom App:** edit the app's YAML and set
  `RUNNERHUB_ADMISSION_FAIRNESS: "true"` on the `control` service. Apps
  installed from an older template need the line added.
- **TrueNAS catalog app:** turn on **Fair Scheduling Between Pools**.

The flag defaults to false. Disable it and restart the controller
to roll back. Older listeners continue to use their existing capacity
preflight and can still provision, subject to any waiting pools that report
demand. They do not earn a turn until upgraded.

## Allocation

- A listener reports demand before generating a GitHub JIT registration, even
  when the pool is out of capacity. The controller compares its target with
  live workers and the pool limit. A positive deficit earns one turn.
- Older eligible demand gets first use of contested capacity. A committed
  provision moves that pool to the back of the line. Equal wait timestamps
  are ordered by pool ID.
- A pool can use any remaining compatible capacity. A newer request can use
  a placement that leaves older feasible demand serviceable elsewhere.
- After 30 seconds, an older worker that could fit an empty compatible
  placement domain gets headroom there. New workers can still use other
  domains or resources outside that claim. The time threshold starts
  protecting the headroom. The worker can run once earlier claims and live
  reservations, including cleanup, release enough resources.
- Demand expires three minutes after the last report or is withdrawn when
  the listener has no deficit or loses its demand statistics. Wait order is
  rebuilt from fresh reports after a restart. Host priority ranks compatible
  placements, and eligible hosts must have checked in within the last minute.

The preflight and the worker create both apply this policy. The listener logs
preflight deferrals with the reason returned by the controller. The actual
worker and create command are committed together under the existing admission
lock. The preflight is advisory, so a change before the create can still cause
a retry and cleanup of the JIT registration. Pausing maintenance fences both
preflight and new worker admission.

The 10-second advertised-capacity refresh still reports the per-pool physical
upper bound. Waiting listeners try again on GitHub deliveries and empty polls.
While a broker poll is outstanding, a listener with fewer active workers than
assigned jobs also retries admission every 10 seconds. Each retry checks
controller ownership, health and admission again. A broker response stops
the preflight. A JIT registration already underway finishes before the SDK
handles the response. Warm capacity alone never starts these retries.
Capacity-release notifications, weighted policies, globally coordinated GitHub
advertisement, and live throughput and latency validation remain open work.

## Reading admission diagnostics

Open **Diagnostics → Why are jobs waiting?** or request
`GET /api/v1/pools/health?includeAdmission=true` as a viewer, operator or
administrator. The scaler cannot request this view. The MCP tools
`runnerhub_pool_health` and `runnerhub_diagnose` include it. Adding
`&pool=<id>` filters the response while retaining all competing pools in
the calculation.

Each enabled repository or organization pool has an `admission` object.
The listener's `target` is capped by its configured maximum and excludes
warm capacity. `unmet` subtracts running (busy), ready and starting workers
from that target, with a floor of zero. Both fields are null without a
current target. Listeners can withdraw satisfied demand or lose statistics,
so these fields cannot measure GitHub queue depth or demand above the cap.

For a positive deficit, `waitReason` describes the next worker. The first
matching condition wins.

| Reason | Condition |
| --- | --- |
| `missing_listener` | The listener lacks a fresh ready heartbeat. |
| `pool_concurrency` | Active workers occupy the pool limit. |
| `host_unavailable` | A fresh host would fit, but every such host is draining, disabled for scheduling, outside its availability schedule or in a maintenance window. |
| `host_incompatible` | No fresh, enabled host can fit the worker even on an empty domain. |
| `eligible_compute_exhausted` | Existing reservations prevent placement on every compatible domain. |
| `higher_priority_reservation` | Fair admission is enabled and an earlier turn prevents placement, including after trying alternate hosts. |
| `host_waking` | Queued jobs wait for a sleeping host that is [being woken](SELF_HOSTING.md#waking-a-host-automatically). |
| `wake_blocked` | A sleeping host with automatic wake could run queued jobs, but was not woken. Also: a sleeping host, with or without automatic wake, has an idle runner that fills the pool's limit, so waking another host would not help, and that host is not being woken. |
| `none` | No reported deficit or no identified scheduling blocker for the next worker. |

The two wake reasons come from the last automatic wake check, about once a
minute. They replace any other reason except `missing_listener` and
`pool_concurrency`, and can appear without a `target`. `waitDetail` names the
hosts.

Each entry in `eligibleDomains` lists compatible agents and one physical
budget. Residual resources account for live workers across all pools,
including cleanup reservations that no longer consume pool concurrency.
Multiple pools may show the same domain. Never add their budgets together.
`capacity` is physical. `residual.cpuMillis` is measured against `effectiveCpuMillis`,
which is higher while [CPU overcommit](CPU_OVERCOMMIT.md) is active.
These readings precede any hypothetical fairness claims. Maintenance,
security checks and actual worker creation remain separate gates.

## Warm ephemeral runners

Admins can set `minIdle` and `maxIdleAgeSeconds` in the dashboard, on
`POST /api/v1/pools`, when connecting a repository or organization pool,
or with `PATCH /api/v1/pools/{id}/resources`. Start with one runner on a busy
standard pool. A warm runner can reduce startup latency but holds a host
reservation, including any DinD overhead. GitHub decides which job it accepts.
Each new warm registration must be ephemeral and is used for at most one job.

The reserve defaults to zero. The listener targets assigned jobs plus the
reserve, bounded by pool concurrency, available host and placement-domain
capacity, and a maximum of two spare runners. Existing higher settings are
capped at runtime without blocking unrelated image, resource, or auto-tune
updates. Set `minIdle` back to zero to stop replenishment and retire unused
runners. Upgrade the controller before the listener. The upgraded listener skips
warm creates when the controller cannot confirm a free reserve slot and physical
capacity. During the rollout window before listeners are upgraded, an older
listener on a warm pool may hit `409 "warm reserve is full"` and generate then
immediately delete a GitHub JIT registration on each poll; upgrade listeners
promptly after the controller (or temporarily set `minIdle` to zero) to avoid
registration churn.

With a reserve enabled, a zero or omitted `maxIdleAgeSeconds` means 30 minutes.
Explicit values range from 60 to 86400 seconds. With both settings at zero,
age rotation stays off. The listener checks age from observed registration
on broker deliveries and empty polls. Rotation can therefore lag the threshold
by a long poll or longer during outages or when GitHub refuses removal.

Pool health and recommendation capacity report `readyIdleWorkers`,
`provisioningWorkers`, `busyWorkers`, `unconfirmedWorkers` and
`readyIdleReserved`. Ready idle requires observed GitHub registration, no
subsequent offline observation and no job evidence. Registration in progress
counts as provisioning. Unconfirmed includes legacy ready records without
an observed registration. The resource total uses scheduler reservations.
Health's `warmSlots` counts unfilled reserve slots only. Admission also needs
`warmAllowed`, a healthy placement and room under `capacityLimit`.

The listener suppresses the warm reserve during maintenance, while a compatible
host or shared placement domain is draining, or while another pool has waiting
demand on a shared placement domain. Demand reporting for warm suppression also
works when fair admission is disabled. The dashboard shows the reason when a
configured warm reserve is blocked. The listener checks with GitHub when
retiring warm runners and leaves runners in place if GitHub refuses deletion
because a job is running.

Adaptive warm sizing is deferred until the queue-to-start baseline is
available.
