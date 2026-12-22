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

The default is `off`, and any value other than `off`, `dry-run` or `retry` stops the control plane at startup. To let RunnerHub act on these jobs, see [Stuck-job retries](STUCK_JOB_RETRIES.md). The Diagnostics page lists the watchdog's recent findings and actions.

## Sharing machines fairly between pools

When several pools compete for the same machines, a busy pool can keep the others waiting. Set `RUNNERHUB_ADMISSION_FAIRNESS=true` in `.env`, then run `docker compose ... up -d`, to start waiting jobs in the order their pools began waiting. The default is `false`. See [Admission fairness](ADMISSION_FAIRNESS.md).

## Health and readiness

The control plane answers two unauthenticated checks:

| Path | Question | Use it for |
| --- | --- | --- |
| `/healthz` | Is the process answering? | Container health checks. It stays `200` when the database is broken, because a restart would not fix that and could loop. |
| `/readyz` | Can it do its job? | Monitoring, and confirming a redeploy. |

`/readyz` returns `200` with `{"status":"ready"}` when the database accepts a write and reads it back, and the reconciler has made progress in the last 5 minutes. Otherwise it returns `503` with `starting` (the reconciler has not finished its first step, for up to 2 minutes after start) or `unready`. The reason is written to the control plane's log, never to the response.

These do not make it unready: a GitHub outage, offline hosts, a listener that is down, or CI paused for maintenance. The database is checked at most once every 10 seconds however often `/readyz` is called. Don't use `/readyz` as a container health check.

## Alert notifications

