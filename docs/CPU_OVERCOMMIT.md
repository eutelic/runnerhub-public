# CPU overcommit

RunnerHub normally reserves each job's full CPU request, so a 32-core host runs six
5-core jobs even when they use a third of the CPU on average. An admin can set a CPU
overcommit factor on a host so more jobs run at once and share the CPU during bursts.

The factor is off (1) by default. At 1, scheduling and containers behave exactly as
before.

## What it changes

- **Schedulable CPU** becomes physical CPU × factor. 32 cores at 1.25 is 40, which
  fits eight 5-core jobs.
- **Memory, disk, GPUs and pool concurrency stay strict.** If memory already limits the
  host, the factor adds no jobs. See [Enabling it](#enabling-it) to check.
- **Each job keeps its CPU limit** and must still fit the host's physical CPU alone.
- **It is a last resort.** RunnerHub uses free physical CPU on any compatible host
  first, whatever the host priorities, and overcommits only when there is none.
- **Contended jobs share CPU by size.** Jobs started on a host with a factor above 1 get
  a CPU weight of 10 per requested core, never above the system default of 100, so no
  single job outranks the agent or a host service.

The maximum is 2. If every job then peaks together, each gets half its CPU limit and
CPU-bound steps take about twice as long. Beyond that, workflow timeouts would start to
fail jobs that only needed to wait.

## When it pauses itself

Agents report how busy the whole machine was over about the last minute. RunnerHub
limits new jobs to physical CPU, as if the factor were 1, when:

- the machine is at least 85% busy, until it drops below 80%; or
- an online agent on the machine reports no reading. Older agents never report one, and
  a restarted agent needs about 30 seconds.

Physical room stays available in both cases. Running jobs are never stopped. A host that
misses heartbeats for a minute gets no new jobs at all, as before.

The reading comes from `/proc/stat`, so it needs a Linux agent. RunnerHub does not use
load average or pressure (PSI), because both also rise when one job hits its own CPU
limit on an otherwise idle machine. Proxmox hosts never overcommit, because the agent
cannot see the node's CPU use.

The reading lags by up to a minute, so several jobs admitted together can still peak
together. The factor is the hard limit on how bad that gets.

## Several agents on one machine

Agents in one placement domain share one CPU budget. The lowest factor among them
applies, and factors are never multiplied. This includes offline agents until they are
archived. Set the same factor on every agent in the domain. Every online agent must
report CPU use, and the busiest reading counts.

## When not to use it

- **A NAS or other shared host.** File serving, databases and apps compete with the
  extra jobs. Keep the factor at 1.
- **Latency-sensitive or timing-sensitive jobs**, such as benchmarks, emulators and
  tests with tight timeouts. Contention makes them slower and less predictable.
- **Jobs that use all their CPU most of the time.** They only slow each other down.

## Enabling it

1. Upgrade the controller, then the agents.
2. Find the next limit. Compare the jobs that fit by CPU (physical CPU × factor ÷ CPU
   request) with those that fit by memory and disk, and with the pool's max concurrency.
   The lowest one wins. For example, 32 cores and 53 GiB fit six 5-core, 5 GiB jobs at 1
   and eight at 1.25, while memory would fit ten.
3. Raise the pool's max concurrency if it is the lowest.
4. Open **Hosts → Capacity and scheduling settings** on one host that runs only CI, and
   set the factor to 1.25. Leave any NAS at 1.
5. For a week, compare queue delay, job duration, timeouts and failures with the week
   before. Raise the factor in small steps only if durations hold.

Jobs already running when you raise the factor keep the default CPU weight, so they get
more CPU than new ones under contention until they finish.

To stop, set the factor back to 1. Running jobs finish normally, and new ones wait until
reservations fit physical CPU again.

The API equivalent needs an admin key. The value is a percentage from 100 to 200:

```sh
curl -X PUT "$RUNNERHUB_URL/api/v1/hosts/<host-id>/cpu-overcommit" \
  -H "Authorization: Bearer $RUNNERHUB_API_KEY" -H 'Content-Type: application/json' \
  -d '{"cpuOvercommitPercent":125}'
```

Changes are recorded in the audit log. A host that enrolls again as a new host starts at
1, and so does every host after a rollback to a controller without this feature.

## Reading the numbers

`GET /api/v1/hosts`, the MCP host tools and the host card show:

| Field | Meaning |
| --- | --- |
| `accounting.capacity.cpuMillis` | Physical CPU. Unchanged by the factor. |
| `accounting.effectiveCpuMillis` | CPU that placement may reserve right now. |
| `accounting.reserved.cpuMillis` | CPU reserved by jobs. It can exceed physical CPU. |
| `accounting.cpuOvercommitPercent` | The factor that applies to the machine. |
| `accounting.cpuOvercommitState` | `off`, `active`, `saturated` or `no_telemetry`. |
| `cpuOvercommitPercent` | This host's own setting. Absent at the default. |
| `cpuBusyPercent` | The agent's latest reading. |
| `cpuSaturated` | True from 85% busy until use drops below 80%. |

Pool recommendations report `capacity.effectiveCpuMillis`, and admission diagnostics
report it per placement domain.

## Resource recommendations

- CPU growth is still capped by physical CPU. If requests could grow into the
  overcommitted share, the extra jobs would no longer fit.
- CPU decreases are withheld while a compatible host has a factor above 1, because
  contention hides true peaks. Memory recommendations are unaffected. After turning
  overcommit off, reset learning for the pools that used it.

## Estimated effect

This is a simulation, not a measurement. It runs the real placement code on a synthetic
week shaped like production: 1431 jobs, 5 cores each, 31% average CPU use, one 32-core
host with a factor and one 6-core host without. Burst sizes, job lengths and the 60-second
startup time are assumptions, chosen so that factor 1 lands near the observed queue delay
(p50 79s, p95 1035s). The ranges cover two such workloads.

| Factor | Queue p50 | Queue p95 | Jobs at once, both hosts |
| --- | --- | --- | --- |
| 1 | 64s | 982–1040s | 7 |
| 1.25 | 63s | 704–716s | 9 |
| 1.5 | 63s | 605–625s | 10 |
| 2 | 62s | 427–439s | 13 |

The median barely moves because most jobs already start at once and only wait for
startup. The estimate assumes that neither memory nor pool concurrency is the limit. It
also assumes jobs peak independently, so it shows almost no slowdown (p95 1.03–1.06×). Jobs from one workflow
often peak together, so expect more.

Reproduce it with:

```sh
go test ./internal/scheduler -run TestCPUOvercommitQueueDelayEstimate -v
```
