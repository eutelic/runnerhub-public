# Deploy RunnerHub on TrueNAS SCALE

This is the supported image-based deployment path for TrueNAS SCALE 24.10+.

RunnerHub now uses a **deploy first, connect repositories from the browser later** flow:

1. create one GitHub App;
2. deploy RunnerHub with the App's numeric App ID, client ID, client secret and private key;
3. open the RunnerHub dashboard;
4. sign in with GitHub;
5. install/manage the RunnerHub GitHub App and choose repositories;
6. click **Connect** beside a private repository;
7. use `runs-on: runnerhub` in that repository.

You no longer put a GitHub installation ID or repository URL in the TrueNAS YAML.

## Security model

The RunnerHub Docker agent mounts `/var/run/docker.sock` because it creates and deletes ephemeral runner containers. Treat the agent as root-equivalent trusted infrastructure. Workflow containers do not receive the host Docker socket.

The default `container-trusted` mode is intended for trusted private repositories. Use `container-dind` only when trusted workflows require Docker container actions, services or job containers.

Publisher runners use `container-dind` as a separate per-repository runner class. To make that class available while keeping ordinary runners on `container-trusted`, enable privileged-worker capability at deployment time and leave the default isolation trusted. Repositories still opt in individually from the dashboard.


Do not expose the dashboard directly to the public Internet. A LAN or Tailscale URL is appropriate. The GitHub OAuth callback and App setup flow are browser redirects, so the RunnerHub URL only needs to be reachable by the browser completing setup.

## 1. Prepare storage

Create:

```text
/mnt/tank/runnerhub
/mnt/tank/runnerhub/data
/mnt/tank/runnerhub/agent
/mnt/tank/runnerhub/secrets
```

Replace `tank` with your TrueNAS pool.

## 2. Create the GitHub App

Create one GitHub App, preferably owned by the same organization as RunnerHub.

Repository permissions:

```text
Administration: Read & write
Actions: Read-only
Pull requests: Read-only
Metadata: Read-only
```

Webhook:

```text
Inactive
```

Set the App URLs to your RunnerHub dashboard URL. If RunnerHub will be opened at:

```text
http://100.64.0.10:8787
```

configure:

```text
Homepage URL:
http://100.64.0.10:8787

Callback URL:
http://100.64.0.10:8787/auth/github/callback

Setup URL:
http://100.64.0.10:8787/auth/github/setup
```

Enable redirect after installation/update for the Setup URL.

RunnerHub performs the GitHub sign-in explicitly, so it does not require "Request user authorization during installation" to be enabled.

Record:

```text
App ID          numeric ID from the GitHub App settings
Client ID       Iv1...
Client secret   generated in the GitHub App settings
App slug        the URL slug from github.com/apps/<slug>
Private key     generated .pem
```

Do **not** choose repositories yet if you do not want to. Repository selection happens after RunnerHub is deployed.

## 3. Store the GitHub App secrets

### Local RunnerHub secrets

Place:

```text
/mnt/tank/runnerhub/secrets/github-app.pem
/mnt/tank/runnerhub/secrets/github-client-secret
```

Then:

```bash
sudo chmod 600 /mnt/tank/runnerhub/secrets/github-app.pem
sudo chmod 600 /mnt/tank/runnerhub/secrets/github-client-secret
```

### Scale Secrets

Both files can instead be supplied from protected Scale Secrets paths. Pass those paths to the generator with:

```text
--github-app-key-path
--github-client-secret-path
```

Mode `0444` is accepted for managed secret files when their containing directory is mode `0700`.

## 4. Host preflight

Default paths:

```bash
sudo bash deploy/truenas/preflight-host.sh /mnt/tank/runnerhub
```

External secret paths:

```bash
sudo bash deploy/truenas/preflight-host.sh \
  /mnt/tank/runnerhub \
  /mnt/tank/app-secrets/secrets/runnerhub_github_app \
  /mnt/tank/app-secrets/secrets/runnerhub_github_client_secret
```

The preflight checks TrueNAS/Docker readiness, RunnerHub datasets, the App private key, and the OAuth client secret.

## 5. Verify the release images

RunnerHub publishes:

```text
ghcr.io/eutelic/runnerhub-control
ghcr.io/eutelic/runnerhub-agent
ghcr.io/eutelic/runnerhub-bootstrap
ghcr.io/eutelic/runnerhub-scaleset
ghcr.io/eutelic/runnerhub-deployer
ghcr.io/eutelic/runnerhub-agent-updater
```

Verify the release:

```bash
bash deploy/truenas/check-images.sh --tag latest
```

Or pin one commit:

```bash
bash deploy/truenas/check-images.sh --tag sha-FULL_COMMIT_SHA
```

If the packages are private, TrueNAS needs a GHCR credential that can pull packages from `eutelic`.

## 6. Generate the TrueNAS YAML

