# Dev instance: a separate RunnerHub install for testing

`scripts/dev-instance.sh` runs a complete RunnerHub install the way a self-hoster would: the release Compose stack, from the release env generator. It runs inside its own Docker-in-Docker daemon on your machine, so it is a separate instance with its own:

- Docker daemon (`runnerhub-dev-docker`): its workers never appear in the host's `docker ps`, and no other RunnerHub agent can see or clean them up;
- control-plane database, agent identity and internal secrets;
- dashboard address (default `http://localhost:18080`);
- GitHub App.

Delete it at any time with `reset` and start over from a clean install.

## Verify local enrollment before configuring GitHub

Run `bash scripts/dev-instance.sh verify` on Linux with Go, Python 3.9+ and a
local Docker daemon available through the default socket. This builds the
control plane and agent from the checkout, starts them on loopback with
temporary state, and checks for an online Docker host and fresh heartbeats.
It restarts both processes without giving the agent another enrollment token
and checks that the same host reconnects. The test uses the host's Docker
daemon for capability checks. It starts no workers and leaves the dev instance
and GitHub untouched. Use the tester workflow below for actual CI.

## Test a local repository before publishing

Copy the bundled workflow to
`.github/workflows/runnerhub-smoke.yml` in the tester repository and commit
it. With Git, Python 3.9+, PyYAML and Docker installed, run this from RunnerHub.

```bash
bash scripts/dev-instance.sh ci ../my-tester --offline
```

The command checks both the committed file and the working copy against the
bundled workflow. It runs only the bundled shell step in the pinned runner
image with simulated runner variables. The container has no network or
checkout mount. If the image is missing, the command prints the exact
`docker pull` command to run once while connected.

This tests the workflow step without GitHub credentials. Use `verify` for
agent enrollment and `--run --local` for GitHub dispatch and worker pickup.

## First run

Building this checkout with `up` requires Docker Buildx. Check it with `docker buildx version` or install `docker-buildx-plugin` from Docker's package repository. Running published images with `up --images` skips the build.

```bash
bash scripts/dev-instance.sh init
```

Then:

1. run `bash scripts/dev-instance.sh up`;
2. open the one-time setup link that `up` prints and create the GitHub App. The link works for an hour and each new one replaces the last; run `bash scripts/dev-instance.sh setup-link` for another. Images from before setup links can't make one, so `up` then points you to `<dashboard URL>/setup/github-app` and the admin key, which is `RUNNERHUB_ADMIN_KEY` in `~/.runnerhub-dev/.env`. Create a **new** App for the dev instance. Don't reuse your production App: its callback URLs point at production, and sharing the private key would tie the two instances together;
3. install the App on one or more **test repositories** that your production RunnerHub isn't connected to. Two instances listening on the same repository with the same `runs-on` label would compete for its jobs.

To use an App you created by hand instead, set `RUNNERHUB_GITHUB_APP_ID`, `RUNNERHUB_GITHUB_APP_CLIENT_ID` and `RUNNERHUB_GITHUB_APP_SLUG` in `~/.runnerhub-dev/.env`, and save the private key as `~/.runnerhub-dev/github-app.pem` and the client secret as `~/.runnerhub-dev/github-client-secret` before running `up`.

## Keep it running

The instance restarts with the host unless you stopped it with `down`.

To reach it from other machines, put a TLS proxy in front and pass its URL to `init`. The dashboard then listens on `127.0.0.1:18080` only. With Tailscale:

```bash
RUNNERHUB_DEV_PUBLIC_URL=https://HOST.TAILNET.ts.net:18443 bash scripts/dev-instance.sh init
tailscale serve --bg --https=18443 http://127.0.0.1:18080
```

A plain `http://HOST:18080` URL also works. It listens on all interfaces and sends the setup link's token, the admin key and session cookies unencrypted, so use it only on a network you trust.

To follow published images, start with `up --images latest` and run `update` from cron:

```cron
*/15 * * * * bash $HOME/repos/runnerhub/scripts/dev-instance.sh update > $HOME/.runnerhub-dev/update.log 2>&1
```