RunnerHub shows fleet alerts, such as an offline host or a failing listener, on the dashboard. It can also send them to a webhook or an [ntfy](https://ntfy.sh) topic. This is off by default. To turn it on, set the URL in `.env`, then run `docker compose ... up -d`:

```bash
RUNNERHUB_ALERT_WEBHOOK_URL=https://ntfy.example.com/my-secret-topic
RUNNERHUB_ALERT_WEBHOOK_FORMAT=ntfy
```

Then use **Send test notification** under Fleet alerts on the dashboard (admins only). The same line shows the result of the last delivery.

| Variable | Default | Meaning |
| --- | --- | --- |
| `RUNNERHUB_ALERT_WEBHOOK_URL` | empty (off) | Where to send notifications. For ntfy, end it with the topic. |
| `RUNNERHUB_ALERT_WEBHOOK_FORMAT` | `json` | `json` or `ntfy`. |
| `RUNNERHUB_ALERT_WEBHOOK_TOKEN` | empty | Sent as `Authorization: Bearer <token>`. |
| `RUNNERHUB_ALERT_WEBHOOK_SIGNING_SECRET` | empty | Signs each request with HMAC-SHA256. |
| `RUNNERHUB_ALERT_WEBHOOK_MIN_SEVERITY` | `warning` | `warning` or `critical`. |
| `RUNNERHUB_ALERT_WEBHOOK_DELAY` | `5m` | How long a problem must last before it is sent, from `2m` to `24h`. |
| `RUNNERHUB_ALERT_WEBHOOK_ALLOW_HTTP` | `false` | Allows an `http://` URL with a public address or a host name. |

The URL, token and signing secret can each come from a file instead: add `_FILE` to the name. The TrueNAS template passes these through, and the file can go in its secrets directory. In the TrueNAS catalog app, use the Alert Configuration section. An invalid setting stops the control plane at startup.

### What is sent

- One `open` notification once a problem has lasted for the delay, and one `resolve` after it has been gone for five minutes. A problem that clears before its `open` is sent sends nothing. If an attempt to send the `open` may have arrived, such as one that timed out, only the `resolve` is sent once the problem clears.
- A second `open` for the same incident if its severity rises from warning to critical and stays there for the delay. If the severity keeps going up and down, a critical notification repeats at most every four hours.
- Nothing new for an acknowledged alert, unless its severity rises later. If the `open` was already sent, its `resolve` still is.
- Nothing while an alert is muted. If the alert is still active when the mute ends, it is sent then. A resolve waits for the mute to end.
- One incident when three or more listeners fail together, or when none is ready, instead of one alert per pool. It lists the affected pools. A pool that already had its own active alert keeps it. If one pool is still failing when the others recover, it continues as its own alert and keeps the acknowledgement and mute.

While RunnerHub is paused for maintenance, open alerts are kept as they are and nothing is sent. Pausing or resuming, however briefly, also withdraws any `open` still waiting to be sent. Afterwards, an incident that continues stays quiet, one that is over sends its `resolve`, and a problem not yet sent must last for the full delay again. After a restart, nothing is sent until alerts have been checked once. If maintenance hasn't ended after two hours, alerts resume anyway, so an interrupted redeploy can't silence them for good.

### Delivery

Pending notifications are stored in the database, so they survive a restart. The last 500 finished ones are kept. A failed delivery is tried up to 10 times over about two hours, starting 30 seconds apart. Any response other than 2xx counts as a failure, including a redirect, which is never followed. After the last attempt, RunnerHub gives up on that notification and shows the failure on the dashboard.

A notification can arrive twice, for example if RunnerHub restarts during a request. Use `eventId` to ignore repeats. ntfy may show the message twice.

RunnerHub can't report its own outage. Use an external uptime check on `/healthz` for that.

### JSON format

```json
{
  "version": 1,
  "event": "open",
  "eventId": "0f6c0e5b6d1f4b0c9a7e2d3c4b5a6978",
  "incidentId": "5b1d7c9e3f2a4860b7c6d5e4f3a29180",
  "occurredAt": "2026-12-22T15:22:55Z",
  "alert": {
    "id": "listeners:none-ready",
    "title": "No connected scale-set listeners are ready",
    "detail": "All enabled connected pools have reported listener state, but none is ready. ...",
    "severity": "critical",
    "cause": "no_ready_listeners",
    "affectedType": "fleet",
    "affectedId": "listeners",
    "affectedPoolCount": 41,
    "affectedPools": [{"id": "pool-1", "name": "example"}],
    "firstSeenAt": "2026-12-22T15:17:55Z"
  },
  "url": "https://runnerhub.example.com/"
}
```

- `event` is `open`, `resolve` or `test`. A `resolve` adds `alert.resolvedAt`.
- `incidentId` is the same for every event of one incident.
- `affectedPools` has at most 50 entries; `affectedPoolCount` is the full count.
- `repository`, `affectedType`, `affectedId`, the pool fields and `url` are left out when they don't apply. New fields may be added within version 1.

Every request also has `X-RunnerHub-Event` and `X-RunnerHub-Event-Id` headers. With a signing secret, `X-RunnerHub-Signature` is `sha256=` followed by the hex HMAC-SHA256 of the `X-RunnerHub-Timestamp` value, a `.`, and the raw body. To prevent replays, reject old timestamps.

### Security

Notifications contain host, pool and repository names, so send them only to a service you trust with those. Treat the URL as a secret: anyone who knows an ntfy topic may be able to read it. RunnerHub never logs or shows the token, signing secret, or the URL's path and query. Admins see only its scheme and host.

`http://` sends the alert and token unencrypted. It is accepted only for `localhost` or a loopback or private IP address, unless you set `RUNNERHUB_ALERT_WEBHOOK_ALLOW_HTTP=true`. That includes container names such as `http://ntfy/topic`. RunnerHub connects directly, ignoring proxy variables, and refuses link-local addresses such as cloud metadata services.

## Audit and retention

The reconciler periodically prunes historical `audit_events` and `provider_delete_results` rows in bounded batches (preserving rolled-up totals in `provider_delete_summary`). Defaults are conservative and can be tuned or disabled (`0`) via environment variables on the control plane:

- `RUNNERHUB_AUDIT_RETENTION_DAYS`: days to retain general `audit_events` rows (default `90`, `0` disables).
- `RUNNERHUB_AUDIT_MAX_ROWS`: maximum general `audit_events` rows to keep (default `100000`, `0` disables; `provider_delete_result` rows are excluded from this cap and governed by `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS`).
- `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS`: days to retain `provider_delete_results` and `provider_delete_result` audit rows (default `90`, `0` disables).
- `RUNNERHUB_DELETE_RESULT_MAX_ROWS`: maximum `provider_delete_results` rows to keep (default `100000`, `0` disables).

Both delete-result limits preserve deduplication records for unacknowledged commands. These records can temporarily exceed the row cap so retries cannot count the same deletion twice.

## Monitoring with Prometheus

RunnerHub serves Prometheus metrics to API keys with the viewer role. See [Prometheus metrics](METRICS.md) for the key, a scrape configuration and alert rules.

## Upgrading

Releases are tagged `vX.Y.Z`. To upgrade, change `RUNNERHUB_IMAGE_TAG` in `.env`, then:

```bash
docker compose --env-file .env -f compose.yaml pull
docker compose --env-file .env -f compose.yaml up -d
```

Read the release notes first. While v0.x, minor versions may contain breaking changes.

Upgrade the control plane, listener and agent images together. An older listener for an organization pool is refused by a newer control plane. If you set `RUNNERHUB_TRUST_OIDC_HEADERS=true`, the control plane now also needs `RUNNERHUB_OIDC_PROXY_UNIX_SOCKET` or `RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE` to start; see [Security](SECURITY.md).

Releases from before December 2026 gave agents an older credential format. The control plane accepts it and replaces it the first time each agent checks in, so agents don't need to re-enroll. An agent that has been offline for more than 24 hours does.

RunnerHub saves a database snapshot before the first start of a new version. To go back, see [Restore a snapshot](#restore-a-snapshot).

**Rolling back is not symmetrical.** The older control plane doesn't understand the replaced credential. After going back to one of those releases, every agent that had checked in needs a new enrollment token.

## Backups

RunnerHub saves a snapshot of its database every day, and one before the first start of a new version. They're in the `backups` directory of the data volume, and only RunnerHub's own user can read them.

Snapshots protect you from a bad upgrade, a damaged database or a mistake. They're on the same disk as the database, so **they don't protect you from losing the disk or the volume**. For that, copy everything listed under [What a full recovery needs](#what-a-full-recovery-needs) to another machine.

| Setting | Default | Meaning |
| --- | --- | --- |
| `RUNNERHUB_BACKUP_ENABLED` | `true` | `false` turns off all snapshots, including those before upgrades |
| `RUNNERHUB_BACKUP_INTERVAL` | `24h` | Time between scheduled snapshots, from `1h` to `720h` |
| `RUNNERHUB_BACKUP_KEEP` | `7` | Scheduled snapshots to keep, from `1` to `365` |
| `RUNNERHUB_BACKUP_DIR` | `backups` beside the database | An absolute path inside the container, used only for snapshots. See [Use another disk](#use-another-disk-for-snapshots) |

An invalid value stops the control plane at startup. The last 3 snapshots from before an upgrade (`-upgrade.db`) are kept separately from the scheduled ones, and so are up to 2 from later attempts at an upgrade that failed (`-retry.db`). RunnerHub only ever deletes files that have its own snapshot names, so other files in the directory are safe.

RunnerHub writes each snapshot next to the database first, checks it, then moves it into place. This needs free space for one more copy of the database on the data volume, and RunnerHub always leaves 64 MiB free. It stops the copy if the volume gets too full or the database's write-ahead log grows by more than 256 MiB meanwhile.

If a scheduled snapshot fails, RunnerHub keeps the existing ones, logs an `ERROR` line, adds a `database_snapshot` entry to the audit log and tries again within an hour. It reports the same way when it can't delete old snapshots.

**If the snapshot before an upgrade fails or takes longer than 90 seconds, the upgrade continues without it.** A full disk or an unreachable backup disk would otherwise keep RunnerHub down. The log then says `continuing the upgrade ... WITHOUT a pre-upgrade database snapshot`, and the audit log gets an entry. The database has been upgraded by then, so that snapshot can't be retried. RunnerHub takes a scheduled one about a minute later instead. Before an important upgrade, check that a recent snapshot exists.

RunnerHub also takes this snapshot when an older version without snapshots used the database in between, even if you then go back to the same new version. It can't tell if the new version was killed or crashed instead of being stopped before you switched to the older one.

If an upgrade fails and RunnerHub keeps restarting, it reuses the snapshot from before the first attempt. It takes another if that one is damaged or the database has changed in the meantime, for example because you went back to the older version. The first snapshot, `-upgrade.db`, is still kept until RunnerHub starts successfully.

### Use another disk for snapshots

Mount the disk into the `control` container and set `RUNNERHUB_BACKUP_DIR` to the mount. RunnerHub doesn't change a directory that already exists, so prepare it on the host first. It must be private to the container's user, which has ID `10001`:

```bash
sudo install -d -m 0700 -o 10001 -g 10001 /mnt/backup-disk/runnerhub
```

### Restore a snapshot

Restoring replaces the whole database. Everything recorded since the snapshot is lost, including pool changes and job history.

1. List the snapshots:

   ```bash
   docker compose --env-file .env -f compose.yaml run --rm --no-deps --entrypoint runnerhub-restore control
   ```

2. Stop RunnerHub. The restore refuses to run while the control plane is using the database.

   ```bash
   docker compose --env-file .env -f compose.yaml stop
   ```

3. Restore one by name:

   ```bash
   docker compose --env-file .env -f compose.yaml run --rm --no-deps --entrypoint runnerhub-restore control runnerhub-20261222T030000.000Z-scheduled.db
   ```

4. To undo an upgrade, set `RUNNERHUB_IMAGE_TAG` to the old version now. Otherwise the new version upgrades the restored database again. Do this after step 3, because versions from before this feature don't have the restore command.
5. Start RunnerHub:

   ```bash
   docker compose --env-file .env -f compose.yaml up -d
   ```

The snapshot is checked first. RunnerHub refuses one that is damaged, or that has a `-wal`, `-shm` or `-journal` file beside it, because that means something opened it. The check finds structural damage, but can't notice every changed byte inside a record.

The database you replaced is kept in a directory beside the new one, `runnerhub.db.replaced-<time>`. To go back to it, restore it the same way, using the directory's full path (`/data/runnerhub.db.replaced-<time>`). Delete the directory when you no longer need it.

**If a restore is interrupted**, for example by a power cut, run the same restore command again:

- If it had already started to replace the database, running the command again finishes that restore, whichever snapshot you name, and prints where the previous database is.
- If it hadn't, the database is unchanged, and the command starts over.

Until you do, RunnerHub may refuse to start and log `a database restore was interrupted`. Older versions, which don't have the restore command, fail with `file is not a database` while the database is only partly replaced. The database isn't lost: run the restore again with the version that has the command.

After a restore:

- **Agents must enroll again.** An agent's credential changes each time it checks in, so an older database doesn't recognize it. The agent in this bundle does this by itself, using the enrollment token in `.env`. Other agents need a new enrollment token. Each one appears as a new host, and you can merge the old entry into it.
- Check for runner containers left over from jobs the restored database doesn't know about.
- If you revoked an agent's credentials or removed a host after the snapshot, do it again.

### What a full recovery needs

A snapshot contains the database only: pools, hosts, workers, job history and the audit log. Treat it as sensitive, because it can include registrations for runners that were starting at that moment.

It does **not** contain any of the following. RunnerHub doesn't copy credentials into snapshots.

| Not in a snapshot | Where it is | Without it |
| --- | --- | --- |
| The owner record | `runnerhub_runnerhub-data` volume | You have to claim RunnerHub again. With an App created from the dashboard, sign-in stays closed until you restore it |
| Browser sessions (`github-sessions.json`) | `runnerhub_runnerhub-data` volume | Everyone signs in again |
| MCP access grants (`mcp_access.json`) | `runnerhub_runnerhub-data` volume | MCP clients pair again |
| Redeployer settings (`deployer-bootstrap`), if you use it | `runnerhub_runnerhub-data` volume | Set up the redeployer again |
| The GitHub App created from the dashboard | `runnerhub_runnerhub-github-app` volume | Create a new App |
| An App's private key and client secret, if you created it by hand | The two files you set in `.env` | Generate new ones on GitHub |
| `.env` (enrollment token, agent secret, admin key) | Beside `compose.yaml` | Every agent enrolls again |
| The agent's credential and state | `RUNNERHUB_STATE_DIR` on the host | That agent enrolls again |

To recover on a new machine, you need both volumes, `.env` and any App secret files. Restore the data and GitHub App volumes as a pair, because the owner record is in the data volume.

Stop RunnerHub before copying the data volume. A copy taken while it's running can catch the database halfway through a change. If you can't stop it, include the `backups` directory in the copy and restore the newest snapshot from it.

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