Example using a Tailscale/LAN URL:

```bash
bash deploy/truenas/prepare-compose.sh \
  --root /mnt/tank/runnerhub \
  --github-app-id 123456789 \
  --github-client-id Iv1.EXAMPLE \
  --github-app-slug runnerhub-self-hosted-ci \
  --public-url http://100.64.0.10:8787 \
  --output runnerhub-truenas.yaml
```

With external secret files:

```bash
bash deploy/truenas/prepare-compose.sh \
  --root /mnt/tank/runnerhub \
  --github-app-id 123456789 \
  --github-client-id Iv1.EXAMPLE \
  --github-app-slug runnerhub-self-hosted-ci \
  --public-url http://100.64.0.10:8787 \
  --github-app-key-path /mnt/tank/app-secrets/secrets/runnerhub_github_app \
  --github-client-secret-path /mnt/tank/app-secrets/secrets/runnerhub_github_client_secret \
  --output runnerhub-truenas.yaml
```

Useful options:

```text
--port 8787
--isolation container-trusted
--allow-privileged-workers true   # permits opt-in runnerhub-publisher pools
--runnerhub-tag sha-FULL_COMMIT_SHA
--runner-image ghcr.io/actions/actions-runner:2.339.1@sha256:c42d2486c3e48af611257202bf1616cceaa916d5b56d5a1c84a5a138d206e84f
--dind-image docker:29.8.1-dind@sha256:3f3c01aaaebf7cce837356b688b7c059a4749f10bd7660dec7c58fc454a283f0
```

There is intentionally no `--github-installation-id` and no `--github-url`.

The dashboard port and the redeployer's port `8789` are published on every address of the NAS over plain HTTP, so anyone who can watch that network can read API keys and session cookies; use a trusted LAN, Tailscale or a TLS reverse proxy.

## 7. Install RunnerHub

In TrueNAS:

1. **Apps > Discover Apps**
2. **Custom App > Install via YAML**
3. Name it `runnerhub`
4. Paste `runnerhub-truenas.yaml`
5. Save

Startup order is now:

```text
init-secrets
    ↓
control
    ↓
agent
    ↓
dynamic scale-set manager
```

TrueNAS container health tracks whether the scale-set manager is running. Check the RunnerHub dashboard or Diagnostics for each pool's GitHub listener readiness. TrueNAS can show the app as running while a pool is starting or backing off, and pools become ready independently as their listeners connect.

No bootstrap container needs to create a repository pool before the UI can start.

## 8. Verify the pre-onboarding deployment

Run:

```bash
sudo bash deploy/truenas/verify.sh \
  /mnt/tank/runnerhub \
  http://127.0.0.1:8787
```

A valid fresh deployment may report:

```text
[note] no repositories connected yet; finish setup from the RunnerHub dashboard
```

That is expected.

The verifier checks:

- persistent RunnerHub credentials;
- App key and OAuth client secret;
- control health;
- GitHub browser authentication being enabled;
- API authorization boundaries;
- online Docker host;
- persisted agent identity;
- dynamic scale-set manager health when host Docker access is available;
- stale workers and orphan DinD sidecars.

## 9. Sign in and connect repositories

Open the exact URL configured as `--public-url`.

The dashboard shows:

```text
Sign in with GitHub
```

After sign-in, choose:

```text
Add / manage accounts
```

GitHub then lets you install the RunnerHub App on your user/org and choose **All repositories** or **Only select repositories**.

After GitHub redirects back to RunnerHub, the dashboard lists repositories available through every installation of that App that the signed-in RunnerHub owner can access. Repositories are grouped by GitHub account, so a personal installation and one or more organization installations can be used by the same RunnerHub deployment.

### Personal repositories and multiple accounts

To use both organization repositories and personal repositories with one RunnerHub deployment, configure the GitHub App as **Any account** rather than **Only on this account**. GitHub only allows a private/owner-only App to be installed on the account that owns it.

Then use **Add / manage accounts** in RunnerHub and install the same GitHub App on each desired account:

1. install it on the organization, such as `eutelic`;
2. install it on the personal account, such as `Octouser`;
3. choose **All repositories** or the specific repositories RunnerHub should access on each account.

RunnerHub discovers all accessible installations through the signed-in user's GitHub App user token and shows each account separately. No second RunnerHub deployment, PAT, or second GitHub App is required.

RunnerHub continues to reject public repositories by default. This is intentional because self-hosted runners attached to public repositories require a stronger untrusted-contribution threat model. Private personal repositories can be connected normally.


### Enable a publisher runner for a repository

For Docker builds and image publishing, deploy RunnerHub with publisher capability enabled while leaving the normal runner class trusted:

```bash
bash deploy/truenas/prepare-compose.sh \
  --root /mnt/tank/runnerhub \
  --github-app-id 123456789 \
  --github-client-id Iv1.EXAMPLE \
  --github-app-slug runnerhub-self-hosted-ci \
  --public-url http://100.64.0.10:8787 \
  --isolation container-trusted \
  --allow-privileged-workers true \
  --output runnerhub-truenas.yaml
```

This does **not** make normal `runnerhub` jobs privileged. It only lets the host advertise the separate Docker-capable class. In the repository card, enable **Publisher runner** and use `runs-on: runnerhub-publisher` for Docker/image jobs. Normal CI continues to use `runs-on: runnerhub`.

Publisher pools are repository-scoped and can be disabled independently. They use a private Docker-in-Docker daemon rather than exposing the TrueNAS host Docker socket to workflow jobs.

### Automatic CPU/RAM sizing

Each standard, publisher, or custom runner pool can opt into **Auto-size CPU/RAM from observed job usage**. Resource learning is pool-specific, so a repository's standard runner, publisher runner, and custom profiles learn independently.

The sizing policy is intentionally conservative:

- the most recent 50 well-sampled completed jobs (two or more runtime samples) are considered, together with any short single-sample jobs that finished in the same span; a burst of tiny jobs (cron prunes, labelers) therefore cannot push real builds out of the learning window;
- at least 5 well-sampled jobs are required before an automatic upsize;
- CPU targets use the observed p95 per-container peak of well-sampled jobs plus 25% headroom; single-sample jobs can only raise the CPU tail and RAM maximum, never dilute the p95; RAM targets use the maximum recent valid per-container peak plus 25% headroom because memory is a hard failure boundary; targets are rounded to 0.25 CPU and 0.5 GiB RAM steps;
- automatic downsizing requires at least 25 valid jobs with at least two runtime samples each; when a recent job's CPU peak exceeds the p95-based target, CPU shrinks only to that observed peak instead of being held at its previous size;
- auto-sized CPU growth is capped so the pool's configured max concurrency fits on its best compatible host, using the same placement-domain capacity as admission, the pool's RAM/disk/GPU requests and the legacy DinD x2 reservation where it applies. CPU is compressible: parallel builds saturate whatever quota they receive, so without a cap "peak + headroom" ratchets upward and starves concurrency. The cap only stops growth; it never forces a reduction, so a host going offline cannot make sizes oscillate. RAM is never capped this way because it is a hard failure boundary;
- ordinary failed jobs are excluded, while any recent OOM-killed job raises the memory floor even when it falls outside the p95 tail;
- impossible or incompatible telemetry is ignored rather than allowed to inflate the learned size;
- a recommendation is applied only when it still passes RunnerHub policy and can fit at least one compatible host.

For `container-dind` publisher/Docker-capable runners, the meaning of the configured CPU and RAM depends on the host. On a Docker host that passes the aggregate cgroup probe (`feature.aggregateResourceGroups`), they are the **total logical-worker budget** shared by the Actions runner and its private DinD sidecar, reserved once, and learning uses the aggregate usage of that shared cgroup. On hosts without it (dashboard shows `legacy x2` and a `docker.aggregate-fallback-reason`), each outer container gets the full envelope and RunnerHub reserves two envelopes; samples from those workers are excluded from DinD learning because they cannot be converted into a total-worker measurement. TrueNAS uses Docker's `cgroupfs` driver. There the stock app agent can qualify through per-worker budget containers (dashboard: `aggregate (budget container)`) once `RUNNERHUB_DOCKER_BUDGET_CONTAINER=true` is set in its environment, with no cgroup-mount or capability change. The setting is off by default, pending a security decision and the acceptance checklist in [docs/providers/docker.md](../../docs/providers/docker.md#cgroupfs-driver-hosts-budget-containers).

Changing a pool's CPU, RAM, GPU request, isolation mode, runner image, or machine selector manually starts a new learning window. Turning auto-size on for an existing pool also starts fresh rather than immediately acting on usage collected while automation was disabled. The dashboard also provides **Reset learning** for one runner class and **Reset all learning** for every runner class in a repository. Resetting is non-destructive: historical worker/audit records remain available, but only runners created after the reset join the new learning cohort; an older runner that finishes after the reset is still excluded. Reset does not itself change the currently configured CPU/RAM.

Because runtime usage is sampled periodically, very short bursts can be missed. RunnerHub refuses to auto-downsize until at least 25 jobs have two or more runtime samples, and OOM kills are treated as memory-limit pressure. Users with unusually bursty workloads should still review the displayed CPU p95, RAM maximum, and learning coverage.

For each private repository you want RunnerHub to serve, click:

```text
Connect
```

RunnerHub then:

1. verifies the selected repository belongs to an App installation accessible to the signed-in user;
2. creates a repository-scoped RunnerHub pool;
3. stores the GitHub installation ID with that pool;
4. exposes it to the dynamic scale-set manager;
5. starts an outbound GitHub scale-set listener;
6. creates/resolves the `runnerhub` scale set;
7. reports **Ready** only after the GitHub scale-set listener and message session are established.