`update` recreates only services whose image or Compose settings changed. On `latest` it takes the Compose file from `main`. It does nothing while a local build is running or the instance is stopped, so testing a branch with `up` isn't overwritten. It also skips a run while another command is changing the instance. Run `up --images latest` to go back.

The whole instance, workers included, is limited to 8 CPUs and 16 GB of memory. Change `RUNNERHUB_DEV_CPUS` and `RUNNERHUB_DEV_MEMORY` in `~/.runnerhub-dev/.env`, then run `down` and `up`. RunnerHub schedules within the CPU limit but still shows the machine's full memory, so pools with large memory requests can exceed the limit and have jobs killed.

The instance's Docker daemon is privileged. Treat it as separate from your other installs, not as a security boundary, and connect only trusted private repositories.

## Day to day

```bash
bash scripts/dev-instance.sh up                    # build this checkout and (re)start it
bash scripts/dev-instance.sh up --images v0.1.0    # run a published release instead
bash scripts/dev-instance.sh up --images sha-<commit>
bash scripts/dev-instance.sh update                # pull newer images for a published tag
bash scripts/dev-instance.sh setup-link            # new one-time link to create the GitHub App
bash scripts/dev-instance.sh status
bash scripts/dev-instance.sh logs control
bash scripts/dev-instance.sh shell                 # docker ps etc. inside the instance
bash scripts/dev-instance.sh down                  # stop, keep data
bash scripts/dev-instance.sh reset                 # delete everything except the config
```

`up` with no options builds the control, agent and scale-set images from your working tree and loads them straight into the instance's daemon. Nothing is pushed to GHCR, and no dev tags are left on the host. For published images, `up --images` logs in to GHCR with `gh auth token` when `gh` is available, which private packages require.

To rehearse an upgrade, start with `up --images <older tag>`, connect a repository, run jobs, then run `up` again with the newer images.

## Run CI on a tester repository

Use a trusted private repository dedicated to this instance. In the dev dashboard,
sign in, choose **Connect** for the repository, and wait for **Ready**. Use the
default `runnerhub` label. Choose **Copy smoke workflow** in Repositories or use
the bundled workflow. Save it unchanged
to `.github/workflows/runnerhub-smoke.yml` on the tester's default branch.

From the RunnerHub checkout, use Python 3.9+ and GitHub CLI signed in to
github.com with permission to read the repository and dispatch Actions workflows.

```bash
bash scripts/dev-instance.sh ci OWNER/REPO --check --local
bash scripts/dev-instance.sh ci OWNER/REPO --run --local --timeout 600
bash scripts/dev-instance.sh ci OWNER/REPO --watch RUN_ID --local
```

`--check` reads GitHub metadata and compares the workflow with this checkout.
`--run` also dispatches once on the default branch and prints the exact run URL,
status and worker name. It exits successfully only if the workflow and its
`smoke` job succeed on a runner with the expected label. A timeout stops watching
and leaves the job on GitHub. Use the numeric ID from the URL to resume.

With `--local`, both `--check` and `--run` ask the isolated controller for its
read-only onboarding report. They require one ready `runnerhub` route for
the tester repository, including a fresh listener and an eligible host.
Resolve any label conflict or connect the repository before dispatch. This
check cannot reserve capacity or guarantee which runner GitHub will choose.

`--watch` can resume an existing run even if route readiness has changed. On completion,
the CLI matches the GitHub worker name against runner container start or exit
events in that same isolated Docker daemon since dispatch. If the job used a
warm runner that hasn't exited yet, retry `--watch RUN_ID --local` after exit.
Docker retains limited event history. Missing evidence fails the local check
even if GitHub reports success.

Omit `--local` for a GitHub-only check. This verifies the job and label without
identifying the instance. Neither mode changes App installations or pool settings.
If a job stays queued, check listener logs with
`bash scripts/dev-instance.sh logs scaleset` and available capacity in the dashboard.

## Practise an outage

`scripts/dev_failure_drill.py` breaks this instance's control plane, listener or agent around real jobs, or sends it a burst or a cancelled run, and checks that nothing is lost or left behind. It only checks and prints its plan unless you add `--apply`. See [failure tests](FAILURE_TESTS.md#drill-on-the-dev-instance).
