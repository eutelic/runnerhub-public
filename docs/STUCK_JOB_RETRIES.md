# Stuck-job retries

The stuck-job watchdog finds queued GitHub jobs that no runner picks up (see [Detecting jobs that never get picked up](SELF_HOSTING.md#detecting-jobs-that-never-get-picked-up)). By default it is off. In `dry-run` mode it only reports. In `retry` mode it also tries to get the job running, within strict limits.

For jobs that did start and then failed because their host or worker was lost, see [Infrastructure retries](INFRASTRUCTURE_RETRIES.md).

## What it does

1. **Refresh the listener session.** RunnerHub closes the pool's GitHub message session and opens a new one. The new session reports the pool's assigned jobs again, and RunnerHub starts any missing runners. This doesn't touch your workflow, and running jobs continue. It works for any pool and needs no extra permission.
2. **Cancel and re-run the workflow run.** This is the last resort. It happens only if the job is still queued 10 minutes after a confirmed new session, and only in repositories you list.

If neither step is safe, RunnerHub records the reason and leaves the job alone.

### Why cancel and re-run the whole run

GitHub has no API to put one queued job back in the queue:

- A queued job [stays queued until a matching runner comes online](https://docs.github.com/en/actions/reference/runners/self-hosted-runners), and fails after 24 hours.
- [Cancel](https://docs.github.com/en/rest/actions/workflow-runs#cancel-a-workflow-run) applies to a whole run. GitHub answers `202` before the run has stopped, or `409` if it can't be cancelled.
- [Re-run](https://docs.github.com/en/rest/actions/workflow-runs#re-run-a-workflow) starts a new attempt with [the original commit and the original actor's privileges](https://docs.github.com/en/actions/how-tos/manage-workflow-runs/re-run-workflows-and-jobs).

RunnerHub therefore cancels the run, waits until GitHub shows it as cancelled, checks that no job ever reached a runner, and then re-runs it.

## When it never acts

Neither step happens when:

- the pool is at its limit, no host has room, or the scheduler reports an ordinary wait;
- maintenance has paused new workers;
- the pool has room only because of a host that RunnerHub [woke](SELF_HOSTING.md#waking-a-sleeping-host) less than 10 minutes ago;
- the only sign that the job is stuck is an idle runner that slept with such a host. For 10 minutes after the wake, the watchdog ignores runners at least 5 minutes old that were waiting for a job since before it, so it judges the pool by its remaining room;
- the listener isn't ready, hasn't reported within a minute, or connected less than 10 minutes ago;
- any GitHub read in that check failed;
- the job has started or has a runner, or more than one pool can serve it.

A run is also never cancelled when:

- its repository isn't listed;
- any job in it is running, finished, on a runner, waiting for approval, or waiting normally. Skipped jobs are fine;
- it was started by anything other than `push`, `workflow_dispatch` or `schedule`. Pull request runs only ever get the session refresh, because RunnerHub can't be sure which version of the workflow file GitHub used;
- the workflow uses `environment:`, `concurrency:`, a reusable workflow, a runner group or an expression anywhere in `runs-on`;
- a job's `if:` mentions `always()`, `cancelled()`, `failure()` or `github.run_attempt`. Such a job can start because of the cancellation;
- the workflow file can't be read, or RunnerHub doesn't fully understand it;
- someone else already re-ran it.

RunnerHub remembers why it left a run alone, so a blocked run doesn't use up GitHub's API quota. A reason that can't change holds for that attempt. After you grant a missing permission, allow up to 30 minutes; other reasons are checked again after 10.

RunnerHub reads the run again just before it cancels. If a job still starts in that moment, the cancellation stops it, and RunnerHub reports the run instead of re-running it.

## Limits

These are stored in the database, so a restart doesn't reset them.

| Limit | Value |
| --- | --- |
| New actions | 1 per check (every 2 minutes) |
| Retries of one run | 1, or up to 3 with `RUNNERHUB_STUCK_JOB_RETRIES_PER_RUN` |
| Run retries in one repository | 2 per hour, at least 20 minutes apart |
| Refreshes of one pool | 1 per hour, and once per job |
| All actions | 4 per hour |

A circuit breaker stops all new actions for 6 hours when 5 or more jobs are stuck within 10 minutes, or when 3 actions in a row don't get a job running. Both suggest an outage. RunnerHub keeps reporting stuck jobs during that time, and still finishes a re-run it has already cancelled the run for.

RunnerHub never repeats a request whose outcome is unknown, such as a timeout or a `5xx` response. It records the result as `unknown`.

When RunnerHub shuts down, a request it already sent gets 4 seconds to finish, and its result is saved before the database closes. This fits in the 10 seconds that Docker allows by default, so don't set a shorter `stop_grace_period`. If GitHub takes longer, the outcome is unknown. For a cancellation, RunnerHub then leaves the run alone. For a re-run, it looks for the new attempt after it starts again.

## Risks

- **A run can be left cancelled.** This happens if a job started at the last moment, GitHub refuses the re-run, or RunnerHub stops at the wrong time. The audit log then tells you to re-run it yourself.
- **Runs can finish out of order.** A re-run uses its original commit, so it can finish after a newer run. Don't list a repository whose workflow publishes or deploys from a plain `run:` step, because RunnerHub can't recognize that.
- **Other workflows may react.** A cancelled run triggers any workflow that listens for `workflow_run: completed`.
- **A refresh pauses job pickup** for the whole pool while the session reopens. If GitHub doesn't confirm that the old session closed, pickup stays paused until it does. See [Diagnostics](DIAGNOSTICS.md#diagnose-a-listener-stuck-closing-its-github-session).
- **Labels shared with other runners.** GitHub doesn't report which runner group a job asked for. Don't list a repository if runners outside RunnerHub use the same labels.

## Optional GitHub permissions

RunnerHub's GitHub App doesn't ask for these. Without them, `retry` mode still refreshes listener sessions, and reports the runs it can't retry.

To allow run retries, open the App's settings on GitHub, add these repository permissions, then approve the change on each installation:

- **Actions: Read and write**, to cancel and re-run.
- **Contents: Read-only**, to check the workflow file.

An App's permissions apply to every repository it's installed on, not only the ones you list. For each cancel or re-run, RunnerHub uses a token limited to Actions on that one repository.

## Rollout

First check that the watchdog finds the right jobs. Set `RUNNERHUB_STUCK_JOB_WATCHDOG=dry-run` in `.env` and run `docker compose ... up -d`. For at least a week, compare the `stuck_job` events in Diagnostics with jobs that were really stuck. Stop here if ordinary waits are reported.

Then turn on retries in stages:

1. **Refresh only.** Set `RUNNERHUB_STUCK_JOB_WATCHDOG=retry` and leave the repository list empty. No run is ever cancelled, and no new permission is needed. Look for `stuck_job_refresh_listener` events with result `helped`. If refreshing is enough, stay at this stage.
2. **One test repository that doesn't deploy or publish anything.** Add the optional permissions and list it:

   ```bash
   RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES=your-org/test-repo
   ```

3. **More repositories, one at a time.** Separate them with commas. Wildcards aren't accepted.

To stop, set the mode to `dry-run` or `off`. First check Diagnostics for a run whose last `stuck_job_rerun` result is `cancel_requested`: RunnerHub won't re-run it after you switch.

In the TrueNAS catalog app, add the variables under **Additional Environment Variables**.

## Reading the events

Diagnostics and the audit log use these actions:

- `stuck_job`: a stuck job was found (`detected`, or `dry_run_retrigger` in dry-run mode).
- `stuck_job_decision`: RunnerHub didn't act, and why. Recorded when the reason changes.
- `stuck_job_refresh_listener` and `stuck_job_rerun`: each step of an action and its result. `helped` means the job started. `unhelpful`, `unconfirmed`, `rejected`, `unknown` and `stopped` count towards the circuit breaker. `superseded` means the run changed for another reason.
- `stuck_job_breaker`: the circuit breaker opened.
