<h1 align="center">
  <picture>
    <source media="(prefers-reduced-motion: reduce)" srcset="docs/assets/runnerhub-social.png">
    <img src="docs/assets/runnerhub.svg" width="1000" alt="RunnerHub runs GitHub Actions on your hardware">
  </picture>
</h1>

<p align="center">
  <a href="docs/SELF_HOSTING.md"><b>Install with Docker</b></a> ·
  <a href="deploy/truenas/README.md"><b>Install on TrueNAS</b></a> ·
  <a href="https://eutelic.github.io/runnerhub-public/#fleet"><b>Try the scheduler</b></a> ·
  <a href="docs/RELEASE_NOTES.md"><b>Release notes</b></a>
</p>

**RunnerHub** runs GitHub Actions jobs on your own Linux servers, NAS boxes and workstations. Connect a private repository and set `runs-on: runnerhub`. RunnerHub chooses an available machine, starts a fresh worker for the job and removes it when the job finishes.

> **Alpha · Trusted private repositories only.** RunnerHub refuses public repositories. Read the [security model](docs/SECURITY.md) before connecting a host.

<p align="center">
  <img src="docs/assets/first-job.gif" width="900" alt="Recording: after git push, three test jobs appear in RunnerHub, run side by side, and a packaging job follows. All four pass and their workers are removed.">
</p>

<p align="center"><sub>A real run on one machine, played at 3× speed. Push to four passed jobs took 46 seconds, with the runner image already downloaded. <a href="docs/assets/first-job.mp4">Watch it at real speed</a>.</sub></p>

## Install