The dashboard shows **Pending/Starting/Ready/Error** per repository. Creating the local pool is not treated as a successful GitHub connection. Listener failures are surfaced in the dashboard and retried by the dynamic manager.

No Compose edit or container restart is required.

The first GitHub user to complete sign-in becomes the local RunnerHub owner. That owner identity is persisted in the RunnerHub data directory. Browser sessions are also persisted server-side in `data/github-sessions.json` with mode `0600`, so normal control-plane restarts and redeploys do not require another GitHub sign-in. Expiring GitHub App user access tokens are refreshed automatically while the 90-day browser session remains valid; signing out removes the persisted session.

API-key administration remains available as a fallback.

## 10. Run a smoke workflow

In a connected repository:

```yaml
name: RunnerHub smoke

on:
  workflow_dispatch:

jobs:
  smoke:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@v6
      - run: |
          uname -a
          echo "RunnerHub smoke test passed"
```

Dispatch the workflow. The dynamic listener should receive demand, RunnerHub should create an ephemeral worker, and the worker should be removed afterward.

## 11. Optional post-onboarding verification

If you want `verify.sh` to assert one specific pool after connecting a repo, pass the pool ID and runner label:

```bash
sudo bash deploy/truenas/verify.sh \
  /mnt/tank/runnerhub \
  http://127.0.0.1:8787 \
  POOL_ID \
  runnerhub \
  container-trusted
```

The pool ID is visible through the RunnerHub API/dashboard. When a pool ID is supplied, the verifier also requires that pool's runtime scale-set listener status to be `ready`.

## Docker workflow compatibility

Default:

```text
container-trusted
```

This does not provide Docker inside workflow jobs.

For trusted repositories that require Docker actions/services/job containers, generate with:

```bash
--isolation container-dind
```

This enables a private privileged Docker-in-Docker sidecar per worker rather than mounting the TrueNAS host Docker socket into workflow containers.

## Persistence and backup

Back up:

```text
data/
agent/
secrets/
```

The `data/` directory contains the persisted GitHub owner claim and `github-sessions.json`. The session file contains GitHub OAuth access/refresh credentials and is written with mode `0600`, so protect `data/` backups as sensitive material. The GitHub App private key and client secret may be local under `secrets/` or externally managed.

Take a recursive ZFS snapshot of the parent dataset, or stop the app before copying the files. Copying `data/` file by file while RunnerHub is running can catch the database halfway through a change.

### Database snapshots

RunnerHub also saves its own database snapshots in `data/backups/`: one a day, keeping 7, and one before the first start of a new version, keeping 3. Existing apps get this with the new image, without a YAML change. To change it, set these on the `control` service:

```yaml
RUNNERHUB_BACKUP_ENABLED: "true"
RUNNERHUB_BACKUP_INTERVAL: 24h
RUNNERHUB_BACKUP_KEEP: "7"
RUNNERHUB_BACKUP_DIR: ""   # empty means /data/backups
```

