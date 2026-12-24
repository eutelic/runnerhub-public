# Failure tests

These tests check that RunnerHub recovers when a listener, control plane, host or runner stops at a bad moment.

```bash
go test -tags failuretest ./tests/failure -count=1 -parallel 4
```

They take just over a minute, plus the build, because one test waits for the one-minute lease on a host command. They need no Docker or GitHub access. Add `-run TestName -v` for one scenario. CI runs them when the control plane or the listener changes.

## What is real

Each test runs the real scale-set listener binary, control-plane API, SQLite database, reconciler and agent client. GitHub is a local fake that keeps each message until it is deleted and gives each job to one runner. The container runtime is also a fake.

| Scenario | Test |
| --- | --- |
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
| Listener is killed while removing an idle runner | `TestListenerKilledDuringScaleDown` |

Tests where every host returns also check that no containers, registrations, active workers or messages are left, and that no job started twice.

## Host lost before a job starts

If a host dies after RunnerHub started a runner on it but before that runner takes a job, the job starts on another host after about 10 minutes. RunnerHub first [removes the runner from GitHub](HOST_HISTORY_MERGE.md#runners-that-never-took-a-job). If GitHub doesn't confirm that, the job waits until the host counts as lost, 2 hours by default. The job runs sooner if the host comes back.

## What these tests don't show

- GitHub's real behaviour. Tests trigger session expiry and lost-runner failures directly, and backdate a lost host's last contact and the control plane's listening time instead of waiting for hours.
- What GitHub does with an offered job that its acquire reply leaves out. The fake leaves out cancelled and already acquired jobs. GitHub documents neither the reason nor whether such a job is offered again, and an [open question about it](https://github.com/actions/scaleset/issues/107) has no answer. RunnerHub asks twice, logs "GitHub did not confirm some offered jobs" and continues. GitHub's own listeners ask once and continue. If a job stays queued after that warning, cancel and re-run it. GitHub.com can also assign jobs without offering them first, which skips this step.
- Whether GitHub refuses to delete a runner that has been given a job but has not started it. The fake refuses. RunnerHub only asks when GitHub reports the runner offline and not busy and its host has been silent for 10 minutes.
- Runner registrations orphaned when the listener dies between GitHub creating one and the listener receiving it.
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

A drill is `INCOMPLETE` (exit status 3) if nothing failed but the jobs never reached the state the scenario is about: for example, no job was still queued while the control plane was down. It is not a pass.

After the run, the drill waits for cleanup and recorded job results. In `host-lost` this can take over 20 minutes, because RunnerHub doubles the delay between its attempts to remove the runner from GitHub.

It prints one `DRILL_RESULT` line with the verdict, each problem, the queue-to-start times and how long cleanup took. `--out FILE` also saves the GitHub jobs and worker records.

The script stops or kills only the control, listener or agent container inside `runnerhub-dev-docker`, and in `host-lost` the one runner container whose name GitHub gives for the drill's job. It refuses to run unless that instance has the dev label and its own Docker daemon, exactly one target matches the expected name, Compose labels and image, and the instance is idle. It holds the instance's lock, so a scheduled `update` skips its turn. It starts the container again even if it is interrupted with Ctrl+C, SIGTERM or a closed SSH session (SIGHUP, unless run under `nohup`), and retries once. Before it stops anything it prints the exact command that starts the container again, in case the script is killed or both attempts fail. If a drill with the longer workflow fails or is interrupted, it cancels its run.

### Live results

None yet. On 2026-12-23 the dev instance had no GitHub App and no connected repository, so every scenario stopped at its check. Record each live run here with its date, commit, run link and `DRILL_RESULT` numbers.
