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
- **TrueNAS catalog app:** add `RUNNERHUB_ADMISSION_FAIRNESS` with the value `true` under **Additional Environment Variables**.

The flag defaults to false. Disable it and restart the controller
to roll back. Older listeners continue to use their existing capacity
preflight and can still provision, subject to any waiting pools that report
demand. They do not earn a turn until upgraded.

## Allocation

- A listener reports demand before generating a GitHub JIT registration, even
  when the pool is out of capacity. The controller compares its target with
  live workers and the pool limit. A positive deficit earns one turn.
- Older eligible demand gets first use of contested capacity. A committed
  provision moves that pool to the back of the line, unless its
  [weight](#pool-weights) allows more in the same turn. Equal wait timestamps
  are ordered by pool ID.
- A pool can use any remaining compatible capacity. A newer request can use
  a placement that leaves older feasible demand serviceable elsewhere.
- After 10 minutes, an older worker that could fit an empty compatible
  placement domain gets headroom there. New workers can still use other
  domains or resources outside that claim. The time threshold starts
  protecting the headroom. The worker can run once earlier claims and live
  reservations, including cleanup, release enough resources.
  With CPU overcommit, load from outside RunnerHub can keep room held for a job that cannot start.
- [Quarantined resources](HOST_HISTORY_MERGE.md) stay reserved even after
  other jobs finish. If that leaves too little room for an older job, it
  won't block smaller jobs on that machine. Once the quarantine clears,
  the older job is protected again. It keeps its place in line unless the
  controller has restarted since.
- Demand expires three minutes after the last report or is withdrawn when
  the listener has no deficit or loses its demand statistics. Wait order is
  rebuilt from fresh reports after a controller restart. The 10-minute wait
  then starts again, so a restart can delay a large job by up to 10 minutes
  more. Host priority ranks compatible placements, and eligible hosts must have
  checked in within the last minute.

The preflight and the worker create both apply this policy. The listener logs
preflight deferrals with the reason returned by the controller. The actual
worker and create command are committed together under the existing admission
lock. The preflight is advisory, so a change before the create can still cause
a retry and cleanup of the JIT registration. Pausing maintenance fences both
preflight and new worker admission.

The 10-second advertised-capacity refresh still reports the per-pool physical
upper bound. On a shared machine only agents that checked in within the last
minute contribute capacity and CPU readings. Workers on silent agents still
count against the machine, and its lowest configured overcommit factor still
applies. Automatic sizing also requires a recent heartbeat from a host that
can fit the proposed size. These checks were tested with simulated heartbeats,
without live GitHub jobs or hardware.

Waiting listeners try again on GitHub deliveries and empty polls.
When capacity rises while every advertised slot has a job, or while there was
no capacity, the listener interrupts the old poll and immediately advertises
the new limit. While GitHub reports jobs assigned
but not running, the listener checks active workers every 10 seconds,
even during a long poll. If it finds fewer active workers than assigned jobs,
it retries admission. Each retry checks
controller ownership, health and admission again. A broker response stops
the preflight. A JIT registration already underway finishes before the SDK
handles the response. Warm capacity alone never starts these retries.
Globally coordinated GitHub advertisement and live throughput and latency
validation remain open work.

RunnerHub does not notify waiting listeners when a worker releases its capacity.
This is a decision for v0.1.0, not a defect: the 10-second retry already bounds
the delay, which is short next to runner startup, and it needs no extra channel
between the controller and the listeners.

## Pool weights

An administrator can give a pool a weight from 1 to 10. The weight is the number
of runners the pool may start in one turn, before it moves to the back of the
line. When two pools always have jobs waiting and compete for the same machines,
weights 3 and 1 start runners in the ratio 3 to 1. The default is 1, and with
every weight at 1 nothing changes.

- Weights are used only while `RUNNERHUB_ADMISSION_FAIRNESS=true`.
- A weight counts runners, not CPU or memory. It does not raise the pool limit,
  and a pool can still use capacity that nobody else needs.
- A large job's 10-minute wait counts once per turn. When a pool with weight 10
  has waited that long, room stays held for its next nine workers without a new
  wait. If they need most of a machine, it can refuse small jobs for that whole
  turn. Keep the weight of such a pool low.
- Every turn ends, so a pool with weight 1 still gets its turn among pools with
  weight 10. It waits longer for it.
- A pool starts a new turn after its demand is satisfied, withdrawn or expired,
  and after a controller restart.

Set it on the dashboard under **Pools → Runners per turn**, or with
`PATCH /api/v1/pools/{id}/resources` and `{"admissionWeight":3}`. Both need the
admin role. `POST /api/v1/pools` without the field keeps the stored weight.

Existing pools need no migration. An older controller ignores the weight. If it
saves the pool, the weight is lost and the pool is back at 1 after the next
upgrade.

## Simulated effect

**These figures are simulated. They were not measured on GitHub or on real
hosts.** The simulation runs the controller's own demand, turn and placement
code on a virtual clock. Job lengths, a 30-second startup, a 10-second cleanup,
a 1-second runner registration and the listeners' 10-second retries are
assumptions. Use the comparison, not the absolute times.

The fleet has one 32-core machine with a Docker agent and a native agent in one
placement domain, and one 6-core machine. Six repositories compete: small
1-CPU jobs (45% of all jobs), 2.5-CPU jobs, 16-CPU jobs, Docker-in-Docker
publishers, native 2.5-CPU jobs and GPU jobs. A seventh asks for 64 CPUs, which
no machine has. All jobs arrive within two minutes. Each row covers 20 random
workloads. Wait is the time from arrival to job start.

| Jobs | Fairness | Wait p50 | Wait p95 | Jobs per hour | Jain index | Slowest repository, mean wait | Registrations discarded per run |
| --- | --- | --- | --- | --- | --- | --- | --- |
| 20 | off | 31 s | 482 s | 50.6 | 0.52 | 467 s | 0.4 |
| 20 | on | 31 s | 482 s | 50.6 | 0.52 | 466 s | 0.1 |
| 50 | off | 374 s | 1645 s | 59.3 | 0.67 | 1488 s | 4.1 |
| 50 | on | 395 s | 1656 s | 59.9 | 0.70 | 1423 s | 0.4 |
| 100 | off | 836 s | 3584 s | 61.1 | 0.68 | 3385 s | 8.3 |
| 100 | on | 1114 s | 3519 s | 64.4 | 0.81 | 2894 s | 0.6 |

The Jain index compares the mean waits of the six repositories: 1.00 means all
waited equally long, 0.17 means one did all the waiting.

In a second scenario, two repositories keep more small jobs queued than the
fleet can run for three hours (one workload):

| Repository | Off: jobs started | Off: first start | On: jobs started | On: first start |
| --- | --- | --- | --- | --- |
| 1 CPU, always queued | 676 | 31 s | 341 | 31 s |
| 2.5 CPU, always queued | 137 | 31 s | 144 | 31 s |
| 16 CPU, 6 jobs | 0 | never | 6 | 709 s |
| Publisher, 12 jobs | 12 | 39 s | 12 | 39 s |
| Native, 12 jobs | 6 | 4825 s | 12 | 424 s |
| GPU, 6 jobs | 6 | 400 s | 6 | 340 s |

What this suggests:

- Fairness prevents starvation. Without it, the 16-CPU jobs never saw 16 free
  cores while small jobs kept arriving.
- It costs small jobs time. They give up turns, and cores stay free while an
  older large job waits for enough of them. The median wait was a third longer
  in the 100-job bursts and barely changed in the smaller ones.
- Under overload it finishes fewer jobs. In the second scenario, completions
  fell from 271.0 to 166.7 jobs per hour because larger jobs got the cores.
- Turn it on when a large or rare job waits far longer than the others. Leave it
  off when one repository, or short waits for small jobs, matter most.

In every simulated run no machine or pool went over its limit, including during
startup and cleanup. The 64-CPU job never ran and never blocked another
repository, and a pool that could be admitted got its worker within 21 seconds.

### How long an older job waits before room is held for it

Free cores are kept for an older, larger job only after it has waited 10
minutes. Before this value, fairness used 30 seconds. **These figures are
simulated too.** They use workloads that are not in the tables above, so the
figures differ from those:

| Hold after | 100 jobs, wait p50 | Wait p95 | Slowest repository, mean wait | Jain index | 16-CPU jobs started in 3 h |
| --- | --- | --- | --- | --- | --- |
| fairness off | 714 s | 3792 s | 3665 s | 0.61 | 1.6 |
| 30 seconds | 1754 s | 4440 s | 3012 s | 0.89 | 18.4 |
| 5 minutes | 1430 s | 4002 s | 3074 s | 0.83 | 17.4 |
| **10 minutes** | 988 s | 3584 s | 3170 s | 0.75 | 16.1 |
| 15 minutes | 823 s | 3521 s | 3299 s | 0.69 | 15.1 |

The burst columns cover 12 workloads. The last column is the average of 8 other
workloads, in which small jobs and 40 16-CPU jobs are queued from the start.

- **Gain:** the median wait of the 100-job burst falls from 1754 to 988
  seconds. It is still longer than the 714 seconds without fairness.
- **Cost:** large jobs wait longer. About 12% fewer 16-CPU jobs start while they
  are always queued. When small jobs keep the fleet full, the first 16-CPU job
  starts after 700 seconds on average instead of 422 (8 workloads with six
  16-CPU jobs). Waits are also less equal
  between repositories, as the lower Jain index shows.
- A large job still cannot wait forever. Once its room is held, it starts when
  the workers that are already there finish. A test checks this limit.

**If you already use fairness**, this changes when you upgrade the controller.
You do not need to change a setting, and there is none to bring back 30 seconds.
Expect small jobs to start sooner. A job that needs most of a machine can wait
about 10 minutes longer before RunnerHub starts to free that machine for it, and
Diagnostics shows other pools waiting for its turn later than before. With
fairness off, nothing changes.

To reproduce the first two tables, which use the 10-minute value:

```sh
go test ./internal/api -run TestAdmissionSimulation -v -args -admission-sim-seeds=20
```

To reproduce the hold-time table (random seeds 1000 to 1011 for the bursts, 1000
to 1007 for the three-hour runs):

```sh
go test ./internal/api -run TestAdmissionHoldTimeTable -v -args -admission-sim-hold-table
```

This prints the rows for fairness off and for 10 minutes. For another row, first
set both `admissionAge` in `internal/scheduler/admission.go` and
`admissionSimProtectAfter` in `internal/api/pool_admission_sim_test.go` to that
value, and change them back afterwards.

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
| `runner_start_retry` | Runners on a matching host [kept failing to start](DIAGNOSTICS.md#runners-keep-failing-to-start). RunnerHub tries again within about a minute. |
| `host_unavailable` | A fresh host would fit, but every such host is draining, disabled for scheduling, outside its availability schedule, in a maintenance window or going to sleep. |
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

RunnerHub can also choose the size of the reserve from recent jobs. This is off
by default; see [Adaptive warm runners](ADAPTIVE_WARM_RUNNERS.md).
