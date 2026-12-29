# Failure tests

These tests check that RunnerHub recovers when a listener, control plane, host or runner stops at a bad moment.

```bash
go test -tags failuretest ./tests/failure -count=1 -parallel 4
```

They take just over a minute, plus the build, because one test waits for the one-minute lease on a host command. They need no Docker or GitHub access. Add `-run TestName -v` for one scenario. CI runs them when the control plane or the listener changes.

### Soak

`TestRandomRestartSoak` runs jobs while the control plane, agents and listener restart in random order, hosts lose power, messages arrive twice and one in 50 replies from GitHub is lost. It only runs when `RUNNERHUB_SOAK_JOBS` is set, so the command above skips it. The `restart-soak` workflow runs it every night on `main`, or by hand on any branch.

```bash
RUNNERHUB_SOAK_JOBS=1000 go test -tags failuretest ./tests/failure -run TestRandomRestartSoak -v -count=1 -timeout 60m
```

It prints its seed. `RUNNERHUB_SOAK_SEED` repeats the same choices, but not the exact timing. The last lines show the database size, goroutines and open files.

## What is real

Each test runs the real scale-set listener binary, control-plane API, SQLite database, reconciler and agent client. GitHub is a local fake that keeps each message until it is deleted and gives each job to one runner. The container runtime is also a fake.

| Scenario | Test |
| --- | --- |
| Queue token expires during polling, acquisition and acknowledgement, with transient 503s | `TestPickupAfterBrokerRetries` |
| GitHub offers the same job again after cancelling its first assignment | `TestPickupAfterRequeueBeforeStart` |
| A host returns while the listener is polling with zero capacity | `TestPickupAfterZeroCapacityPoll` |
| A runner dies during a long poll before starting its assigned job | `TestPickupAfterRunnerDiesDuringLongPoll` |
| GitHub assigns a job without sending any message | `TestPickupAfterSilentAssignment` |
| Acquisition succeeds but the assignment message or its counts are missing | `TestPickupAfterIncompleteAssignment` |
| Listener restarts or is killed with jobs queued | `TestListenerRestartWithQueuedJobs` |
| Listener is down while running jobs finish | `TestListenerRestartWhileJobsFinish` |
| Listener is killed while requesting a runner | `TestListenerKilledDuringAdmission` |
| Control plane restarts with jobs running | `TestControlPlaneRestartWithRunningJobs` |
| Control plane is down longer than the host-lost threshold | `TestControlPlaneDownLongerThanHostLostThreshold` |
| Host dies with jobs queued and running, then returns | `TestHostLossAndRecovery` |
| Host never returns | `TestHostLostPastThreshold` |
| Host dies before its runner takes a job, then returns | `TestHostLossBeforeAssignment` |
| Agent loses its connection while jobs keep running | `TestAgentPartitionKeepsJobs` |
| Runner exits before it takes a job | `TestRunnerDiesBeforeAssignment` |
| Job runs before the host reports the container | `TestJobRunsBeforeCreateIsReported` |
| Agent stops before it reports the container, and the job finishes | `TestAgentLostBeforeCreateIsReported` |
| GitHub delivers every message twice | `TestDuplicateMessages` |
| Job is cancelled between the offer and acquisition | `TestCancelBetweenOfferAndAcquire` |
| Job is cancelled while queued | `TestCancelWhileQueued` |
| Job is cancelled after its runner was requested | `TestCancelAfterRunnerRequested` |
| Job is assigned to an idle runner that is being removed | `TestJobAssignedDuringScaleDown` |
| Job runs and ends on an idle runner just before it is removed, also if the listener is killed then | `TestJobEndsDuringScaleDown` |
| Listener is killed while removing an idle runner | `TestListenerKilledDuringScaleDown` |
| Listener is killed after GitHub creates a runner, before the reply | `TestListenerKilledBeforeRunnerReply` |

Tests where every host returns also check that no containers, registrations, active workers or messages are left, and that no job started twice.

## Jobs waiting during a long poll