These snapshots contain only the database. They don't include the owner claim, `github-sessions.json`, `agent/`, `secrets/` or the app's YAML, and they're on the same pool, so they don't replace the backup above. See [Backups](../../docs/SELF_HOSTING.md#backups) for what each missing file means, and for what happens when a snapshot fails.

To restore one:

1. Stop the RunnerHub app in TrueNAS and wait until it shows as stopped.
2. In a TrueNAS shell, list the snapshots. Use your own data path and the control image the app uses:

   ```bash
   sudo docker run --rm -v /mnt/tank/runnerhub/data:/data -e RUNNERHUB_DB=/data/runnerhub.db \
     --entrypoint runnerhub-restore ghcr.io/eutelic/runnerhub-control:latest
   ```

3. Run the same command again with the snapshot's name at the end. It refuses if the control plane is still running or the snapshot is damaged. The database it replaces is kept in `data/runnerhub.db.replaced-<time>/`. If the command is interrupted, run it again before starting the app.
4. To undo an upgrade, set the app's images to the previous `sha-` tag. With `:latest`, the new version upgrades the restored database again.
5. Start the app.

If you set `RUNNERHUB_BACKUP_DIR` to another mount, add the same mount and variable to the command. That directory must have mode `0700` and belong to user `10001`; RunnerHub doesn't change it for you.

Agents must enroll again after a restore, because their credentials change each time they check in. See [After a restore](../../docs/SELF_HOSTING.md#restore-a-snapshot).

## Updates and rollback

The template defaults to `:latest` with `pull_policy: always`.

The control service passes the selected RunnerHub agent image to native SSH
onboarding as `RUNNERHUB_MACHINE_AGENT_IMAGE`. A KVM agent installed through
**Hosts → Set up KVM** therefore uses the same release tag as the TrueNAS
agent rather than an unrelated moving `:latest` tag. This setting is generated
by the template and should not be replaced with a different image revision.

**Existing Custom App upgrades:** merely pulling a newer control image will not add
new Compose environment variables. Regenerate the Custom App YAML with the
matching `prepare-compose.sh` release before updating, or add
`RUNNERHUB_MACHINE_AGENT_IMAGE` explicitly to the existing control service
with the *same immutable agent image reference* already used by the agent
service. Preserve the current state volumes and secrets; never reinstall
from scratch just to introduce this variable.

For a deterministic deployment:

```bash
--runnerhub-tag sha-FULL_COMMIT_SHA
```

Validate the image set first:

```bash
bash deploy/truenas/check-images.sh --tag sha-FULL_COMMIT_SHA
```

All RunnerHub services should always move together to the same release SHA.

## Optional automatic Custom App redeployments

### Dashboard setup

Current RunnerHub releases can install or update the standalone TrueNAS redeployer from the **Deployments** card in the dashboard. The wizard asks for the TrueNAS WSS endpoint and a service account/API key with `APPS_READ` + `APPS_WRITE`. The wizard's redeployer port defaults to `8790`; change it if another TrueNAS app already uses that port. The manual `deployer.compose.yaml` template publishes `8789` instead. RunnerHub discovers the host path backing the current app's `/data` mount through TrueNAS; the UI keeps a data-path field only as an override. The RunnerHub app name and health URL are prefilled.

RunnerHub then:

1. creates a random target-specific workflow token;
2. writes the TrueNAS API key and deployment policy beneath `/data/deployer-bootstrap` with private permissions;
3. generates the standalone deployer Compose configuration;
4. creates or updates the separate `runnerhub-deployer` TrueNAS Custom App through `app.create` / `app.update`;
5. records non-secret bootstrap state so the dashboard can show deployer health; and
6. returns the workflow token once so it can be saved as the repository Actions secret `RUNNERHUB_DEPLOY_TOKEN`.

The API key is never written to the RunnerHub database or embedded in the generated Compose YAML. Re-running the wizard rotates the deployment token and updates the standalone app.

The manual setup below remains available for installations that do not want to grant the RunnerHub control plane one-time TrueNAS app-management access.

RunnerHub can run a small deployment coordinator as a **separate TrueNAS Custom App**. Keep it separate from the main `runnerhub` app: this allows the deployer to update RunnerHub itself without being terminated by the redeploy it is coordinating.

The deployer never gives a workflow the TrueNAS API key or the host Docker socket. A workflow receives only a target-specific RunnerHub deployment token. The server-side policy maps that target to one fixed TrueNAS app and optional health URL.

### Upgrading RunnerHub itself to a published release

The public source has no workflow that publishes images or redeploys
RunnerHub, so you upgrade the app yourself. Neither path below has been tried
against a real release yet. The image tag you run decides which path to take.

**You stay on `:latest`.** This is the template default and the normal choice if
you use the redeployer. `:latest` moves only when a maintainer publishes from
the main branch, so it can be older or newer than the newest release. For one
particular release, use its version tag.

1. Read the release notes. If the release adds Compose settings, run
   `prepare-compose.sh` from its checkout with your original options and without
   `--runnerhub-tag`. Do not save the output in TrueNAS yet.
2. Pause new workers and wait (step 2 below).
3. Redeploy the `runnerhub` app in TrueNAS so it pulls the new images. If you
   made new YAML, replace the app's YAML with it and save instead. The template
   sets `pull_policy: always`, so this pulls too. Replacing YAML drops manual
   edits.
4. Verify and resume (steps 4 and 5 below).

**You use version tags.** Self-redeploy then needs
`"self_redeploy_mode": "pinned"` and a `FULL_ADMIN` key.

1. Pick a release `vX.Y.Z` and read its notes. Check its images:

   ```bash
   bash deploy/truenas/check-images.sh --tag vX.Y.Z
   ```

2. Pause new workers. Read the admin key on the NAS, then call the API from the
   same shell:

   ```bash
   RUNNERHUB_ADMIN_KEY="$(sudo cat /mnt/tank/runnerhub/secrets/admin-key)"
   curl --fail-with-body -X POST -H "Authorization: Bearer $RUNNERHUB_ADMIN_KEY" \
     http://TRUENAS_HOST:8787/api/v1/maintenance/pause
   ```

   Keep the `generation` from the reply. Repeat a `GET` of
   `/api/v1/maintenance` until `activeWorkers` is `0`.
3. From a checkout of that release, run `prepare-compose.sh` with your original
   options and `--runnerhub-tag vX.Y.Z`. In TrueNAS, edit the `runnerhub`
   Custom App, replace its YAML with the output and save. This drops any edits
   you made to the YAML by hand, so copy the old YAML first and apply them again.
4. Wait until TrueNAS shows the app as running. On the NAS, run:

   ```bash
   sudo bash deploy/truenas/verify.sh /mnt/tank/runnerhub http://127.0.0.1:8787
   ```

   If your GitHub secret files are outside `/mnt/tank/runnerhub/secrets`, pass
   them as arguments 6 and 7:

   ```bash
   sudo bash deploy/truenas/verify.sh /mnt/tank/runnerhub http://127.0.0.1:8787 \
     "" "" "" /path/to/github-app.pem /path/to/github-client-secret
   ```

5. Resume:

   ```bash
   curl --fail-with-body -X POST -H "Authorization: Bearer $RUNNERHUB_ADMIN_KEY" \
     -H "Content-Type: application/json" -d '{"generation":"GENERATION"}' \
     http://TRUENAS_HOST:8787/api/v1/maintenance/resume
   ```

Neither path changes the `runnerhub-deployer` app. If you installed it, keep it
on `:latest` and redeploy that app in TrueNAS to pull the new image. To pin it
instead, use an `@sha256:...` digest, which this command shows:

```bash
docker buildx imagetools inspect ghcr.io/eutelic/runnerhub-deployer:vX.Y.Z
```

Do not put a version tag on the redeployer. The dashboard wizard and **Repair
deployer** would no longer recognize the app as theirs and would refuse it.
Running the wizard again puts it back on `:latest`.

### Self-redeployment through the redeployer (maintenance/drain)

The redeployer can also redeploy RunnerHub when a release pipeline of your own
asks it to. It must be a **separate TrueNAS Custom App**, not a service inside
the `runnerhub` app that it restarts.

Self-redeploy needs the `control` service on the `:latest` tag, which is the
normal choice if you use the redeployer. After a manual upgrade to a version tag
it fails its preflight check. To redeploy from a version tag, set
`"self_redeploy_mode": "pinned"` on the `runnerhub` target and use a
`FULL_ADMIN` key. Pinned mode changes only the control image.

Send `POST /api/v1/deployments/runnerhub` with the workflow token. The JSON
body needs `sha` (the 40-character source commit), `run_id` (a string of digits) and
`image_digest` (the control image's `sha256:` digest).

1. The deployer immediately returns HTTP **202 Accepted**, so that a requesting
   RunnerHub CI job can **exit before the drain**.
2. It tells RunnerHub to pause new worker admissions in a SQLite-persisted
   maintenance state. GitHub Actions jobs stay queued instead of being
   provisioned. Already-running jobs on all hosts keep working.
3. Only after there are **zero active/provisioning/cleanup-reserved workers**
   does it ask TrueNAS to pull and redeploy the RunnerHub app. It verifies the
   new app's health, its readiness (`/readyz`) and the exact maintenance
   generation, then resumes admissions. The default drain deadline is four hours.
4. If draining times out **before** an app update, the deployer attempts to
   resume admissions and reports failure. If TrueNAS redeployment or health
   verification fails **after an update was attempted**, admissions remain
   paused for manual recovery. There is no unverified automatic rollback.

An authenticated deployment status is available using the workflow token at
`GET /api/v1/deployments/runnerhub/status`. The RunnerHub **Deployments**
dashboard shows the global maintenance pause and number of remaining workers.

The local administrator can inspect the control plane using
`GET /api/v1/maintenance`. If a deployment fails and maintenance remains
paused, investigate the TrueNAS app, published images, and worker records
**before** using the admin-only
`POST /api/v1/maintenance/resume` with the matching current generation.
Never resume blindly if a redeploy is still running.

The workflow authorization token is separate from the TrueNAS API key and
the control-plane admin credential. The redeployer stores its trusted
maintenance credential as a protected Compose secret.

In `latest` mode the deployer never edits the stored Compose file. The
RunnerHub app's `control` service must use
`ghcr.io/eutelic/runnerhub-control:latest`. After the drain it runs
`app.pull_images` with redeploy and waits for the TrueNAS job and for the app to
return to RUNNING. It then trusts whatever `:latest` TrueNAS pulled, using
TrueNAS's own registry login, and records that digest in the deployment status.
It does not check GHCR beforehand. `:latest` must only move forward (image
publishing moves it only from the current head of the main branch), so the pulled
image is the requested one or a newer publish. This only needs the
`APPS_READ` and `APPS_WRITE` roles, plus permission to see its own TrueNAS
jobs. A failure before TrueNAS is asked to pull reopens CI admissions. A
failure after that point keeps them paused for review.

The `runnerhub` target's `timeout_seconds` (bootstrap default 600, maximum
900) bounds the TrueNAS redeploy and, separately, the health wait. TrueNAS only
reports the app RUNNING once every service is healthy, and the scale-set
service starts its listeners about one every 10 seconds. Give large fleets
enough time, or a healthy redeploy ends in `recovery_required` with CI paused.

When `self_redeploy_mode` is unset, the deployer picks the mode per request:
`latest` if the control service tracks `:latest`, or `pinned` if it is on a
`sha-` commit tag or on `@sha256:…`, as an earlier pinned deploy leaves it. Setting `"self_redeploy_mode": "pinned"`
on the `runnerhub` target instead
rewrites the control image to `@sha256:…` through `app.update`. TrueNAS only
allows custom Compose updates for identities with the `FULL_ADMIN` role, so
only opt in to pinned mode if you accept a full-admin deployer key. In both
modes the deployer fails closed if it cannot verify the running image.

### TrueNAS prerequisite: TLS

TrueNAS 25.04 revokes a user-linked API key if it is submitted over insecure HTTP/WebSocket transport. Configure HTTPS for the TrueNAS management/API endpoint before enabling the deployer. The deployer intentionally accepts only a `wss://` TrueNAS URL.

Create a dedicated local service user for the deployer and grant only the application roles it needs:

```text
APPS_READ
APPS_WRITE
```

Create a user-linked API key for that service user and save it to:

```text
/mnt/tank/runnerhub-deployer/secrets/truenas-api-key
```

### Create the deployment policy

Generate a random workflow token and store only its SHA-256 digest in the deployer policy:

```bash
token="$(openssl rand -hex 32)"
printf '%s\n' "$token"
printf '%s' "$token" | sha256sum
```

Keep the plaintext token in the repository's GitHub Actions secret (for example `RUNNERHUB_DEPLOY_TOKEN`). Put the digest in a policy copied from `deployments.example.json`:

```json
{
  "targets": [
    {
      "id": "sample-app",
      "repository": "eutelic/sample-app",
      "app": "sample-app",
      "image": "ghcr.io/eutelic/sample-app:latest",
      "token_sha256": "REPLACE_WITH_64_HEX_SHA256",
      "health_url": "http://TRUENAS_HOST:3001/health",
      "timeout_seconds": 120
    }
  ]
}
```

The workflow cannot override `repository`, `app`, `image`, or `health_url`; those values are trusted server-side configuration. The repository and image fields are also written to the deployment audit from policy rather than accepted from workflow input.

Store the policy at:

```text
/mnt/tank/runnerhub-deployer/config/deployments.json
```

Create a persistent audit directory:

```text
/mnt/tank/runnerhub-deployer/data
```

### Install the standalone deployer

Copy `deploy/truenas/deployer.compose.yaml`, replace:

```text
/mnt/POOL/runnerhub-deployer
TRUENAS_HOST
runnerhub_deployer
```

and install it as a second TrueNAS Custom App, for example named `runnerhub-deployer`.

The default published port is `8789`. Keep this endpoint on LAN/Tailscale/private infrastructure rather than exposing it directly to the public Internet.

For a TrueNAS certificate signed by a private CA, mount the CA certificate and set `RUNNERHUB_TRUENAS_CA_FILE`. `RUNNERHUB_TRUENAS_TLS_INSECURE_SKIP_VERIFY=true` is available only as an explicit private-network/testing escape hatch; encrypted transport is still required.

### Manage other TrueNAS apps from the RunnerHub dashboard

After the standalone redeployer and the RunnerHub control plane have both been
updated to the release that includes managed apps, open **Deployments → TrueNAS
apps**. RunnerHub discovers installed apps through the existing standalone
redeployer; the TrueNAS API key stays on the server.

1. Enable the **Enable redeploy** checkbox next to an app.
2. Click **Redeploy now** and confirm. The deployer pulls the configured images,
   redeploys the TrueNAS app, waits for `RUNNING`, and audits the result.
3. Uncheck the box to revoke dashboard redeployment permission without changing
   or uninstalling the TrueNAS app.

Enabled apps are saved to the deployer's persistent `/data/managed-apps.json`.
The existing RunnerHub self-redeploy target and the standalone deployer are
protected from this manual flow; they retain their own deployment controls.
No additional GitHub Action secrets, policy hashes, or YAML editing are required
for manual dashboard redeploys.

**Automatic redeploys after verified image publishing are not enabled by this
checkbox.** That integration is separate, so selecting a checkbox alone cannot
cause an unexpected redeploy when a workflow completes.

### Opt in to automatic redeploy after publishing

Under **Deployments → TrueNAS apps**, enable manual redeploy for an app.
When a custom Compose app runs a matching mutable GHCR image
(`ghcr.io/OWNER/REPOSITORY:latest`), you can also turn on
**Auto-redeploy after successful image publishing**. The publishing
repository must be private, connected to RunnerHub, and use `main` as its
default branch.

Choose the connected publishing GitHub repository and the installed image.
RunnerHub automatically selects the repository and image if it can find one
unambiguous match. Leave the workflow filename blank to use the repository's
single active workflow whose filename mentions both "publish" and "image"
(`publish-image.yml`, `publish-images.yml`, ...). A typed filename that does
not exist is only swapped for its image/images counterpart
(`publish-images.yml` <-> `publish-image.yml`); other typos are rejected with
the candidates. Type the filename when a repository has several such
workflows. It will refuse to enable automatic redeploy
unless the image appears in TrueNAS' actual app inventory and exactly
matches the publishing repository's GHCR image path.

The control plane uses its existing GitHub App `Actions: read` permission.
It checks the selected `main` branch workflow approximately every 90 seconds
and only redeploys when a **new**, **completed**, **successful**
`push`/`workflow_dispatch` run of the exact workflow is observed.
At opt-in, it takes the current latest workflow run as its baseline,
so previously successful runs do not immediately trigger a deployment.

A persistent per-app run cursor (in
`/data/deployer-bootstrap/config/automatic-publishing.json`) prevents
repeated deploys on restart. A failed redeploy is recorded, is not retried
automatically, and holds newer releases; use **Redeploy now** after
diagnosing the failure. The app's row shows why a run was skipped or what an
automatic redeploy is waiting for. Disabling manual redeploy also removes the automatic watch.
RunnerHub's own CI-control app and the deployer itself remain protected.

The redeploy is the same TrueNAS `app.pull_images` (with `redeploy: true`)
used by **Redeploy now**: TrueNAS pulls `:latest` and recreates the app, which
needs only `APPS_READ`/`APPS_WRITE`. The app's Compose file is never
rewritten. Enter the workflow file that actually publishes the image
(for example `publish-image.yml`); a missing file is reported by name.

This feature does **not** require manually editing GitHub Actions secrets
or publishing workflow YAML. It assumes the selected workflow really
publishes the installed GHCR image before reporting success; it does not
independently verify that the OCI registry digest changed (that needs a
read-only GHCR token). Publishing workflows must perform their
own image publication and integrity checks. GitHub App permissions must
include Actions-read access to the repository. Apps with digest-pinned tags,
other registries or unlinked images can still use manual **Redeploy now**
but are not eligible for automatic redeploy. See
[`docs/AUTO_PUBLISH_VERIFICATION.md`](../../docs/AUTO_PUBLISH_VERIFICATION.md).

### Trigger from GitHub Actions

A self-hosted RunnerHub job that can reach the deployer can request only its preconfigured target:

```yaml
deploy:
  needs: publish
  runs-on: runnerhub
  steps:
    - name: Redeploy TrueNAS app
      env:
        DEPLOY_TOKEN: ${{ secrets.RUNNERHUB_DEPLOY_TOKEN }}
        DEPLOY_URL: http://TRUENAS_HOST:8789
      run: |
        # Strip whitespace: a trailing newline in the secret ends the header
        # block early and the deployer then rejects the body as invalid JSON.
        DEPLOY_TOKEN="${DEPLOY_TOKEN//[$'\t\r\n ']/}"
        curl --fail-with-body \
          -X POST \
          -H "Authorization: Bearer $DEPLOY_TOKEN" \
          -H "Content-Type: application/json" \
          "$DEPLOY_URL/api/v1/deployments/sample-app" \
          -d "{\"repository\":\"$GITHUB_REPOSITORY\",\"sha\":\"$GITHUB_SHA\",\"run_id\":\"$GITHUB_RUN_ID\"}"
```

For each deployment the coordinator:

1. authenticates the target-specific token;
2. acquires a per-app deployment lock;
3. calls TrueNAS `app.pull_images(app, {"redeploy": true})` and waits for the job result;
4. waits for the app state to become `RUNNING`;

The deployer also runs the configured HTTP health check, when present. It appends a sanitized record to `/data/deployments.jsonl`.

Ordinary targets use their configured image and pull policy. RunnerHub's own
redeploy tracks `:latest` unless pinned mode applies (see above). If the
control image uses a version tag such as `:v0.1.0`, that redeploy fails its
preflight check before CI is paused, unless `self_redeploy_mode` is explicitly
`pinned`. The dashboard shows only each app's last deployment. GitHub OIDC authorization, rollback and
a full deployment history in the dashboard are not implemented.

## Troubleshooting

Check in this order:

1. `init-secrets`: App PEM/internal secret problems.
2. `control`: database, OAuth config, client secret, callback/public URL.
3. `agent`: Docker socket/enrollment/state path.
4. `scaleset`: dynamic manager access to the control API/App key.
5. after connecting a repo: App installation permission or GitHub scale-set listener errors.

If sign-in redirects to the wrong host, `RUNNERHUB_PUBLIC_URL` does not match the URL you configured in the GitHub App.

If a repo does not appear, use **Add / manage accounts** and verify that repository is selected in the GitHub App installation.

If a repo appears but connecting it fails, verify it is private and that the App still has Administration read/write, Actions read-only, and Metadata read-only on it.

No inbound GitHub webhook is required.
