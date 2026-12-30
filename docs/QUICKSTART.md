# RunnerHub alpha quickstart

RunnerHub runs ephemeral GitHub Actions workers on compute you already own. An ephemeral worker runs one job and is then deleted.

The recommended setup is now:

```text
deploy RunnerHub
      ↓
Sign in with GitHub
      ↓
Add / manage accounts (install the GitHub App)
      ↓
select repositories
      ↓
Connect
      ↓
runs-on: runnerhub
```

Repository installation IDs and repository URLs no longer need to be copied into the normal image-based deployment configuration.

## 1. Create the GitHub App

For `github.com` image-based Docker deployments, you can skip manual App creation and create the App directly from the dashboard after starting RunnerHub (see Section 2). Environment-variable configuration takes precedence when set. For GitHub Enterprise Server, read [what works there](#github-enterprise-server) first.

To create the GitHub App manually:

Repository permissions:

```text
Administration: Read & write
Actions: Read-only
Pull requests: Read-only
Metadata: Read-only
```

For organization runner pools, also set the organization permission **Self-hosted runners: Read & write**.

Disable webhooks.

Set the App's:

```text
Homepage URL    <RUNNERHUB_PUBLIC_URL>
Callback URL    <RUNNERHUB_PUBLIC_URL>/auth/github/callback
Setup URL       <RUNNERHUB_PUBLIC_URL>/auth/github/setup
```

Enable redirect after installation/update for the Setup URL.

Generate:

- a client secret;
- an RSA private key.

Record:

- numeric App ID;
- client ID;
- client secret;
- App slug;
- private key.

The App does not need to be installed on a repository before RunnerHub itself is deployed.

## 2. Deploy RunnerHub

For TrueNAS SCALE, follow [the TrueNAS guide](../deploy/truenas/README.md).

For image-based Docker, configure `RUNNERHUB_PUBLIC_URL`, `RUNNERHUB_GITHUB_APP_DIR` (preset to `/github-app` in `deploy/docker/compose.release.yaml`), and an admin API key (`RUNNERHUB_API_KEYS` directly, or derived by `control-entrypoint.sh` from `RUNNERHUB_ADMIN_KEY` + `RUNNERHUB_SCALESET_KEY`). Then either leave the GitHub App environment variables unset to create the App from the dashboard (`github.com` only, stored in `RUNNERHUB_GITHUB_APP_DIR`; see [Create the App with a setup link](#create-the-app-with-a-setup-link)) or configure them explicitly:

```dotenv
RUNNERHUB_GITHUB_APP_ID=123456789
RUNNERHUB_GITHUB_APP_CLIENT_ID=Iv1.your-client-id
RUNNERHUB_GITHUB_APP_SLUG=your-app-slug
RUNNERHUB_GITHUB_OWNER=your-github-login
RUNNERHUB_PUBLIC_URL=http://runnerhub-host:8080
RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=/absolute/path/github-app.pem
RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=/absolute/path/github-client-secret
```

The release Compose stack starts:

- control plane;
- Docker host agent;
- dynamic scale-set manager, which listens to GitHub for jobs through a runner scale set (GitHub's autoscaling set of runners).

The scale-set container health check reports manager process liveness. It does not imply that every GitHub listener is ready. RunnerHub reports readiness per pool in the dashboard and Diagnostics, including ready/total counts and details for unavailable listeners; job admission for each pool stays blocked when readiness cannot be confirmed ("fail-closed").

Keep the scale-set manager's dedicated `scaleset-state` volume across upgrades.
It records the name and GitHub ID of runners awaiting admission or cleanup.
It never stores a "just-in-time" (JIT) configuration: the short-lived data that registers one runner.

Upgrade the controller before the listener. When a pending admission has no
matching worker, the listener asks the controller to record a terminal entry
without reserving capacity. This prevents a delayed request from dispatching
that worker after cleanup. Older controllers reject this request and the
listener retains the registration until the controller is upgraded.
If the lookup fails or identities conflict, it keeps the record and retries before provisioning
another runner. Check controller connectivity and the listener logs before
changing storage or pool settings.

For a standalone listener, set `RUNNERHUB_SCALESET_STATE_DIR` to an existing private,
writable persistent directory. It defaults to `runnerhub-scaleset-state` in the
working directory. Keep that directory separate for each installation.

### Build the release stack from source

The release Compose file only pulls images. To run it with images built from your checkout, build the three under a tag of your own, generate `deploy/docker/.env` with that tag, and start with `--pull never`.

The build needs the Docker buildx plugin. Without it, it fails with `failed to parse platform`. Check that this command prints a version before you start:

```bash
docker buildx version
```

Then build and start:

```bash
for target in control agent scaleset; do
  docker build -f deploy/docker/Dockerfile --target "$target" -t "ghcr.io/eutelic/runnerhub-$target:local" .
done
RUNNERHUB_IMAGE_TAG=local bash deploy/docker/init-release-env.sh
bash deploy/docker/start-release.sh --pull never
```

**Add machine** can't use these images: the new machine pulls the agent from a registry, and `runnerhub-agent:local` is in none. Before you add one, set `RUNNERHUB_MACHINE_AGENT_IMAGE` in `deploy/docker/.env` to an image it can pull, either a published release such as `ghcr.io/eutelic/runnerhub-agent:vX.Y.Z` or your own build pushed to your registry, and run the last command again.

`init-release-env.sh` refuses to overwrite an existing `.env`, such as one made for the source Compose stack. In that case, use `RUNNERHUB_IMAGE_TAG=local bash deploy/docker/init-release-env.sh release.env` and start with `docker compose --env-file release.env -f deploy/docker/compose.release.yaml up -d --pull never`.

### GitHub Enterprise Server

Support is limited, and nothing has been tried on a real Enterprise Server. It was only tested against a fake server.

- The oldest supported version is 3.19. RunnerHub asks for REST API version `2026-03-10` and uses `2022-11-28` when the server refuses it. GitHub's documentation lists only the older version for 3.19 and 3.20. If the server refuses both, the error says so and names the server.
- Use the source Compose stack (`deploy/docker/compose.yaml`), whose listener serves one repository. Create the GitHub App on your server, then set `RUNNERHUB_GITHUB_API_URL` to `https://HOST/api/v3` and `RUNNERHUB_GITHUB_URL` to `https://HOST/OWNER/REPOSITORY`.
- These work with `github.com` only: the dashboard's GitHub sign-in, **Connect** and App setup, shared organization pools, and the dynamic scale-set manager that the release and TrueNAS stacks use. Links to runs also point to `github.com`.

### Create the App with a setup link

The release bundle's `start.sh` prints this link when it starts RunnerHub; see [Self-hosting](SELF_HOSTING.md#2-start-runnerhub). Otherwise, once the stack is running without a GitHub App, print a one-time setup link in the folder with `compose.yaml`:

```bash
docker compose exec control runnerhub-setup-link
```

From a repository checkout, add the options you started the stack with, for example `docker compose --env-file deploy/docker/.env -f deploy/docker/compose.release.yaml exec control runnerhub-setup-link`.

Open the link, choose **My personal account** or **An organization**, and create the App on GitHub. For a personal App, RunnerHub then shows the account GitHub created it on. Confirm within 10 minutes if it is yours; that account becomes the administrator. If it isn't, cancel, delete the App on GitHub if it is on your account, and start again.

After you create the App, GitHub asks which repositories it may use. Choose **Only select repositories**: RunnerHub connects the private ones you pick when you sign in. It does this once, for the owner, within an hour of creating the App. If you give it all repositories, or pick more than 25, connect them from the dashboard instead.

- The link can start a setup for an hour and stops working once an App is saved. A setup started in time can still finish after the link expires. If GitHub fails to create the App, open the same link again.
- Printing a new link replaces the old one, including any unfinished setup the old one started. Setups started with the admin key are not affected.
- Keep it private. Whoever opens it first can take over this RunnerHub. Only a hash of its token is stored, and the token isn't sent in a URL to RunnerHub or your proxy.
- If `RUNNERHUB_PUBLIC_URL` is plain `http://` on a network, the link's token crosses it unencrypted, as the admin key would, so use it only on a network you trust.

If you can't run the command, your version doesn't have it, or the browser has no JavaScript, open `RUNNERHUB_PUBLIC_URL/setup/github-app` and enter the admin key (`RUNNERHUB_ADMIN_KEY`) instead.

## 3. Sign in

Open `RUNNERHUB_PUBLIC_URL`.

Click:

```text
Sign in with GitHub
```

When sign-in would grant ownership, RunnerHub shows the GitHub account it authenticated and asks you to confirm. Check the login before choosing **Sign in as @login and become owner**. If it is wrong, cancel and switch GitHub accounts. RunnerHub records the owner in `github-owner` in the state directory before issuing a session.

Complete sign-in in the browser where you started it. RunnerHub checks an HttpOnly cookie on the GitHub callback and refuses a sign-in link or code carried to another browser.

### Who can become owner?

An existing owner keeps ownership. For a new installation, the rules depend on how you configured the App.

- **Environment variables.** Set `RUNNERHUB_GITHUB_OWNER` to your GitHub account name. Only that account can become owner. Without it, RunnerHub refuses the first sign-in, because other people may be able to sign in to your App too. After changing it in `.env`, run `docker compose --env-file .env -f compose.yaml up -d`: `docker compose restart` keeps the old settings. If you can't change the settings, [use the admin key](#recover-an-expired-or-lost-claim) instead. In v0.1.2 and earlier, the first account to confirm becomes owner if the setting is missing.
- **Personal App created at `/setup/github-app`.** GitHub reports which account owns the new App. Setup checks that it is a personal account, asks you to confirm it and records it as owner. If `github-owner` is lost, sign in as that account and confirm to restore ownership.
- **Organization App created at `/setup/github-app`.** Setup verifies the organization. GitHub does not identify the member who created the App, so setup gives the browser a single-use HttpOnly claim cookie valid for one hour. Only its digest and expiry are stored in `github-owner-claim`. Sign in and confirm from that browser before the hour ends.

Use a personal account name for `RUNNERHUB_GITHUB_OWNER`, not an organization. The setting is optional if you create the App at `/setup/github-app`, but works there too: RunnerHub then refuses a personal App of another account, and every other account that tries to become owner. It does not change an owner that is already recorded.

Dashboard setup saves `github-owner-binding` alongside the App credentials in `RUNNERHUB_GITHUB_APP_DIR`. For a new organization App this initially requires a claim. After confirmation, the binding names the verified owner. Losing the auth state directory does not reopen first-come ownership.

### Recover an expired or lost claim

Keep the claim and binding files in place. If a claim is required and no valid claim is available, sign-in cannot grant ownership.

1. In the browser you will use to sign in, open `https://<your RunnerHub>/auth/github/claim` with JavaScript enabled.
2. Enter a RunnerHub admin API key and choose **Issue claim to this browser**. The key is `RUNNERHUB_ADMIN_KEY` in `.env`, or the file `secrets/admin-key` in the RunnerHub folder on TrueNAS. The page sends the key only in the `Authorization: Bearer` header of a same-origin POST. Keep it out of URLs and form bodies.
3. Choose **Sign in with GitHub** and confirm the account within one hour. A new claim invalidates the previous one.

Recovery refuses to replace an existing owner. If the binding names a GitHub account, only that account can use the new claim, including after loss of `github-owner`. If you lose the binding as well, restore it from backup to retain the account restriction. With no binding or owner record, an admin can issue a new claim and must verify the account before confirming.

**Personal App with an expired claim.** A personal App's binding names the only login that can become owner. If you reissue a claim and it expires (one hour) before you confirm, that bound login is refused until you reissue again. Repeat the steps above; the binding keeps it restricted to the same account.

**App created by hand with an expired claim.** While an unused claim exists, even the account in `RUNNERHUB_GITHUB_OWNER` is refused in other browsers. Repeat the steps above for a new claim.

### Recover an empty `github-owner` file

Older versions could leave a zero-byte (or whitespace-only) `github-owner` file after a crash. It is never treated as an owner and never lets the first sign-in take ownership: sign-in is refused with an "owner record is empty" error.

- **Preferred:** use the claim recovery above. An admin-key claim reissue treats the empty file as "no owner recorded" (and logs a warning). Signing in with the reissued claim replaces the empty file with the real owner. A plain sign-in without a valid claim stays refused.
- **Manual:** stop RunnerHub or accept the brief window, delete the empty `github-owner` file in the auth state directory, then follow the rules for how the App was created (above).

On state volumes without hard-link support (some FUSE/SMB/NFS mounts), the owner file is created with an exclusive create-and-fsync instead; it still never replaces an existing owner.

### Protect browser session files

RunnerHub saves session IDs, cross-site request forgery (CSRF) values, and GitHub OAuth access and refresh tokens in a JSON file in the control-plane state directory. Unexpired sessions are loaded again after a control-plane restart, so restarting the service does not sign everyone out. Expired sessions are ignored on load.

RunnerHub requests mode `0700` when creating the state directory. Each time it saves `github-sessions.json`, it writes a temporary file with mode `0600`, replaces the session file, and reapplies mode `0600`. It does not tighten permissions on an existing state directory or its parents, and an existing session file can retain its old mode until the next save. Before the first GitHub sign-in, verify ownership and access modes for the state directory **and any existing session file**. The state directory is set by `RUNNERHUB_GITHUB_AUTH_STATE_DIR`, or defaults to the directory containing the control-plane database. Use the actual mounted host path rather than a path inside a different container. On Linux, you can inspect it with:

```sh
STATE_DIR=/path/to/control-plane-state
stat -c '%a %U:%G %n' "$STATE_DIR" "$STATE_DIR/github-sessions.json"
namei -l "$STATE_DIR/github-sessions.json"
```

A malformed or unreadable session file prevents the control plane from starting until the file is repaired or restored. If the session file does not exist yet, check the directory and repeat after the first sign-in. Ensure only the control-plane account can read the session file; check parent-directory access and mounted-volume permissions. These commands display metadata, **not** the token-bearing file contents. Do not paste the file contents into logs, support requests, or issue reports. Treat the state directory and its backups as credentials: limit access to the control-plane account, encrypt backups, exclude them from logs and support bundles, and dispose of obsolete copies securely. Filesystem permissions alone do not protect copies in snapshots or backups. Restoring an older backup can also restore sessions that were previously signed out: do not restore `github-sessions.json` unless session restoration is intentional, and treat any copied or exposed tokens as compromised. Revoke affected GitHub authorizations and require fresh sign-in after a suspected disclosure; deleting the local file alone does not revoke tokens already copied elsewhere.

API keys remain available for automation and recovery.

## 4. Install/select repositories

Click:

```text
Add / manage accounts
```

GitHub lets you install the RunnerHub App on an account/organization and choose all or selected repositories.

GitHub redirects back to RunnerHub's Setup URL. RunnerHub verifies that the returned installation is accessible to the signed-in user, then queries the repositories exposed by that installation.

## 5. Connect a repository

The dashboard lists repositories RunnerHub can see.

Click **Connect** on a private repository.

RunnerHub:

1. validates that the repository is available through the selected GitHub App installation;
2. creates a repository-scoped RunnerHub pool;
3. associates the GitHub installation ID with the pool;
4. exposes the pool to the dynamic scale-set manager;
5. starts an outbound listener for that repository;
6. marks the repository **Ready** only after GitHub scale-set creation/discovery and message-session setup succeed.

The dashboard reports **Pending**, **Starting**, **Ready**, or **Error**. A saved RunnerHub pool alone is not presented as a successful GitHub connection, and listener failures remain visible while the manager retries them.

No Compose edit or service restart is required.

Public repositories remain denied by default because the Docker trust model is designed for trusted private CI.

## 6. Run a workflow

In the connected repository:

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

Dispatch it.

Expected lifecycle:

1. GitHub sends job demand through the outbound scale-set message session.
2. RunnerHub selects a host.
3. RunnerHub obtains short-lived JIT runner configuration.
4. The host creates an ephemeral worker.
5. The job runs.
6. RunnerHub removes the worker and runner registration.

## 7. Docker compatibility

Default isolation:

```text
container-trusted
```

This intentionally does not provide a Docker daemon to workflow jobs.

Trusted workflows requiring Docker container actions, service containers, or `container:` jobs can use:

```text
container-dind
```

That mode creates a private privileged Docker-in-Docker daemon for each worker. It does not mount the host Docker socket into the job container, but it is still trusted-workload-only.

## Legacy/manual configuration

The source-development Compose path retains the existing static environment configuration for tests and manual deployments:

```dotenv
RUNNERHUB_GITHUB_APP_ID=123456789
RUNNERHUB_GITHUB_APP_CLIENT_ID=Iv1...
RUNNERHUB_GITHUB_APP_SLUG=your-app-slug
RUNNERHUB_GITHUB_APP_INSTALLATION_ID=12345678
RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=/path/app.pem
RUNNERHUB_GITHUB_URL=https://github.com/OWNER/REPOSITORY
```

That path remains supported as a fallback, but browser onboarding is the recommended image-based deployment experience.
