# Infrastructure retries

When a host goes offline or a worker disappears in the middle of a job, GitHub marks the job as failed, and someone has to click **Re-run**. RunnerHub can do that for you. This is off by default. In `dry-run` mode it only records what it would re-run. In `retry` mode it re-runs the job once, in repositories you list.

This is separate from [stuck-job retries](STUCK_JOB_RETRIES.md), which handle jobs that never started.

> [!WARNING]
> **A re-run starts the job again from its first step.** If the job was part-way through a deploy, publish, migration or release when it was lost, everything it had already done happens a second time. RunnerHub can't tell which steps are safe to repeat. That is why you have to list each repository. Don't list one whose jobs can't safely run twice.

## What counts as lost

RunnerHub needs its own record that it lost the worker while a job was running on it:

| Evidence | Meaning |
| --- | --- |
| Host offline | RunnerHub had been listening for at least a minute and heard nothing from the host in that time: no heartbeat, and no report about any worker on it. A failed inspection counts as a report, and so does a sign that an inspection is still running. This counts only while the host stays silent; see [If the host comes back](#if-the-host-comes-back). |
| Worker gone | The host reported that the container or VM no longer exists, before the job had a result. |
| Worker can't be inspected | The host failed to inspect the worker 8 times in a row, so RunnerHub removed it. |
| Forced agent update | An administrator forced an agent update, which removed the worker. |

A native runner or microVM that stops after its agent was restarted isn't evidence. The new agent can't see how it ended, and the job may have caused it, for example by using up the memory.

### If the host comes back

RunnerHub can't tell a job that was cut off by the outage from one that survived it and then failed by itself. So once it has heard from the host again, it re-runs the job only with proof that the worker was already gone: the host reports that the container or VM no longer exists, no inspection after the outage was recorded still found it, and the job had no result yet. RunnerHub waits 2 minutes for that report, then skips the job.

**In practice, most jobs on a host that comes back are skipped**, including most jobs lost to a reboot. After a reboot the stopped container is usually still there, which looks the same as a crash. The feature mainly helps when the host stays offline until the re-run is sent.

RunnerHub checks this first, and again right before it sends a re-run. After RunnerHub itself restarts or was suspended, it waits at least a minute before it treats a host as silent, so that agents can reconnect. If the host was archived or removed, RunnerHub can't tell whether it came back, so it skips the job.

### What GitHub must show

GitHub must then agree. RunnerHub reads the run and re-runs the job only if all of these are true:

- the job is in the run's current attempt, and its runner is the lost worker;
- the job failed after the worker was lost, and GitHub shows a step that was cut off;
- the whole run has finished as failed. GitHub can't re-run a job before that.

It reads the run a second time, and then its own records, just before it acts. It then [re-runs that job](https://docs.github.com/en/rest/actions/workflow-runs#re-run-a-job-from-a-workflow-run). GitHub also re-runs the jobs that depend on it.

## When it doesn't act

- One of the job's own steps failed or timed out.
- The job or the run was cancelled. GitHub doesn't say whether a person, a timeout or a lost runner caused it.
- RunnerHub knows that the worker ran out of its memory limit, or that the runner exited normally.
- The host came back, and nothing proves that the worker was already gone by then.
- Someone already re-ran the run, or RunnerHub already acted on it, including through the stuck-job watchdog.
- The job failed more than 2 hours ago, or GitHub didn't finish the run within 6 hours of the loss.
- A GitHub read failed. RunnerHub records that and checks again about 2 minutes later.
- Anything else is unclear, such as a missing timestamp.

## Limits

These are stored in the database, so a restart doesn't reset them.

| Limit | Value |
| --- | --- |
| Re-runs of one workflow run | 1, whichever job was lost |
| Re-runs in one repository | 2 per hour |
| All re-runs | 4 per hour |

**If one outage takes several jobs of the same run, only one of them is re-run.** The re-run starts a new attempt, and RunnerHub never acts on an attempt it started. Re-run the others yourself.

RunnerHub records a re-run before it sends the request, and never repeats a request whose outcome is unknown, such as a timeout or a `5xx` response. If RunnerHub stops at that moment, the audit log tells you to check the run yourself.

## Other risks

- **A re-run uses the original commit.** It can finish after a newer run.
- **The pool may still be short of hosts.** The re-run then waits in GitHub's queue like any other job.
- **A host that is offline may still be running the job.** Silence doesn't prove that the old process stopped. The job can continue next to its re-run, for example when only the network failed. A host that slept in the middle of a job can also be woken by the re-run: with [automatic wake](SELF_HOSTING.md#waking-a-host-automatically), the queued job wakes the host, and the old job may resume next to its re-run.
- **A failure during the silence can be missed.** If the host stays offline, or comes back and finds the worker gone, RunnerHub can't know whether the job had already failed by itself, for example by using up the memory.
- **A missing container counts as proof, whoever removed it.** If the host comes back, the job's container crashes by itself, and something outside RunnerHub removes it before RunnerHub's first inspection, the job can be re-run. The TrueNAS provider also reports a worker as gone after any error that contains "not found".
- **An agent that restarts while its runtime hangs counts as silent.** An agent that was already running still reports failed inspections and says which ones haven't ended, so its host isn't treated as offline when Docker hangs. But a restarted agent can't report anything until its runtime answers. A job that fails by itself in that time could be re-run. This was tested with a simulated runtime, not with a real hung Docker daemon.
- **A host that comes back under another identity isn't recognized.** A machine that enrolls again gets a new host ID, so the old host stays silent for good. A job that survived and later fails by itself could then be re-run. The same can happen after you revoke a host's credentials, because its agent can no longer report.
- **Rolling back RunnerHub loses evidence.** An older version drops the times at which a worker was last seen and its host last reported on it when it updates that worker. After you upgrade again, RunnerHub may treat such a worker as lost although its host had reported it. Set the mode to `off` before you roll back, and turn it on again when the jobs that were running have finished.

## Turning it on

First set `RUNNERHUB_INFRA_RETRY=dry-run` in `.env` and run `docker compose ... up -d`. Dry-run covers every repository and needs no new permission. Compare the `would_rerun` events in Diagnostics with jobs that were really lost.

To allow re-runs, open the GitHub App's settings on GitHub, change the repository permission **Actions** to **Read and write**, and approve the change on each installation. RunnerHub doesn't ask for this by default. An App's permissions apply to every repository it's installed on, but for each re-run RunnerHub uses a token limited to Actions on that one repository.

Then list the repositories, separated by commas. Wildcards aren't accepted:

```bash
RUNNERHUB_INFRA_RETRY=retry
RUNNERHUB_INFRA_RETRY_REPOSITORIES=your-org/test-repo
```

To stop, set the mode to `dry-run` or `off`. In the TrueNAS catalog app, add the variables under **Additional Environment Variables**.

## Reading the events

The **Diagnostics** page lists recent decisions, and `GET /api/v1/infra-retries` returns them. They are also in the audit log, with these actions:

- `infra_retry_decision`: `waiting` and `skipped` give the reason, and `would_rerun` is what dry-run mode would have done. `waiting` is recorded once per cause for each lost job. For GitHub errors the cause is the kind of error, such as `4xx` or `5xx`, so repeated errors of one kind add one event.
- `infra_retry_rerun`: `sending`, then the result. `rerun_requested` means GitHub accepted it, `rejected` means GitHub refused, and `unknown` means you should check the run.

If RunnerHub's checks are delayed by more than 45 seconds several times in a row, or the system clock is set back before them, a `scan` event with the result `delayed` says which it was, and that offline hosts aren't being treated as lost. This is recorded at most once every 6 hours. Check whether RunnerHub is overloaded or often suspended, or whether its clock is synchronized.

Like stuck-job retries, these don't send [alert notifications](SELF_HOSTING.md#alert-notifications). The offline host does.