You need a 64-bit Linux machine (Intel, AMD or Arm) with Docker, its Compose plugin and `openssl`. Download the bundle from the [latest release](https://github.com/eutelic/runnerhub-public/releases/latest), unpack it, and run:

```bash
bash start.sh
```

Open the link it prints. RunnerHub creates a GitHub App that belongs to you, and you choose which private repositories may use it. There's no webhook to set up and no port to open to the internet.

The [self-hosting guide](docs/SELF_HOSTING.md) covers remote access, updates and more machines. For a NAS, follow the [TrueNAS SCALE guide](deploy/truenas/README.md). To build from a checkout, use the [source quickstart](docs/QUICKSTART.md).

## Is it a good fit?

**Good fit:** you have private repositories, a machine or several with spare capacity, and want one place to see which job ran where.

**Choose something else if:**

- Your repository is public. Anyone could open a pull request that runs code on your machine, so RunnerHub refuses it. GitHub's standard hosted runners are free for public repositories.
- You already run Kubernetes. GitHub's [Actions Runner Controller](https://github.com/actions/actions-runner-controller) is built for it.
- You need a new virtual machine for every job, for example to isolate code you don't trust. Look at [GARM](https://github.com/cloudbase/garm), which starts runners on several clouds and VM systems.
- You have one machine and one repository. GitHub's [plain self-hosted runner](https://docs.github.com/en/actions/how-tos/manage-runners/self-hosted-runners/add-runners) may be all you need, though it doesn't start clean for each job by default.

[Zoomies](https://github.com/eyupio/zoomies) is the closest alternative, and also runs without Kubernetes. The main differences: RunnerHub installs on TrueNAS SCALE, and it learns about jobs through GitHub's runner scale sets. Zoomies uses webhooks, with slower polling as a fallback.

**Will your workflow run?** Checkout, language setup, caches, artifacts and matrices work as they are. `sudo`, service containers and `docker build` need Docker mode, and some tools that GitHub preinstalls are missing. [See the full table](docs/SELF_HOSTING.md#will-my-workflow-run).

## Run your first job

For an existing job, set `runs-on: runnerhub`. Here's a minimal workflow you can run by hand.

```yaml
name: First RunnerHub job
on: workflow_dispatch
permissions: {}

jobs:
  test:
    runs-on: runnerhub
    timeout-minutes: 5
    steps:
      - run: echo "Running on $RUNNER_NAME"
```

The listener connects out to GitHub. You don't need a public webhook endpoint. The control plane keeps the GitHub App key and sends a short-lived, single-runner configuration to the worker. [Follow a job step by step](https://eutelic.github.io/runnerhub-public/#lifecycle) or [watch the lifecycle animation](docs/assets/job-lifecycle.svg).

<a name="implemented"></a>
<details>
<summary><b>Explore the full feature list</b></summary>

- GitHub App + direct JIT runner backend, GitHub App creation from the dashboard using GitHub's App manifest flow (`/setup/github-app`), and repository/org discovery
- GitHub browser sign-in with persisted sessions, App installation validation, repository selection, restricted org-scoped pools, and guided repository onboarding with a smoke job (a tiny test run) to verify it
- dynamic multi-repository GitHub Runner Scale Set manager for automatic demand-driven workers, opt-in cross-pool admission fairness (`RUNNERHUB_ADMISSION_FAIRNESS=true`, default `false`; see [docs/ADMISSION_FAIRNESS.md](docs/ADMISSION_FAIRNESS.md)), and safe warm-runner (`minIdle`) controls with an opt-in [adaptive policy](docs/ADAPTIVE_WARM_RUNNERS.md)
- GitHub runner-group security posture checks against actual repository/workflow restrictions
- SQLite state, audit, reconciliation and a durable leased command queue with encrypted JIT payloads
- bootstrap enrollment followed by persisted, rotating per-host credentials
- Docker provider with default `container-trusted` workers and administrator-gated per-worker Docker-in-Docker compatibility
- separate experimental TrueNAS `midclt` provider for host-managed Custom Apps
- multi-host resource/capability scheduler, global pool concurrency and draining
- dashboard/API, GitHub owner sessions with cross-site request forgery (CSRF) protection, API-key roles, a constrained scale-set API role, and trusted reverse-proxy identity-header integration
- persisted queue-to-start stage latency, live GitHub queue inspection, durable fleet incident alerts, operation/job lifecycle timelines, and evidence-backed CI efficiency diagnostics
- Model Context Protocol (MCP) server over standard input/output (`stdio`), with dashboard-approved device pairing, fleet/CI diagnostics, and dual-confirmed worker-start approvals
- scale-set restart recovery, per-demand active-worker resync and job/repository/workflow timing metadata
- experimental Firecracker, Proxmox, and trusted process-provider profiles for macOS/Windows/special hardware (including experimental native Windows and Android KVM profiles, not yet tested end to end on real hardware; see [docs/ANDROID_EMULATOR_RUNNERS.md](docs/ANDROID_EMULATOR_RUNNERS.md) and [docs/WINDOWS_RUNNERS.md](docs/WINDOWS_RUNNERS.md))
- opt-in safe-drain Docker agent updates pinned by image digest (RunnerHub does not check signatures itself; release images are signed with Cosign, and [a script](deploy/truenas/verify-agent-update-attestations.sh) verifies them), image/version inventory, read-only Docker resource audits, local content-addressed storage (CAS) cache and cost/capacity telemetry
- a simulated 100-job soak (long repeated-job) test exercising scheduler/store/agent/reconciler with zero simulated stale registrations
- CI with tests, race detection, vet, `govulncheck`, macOS/Windows agent cross-builds and quick runtime smoke tests shaped like Docker and TrueNAS installs
- source-free release Compose packaging plus multi-architecture GitHub Container Registry (GHCR) images for the control, agent, bootstrap, scale-set, standalone TrueNAS deployer and agent updater services
- TrueNAS SCALE 24.10+ Custom App deployment with host/image preflights, deterministic YAML generation, persistent state, automatic internal-secret generation, deploy-before-repository onboarding, dynamic scale-set readiness health and post-install verification

</details>

## Scheduling and runner profiles

An ordinary build can move to a second machine when your preferred host fills up. A job that requires a GPU waits for a compatible machine, even if another host has a free slot.

<p align="center">
  <a href="https://eutelic.github.io/runnerhub-public/#fleet"><img src="docs/assets/fleet-routing.svg" width="900" alt="A build uses the fallback host while a GPU job waits for a slot on the machine tagged gpu."></a>
</p>

[Try these scheduling decisions in your browser](https://eutelic.github.io/runnerhub-public/#fleet) or [download the GIF](docs/assets/fleet-routing.gif).

- Give a machine a higher scheduling priority when normal `runs-on: runnerhub` work should prefer it. Priority is considered only after compatibility and resource checks, so jobs automatically fall back to lower-priority hosts when the preferred machine is offline or full.
- An admin can let a host run more jobs than its physical CPU would allow, up to a factor of 2. Memory and disk stay strict. It is off by default; read [CPU overcommit](docs/CPU_OVERCOMMIT.md) before enabling it.
- Use machine tags for hard capabilities or intentional placement boundaries such as `gpu`, `high-memory`, or `fast`.
- Use a custom runner profile when a workflow must explicitly select a machine class. A profile named `fast` is exposed to GitHub as `runs-on: runnerhub-fast`.
- Ordinary custom profiles use `container-trusted` or `container-dind`; Docker-capable publisher profiles require privileged-worker support on both the RunnerHub deployment and the selected host. DinD means Docker-in-Docker: a private Docker daemon for one worker. On Docker hosts with verified cgroup v2 (Linux resource limits), DinD CPU/RAM is a total logical-worker budget shared by the runner, daemon, and nested containers; other hosts conservatively reserve separate CPU/RAM for the runner and for DinD.
- The **dedicated `runnerhub-android-emulator` profile** is an exception: it requires a trusted private repository and a separate Linux/amd64 native process agent with kernel-verified KVM. From **Hosts**, choose **Set up KVM** on an online Docker machine (or **Add machine → Native Android emulator / KVM agent**). RunnerHub installs a second unprivileged systemd agent and the pinned GitHub Actions runner over SSH; the existing Docker agent is not replaced. See [the Android worker setup guide](docs/ANDROID_EMULATOR_RUNNERS.md).
- The Vercel deployment preset creates `runnerhub-vercel` as a `container-trusted` profile pinned to machines tagged `vercel`, with max concurrency 1. RunnerHub keeps `VERCEL_TOKEN` out of its database; the dashboard provides a copyable GitHub Actions workflow that reads the token from GitHub Actions secrets and uses `VERCEL_ORG_ID` / `VERCEL_PROJECT_ID` variables.

This keeps ordinary workflows portable while still supporting explicit lanes for specialized hardware or Docker-heavy release jobs.

## Fastest local Docker install

Follow [Self-hosting RunnerHub](docs/SELF_HOSTING.md). It uses published images, so nothing is built, and the dashboard creates the GitHub App for you.

### Build from a checkout instead

This path builds the images, which needs the Docker buildx plugin (check with `docker buildx version`), and a GitHub App you create by hand. The control plane listens on `127.0.0.1:8080`, so port 8080 must be free. The default single-host setup keeps the control API on loopback and uses an outbound scale-set listener for automatic job demand:

```bash
bash scripts/init-docker-env.sh
# Fill in the GitHub App ID, Client ID, slug, installation ID, PEM path, and repository URL in deploy/docker/.env.
bash scripts/start-docker.sh
```

The initializer generates independent enrollment, agent, admin and constrained scale-set credentials and writes the local `.env` with mode `0600`. The start script builds the control plane and Docker agent, waits for enrollment, creates a repository-scoped pool, starts the scale-set listener, and does not report success until GitHub authentication/message-session setup completes. Use the configured scale-set name (default `runnerhub`) directly in `runs-on`.

No inbound GitHub webhook or public RunnerHub listener is required for this default path. The default Actions runner is an immutable digest-pinned image; RunnerHub refreshes that exact identity rather than following a moving tag. Runner image upgrades are explicit release changes gated by a real JIT acceptance run. The `.env`, private keys, and RunnerHub database are excluded by `.gitignore`. See the [alpha quickstart](docs/QUICKSTART.md) for GitHub App permissions and the first workflow.

## Image-based Docker / TrueNAS install

RunnerHub publishes six runtime images to GHCR: `runnerhub-control`, `runnerhub-agent`, `runnerhub-bootstrap`, `runnerhub-scaleset`, `runnerhub-deployer`, and `runnerhub-agent-updater`. Only images with changed inputs are rebuilt; unchanged verified digests are carried forward under the new commit tag. `latest` advances only after the complete image set is validated.

The normal image-based deployment is repository-independent. On `github.com`, you can leave the GitHub App environment variables unset and start the stack with `RUNNERHUB_PUBLIC_URL`, `RUNNERHUB_GITHUB_APP_DIR` (preset to `/github-app` in `deploy/docker/compose.release.yaml`), and an admin API key (`RUNNERHUB_API_KEYS` directly, or derived by `control-entrypoint.sh` from `RUNNERHUB_ADMIN_KEY` + `RUNNERHUB_SCALESET_KEY`), then create the GitHub App from the dashboard via **Connect GitHub** (`/setup/github-app` manifest flow). Alternatively, configure the GitHub App client ID, client secret, App slug, private key and RunnerHub public URL via environment variables. This stack works with `github.com` only; see [what works with GitHub Enterprise Server](docs/QUICKSTART.md#github-enterprise-server). Open the dashboard, sign in with GitHub, install/manage the App, select repositories, and click **Connect**. The dynamic scale-set manager starts or stops repository listeners as connected pools change; no Compose edit or restart is needed.

For TrueNAS SCALE 24.10+, follow [deploy/truenas/README.md](deploy/truenas/README.md). The recommended path is:

<p align="center">
  <img src="docs/assets/truenas-install.svg" width="900" alt="Ten steps: create a GitHub App, run preflight-host.sh, check-images.sh and prepare-compose.sh, install via YAML in TrueNAS Apps, run verify.sh, sign in with GitHub in the dashboard, pick repositories, connect, then run a real runs-on: runnerhub smoke job.">
</p>

The TrueNAS stack stores control, agent and secret state in explicit datasets and generates RunnerHub's internal enrollment/API credentials on first boot. A fresh installation is considered healthy with zero connected repositories. The post-install verifier checks GitHub browser-auth configuration, API authorization, Docker-host registration, persistence, scale-set-manager health, stale workers, and orphan DinD sidecars.

The Docker agent intentionally mounts the host Docker socket and must be treated as trusted/root-equivalent infrastructure. Workflow containers never receive that host socket. The default `container-trusted` pool therefore does not support Docker container actions/service containers. Repositories that need those GitHub features can explicitly opt into `container-dind`, which gives each worker a private Docker daemon but uses a privileged sidecar and remains trusted-workload-only. See [docs/providers/docker.md](docs/providers/docker.md) and [docs/SECURITY.md](docs/SECURITY.md).

## RunnerHub MCP

RunnerHub includes a small stdio MCP server for fleet status, diagnostics, worker history, and operator-approved worker requests. It uses the existing RunnerHub API and role checks; requesting a worker does not dispatch a GitHub Actions workflow. See [MCP setup and tool guide](docs/MCP.md).

## Development

Read the [contribution guide](docs/CONTRIBUTING.md) to build from the public source, report a bug or suggest a change.

To try changes in a separate, disposable RunnerHub install with its own GitHub App, use the [dev instance](docs/DEV_INSTANCE.md).

CI and production container builds use **Go 1.26.12** for the core module and **Go 1.27.5** for the nested `scaleset/` module. The `scaleset/` module is tested separately against GitHub's standalone scale-set client.

```bash
go test ./...
go test -race ./internal/...
go test -tags localtest ./tests/soak -count=1
go vet ./...
```

The normal SQLite implementation uses the CGO-free `modernc.org/sqlite` driver. `localtest` exists only to let the lifecycle soak run in restricted/offline development environments.

## Run the control plane from source

```bash
export RUNNERHUB_ENROLLMENT_TOKEN='replace-with-a-long-random-value'
export RUNNERHUB_AGENT_SECRET='replace-with-at-least-32-random-bytes'
export RUNNERHUB_API_KEYS='replace-with-a-long-random-key:admin:local-admin'
go run ./cmd/runnerhubd
```

The listener defaults to `127.0.0.1:8080`. For a non-loopback listener, configure `RUNNERHUB_TLS_CERT_FILE` and `RUNNERHUB_TLS_KEY_FILE`, or deliberately set `RUNNERHUB_ALLOW_INSECURE_HTTP=true` only when another private network layer already protects the connection.

## Enroll a Docker host agent from source

First launch:

```bash
export RUNNERHUB_CONTROL_PLANE_URL='https://runnerhub.example.com'
export RUNNERHUB_ENROLLMENT_TOKEN='same-enrollment-token'
export RUNNERHUB_PROVIDER='docker'
export RUNNERHUB_STATE_DIR="$HOME/.runnerhub-agent"  # the default, /var/lib/runnerhub, needs root
go run ./cmd/runnerhub-agent
```

After successful enrollment, the agent writes only its rotating per-host credential to `RUNNERHUB_CREDENTIAL_FILE` (default under `RUNNERHUB_STATE_DIR`). The bootstrap enrollment token can then be removed from that host's environment. If the stored credential is later rejected after a long offline period, supply the enrollment token again to re-enroll deliberately.

Heartbeats continue while the agent creates or deletes workers. If a heartbeat returns HTTP 401 and no refreshed credential succeeds, the agent stops polling and cancels in-flight commands, including creates and deletes. It waits for provider cleanup before leaving the session. Unacknowledged commands can be leased again after their leases expire.

No production runner ports are published by default and the host Docker socket is not mounted into workflow job containers.

## Support

If RunnerHub helps you, [star the project](https://github.com/eutelic/runnerhub-public) or [report a problem](https://github.com/eutelic/runnerhub-public/issues). See [Contributing](docs/CONTRIBUTING.md) for what to include. Please [report security issues privately](docs/SECURITY.md#reporting-a-vulnerability).

The [media kit](docs/MEDIA.md) includes downloadable GIFs, a static preview and the editable diagrams.

## License

RunnerHub is licensed under the [GNU Affero General Public License v3.0](LICENSE) only. If you run a modified version for others over a network, you must offer them its source code. Published images and binaries carry the notices of the third-party software they include.
