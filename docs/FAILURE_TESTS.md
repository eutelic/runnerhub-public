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
| Host dies before its runner takes a job | `TestHostLossBeforeAssignment` |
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

## Known gap: host lost before a job starts

If a host dies after RunnerHub started a runner on it but before that runner takes a job, the lost runner still counts towards the queued job. RunnerHub does not start another one, even if a second host is free, until the host has been gone for `RUNNERHUB_HOST_LOST_AFTER` while the control plane was [listening](HOST_HISTORY_MERGE.md#time-the-control-plane-was-not-listening). The default is 2 hours and the minimum is 10 minutes. A shorter value recovers sooner, but gives up earlier on workers of a host that only lost its connection. The job runs sooner if the host comes back.

## What these tests don't show

- GitHub's real behaviour. Tests trigger session expiry and lost-runner failures directly, and backdate a lost host's last contact and the control plane's listening time instead of waiting for hours.
- What GitHub does with an offered job that its acquire reply leaves out. The fake leaves out cancelled and already acquired jobs. GitHub documents neither the reason nor whether such a job is offered again, and an [open question about it](https://github.com/actions/scaleset/issues/107) has no answer. RunnerHub asks twice, logs "GitHub did not confirm some offered jobs" and continues. GitHub's own listeners ask once and continue. If a job stays queued after that warning, cancel and re-run it. GitHub.com can also assign jobs without offering them first, which skips this step.
- Runner registrations orphaned when the listener dies between GitHub creating one and the listener receiving it.
- The listener's managed mode, which reads its pools from the control plane. The tests use the single-pool mode, with the same message handling.
- The `runnerhubd` process itself. The control plane restarts inside the test, with the same database and all connections dropped.

## Drill on the dev instance

`scripts/dev_failure_drill.py` repeats three scenarios with real GitHub, Docker and containers on the isolated [dev instance](DEV_INSTANCE.md). It needs a private tester repository connected to that instance, with the bundled smoke workflow.

```bash
python3 scripts/dev_failure_drill.py listener-queued OWNER/REPO           # check only
python3 scripts/dev_failure_drill.py listener-queued OWNER/REPO --apply   # dispatch one job and run it
```

| Scenario | What happens |
| --- | --- |
| `listener-queued` | The listener is down for 60 seconds while a job is queued |
| `listener-running` | The listener is killed once a runner exists for the job |
| `host-queued` | The host's agent is down for 60 seconds while a job is queued |

A drill passes when the same job succeeds on a runner of the dev instance and all runner containers are removed. Each takes about 2 to 5 minutes. The smoke job is too short to lose a host in the middle of it, so only the Go tests cover that.

The script changes only the listener or agent container inside `runnerhub-dev-docker`. It refuses to run unless that container has the dev instance's label and its own Docker daemon, exactly one target matches the expected name, Compose labels and image, and the instance is idle. It holds the instance's lock, so a scheduled `update` skips its turn. It starts the container again even if it is interrupted with Ctrl+C, and retries once. Before it stops anything it prints the exact command that starts the container again, in case the script is killed or both attempts fail.
