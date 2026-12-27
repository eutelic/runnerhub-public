# Adaptive warm runners

A [warm runner](ADMISSION_FAIRNESS.md#warm-ephemeral-runners) waits idle so that the
next job starts without a cold start. `minIdle` keeps a fixed number of them. With the
adaptive policy, RunnerHub picks the number from recent jobs, between zero and a maximum
that you set.

The policy is off by default and set per pool. It has been tested with fake clocks and a
simulation, **not yet with real GitHub jobs or real hosts**. Try it on one busy pool and
compare the figures below before and after.

## Turning it on and off

An admin sets the **adaptive maximum** next to the pool's minimum idle in the dashboard,
or `adaptiveWarmMax` with `PATCH /api/v1/pools/{id}/resources`:

- `0` (default): off. `minIdle` is a fixed reserve, as before.
- `1` or `2`: the policy keeps between zero and this many idle runners, and never more
  than the pool's concurrency limit. It cannot be below `minIdle`.

While the policy is on, `minIdle` applies only when there is too little data. The policy
can go below it, down to zero. To roll back, set `adaptiveWarmMax` and `minIdle` to `0`:
unused warm runners are then retired. Upgrade the controller before the listener. An older
listener follows a drop to zero, but only leaves a drop from two to one to idle rotation.

When a repository [moves between shared and dedicated pools](SHARED_POOLS.md), the maximum
is not carried over: a new pool starts with `0`, as for `minIdle`. The preview says so and you
must confirm it. An existing pool keeps its own maximum.

## How it decides

The policy uses the worker records behind the [latency report](MCP.md#queue-to-start-latency):

- **Arrivals:** when jobs that started in the last hour reached the pool. A job counts
  once it has started, so the policy learns of a cold job one cold start late. A job with only
  an estimated start and no arrival time does not count.
- **Cold start:** the median time from creating a runner until it was usable, over seven
  days. An estimated job start is too early to measure it, so it is not used.

Jobs that arrive within one cold start of each other form a burst, because a used runner
cannot be replaced in time for them. The first warm runner is worth keeping if a burst comes
at least once every 20 cold starts. The second needs bursts of two or more jobs that often.
With a 60 second cold start that is every 20 minutes. In other words, the policy adds a runner
if it expects at most about 20 idle minutes for each minute of waiting saved. The interval for
adding one is never longer than 30 minutes. Keeping a runner is allowed to cost more, as
described next.

To avoid thrashing:

- A runner is kept until the interval is 1.5 times that limit for five minutes. With a 60
  second cold start, that is up to about 30 idle minutes for each minute saved, plus the five
  minutes. After the last job, it goes after 35 minutes with a 60 second cold start and after 50 minutes at most.
- The target rises only if it has not changed for two minutes.

It drops to zero at once during maintenance, while a compatible host is draining, while
another pool waits for the same machine, and when no compatible host is awake. It can rise
again two minutes after that ends. The listener carries out a change on its next poll of
GitHub, which can take a minute or more, and never removes a runner that has a job.

If GitHub [refuses the pool's runner version](DIAGNOSTICS.md#workers-exit-at-once-because-the-runner-version-is-too-old), the target stays but no new
warm runner starts, except the one that tests the version again every 30 minutes.

An adaptive warm runner is admitted like a fixed one: it counts toward the pool's
[weight](ADMISSION_FAIRNESS.md#pool-weights) and gets no room that is kept for a larger job.

With fewer than 10 jobs or 5 measured cold starts in seven days, the policy does not guess.
It uses `minIdle`. A pool that hardly runs jobs therefore returns to `minIdle`; leave that at
zero if you do not want a runner there.

The hysteresis is kept in memory. After a controller restart, a pool continues from the
unused warm runners it already has, so a restart adds none. Until the job history has been
read, those runners stay and only `minIdle` is topped up.

## Hosts that sleep

If a host uses [idle sleep](SELF_HOSTING.md#putting-idle-hosts-to-sleep), the current target decides, not `minIdle`. A
warm runner on the host, or one that is still missing, keeps it awake. The host's card then
says why. Once jobs stop, the target drops to zero, the listener removes the idle runner and
the host's idle time starts. While every compatible host sleeps, the target stays zero, and a
missing warm runner does not wake a host. Queued jobs do.

The host also stays awake if the job history has not been read in the last 3 minutes, for example
just after a controller restart. With too little data the target is `minIdle`, so a `minIdle` above zero then keeps a host awake.

## What you can see

The Pools page and `GET /api/v1/pools/{id}/recommendation` show, for pools with a reserve:

- `capacity`: `readyIdleWorkers`, `provisioningWorkers`, `busyWorkers`, and the host
  resources held by idle runners in `readyIdleReserved`.
- `warmStatus.adaptive`: the target, the maximum, and the `reason` with the figures behind it.
  `mode` is `adaptive`, `static` (too little data) or `suppressed`. Pool health has this too.
- `warmUsage`, for the last 24 hours:
  - `servedWarm`: jobs that found a registered runner when they arrived.
  - `servedCold`: jobs whose runner was not ready yet.
  - `servedUnknown`: jobs without the timestamps to tell.
  - `idleRunnerMinutes`: how long runners were registered without a job. This includes runners
    whose job was cancelled before they were ready, because they then act as warm runners.
  - `estimatedSecondsSaved`: `servedWarm` times the median cold start. This is an estimate, not
    a measurement.

GitHub decides which runner gets a job, and its clock can differ from RunnerHub's by a few
seconds, so treat single starts with care.

## Simulated comparison

**These figures come from a simulation, not from real runs.** It uses the real decision code
with made-up jobs over seven days: cold starts of 35 to 60 seconds, jobs of 2 to 6 minutes, a
limit of 8 runners, a listener poll every 50 seconds and `minIdle` 0 for the adaptive pool.
"Steady" is one job every 5 minutes on average, "bursty" is 2 to 5 jobs within 20 seconds every
20 minutes on average, and "quiet" is one job every 3 hours on average. Capacity waits, GitHub
delays and other pools are left out.

<!-- simulated results: begin -->
| Arrivals | Reserve | Jobs | p50 wait | p95 wait | Served warm | Idle runner-minutes per day |
| --- | --- | ---: | ---: | ---: | ---: | ---: |
| steady | 0 | 2008 | 50 s | 61 s | 0% | 0 |
| steady | 1 | 2008 | 2 s | 34 s | 85% | 1229 |
| steady | 2 | 2008 | 2 s | 2 s | 99% | 2650 |
| steady | adaptive (0 to 2) | 2008 | 2 s | 31 s | 87% | 1378 |
| bursty | 0 | 1680 | 50 s | 61 s | 0% | 0 |
| bursty | 1 | 1680 | 40 s | 54 s | 27% | 1345 |
| bursty | 2 | 1680 | 2 s | 49 s | 55% | 2702 |
| bursty | adaptive (0 to 2) | 1680 | 45 s | 60 s | 22% | 970 |
| quiet | 0 | 59 | 51 s | 62 s | 0% | 0 |
| quiet | 1 | 59 | 2 s | 11 s | 95% | 1400 |
| quiet | 2 | 59 | 2 s | 2 s | 100% | 2804 |
| quiet | adaptive (0 to 2) | 59 | 50 s | 62 s | 0% | 2 |
<!-- simulated results: end -->

What this suggests:

- **Steady jobs:** adaptive does about the same as a fixed reserve of one.
- **Bursts:** a small reserve helps only the first jobs of a burst. Adaptive barely changes p95
  here. If bursts matter more than idle time, use a fixed `minIdle` of 2.
- **Quiet pools:** adaptive costs almost nothing and also saves almost nothing. A fixed runner
  is faster but idles nearly all day.

`go test ./internal/warm` checks this table against the simulation.