The listener checks capacity every 10 seconds. If a host becomes available while a poll advertises zero capacity, the listener interrupts that poll and asks again with the new capacity. It keeps the session and the last message ID. While GitHub reports an assignment that hasn't started, the listener also checks for workers that disappeared every 10 seconds. It requests a replacement only after RunnerHub confirms a shortage and admission succeeds.

The host-return and runner-exit tests hold a poll open for up to 50 seconds. They use a fake GitHub service and a fake container runtime. Live GitHub timing and real hardware were not tested.

## Missing job counts

A job can stay queued even though the listener says ready. The listener now checks the scale set's counts on the first empty poll after a minute without new counts. It checks sooner if a message has no counts or if an offer is followed by an empty poll. Lookups for a pool are at least 30 seconds apart, with a 10-second timeout. An idle pool makes about one every two minutes. GitHub server errors can be retried within that timeout. Only assigned jobs count toward the worker target. An available job still needs GitHub to offer or assign it.

The tests use a fake that returns up-to-date statistics when asked for a scale set by ID. We haven't confirmed this with live GitHub. If the lookup fails or returns no counts, the listener keeps polling and retries the lookup automatically.

## Host lost before a job starts

If a host dies after RunnerHub started a runner on it but before that runner takes a job, the job starts on another host after about 10 minutes. RunnerHub first [removes the runner from GitHub](HOST_HISTORY_MERGE.md#runners-that-never-took-a-job). If GitHub doesn't confirm that, the job waits until the host counts as lost, 2 hours by default. The job runs sooner if the host comes back.

## Interrupted runner requests

GitHub can create a runner whose ID and credentials never reach the listener: because the listener stops, a new message interrupts the request, or the reply is lost. The runner then stays offline on GitHub.

The listener writes down each runner's name before it asks GitHub, and removes that note before it passes the credentials on. A note that remains therefore belongs to a runner that never started. When the note is 30 minutes old, the listener looks the name up, at most once a minute, and removes the runner if its name and scale set match exactly. If that fails, it tries the other notes first and this one again later, without holding up jobs. It never touches a runner without such a note. That includes runners left behind before this version, or if the listener's state directory was lost.

GitHub removes the rest itself. Its documentation says that an ephemeral runner is [removed automatically if it has not connected for more than one day](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/remove-runners). RunnerHub's runners are ephemeral. This was not tested.

## What these tests don't show

- GitHub's real behaviour. The fake frees an unused session after 10 seconds. GitHub's own delay was not measured. Tests also trigger session expiry and lost-runner failures directly, and backdate a lost host's last contact and the control plane's listening time instead of waiting for hours.
- What GitHub does with an offered job that its acquire reply leaves out. The fake leaves out cancelled and already acquired jobs. GitHub documents neither the reason nor whether such a job is offered again, and an [open question about it](https://github.com/actions/scaleset/issues/107) has no answer. RunnerHub asks twice, logs "GitHub did not confirm some offered jobs" and continues. GitHub's own listeners ask once and continue. If a job stays queued after that warning, cancel and re-run it. GitHub.com can also assign jobs without offering them first, which skips this step.
- Whether GitHub refuses to delete a runner that has been given a job but has not started it. The fake refuses. RunnerHub only asks when GitHub reports the runner offline and not busy and its host has been silent for 10 minutes.
- Whether real GitHub finds a runner by name the way the fake does. See [Interrupted runner requests](#interrupted-runner-requests).
- The listener's managed mode, which reads its pools from the control plane. The tests use the single-pool mode, with the same message handling.
- The `runnerhubd` process itself. The control plane restarts inside the test, with the same database and all connections dropped.

## Drill on the dev instance

`scripts/dev_failure_drill.py` breaks one part of the isolated [dev instance](DEV_INSTANCE.md) around jobs on real GitHub, Docker and containers. It needs a private tester repository connected to that instance, and a `gh` login with admin access to it, to list its runners.

```bash
python3 scripts/dev_failure_drill.py listener-queued OWNER/REPO           # check only
python3 scripts/dev_failure_drill.py listener-queued OWNER/REPO --apply   # dispatch and run it
```

The first three scenarios use the bundled smoke workflow. The others need a longer job: copy `tests/fixtures/runnerhub-drill.yml` unchanged to `.github/workflows/runnerhub-drill.yml` on the tester's default branch.

| Scenario | What happens | Jobs |
| --- | --- | --- |
| `listener-queued` | The listener is down for 60 seconds while a job is queued | smoke |
| `listener-running` | The listener is killed once a runner exists for the job | smoke |
| `host-queued` | The host's agent is down for 60 seconds while a job is queued | smoke |
| `burst` | Many jobs are dispatched at once | 12 of 5 seconds |
| `cancel` | The run is cancelled with some jobs running and others queued | 12 of 120 seconds |
| `control-running` | The control plane is down for 60 seconds with jobs running and queued | 12 of 45 seconds |
| `agent-running` | The host's agent is killed for 60 seconds in the middle of a job | 1 of 150 seconds |
| `host-lost` | The agent and the job's runner are killed together, and only the agent returns, after 60 seconds | 1 of 600 seconds |

`--hold` changes how long the part is down. `--jobs`, `--max-parallel` and `--job-seconds` change the load of the last five. If no job queues in `cancel` or `control-running`, add jobs until they exceed the pool's capacity.

The agent in `host-lost` returns long before RunnerHub counts its host as lost (2 hours by default), so RunnerHub's host-lost handling is not exercised. The drill covers a job whose runner dies and whose agent is briefly away.

A drill passes when:

- every job succeeds on its own runner. In `cancel`, jobs must be cancelled or have succeeded, and in `host-lost` GitHub must fail the job;
- RunnerHub has one worker record for each job that got a runner, and recorded each success;
- every worker created during the drill, including one that never got a job, is deleted and removed from GitHub, and its host confirmed the removal. A worker given up before it had a container or a job has nothing to confirm;
- every worker is registered with the tester repository, so that its runner can be checked there;
- no runner container is left, and the repository lists no runner that it didn't list before the dispatch.

A drill is `INCOMPLETE` (exit status 3) if nothing failed but the jobs never reached the state the scenario is about: for example, no job was still queued while the control plane was down. It is not a pass. A job counts as queued only while GitHub names no runner for it. `queuedWithRunner` in the result lists the jobs that GitHub showed as `queued` with a runner name.

After the run, the drill waits for cleanup and recorded job results. In `host-lost` this can take over 20 minutes, because RunnerHub doubles the delay between its attempts to remove the runner from GitHub.

It prints one `DRILL_RESULT` line with the verdict, each problem, the queue-to-start times and how long cleanup took. `--out FILE` also saves the result, the GitHub jobs and the worker records. Always use it: a closed terminal loses the printed line.

A record that the drill cannot read, or an interrupt, is a problem in the result, so the verdict is `fail`. After an interrupt the drill reads nothing more, cancels its run if it uses the longer workflow, writes the result and stops. Until it finishes, the `--out` file holds `fail`, so a killed drill cannot leave an earlier pass behind. A killed drill (`SIGKILL`, power loss) prints nothing.

The drill reads the whole worker history, up to the API's largest offset of 100,000, and up to 10,000 jobs or runners. Past a limit it reports a problem instead of judging part of the list.

The script stops or kills only the control, listener or agent container inside `runnerhub-dev-docker`, and in `host-lost` the one runner container whose name GitHub gives for the drill's job. It refuses to run unless that instance has the dev label and its own Docker daemon, exactly one target matches the expected name, Compose labels and image, and the instance is idle. It holds the instance's lock, so a scheduled `update` skips its turn. It restarts the container even if it is interrupted with Ctrl+C, SIGTERM or a closed SSH session (SIGHUP, unless run under `nohup`), and retries once. It uses `docker restart`, which waits for a stop that is still under way, and checks that the container runs. Only the first interrupt stops the drill. Later ones are ignored, so they cannot cut the restart short; if the first one arrives during the restart, the drill restarts again. Before it stops anything it prints the exact command that restarts the container, in case the script is killed or both attempts fail. If a drill with the longer workflow fails or is interrupted, it cancels its run.

### Live results

None yet. On 2026-12-23 the dev instance had no GitHub App and no connected repository, so every scenario stopped at its check. Record each live run here with its date, commit, run link and `DRILL_RESULT` numbers.
