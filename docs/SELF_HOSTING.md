# Self-hosting RunnerHub

RunnerHub runs GitHub Actions jobs on machines you already own. A small control plane picks up job demand from GitHub over an outbound connection and starts a fresh, single-use runner container for each job. The container is removed when the job finishes.

This guide installs RunnerHub on one Linux machine with Docker. That machine runs the control plane and also runs your jobs.

> **Status: alpha (v0.x).** Supported: private repositories, Docker hosts on Linux.
> Experimental: TrueNAS SCALE apps, Firecracker, Proxmox, Android emulator and macOS/Windows process hosts.
> Public repositories are refused on purpose. Anyone can open a pull request against a public repository, so its jobs must be treated as untrusted code. Don't run them on machines you care about.

## What you need

- A Linux machine (amd64 or arm64) with Docker Engine 24+ and the Docker Compose plugin.
- `openssl`.
- A GitHub account or organization that owns the private repositories you want to run jobs for.
- A URL your browser can use to reach the machine, such as `http://localhost:8080` on the machine itself, or an HTTPS URL behind a reverse proxy.

RunnerHub does not need any inbound connection from GitHub. No webhooks or public ports are required.

## 1. Download the release bundle

Download `runnerhub-selfhost-<version>.tar.gz` from the [release page](https://github.com/eutelic/runnerhub-public/releases) and unpack it:

```bash
tar -xzf runnerhub-selfhost-<version>.tar.gz
cd runnerhub-selfhost-<version>
```

It contains:

| File | Purpose |
| --- | --- |
| `compose.yaml` | The control plane, Docker host agent and scale-set listener, pinned to this version |
| `init-env.sh` | Generates `.env` with RunnerHub's internal secrets |
| `README.md` | This guide |
| `LICENSE` | AGPL-3.0-only |

## 2. Generate the environment file

```bash
bash init-env.sh
```

This creates `.env` (mode `0600`) with random internal credentials and placeholders for your GitHub App. Set `RUNNERHUB_PUBLIC_URL` now: you need it to create the App.

## 3. Create a GitHub App

The quickest way is to let RunnerHub create the App. Start the stack first:

```bash
sudo mkdir -p /var/lib/runnerhub
docker compose --env-file .env -f compose.yaml up -d --wait
```

Then print a one-time setup link and open it:

```bash
docker compose --env-file .env -f compose.yaml exec control runnerhub-setup-link
```

Choose your personal account or an organization and create the App on GitHub. For a personal App, RunnerHub then asks you to confirm the GitHub account that created it, which becomes RunnerHub's owner. For an organization App, sign in from the same browser within an hour to become owner. Then go to [step 5](#5-sign-in-and-connect-a-repository).

The link works for an hour and until an App is saved. Run the command again for a new one, which replaces the old. Keep it private: whoever opens it first can take over this RunnerHub. With a plain `http://` URL, anyone watching the network can read it, so use HTTPS or a network you trust. If the command isn't available, open `<RUNNERHUB_PUBLIC_URL>/setup/github-app` and enter the `RUNNERHUB_ADMIN_KEY` value from `.env`.

### Create the App by hand

You can also create the App yourself. On GitHub, go to **Settings → Developer settings → GitHub Apps → New GitHub App**. For an organization, use the organization's settings instead.

| Field | Value |
| --- | --- |
| Homepage URL | `<RUNNERHUB_PUBLIC_URL>` |
| Callback URL | `<RUNNERHUB_PUBLIC_URL>/auth/github/callback` |
| Setup URL | `<RUNNERHUB_PUBLIC_URL>/auth/github/setup`, with **Redirect on update** checked |
| Webhook | Uncheck **Active** |

Repository permissions:

| Permission | Access |
| --- | --- |
| Administration | Read & write (registers ephemeral runners) |
| Actions | Read-only (queue visibility and timing) |
| Pull requests | Read-only |
| Metadata | Read-only |

After creating it:

1. Note the numeric **App ID**, the **Client ID** and the App **slug** (the last part of the App's URL).
2. Click **Generate a new client secret**, then save it to a file such as `/etc/runnerhub/github-client-secret`.
3. Click **Generate a private key**, then save the downloaded `.pem` file, for example as `/etc/runnerhub/github-app.pem`.
4. Restrict both files: `chmod 600 /etc/runnerhub/*`.

You don't need to install the App on any repository yet.

## 4. Fill in `.env` and start

Skip this step if you used a setup link.

Edit `.env` and set:

```dotenv
RUNNERHUB_PUBLIC_URL=http://localhost:8080
RUNNERHUB_GITHUB_APP_ID=123456
RUNNERHUB_GITHUB_APP_CLIENT_ID=Iv23li...
RUNNERHUB_GITHUB_APP_SLUG=my-runnerhub
RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=/etc/runnerhub/github-app.pem
RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=/etc/runnerhub/github-client-secret
```

Then start the stack:

```bash
sudo mkdir -p /var/lib/runnerhub
docker compose --env-file .env -f compose.yaml up -d
docker compose --env-file .env -f compose.yaml ps
```

All three services should report `healthy` within a minute.

## 5. Sign in and connect a repository

1. Open `RUNNERHUB_PUBLIC_URL` and click **Sign in with GitHub**. If you created the App by hand, the first account to sign in becomes the RunnerHub owner.
2. Click **Install / manage repositories** and install the App on the private repositories you want.
3. Back in RunnerHub, click **Connect** next to a repository. It changes from **Starting** to **Ready** once its GitHub listener is up.

## 6. Run a job

Add a workflow to the connected repository:

```yaml
name: RunnerHub smoke
on: workflow_dispatch
jobs:
  smoke:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@v6
      - run: echo "Hello from $(hostname)"
```

Run it from the **Actions** tab. RunnerHub starts a fresh runner container, runs the job and removes the container afterwards. You can follow each step on the dashboard.

## Reaching the dashboard from other machines

By default, the dashboard only accepts connections from the machine itself (`RUNNERHUB_HTTP_BIND=127.0.0.1`). To use it from elsewhere, put a TLS reverse proxy (Caddy, nginx, Traefik) in front of `127.0.0.1:8080` and set `RUNNERHUB_PUBLIC_URL` to the proxy's HTTPS URL. If you change the URL, update the GitHub App's URLs to match. Only set `RUNNERHUB_HTTP_BIND=0.0.0.0` on a network you fully trust: without a proxy, sign-in cookies travel over plain HTTP. Behind a proxy, also set `RUNNERHUB_TRUSTED_PROXY_CIDRS` to the proxy's address (for example `127.0.0.1`) so rate limits on unauthenticated MCP pairing apply per client rather than to the proxy as a whole (this applies to TCP proxy peers and also enables `X-Forwarded-For` parsing on `RUNNERHUB_OIDC_PROXY_UNIX_SOCKET` when set); see [MCP](MCP.md#pairing-rate-limits-and-reverse-proxies).

## Jobs that need Docker

By default, runner containers have no Docker daemon (`container-trusted`). Jobs that use Docker container actions, `services:` or `container:` need Docker-in-Docker:

1. Set `RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true` in `.env`, then run `docker compose ... up -d`.
2. In the dashboard, set the pool's isolation to `container-dind`.

Each job then gets its own privileged Docker daemon. Use this only for code you trust.

## Detecting jobs that never get picked up

Occasionally GitHub queues a job that no runner ever takes. To find these, set `RUNNERHUB_STUCK_JOB_WATCHDOG=dry-run` in `.env`, then run `docker compose ... up -d`.

Every 2 minutes, RunnerHub checks each repository that has a pool for jobs that have been queued for more than 5 minutes when no RunnerHub worker is running or starting for them. It records each one in the audit log, with action `stuck_job` and result `dry_run_retrigger`. A job still stuck after the control plane restarts is recorded again.

These aren't counted as stuck:

- Jobs waiting for capacity: the pool is at its maximum concurrency, no online host has room, or maintenance has paused new workers.
- Jobs waiting on `needs:`. Their queue time starts only when their dependencies finish.
- Jobs for disabled pools, or for pools restricted to certain workflows.

Dry-run only records; it never cancels or re-runs a workflow. Some limits to know about:

- GitHub doesn't report which runner group a queued job asked for. If another runner group or non-RunnerHub runner uses the same labels as a pool, its waiting jobs can be recorded too.
- Organization pools are checked only for the repositories in their allowlist.
- Each check reads up to 10 active runs per repository and continues with the rest on the next check. Only the newest 100 queued and 100 in-progress runs are considered.

The default is `off`, and any value other than `off` or `dry-run` stops the control plane at startup.

## Audit and retention

The reconciler periodically prunes historical `audit_events` and `provider_delete_results` rows in bounded batches (preserving rolled-up totals in `provider_delete_summary`). Defaults are conservative and can be tuned or disabled (`0`) via environment variables on the control plane:

- `RUNNERHUB_AUDIT_RETENTION_DAYS`: days to retain general `audit_events` rows (default `90`, `0` disables).
- `RUNNERHUB_AUDIT_MAX_ROWS`: maximum general `audit_events` rows to keep (default `100000`, `0` disables; `provider_delete_result` rows are excluded from this cap and governed by `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS`).
- `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS`: days to retain `provider_delete_results` and `provider_delete_result` audit rows (default `90`, `0` disables).
- `RUNNERHUB_DELETE_RESULT_MAX_ROWS`: maximum `provider_delete_results` rows to keep (default `100000`, `0` disables).

Both delete-result limits preserve deduplication records for unacknowledged commands. These records can temporarily exceed the row cap so retries cannot count the same deletion twice.

## Upgrading

Releases are tagged `vX.Y.Z`. To upgrade, change `RUNNERHUB_IMAGE_TAG` in `.env`, then:

```bash
docker compose --env-file .env -f compose.yaml pull
docker compose --env-file .env -f compose.yaml up -d
```

Read the release notes first. While v0.x, minor versions may contain breaking changes.

Upgrade the control plane, listener and agent images together. An older listener for an organization pool is refused by a newer control plane. If you set `RUNNERHUB_TRUST_OIDC_HEADERS=true`, the control plane now also needs `RUNNERHUB_OIDC_PROXY_UNIX_SOCKET` or `RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE` to start; see [Security](SECURITY.md).

Releases from before December 2026 gave agents an older credential format. The control plane accepts it and replaces it the first time each agent checks in, so agents don't need to re-enroll. An agent that has been offline for more than 24 hours does.

**Rolling back is not symmetrical.** The older control plane doesn't understand the replaced credential. After going back to one of those releases, every agent that had checked in needs a new enrollment token.

## Backups

RunnerHub stores everything it needs to recover in two places:

- the `runnerhub_runnerhub-data` Docker volume (database, owner and pool configuration);
- the `runnerhub_runnerhub-github-app` Docker volume (the GitHub App created from the dashboard, if you used that);
- `RUNNERHUB_STATE_DIR` on the host (the agent's host credential).

Back up all of them together, with `.env` (and the two GitHub App secret files if you created the App by hand). Restore the data and GitHub App volumes as a pair: the owner record lives in the data volume.

## Uninstalling

```bash
docker compose --env-file .env -f compose.yaml down        # stop RunnerHub
docker compose --env-file .env -f compose.yaml down -v     # also delete its data
```

Then uninstall the GitHub App from your account or organization.

## Security model in one paragraph

The Docker host agent mounts the host's Docker socket, so it has root-level access to that machine. Job containers never receive that socket. Long-lived GitHub credentials stay with the control plane and scale-set listener. Each runner receives only a short-lived, single-use registration. RunnerHub is built for **your own trusted private code**: it is not a sandbox for untrusted pull requests.

## Getting help

When reporting a problem, include the output of `docker compose ... ps`, the last 200 lines of `docker compose ... logs`, and the version from `RUNNERHUB_IMAGE_TAG`.
