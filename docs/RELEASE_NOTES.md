# Release notes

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

The [limits of v0.1.0](#known-limits-1) still apply.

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
