# Release notes

## v0.1.4

**Alpha for trusted private repositories.** A small release: you can turn off the TrueNAS redeployer.

- **New setting `RUNNERHUB_DEPLOYER_ENABLED`.** Set it to `false` on the control plane if you use neither the **Deployments** page nor automatic redeploys of your TrueNAS apps. The control plane then never calls the TrueNAS API, does no automatic redeploys and hides that page. While new jobs are paused the page stays, because it has the button that resumes them. A redeployer you installed stays on your TrueNAS until you remove its app there.
- **Nothing changes if you leave it out.** The default is `true`.
- **With Docker Compose, the setting needs this release's Compose file.** Older ones don't pass it on.

### Upgrading from v0.1.3

Follow the [upgrade instructions](SELF_HOSTING.md#upgrading) and keep your `.env`. On TrueNAS, follow [its upgrade steps](../deploy/truenas/README.md#upgrading-runnerhub-itself-to-a-published-release). The agents have no changes. You can upgrade those on your other machines later; until then the dashboard shows them as outdated.

You can also upgrade straight from an older version. Read its notes below first.

The [limits of v0.1.3](#known-limits) still apply.

## v0.1.3

**Alpha for trusted private repositories.** A large job history no longer slows down new jobs, and RunnerHub names the machine that keeps failing.

### Changed: name the owner of a hand-made App

If you create the GitHub App yourself and put it in the settings, also set `RUNNERHUB_GITHUB_OWNER` to your GitHub account name. RunnerHub now refuses the first sign-in without it; before, the first account to sign in could become the administrator. You can also [use the admin key](QUICKSTART.md#recover-an-expired-or-lost-claim) instead.

Nothing changes if RunnerHub already has an owner, or if you create the App with the setup link.

### Running jobs

- **Searching old jobs no longer delays new ones.** In a test with 200,000 finished jobs, admitting a job during a 30-day latency report took 1.4 seconds. It now takes a few milliseconds.
- **Alert when runners keep failing to start on one host.** It names the host and the pool, gives the last known cause and says whether jobs can go to another host.
- **Out-of-memory kills** are recorded even if the runner itself finishes. A job that GitHub reports as passed still counts as passed.

### Machines

- **Release capacity held by lost workers** in **Compute → Hosts**, after you check the machine. Before, this needed the API.
- **A silent agent no longer counts as free capacity** in the dashboard, metrics and advice. Jobs already ignored it.
- **Adding a machine over SSH** says what to fix when the address, login, host key or Docker is the problem. Keys with a passphrase are refused at once, and IPv6 addresses with a port work, such as `[2001:db8::1]:2222`.

### Repositories

- **Cards explain** repositories that are archived or that GitHub no longer lists for you.
- **Enable runner** turns a disabled runner back on with its saved settings.
- **First-job progress** disappears when its repository or pool is gone.

### API and MCP

- API requests with a bad body get an answer that says what to fix.
- `runnerhub_overview` and `runnerhub_diagnose` report an error when every check fails, for example because the token is wrong.

### Upgrading from v0.1.2

Follow the [upgrade instructions](SELF_HOSTING.md#upgrading) and keep your `.env`. On TrueNAS, follow [its upgrade steps](../deploy/truenas/README.md#upgrading-runnerhub-itself-to-a-published-release). Upgrade the agents on your other machines too, for the out-of-memory reports.

If you use the Prometheus metrics, note that `runnerhub_host_state` shows a silent agent as offline after a minute, that `runnerhub_host_capacity_*` is 0 when no agent on a machine reports, and that agents on the same machine report the same value. [Count each machine once](METRICS.md).

You can also upgrade straight from an older version. Read its notes below first.

### Known limits

- Docker workers have no limit on the number of processes, and disk limits are not enforced for jobs in Docker mode.
- If a host's disk fills up during a job, the error can be a general one.
- Jobs on a host without containers can leave processes behind after they end.
- The [limits of v0.1.2](#known-limits-1) still apply.

## v0.1.2

**Alpha for trusted private repositories.** Waiting jobs start sooner and more reliably, and RunnerHub says why a job is still waiting.

### Jobs that waited for no visible reason

- **Assigned jobs are no longer missed.** If GitHub's message about a job arrived incomplete or not at all, the job could stay queued although everything looked ready. RunnerHub now checks again on its own.
- **Free capacity is used at once.** When a host came back, a runner died or a slot became free, a waiting job could sit for up to 50 seconds. It now starts within seconds.
- **A broken host no longer takes every job.** If a host keeps failing to create or start runners, for example because its disk is full, jobs go to your other hosts. RunnerHub tries the host again after a minute. With only one host, jobs wait that minute.
- **Pools connect faster after a restart or an upgrade**: normally all within seconds, instead of one every 10 seconds. A pool that keeps failing no longer holds up the others.
- **Restarting an agent no longer delays jobs by up to a minute.** This needs the new version on the control plane and on the agent. After a crash, and on Proxmox and TrueNAS app workers, the wait remains.
- **Lost workers and silent agents** no longer make a machine look fuller or emptier than it is.

### Finding out what is wrong

- **Why is my job waiting?** Diagnostics and Active runners say it in plain words and name the next step, also when GitHub has accepted a run but not created its jobs yet.
- **Activity starts with Worker history**, with results and failure reasons first.
- **Workers that fail before they start** show the reason, such as an expired token or an image that did not download in time.
- **The runner table works on phones**, and Pools and Compute use plainer names: "Placement domain" is now "Machine group" and "Admission weight" is "Runners per turn". Settings and API names are unchanged.

### Setup

- **`start.sh` recovers** from a full disk or a failed download, and names the next step for common problems, including Podman in place of Docker. Interrupting it no longer leaves a file with secrets behind.
- **The runner image downloads when the agent starts**, not with the first job. A job that arrives before the download ends still waits for it, and so does the first Docker-mode job, for its Docker image.
- **Clearer SSH address errors** when you add a machine.
- **Rewritten first steps** in the self-hosting, Docker and TrueNAS guides, with a way to check the image signatures.
- **Reserve the owner account.** Set `RUNNERHUB_GITHUB_OWNER` so that only that GitHub account can become the administrator. Recommended if you configure the GitHub App by hand.

### Security

- Requests whose body does not arrive within a minute are closed.
- The secret parts of signed download links are hidden in more error messages and logs.

### Upgrading from v0.1.1

Follow the [upgrade instructions](SELF_HOSTING.md#upgrading) and keep your `.env`. On TrueNAS, follow [its upgrade steps](../deploy/truenas/README.md#upgrading-runnerhub-itself-to-a-published-release). Upgrade the agents on your other machines too: several fixes for waiting jobs are in the agent.

The new `compose.yaml` passes on one new setting, `RUNNERHUB_GITHUB_OWNER`. It is optional and doesn't change an owner who has already signed in. On TrueNAS with `:latest`, generate the YAML again only if you want to use it.

You can also upgrade straight from v0.1.0. If you use Docker mode, read [what changed there in v0.1.1](#upgrading-from-v010) first.

### Known limits

- After an agent crashes, and on Proxmox and TrueNAS app workers, a job can still wait up to a minute for the next attempt.
- When GitHub accepts a run but takes minutes to create its jobs, RunnerHub can only tell you so.
- The [limits of v0.1.0](#known-limits-3) still apply. Docker agents now download the runner image when they start, so the first worker after an image upgrade is less likely to time out.

## v0.1.1

**Alpha for trusted private repositories.** Setup now takes one command, and workflows that use `sudo` run in Docker mode.

### Easier setup

- **Setup works at `localhost`.** In v0.1.0, GitHub refused to create the App when RunnerHub used its default address, `http://localhost:8080`, with "Hook url is not supported".
- **One command to start.** Unpack the release and run `bash start.sh`. It writes the settings, starts RunnerHub and prints a one-time link that connects GitHub. See the [Linux Docker guide](SELF_HOSTING.md).
- **Repositories connect by themselves.** The private repositories you pick on GitHub during setup connect without a second round in the dashboard. This happens once, within an hour of creating the App. If you give the App all repositories or pick more than 25, you choose in the dashboard instead.
- **Progress you can follow.** After setup or **Connect all**, the dashboard shows when each repository is starting, is ready and has passed its first job.
- **Clearer sign-in errors.** A cancelled or failed GitHub sign-in now says what happened and what to do next.
- **Reinstalling the App works sooner.** When GitHub sends you back to RunnerHub after a reinstall, repository pools reconnect without the wait of up to five minutes. If a job queued during the gap doesn't start, queue another one.

On TrueNAS, the [Custom App](../deploy/truenas/README.md) still needs a GitHub App you create by hand, and you connect repositories in the dashboard. The one-command start and automatic connection don't apply there.

### Running your workflows

- **`sudo` works in Docker mode**, so steps such as `sudo apt-get install` run. It stays blocked in the default mode, and on machines whose Docker settings turn on `no-new-privileges` for every container.
- **[Will my workflow run?](SELF_HOSTING.md#will-my-workflow-run)** lists what each mode supports and the errors you would see.
- The dashboard describes routine worker states in plain words. Routine cleanup no longer shows a warning; a cleanup that fails or can't be confirmed still does.

### Upgrading from v0.1.0

On Linux, follow the [upgrade instructions](SELF_HOSTING.md#upgrading) and keep your `.env`. On TrueNAS, follow [its upgrade steps](../deploy/truenas/README.md#upgrading-runnerhub-itself-to-a-published-release). Existing pools and repositories stay connected.

Upgrade the agents on your other machines too: `sudo` works only with the new agent.

**If you use Docker mode** (pools with `container-dind` isolation, including Publisher runners), its runner containers no longer have the `no-new-privileges` flag, because `sudo` needs it off. Those jobs already controlled a privileged Docker daemon, so use this mode only for repositories you trust. The default mode keeps the flag. See the [trust model](SECURITY.md).

### Known limits

The [limits of v0.1.0](#known-limits-3) still apply.

## v0.1.0

**Alpha for trusted private repositories.** Run GitHub Actions on Linux machines you already own. Start with one Docker host, then add a NAS or workstation when you need more capacity.

### What you can do

- **Run one job per worker.** Set `runs-on: runnerhub` in a connected repository. The listener contacts GitHub over an outbound connection. RunnerHub creates a worker for one job, removes it afterwards and checks that its runner registration is gone.
- **Choose where jobs run.** Prefer a machine by priority, require capabilities with tags or drain a host for maintenance. [Try the scheduler](https://eutelic.github.io/runnerhub-public/#fleet) without installing anything.
- **See what happened.** Follow jobs in Active runners and Worker history, export [Prometheus metrics](METRICS.md) or pair a local [MCP client](MCP.md) to inspect the fleet.

### Getting started

Use the [Linux Docker guide](SELF_HOSTING.md) or the [TrueNAS SCALE Custom App guide](../deploy/truenas/README.md). The container images target Linux amd64 and arm64. The separate MCP client also supports macOS.

Look for `runnerhub-selfhost-v0.1.0.tar.gz` and `runnerhub-selfhost-SHA256SUMS` under [Releases](https://github.com/eutelic/runnerhub-public/releases). If you see only a source tag, use the [source quickstart](QUICKSTART.md) or wait for the bundle. A source archive does not include prebuilt images.

After setup, connect one trusted private repository, wait for **Ready** and run the [smoke workflow](../.github/workflows/runnerhub-smoke.yml). Check that the job ran on the expected host and the worker was removed.

### Upgrading from a preview

- Save a database snapshot and keep your existing `.env` and Compose file. Follow the [upgrade instructions](SELF_HOSTING.md#upgrading) to update the control plane, agents and listener together.
- Check hand-written API keys before restarting. Each key needs at least 16 characters. Reverse-proxy sign-in also requires a trusted socket or client certificate configuration.
- The default Actions runner is **2.339.1**. Pools using retired built-in pins move to the new image automatically. Custom pins stay unchanged. When rolling services back with the upgraded database, make sure the older control plane and agents allow the runner image your pools now use.

### What we tested

We tested a TrueNAS upgrade, a service rollback with the upgraded database and a second upgrade. We restored the pre-upgrade snapshot separately.

In two live runs of 20 and 100 jobs, each job succeeded on a separate runner. The reporting step lacked access to worker history, so we matched the GitHub jobs to the worker records separately. All 120 workers and registrations were removed. The 100-job run used one host with four jobs at a time. Its 95th percentile dispatch delay was nine seconds. Timing depends on the host and workload.

### Known limits

- The first worker after one image upgrade timed out. A retry succeeded about a minute later. The cause is still under investigation.
- Public repositories are refused. The default Docker profile does not run container actions, service containers or container jobs. The optional Docker-in-Docker profile uses a privileged sidecar. Review the [trust model](SECURITY.md) before enabling it.
- The TrueNAS Custom App uses Docker workers. The separate TrueNAS worker provider, Firecracker, Proxmox and native process hosts are experimental.

[Report a problem](https://github.com/eutelic/runnerhub-public/issues) or [report a security issue privately](SECURITY.md#reporting-a-vulnerability).
