# Self-hosting RunnerHub

RunnerHub runs GitHub Actions jobs on machines you already own. A small control plane picks up job demand from GitHub over an outbound connection and starts a fresh, single-use runner container for each job. The container is removed when the job finishes.

This guide installs RunnerHub on one Linux machine with Docker. That machine runs the control plane and also runs your jobs. The release bundle works with github.com. For [GitHub Enterprise Server](QUICKSTART.md#github-enterprise-server), use the source setup.

Already installed? [Run a job](#6-run-a-job), [add a machine](#add-another-machine), [upgrade](#upgrading) or [troubleshoot](#troubleshooting).

> **Status: alpha (v0.x).** Supported: private repositories, Docker hosts on Linux, including TrueNAS SCALE 24.10+ with RunnerHub installed as a [Custom App](../deploy/truenas/README.md).
> Experimental: workers that run as TrueNAS SCALE apps (the `midclt` provider), Firecracker, Proxmox, Android emulator and macOS/Windows process hosts.
> Public repositories are refused on purpose. Anyone can open a pull request against a public repository, so its jobs must be treated as untrusted code. Don't run them on machines you care about.

## What you need

- A Linux machine (amd64 or arm64) with Docker Engine 24+ running as a system service and a Docker Compose plugin that supports `up --wait`. The agent uses `/var/run/docker.sock`. Rootless Docker and Podman are unsupported, even if the `docker` command points to Podman.
- `openssl`.
- A GitHub account or organization that owns the private repositories you want to run jobs for.
- A URL your browser can use to reach the machine, such as `http://localhost:8080` on the machine itself, or an HTTPS URL behind a reverse proxy.

RunnerHub does not need any inbound connection from GitHub. No webhooks or public ports are required.

## 1. Download the release bundle

Download the bundle and `runnerhub-selfhost-SHA256SUMS` from the [same release](https://github.com/eutelic/runnerhub-public/releases). In the download folder, replace `v0.1.4` below with your version. Check that the bundle says `OK` before unpacking it:

```bash
version=v0.1.4
sha256sum -c runnerhub-selfhost-SHA256SUMS &&
  tar -xzf "runnerhub-selfhost-$version.tar.gz" &&
  cd "runnerhub-selfhost-$version"
```

The checksum detects an incomplete or damaged download. The release has no separate signature for the bundle.

It contains:

| File | Purpose |
| --- | --- |
| `compose.yaml` | The control plane, Docker host agent and scale-set listener, pinned to this version |
| `start.sh` | Starts RunnerHub and prints the link that connects GitHub |
| `init-env.sh` | Generates `.env` with RunnerHub's internal secrets; `start.sh` runs it for you |
| `README.md` | This guide |
| `LICENSE` | AGPL-3.0-only |

The three container images are signed separately. To check them before starting, use [Cosign](https://docs.sigstore.dev/cosign/system_config/installation/) 3 or newer with the same `version` as above. Cosign 2 can't read these signatures and reports `no signatures found`. The images are signed by a workflow in RunnerHub's private development repository, so the address below doesn't open in a browser. If a check fails with Cosign 3, don't start RunnerHub: first compare the version with the release.

```bash
(
  signer=eutelic/runnerhub
  for image in runnerhub-control runnerhub-agent runnerhub-scaleset; do
    cosign verify \
      --certificate-identity "https://github.com/$signer/.github/workflows/publish-images.yml@refs/heads/main" \
      --certificate-oidc-issuer https://token.actions.githubusercontent.com \
      "ghcr.io/eutelic/$image:$version" || exit 1
  done
)
```

## 2. Start RunnerHub

In the unpacked folder, choose **one** command for the first start. The default is local access at `http://localhost:8080`. The `--url` option only works before `.env` exists.

| You open RunnerHub from | Run |
| --- | --- |
| This machine | `bash start.sh` |
| Your own computer, connected to this machine over SSH | `bash start.sh`, then the `ssh -L` command it prints |
| Anywhere, through an HTTPS reverse proxy ([details](#reaching-the-dashboard-from-other-machines)) | `bash start.sh --url https://runnerhub.example.com` |
| Another machine on a network you fully trust, unencrypted | `bash start.sh --url http://192.168.1.10:8080 --allow-http` |

Nothing else may be using the port. If something is, free the port and run `start.sh` again. To use another local port on the first start, run `bash start.sh --url http://localhost:9000`. After the first start, change the address [in `.env`](#use-another-port) instead.

The script generates `.env` with random internal credentials (keep that file private), starts the stack and prints a one-time setup link. It may ask for your `sudo` password to create `/var/lib/runnerhub`. You can run it again in this folder at any time: it keeps your `.env` and data.

If you stop the download with Ctrl+C, run `bash start.sh` again to continue. If `.env` is a broken link, restore its target before restarting.

If the registry is unreachable and you already have all three images for this version, run `bash start.sh --pull never`. You still need internet access to connect GitHub.

## 3. Create a GitHub App

Open the setup link, choose your personal account or an organization, and create the App on GitHub. The App belongs to you: RunnerHub keeps its key on your machine, and nobody else gets access to your repositories.

GitHub then asks where to install the App. Choose **Only select repositories** and pick the private repositories that should use RunnerHub. Leave out any that another RunnerHub already serves, or the two will compete for the same jobs.

Back in RunnerHub, sign in if prompted. If your repository shows **Listener ready**, [run a job](#6-run-a-job). Otherwise check **Repositories** as described in [step 5](#5-sign-in-and-connect-a-repository).

- For a personal App, RunnerHub first asks you to confirm the GitHub account that created it, which becomes RunnerHub's owner. For an organization App, sign in from the same browser within an hour to become owner.
- RunnerHub connects repositories by itself only once, within an hour of creating the App, and only for the owner. It leaves the choice to you if you gave the App all repositories or picked more than 25: use **Connect all** on the **Repositories** page, or connect one repository as in [step 5](#5-sign-in-and-connect-a-repository).
- The link works for an hour and until an App is saved. Run `bash start.sh` again for a new one, which replaces the old. Keep it private: whoever opens it first can take over this RunnerHub. With a plain `http://` address, anyone watching the network can read it.
- Without `start.sh`, start the stack as in [step 4](#4-fill-in-env-and-start) and print the link with `docker compose --env-file .env -f compose.yaml exec control runnerhub-setup-link`. If that command isn't available, open `<RUNNERHUB_PUBLIC_URL>/setup/github-app` and enter the `RUNNERHUB_ADMIN_KEY` value from `.env`.

### Create the App by hand

You can also create the App yourself. On GitHub, go to **Settings → Developer settings → GitHub Apps → New GitHub App**. For an organization, use the organization's settings instead.

| Field | Value |
| --- | --- |
| Homepage URL | `<RUNNERHUB_PUBLIC_URL>` |
| Callback URL | `<RUNNERHUB_PUBLIC_URL>/auth/github/callback` |
| Setup URL | `<RUNNERHUB_PUBLIC_URL>/auth/github/setup`, with **Redirect on update** checked |
| Webhook | Uncheck **Active** |
| Where can this GitHub App be installed? | **Only on this account**, unless one RunnerHub serves several accounts |

Repository permissions:

| Permission | Access |
| --- | --- |
| Administration | Read & write (registers ephemeral runners) |
| Actions | Read-only (queue visibility and timing) |
| Pull requests | Read-only |
| Metadata | Read-only |

Organization permissions, needed for organization runner pools (they don't exist on a personal App's installation, so they do no harm there):

| Permission | Access |
| --- | --- |
| Self-hosted runners (`organization_self_hosted_runners`) | Read & write |

After creating it:

1. Note the numeric **App ID**, the **Client ID** and the App **slug** (the last part of the App's URL).
2. Make a directory for the two secret files: `sudo mkdir -p /etc/runnerhub`.
3. Click **Generate a new client secret**, then save it to a file such as `/etc/runnerhub/github-client-secret`.
4. Click **Generate a private key**, then save the downloaded `.pem` file, for example as `/etc/runnerhub/github-app.pem`.
5. Restrict both files: `sudo chmod 600 /etc/runnerhub/github-client-secret /etc/runnerhub/github-app.pem`.

You don't need to install the App on any repository yet.

## 4. Fill in `.env` and start

Skip this step if you used a setup link.

If there is no `.env` yet, run `bash init-env.sh` to generate it. Then edit it and set:

```dotenv
RUNNERHUB_PUBLIC_URL=http://localhost:8080
RUNNERHUB_GITHUB_APP_ID=123456
RUNNERHUB_GITHUB_APP_CLIENT_ID=Iv23li...
RUNNERHUB_GITHUB_APP_SLUG=my-runnerhub
RUNNERHUB_GITHUB_OWNER=my-github-login
RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=/etc/runnerhub/github-app.pem
RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=/etc/runnerhub/github-client-secret
```

Use your personal GitHub login for `RUNNERHUB_GITHUB_OWNER`. Only that account can become RunnerHub's owner; without the setting, RunnerHub refuses the first sign-in. In v0.1.2 and earlier, the first account to sign in becomes owner if it is missing, and v0.1.1 ignores it. Check that your `compose.yaml` contains `RUNNERHUB_GITHUB_OWNER`; the file from v0.1.1 does not.

Then start the stack:

```bash
sudo mkdir -p /var/lib/runnerhub
docker compose --env-file .env -f compose.yaml up -d
docker compose --env-file .env -f compose.yaml ps
```

All three services should report `healthy` within a minute.

## 5. Sign in and connect a repository

If you used a setup link, check **Repositories** first. Skip any steps you already completed.

1. Open `RUNNERHUB_PUBLIC_URL` and click **Sign in with GitHub**. If you created the App by hand and reserved the owner account, sign in with that account.
2. Click **Add / manage accounts** and install the App on the private repositories you want.
3. In **Repositories**, expand **Connect standard runner** on the repository card and click **Connect runner**. Wait for **Listener ready**.

### Let other people sign in

Only the owner can sign in at first. To add someone, open **Repositories → Access** as the owner, choose a type, enter a name and pick a role:

| Type | Name | Who can sign in |
| --- | --- | --- |
| GitHub user | `octocat` | That account |
| Organization | `my-org` | Every member |
| Team | `my-org/ops` | Members of the team and its child teams |

| Role | Can |
| --- | --- |
| Viewer | See everything except admin settings |
| Operator | Also start workers, drain hosts and change repository pools |
| Admin | Also manage hosts, maintenance and redeployment |

For an organization or team, you must be a member of it, and the GitHub App needs one more permission. If you ticked **Let RunnerHub read the organization's members** when RunnerHub created the App, it has it already. Otherwise:

1. In the App's settings on GitHub, open **Permissions & events → Organization permissions** and set **Members** to **Read-only**.
2. Install the App on that organization. If it's already installed, an organization owner must approve the new permission.
3. Add the grant. If RunnerHub still reports the permission as missing, sign out, sign in and try again.

If the App loses this permission later, **Access** says so next to your grants, and nobody can sign in through them until it's back.

People who lose their membership lose access within 15 minutes. Removing a grant applies immediately: everyone who used it is signed out, unless another grant admits them. Admins can add hosts unless you set `RUNNERHUB_HOST_ENROLLMENT=owner` in `.env`. Removing an admin does not undo the hosts or settings they added; see [After removing an admin](SECURITY.md#after-removing-an-admin). If GitHub is unreachable when RunnerHub re-checks someone, they can't use the dashboard until it's back; the owner isn't affected.

If a grant shows as **inactive**, it isn't tied to the current owner's GitHub account: another account added it, the grants file was unreadable when the owner's ID was recorded, or it was restored from an older version afterwards. Add it again to restore access. A grant survives the owner renaming their GitHub account (see [The owner's identity](SECURITY.md#the-owners-identity)). Also add an organization grant again after the organization is renamed.

RunnerHub stores a GitHub token for each person who signs in. See [Security](SECURITY.md#who-can-sign-in-with-github) for how those are kept and for what only the owner can do.

## 6. Run a job

1. In **Repositories**, click **Add test workflow** on the connected repository. GitHub opens with the file filled in. If the link is missing, use **Copy smoke workflow** and create `.github/workflows/runnerhub-smoke.yml` yourself.
2. Review the file and commit it to the default branch. On GitHub, open **Actions**, select the workflow and choose **Run workflow**.
3. In RunnerHub, watch **Active runners** while the job runs. Check **Activity → Worker history** for the result. RunnerHub removes the container when the job finishes.

If the job stays queued, [inspect it in Diagnostics](DIAGNOSTICS.md#inspect-a-specific-queued-github-actions-job). For an existing workflow, change the job's runner to `runs-on: runnerhub`.

### Will my workflow run?

RunnerHub uses GitHub's own [runner image](https://github.com/actions/runner/pkgs/container/actions-runner), Ubuntu 24.04 with little else installed. GitHub's hosted runners come with hundreds of tools, so a workflow that relies on them may need a small change.

| Your job uses | Default runner | [Docker mode](#jobs-that-need-docker) |
| --- | --- | --- |
| `actions/checkout`, `setup-node`, `setup-python`, `setup-go`, caches, artifacts, matrices, job outputs | Yes | Yes |
| `sudo apt-get install …` | No | Yes |
| `services:`, `container:`, `docker build`, actions that run in Docker | No | Yes |
| `docker compose` | No | Add `docker/setup-compose-action` first |
| `gcc`, `make`, `wget`, `zip`, `node`, `gh` and other tools that GitHub preinstalls | Use a `setup-…` action where one exists | Use a `setup-…` action, `sudo apt-get install`, or `container:` with an image that has them |

Not having Docker shows up as `failed to connect to the docker API`, and a blocked `sudo` as `The "no new privileges" flag is set`. Docker mode fixes both, but only use it for code you trust: such a job can take over the machine. If all you need is extra tools, a [runner image of your own](#updating-the-runner-image) that includes them keeps the safer default.

## Reaching the dashboard from other machines

By default, the dashboard only accepts connections from the machine itself (`RUNNERHUB_HTTP_BIND=127.0.0.1`), on port `8080` (`RUNNERHUB_HTTP_PORT` changes the published port). To use it from elsewhere, put a TLS reverse proxy (Caddy, nginx, Traefik) in front of `127.0.0.1:8080` and set `RUNNERHUB_PUBLIC_URL` to the proxy's HTTPS URL. If you change the URL, update the GitHub App's URLs to match. Only set `RUNNERHUB_HTTP_BIND=0.0.0.0` on a network you fully trust: without a proxy, sign-in cookies travel over plain HTTP. Behind a proxy, also set `RUNNERHUB_TRUSTED_PROXY_CIDRS` under `services.control.environment` in `compose.yaml` to the address the proxy's requests come from. For a proxy on this machine that is the gateway of RunnerHub's Docker network, not `127.0.0.1`: `docker network inspect -f '{{(index .IPAM.Config 0).Gateway}}' runnerhub_default` prints it. With it, rate limits on unauthenticated MCP pairing apply per client rather than to the proxy as a whole (this applies to TCP proxy peers and also enables `X-Forwarded-For` parsing on `RUNNERHUB_OIDC_PROXY_UNIX_SOCKET` when set); see [MCP](MCP.md#pairing-rate-limits-and-reverse-proxies).

If the dashboard loads but changes fail with "the browser sent it from another web address", RunnerHub can't tell that the request came from its own dashboard. Have the proxy pass on the original host name and port (nginx: `proxy_set_header Host $http_host;`, Apache: `ProxyPreserveHost On`), or set `RUNNERHUB_PUBLIC_URL` to exactly the address you open, without wildcards and with non-ASCII names in their `xn--` form. This happens mainly over plain `http://`, where browsers send less information. The approval buttons on the MCP connections page (`/mcp/connections`) always need the original host name; `RUNNERHUB_PUBLIC_URL` doesn't help there.

If you set up no way to sign in, set `RUNNERHUB_API_KEYS` before you use a proxy. `RUNNERHUB_PUBLIC_URL` is not the fix then, and without a GitHub App it can stop RunnerHub from starting.

### Use another port

Set `RUNNERHUB_HTTP_PORT` in `.env` **and** change the port in `RUNNERHUB_PUBLIC_URL` to match, then run `docker compose up -d`. The setup link and GitHub sign-in use `RUNNERHUB_PUBLIC_URL`, so changing only the port leaves them pointing at the old one. If you already created the GitHub App, update its URLs too.

## Add another machine

The bundle runs one agent, on the control plane's machine. Every further Linux machine with Docker runs its own agent, which only makes outbound connections to RunnerHub.

First make RunnerHub reachable from the other machine. Either use an HTTPS reverse proxy as described above, or, **only on a network you fully trust**, set these in `.env` and run `docker compose up -d`:

```dotenv
RUNNERHUB_HTTP_BIND=0.0.0.0
RUNNERHUB_PUBLIC_URL=http://192.168.1.10:8080
```

Use your control plane machine's address, and update the GitHub App's URLs to match. Over plain `http://`, agent credentials, the dashboard's sign-in cookies and the runner registrations cross the network unencrypted.

Then add the machine in one of two ways.

**From the dashboard, over SSH.** As an admin, open **Hosts → Add machine**, enter the address, SSH user and name, check the host key, and give a password or private key. The control plane must be able to reach the machine's SSH port. RunnerHub installs Docker if it's missing and starts the agent, pointed at `RUNNERHUB_PUBLIC_URL`. It installs the agent of the version in `RUNNERHUB_IMAGE_TAG`; `RUNNERHUB_MACHINE_AGENT_IMAGE` in `.env` overrides the image.

For IPv6 with a port, use brackets, for example `[2001:db8::1]:2222`. If the scan fails, RunnerHub may try one more connection to that port without sending credentials. Follow the advice in **Add machine**. If the host key has changed, setup stops. Verify the fingerprint on the machine's own console before you retry.

The SSH user must be able to run `docker info` directly or with sudo. If sudo needs a password, enter it in **Sudo password**. A private key must not need a passphrase. We checked these failure messages with a temporary OpenSSH container. We tested IPv6 parsing without a live IPv6 host.

**By hand.** On the new machine, with the version from `RUNNERHUB_IMAGE_TAG` and the `RUNNERHUB_ENROLLMENT_TOKEN` value from `.env`:

```bash
sudo mkdir -p /var/lib/runnerhub
```

Run the next line by itself, and paste the token when it asks. Anything pasted with it could be read as the token:

```bash
read -rsp 'Enrollment token: ' RUNNERHUB_ENROLLMENT_TOKEN && export RUNNERHUB_ENROLLMENT_TOKEN
```

Then start the agent:

```bash
docker run -d --name runnerhub-agent --restart unless-stopped \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /var/lib/runnerhub:/var/lib/runnerhub \
  -e RUNNERHUB_CONTROL_PLANE_URL=https://runnerhub.example.com \
  -e RUNNERHUB_ENROLLMENT_TOKEN \
  -e RUNNERHUB_HOST_NAME=second-machine \
  ghcr.io/eutelic/runnerhub-agent:vX.Y.Z
```

For an `http://` URL, also pass `-e RUNNERHUB_ALLOW_INSECURE_HTTP=true`. For [jobs that need Docker](#jobs-that-need-docker), also pass `-e RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true`. The machine appears on the **Hosts** page within a minute.

The token stays visible to anyone who can use Docker on that machine, and lets them enroll further machines. Upgrade these agents together with the control plane: drain the host, `docker rm -f runnerhub-agent`, and run the command again with the new version. The token isn't needed again, because the credential is kept in `/var/lib/runnerhub`.

## Jobs that need Docker

By default, runner containers have no Docker daemon (`container-trusted`). Jobs that use Docker container actions, `services:` or `container:` need Docker-in-Docker:

1. Set `RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true` in the bundle's `.env` and run `docker compose up -d` there. On [additional machines](#add-another-machine), enable the same setting on each agent that should run Docker jobs.
2. In **Repositories**, open **Publisher runner** on the connected repository and click **Enable publisher runner**.
3. Use `runs-on: runnerhub-publisher` for jobs that need Docker. Jobs using `runs-on: runnerhub` keep the default isolation.

By default each publisher job reserves 2.5 CPU cores, 8 GiB of memory and 40 GiB of disk. On a smaller machine, lower them on the repository card or the job keeps waiting.

Each publisher job gets its own privileged Docker daemon, and `sudo` works. Only use it for code you trust. Such a job can take over the machine. On some machines the runner and its daemon each reserve the pool's CPU and memory. See [Docker resource budgets](providers/docker.md#aggregate-dind-resource-budgets).

### Keep a local copy of Docker Hub images

Each of these jobs starts with an empty Docker daemon and downloads its images again. To cache Docker Hub images on this machine, add this to `.env` and run `docker compose up -d`:

```dotenv
RUNNERHUB_DOCKER_REGISTRY_MIRROR=true
RUNNERHUB_DOCKER_REGISTRY_MIRROR_MAX_GIB=20
```

It is off by default and only helps `container-dind` pools. The cache is emptied when it passes the size limit or when less than 10 GiB of disk is free, and it needs 15 GiB free to start. If the cache is unavailable, jobs download from the internet as before. See [Local registry mirror](providers/docker.md#local-registry-mirror) for details.

## Detecting jobs that never get picked up

Occasionally GitHub queues a job that no runner ever takes. To find these, set `RUNNERHUB_STUCK_JOB_WATCHDOG=dry-run` in `.env`, then run `docker compose up -d`.

Every 2 minutes, RunnerHub checks each repository that has a pool for jobs that have been queued for more than 5 minutes when no RunnerHub worker is running or starting for them. It records each one in the audit log, with action `stuck_job` and result `dry_run_retrigger`. A job still stuck after the control plane restarts is recorded again.

These aren't counted as stuck:

- Jobs waiting for capacity: the pool is at its maximum concurrency, no online host has room, or maintenance has paused new workers.
- Jobs whose pool has room only because of a host that was [woken](#waking-a-sleeping-host) less than 10 minutes ago.
- Jobs waiting on `needs:`. Their queue time starts only when their dependencies finish.
- Jobs for disabled pools, or for pools restricted to certain workflows.

Dry-run only records; it never cancels or re-runs a workflow. Some limits to know about:

- GitHub doesn't report which runner group a queued job asked for. If another runner group or non-RunnerHub runner uses the same labels as a pool, its waiting jobs can be recorded too.
- Organization pools are checked only for the repositories in their allowlist.
- Each check reads up to 10 active runs per repository and continues with the rest on the next check. Only the newest 100 queued and 100 in-progress runs are considered.

The default is `off`, and any value other than `off`, `dry-run` or `retry` stops the control plane at startup. To let RunnerHub act on these jobs, see [Stuck-job retries](STUCK_JOB_RETRIES.md). The Diagnostics page lists the watchdog's recent findings and actions.

## Re-running jobs lost with their host

If a host goes offline or a worker disappears in the middle of a job, GitHub marks the job as failed. RunnerHub can re-run it once, in repositories you list. This is off by default, because a re-run repeats anything the job had already deployed or published. To report such jobs without re-running them, set `RUNNERHUB_INFRA_RETRY=dry-run` in `.env`, then run `docker compose up -d`. See [Infrastructure retries](INFRASTRUCTURE_RETRIES.md).

## Run setup again on a Docker host

Use **Repair / re-enroll** on the host to replace its agent container or its settings. Keep the same name: the host then keeps its identity, tags, priority and scheduling setting. For Android hosts, see [Dedicated KVM-backed Android emulator workers](ANDROID_EMULATOR_RUNNERS.md#run-setup-again-on-the-same-host).

- Setup pulls the new image first, while the old agent keeps running. It then renames the old container to `runnerhub-agent-previous`, stops it and starts the new one. The two never run at the same time. Job containers keep running, but nobody manages them until an agent is back, usually after a few seconds.
- The old container is deleted only after the new agent has checked in and restarted without its one-time token.
- If anything fails before that, setup removes its own container, gives the old one its name back and starts it again if it was running before. This also happens if you run setup with the name of another host: the machine stays the host it was.
- If setup is killed halfway and RunnerHub can't reach the machine to clean up, the old container stays there, stopped. Run setup again: it recognizes the container and restores it if the new attempt fails too. You can also run `docker start runnerhub-agent-previous` yourself. The name ends in `-stopped` if the old agent was not running before.
- If the old agent can't be started again, the operation says so.
- If the host's credential had expired, setup succeeds only after the agent has used the new one. If the operation says that the agent has not used it, run setup again.
- Don't run two setups on one machine at the same time. They wait for each other only if the machine has `flock` (part of util-linux) and the SSH user can read its home directory. Otherwise they can undo each other's work and leave no agent running. Run setup again to fix that.
- Setup doesn't watch the agent after its last restart. If the host goes offline soon after a setup that succeeded, run `docker ps -a --filter name=runnerhub-agent` on the machine. If the agent keeps restarting, `docker logs runnerhub-agent` says why, for example a full disk that kept it from saving its credential. Fix that, then run setup again.

If a setup of an already enrolled host fails, see [the reasons and what to do](ANDROID_EMULATOR_RUNNERS.md#run-setup-again-on-the-same-host); the credential rules are the same for Docker.

## Sharing machines fairly between pools

When several pools compete for the same machines, a busy pool can keep the others waiting. Set `RUNNERHUB_ADMISSION_FAIRNESS=true` in `.env`, then run `docker compose up -d`, to start waiting jobs in the order their pools began waiting. The default is `false`. See [Admission fairness](ADMISSION_FAIRNESS.md).

## Sharing one pool between an organization's repositories

Instead of one pool for each repository, selected private repositories of a GitHub organization can share a pool and its concurrency limit. You can move repositories to a shared pool and back. See [Shared organization pools](SHARED_POOLS.md).

## Waking a sleeping host

RunnerHub can wake an offline host with Wake-on-LAN, when someone asks for it or [automatically for queued jobs](#waking-a-host-automatically). It can also [put idle hosts to sleep](#putting-idle-hosts-to-sleep), which is a separate, experimental setting.

1. Enable Wake-on-LAN in the host's firmware and operating system, and note the MAC address of its wired network adapter.
2. On the Hosts page, open the host's **Capacity and scheduling settings**. As an admin, enter the MAC address, choose the host that sends the packet under **Wake via host**, and save.
3. When the host is offline, an operator can click **Wake**. It shows **Waking…** until its agent reports in.

The sending agent broadcasts the packet, so it must be on the same layer-2 network (the same LAN or VLAN) as the sleeping host. RunnerHub cannot check this. An agent in a Docker container on a bridge network, which is Docker's default, cannot reach the LAN's broadcast address: the packet appears to be sent but never arrives. Use a native agent, or a container with host networking (`network_mode: host`). The sending host must be online, and its agent must be recent enough to know the command.

If no heartbeat arrives within 3 minutes ([`RUNNERHUB_WAKE_TIMEOUT`](ENVIRONMENT_VARIABLES.md)), or the packet could not be sent, the host shows **Did not wake** and RunnerHub raises a `host_wake_failed` alert. The alert recovers once the host is online. Until then the host counts as offline and takes no jobs.

A drained host stays in the draining state when it goes to sleep, so it cannot be woken. To keep jobs off a host before it sleeps, use **Disable host** instead.

### Waking a host automatically

**This is experimental.** It relies on the number of available jobs that GitHub sends to a pool's listener, and has not yet been verified against GitHub itself. If GitHub reports no available jobs to a pool that has no capacity, automatic wake does not trigger. Waking by hand is not affected.

Automatic wake is off by default. First check that **Wake** works for the host. Then, as an admin, set **Wake for queued jobs** to **Automatically** in the same settings and save.

RunnerHub then wakes the host when all of this is true:

- Jobs have been waiting for at least 30 seconds, and no awake host has room for the pool's next runner. RunnerHub checks about once a minute, so allow up to two minutes, plus the time the host needs to start.
- The host could run them, going by what its agent last reported: selectors, isolation and resources match.
- The host isn't archived, draining or disabled for scheduling, is inside its availability schedule and is not in a maintenance window. This must also hold for the next 3 minutes ([`RUNNERHUB_WAKE_TIMEOUT`](ENVIRONMENT_VARIABLES.md)), so that the host isn't woken just before it closes.
- The pool's listener is ready, GitHub has answered it within the last 3 minutes, and new workers aren't paused for maintenance.

It wakes one host at a time in the usual placement order, and no more hosts than the waiting jobs need. Hosts that are already waking are counted first. A host still takes no jobs, and adds no capacity at GitHub, until its agent reports in. Empty warm-runner slots never wake a host.

If the host doesn't wake, the alert is the same as for a manual wake. RunnerHub waits 15 minutes ([`RUNNERHUB_AUTO_WAKE_COOLDOWN`](ENVIRONMENT_VARIABLES.md)) before it tries that host again. After 3 automatic attempts in a row it stops, until a job starts on the host or its wake settings are saved again. You can still click **Wake** in the meantime, which doesn't reset the count.

A host that wakes but goes offline again before any job started on it counts as a failed attempt too, with the 15 minutes counted from its last heartbeat. This includes a host whose runners fail to start, or whose warm runner is never used. A host that ran a job can be woken again right away.

A runner that was waiting for a job when its host went to sleep still counts towards the pool's limit, until its host is back or RunnerHub removes the runner. If that fills the limit, only the runner's own host can be woken for the pool. If RunnerHub can't wake that host automatically, Diagnostics names it and gives the host's own reason, such as a maintenance window. It suggests waking the host by hand only if the host has wake settings and the host that sends its wake packet is online. A host that is already being woken is shown as waking instead. This note appears only while at least one offline host has automatic wake turned on or is being woken; otherwise the pool's reason can still be `none`.

**Diagnostics → Why are jobs waiting?** shows which host is being woken, or why it wasn't, for example because the sending host is offline. The host's card says which pool it was woken for, and the audit log records each wake with the actor `system`.

The number of waiting jobs comes from the pool's listener, which gets it from GitHub along with its messages. This needs no extra GitHub requests or permissions. Upgrade the listener together with the control plane: an older one doesn't report the number, and then no host is woken for its pools. To see what GitHub reported, look at `jobs.available` in `GET /api/v1/scalesets/status`; if `jobs` is missing, the number is unknown.

**Anyone who can queue a workflow that GitHub routes to the pool can power on a host with automatic wake.** Turn it on only where that is acceptable, and limit the pool's repositories and who can trigger their workflows.

### Putting idle hosts to sleep

**This is experimental and has never been tried on real hardware.** Its tests use fakes in place of a machine. Whether your machine suspends, keeps Wake-on-LAN armed while it sleeps, and comes back is up to its firmware, network adapter and operating system. Try it on a machine you can reach by hand.

RunnerHub can suspend a host that has had nothing to do for a while. This suspends the **whole machine**, with everything that runs on it. It is off by default, and nobody can turn it on from the control plane alone:

1. Set up [automatic wake](#waking-a-host-automatically) for the host. The host that sends the packet must stay awake, so it can't use idle sleep itself. RunnerHub must also know which machine it runs on itself. In a container, mount `/etc/machine-id` of that machine read-only and name it in the control plane's `RUNNERHUB_MACHINE_ID_FILE`:

   ```yaml
   environment:
     RUNNERHUB_MACHINE_ID_FILE: /run/runnerhub-host/machine-id
   volumes:
     - /etc/machine-id:/run/runnerhub-host/machine-id:ro
   ```

2. On the machine, start the agent with `RUNNERHUB_ALLOW_IDLE_SLEEP=true`. Without it, the agent refuses to suspend the machine, whatever the control plane asks.
3. Verify the wake. Suspend the machine yourself, wait until the host is offline, then click **Wake**. If it reports in within the timeout, its settings show **Wake verified** with the time and the sender. The agent also reports how long its machine has been suspended, and that time must have grown. So stopping the agent or the network is not enough, a shutdown or restart doesn't count, and an agent from an older release can't be verified. RunnerHub can't tell the wake packet from someone pressing the power button, or from any other cause that wakes the machine at that moment. Keep your hands off it during the test.
4. As an admin, enter **Sleep after idle minutes** (10 to 10080) in the host's **Capacity and scheduling settings** and save.
5. Let it sleep and wake once while you can still reach the machine.

If you change the MAC address or the sender, or the agent reports another machine, the wake is no longer verified and the host stays awake until you verify it again. A host that enrolls as a new one starts unverified, with idle sleep off.

A host goes to sleep only if all of this has been true for the whole idle time. RunnerHub checks once a minute. If it can't get the answer to one of these, or the answer is out of date or dated in the future, the host stays awake.

- The host is online, enabled for scheduling, not in a maintenance window, and automatic wake isn't paused for it. Being outside its availability schedule doesn't keep it awake.
- It has no workers in any state, no lost workers waiting for clean-up, no unanswered agent commands, and no agent update or enrollment in progress. RunnerHub isn't paused for maintenance.
- For every enabled pool the host could serve, the listener is ready and reported GitHub's job count in the last 3 minutes, no job is waiting, and no warm runner is missing. A pool with warm runners keeps awake any host that would have to run them. With the [adaptive policy](ADAPTIVE_WARM_RUNNERS.md#hosts-that-sleep) that is so only while its target is above zero. A warm runner isn't missing while GitHub refuses the pool's runner version, but the runner that tests the version again every 30 minutes restarts the idle time. A host with an idle time of 30 minutes or more may therefore never sleep while such a pool wants a warm runner. A pool without a listener keeps its hosts awake until you disable it. So does a pool that RunnerHub stopped because of a [restricted network profile](SECURITY.md#network-access-of-docker-jobs), until an admin settles it.
- The host that wakes it is online, isn't draining or in maintenance, and doesn't use idle sleep. The host doesn't send the wake packet for another host.
- As far as RunnerHub can tell, the control plane runs on another machine, and so does every other online agent, even an idle one. RunnerHub goes by [machine fingerprints](ARCHITECTURE.md#placement-domains-and-shared-machines) and placement domains. It can only compare fingerprints from the same source, so the control plane and every online host must share one with this host. That is usually the machine ID; for agents in a container, set `RUNNERHUB_MACHINE_ID_FILE` there too. One matching fingerprint is enough to keep the host awake, even if another differs: a container on the machine can have its hardware ID (the DMI product UUID) and a machine ID of its own. Some separate machines also share an ID, because their firmware has no unique one or because one is a copy of the other. The host's card then says which ID matches.

RunnerHub then stops placing work on the host, checks everything again, and asks its agent. The agent looks for RunnerHub workers on the machine itself and asks back. RunnerHub checks everything once more before it agrees, and the agent looks for workers a last time before it suspends. If an answer is missing or late, the machine stays awake and takes work again within about two minutes. However a request ends, the idle time starts over. After repeated failures it doubles each time, up to 24 hours, until the host has slept or you save the setting again.

The host's card shows **Going to sleep…** and then **Sleeping**, which raises no offline alert. Otherwise it says what keeps the host awake. Queued jobs wake it again, as described above; you can also click **Wake**. If it doesn't wake, it counts as offline, the `host_wake_failed` alert fires, and RunnerHub turns idle sleep off for that host. Its card and the audit log say why, for example that the packet could not be sent. Verify the wake again, then turn it on again. The audit log records each step.

**A host can sleep for up to 30 days.** An agent's credential normally expires after 24 hours without contact. If RunnerHub let the host sleep, its last credential can still be used once to come back within 30 days. After that, [run setup again](#run-setup-again-on-a-docker-host); the host keeps its identity. Revoking the credential or archiving the host ends this at once. See [Security](SECURITY.md#idle-sleep).

Limits:

- **Only Linux with systemd 248 or later**, and only an agent that runs directly on the machine with the `docker`, `process` or `firecracker` provider. An agent in a container, which is how the Compose file and machine enrollment run it, reports that it can't. So do agents on other systems and with the Proxmox or TrueNAS provider. The agent's user must be allowed to suspend the machine; the agent asks systemd-logind.
- **Don't use it on the machine that runs RunnerHub.** RunnerHub refuses when both report the same machine fingerprint or when the two can't be compared, and the agent refuses when the control plane's address is one of the machine's own. A control plane in a virtual machine has that machine's ID, so RunnerHub doesn't notice if the physical machine under it goes to sleep. The same goes for a wrong file in `RUNNERHUB_MACHINE_ID_FILE`.
- **Don't use it on a machine that also has an agent in a virtual machine, or in a container, unless both that agent and the machine's own agent can read the hardware ID** (`/sys/class/dmi/id/product_uuid`, readable only by root). An agent that runs as a normal user on the machine can't read it either. Without that ID on both sides, or with an agent in a virtual machine, RunnerHub sees different IDs, takes the two for separate machines and can suspend running jobs. If you give all agents on the machine the same [placement domain](ARCHITECTURE.md#placement-domains-and-shared-machines), RunnerHub treats them as one machine and the host stays awake while another of them is online.
- RunnerHub sees only its own workers. Other services, containers, virtual machines, file shares and people on the machine don't keep it awake, unless they hold a systemd sleep inhibitor.
- If a host was woken automatically and no job started on it, the 15 minutes of [`RUNNERHUB_AUTO_WAKE_COOLDOWN`](ENVIRONMENT_VARIABLES.md) apply before it is woken automatically again.
- A job that arrives while the machine is going to sleep waits until the host counts as offline, about a minute, before it wakes the host.
- Some machines need Wake-on-LAN enabled again after each resume. Check that a second sleep and wake works too.

## Health and readiness

The control plane answers two unauthenticated checks:

| Path | Question | Use it for |
| --- | --- | --- |
| `/healthz` | Is the process answering? | Container health checks. It stays `200` when the database is broken, because a restart would not fix that and could loop. |
| `/readyz` | Can it do its job? | Monitoring, and confirming a redeploy. |

`/readyz` returns `200` with `{"status":"ready"}` when the database accepts a write and reads it back, and the reconciler has made progress in the last 5 minutes. Otherwise it returns `503` with `starting` (the reconciler has not finished its first step, for up to 2 minutes after start) or `unready`. The reason is written to the control plane's log, never to the response.

These do not make it unready: a GitHub outage, offline hosts, a listener that is down, or CI paused for maintenance. The database is checked at most once every 10 seconds however often `/readyz` is called. Don't use `/readyz` as a container health check.

## Alert notifications

RunnerHub shows fleet alerts, such as an offline host or a failing listener, on the dashboard. It can also send them to a webhook, an [ntfy](https://ntfy.sh) topic, or a Slack or Discord channel. This is off by default. To turn it on, set the URL in `.env`, then run `docker compose up -d`:

```bash
RUNNERHUB_ALERT_WEBHOOK_URL=https://ntfy.example.com/my-secret-topic
RUNNERHUB_ALERT_WEBHOOK_FORMAT=ntfy
```

For Slack or Discord, create an incoming webhook for the channel and set its URL with the matching format:

```bash
RUNNERHUB_ALERT_WEBHOOK_URL=https://hooks.slack.com/services/...
RUNNERHUB_ALERT_WEBHOOK_FORMAT=slack
```

Then use **Send test notification** under Fleet alerts on the dashboard (admins only). It makes one attempt to reach every destination, whatever its filters, and shows each result. The dashboard also shows the last delivery to each destination.

| Variable | Default | Meaning |
| --- | --- | --- |
| `RUNNERHUB_ALERT_WEBHOOK_URL` | empty (off) | Where to send notifications. For ntfy, end it with the topic. |
| `RUNNERHUB_ALERT_WEBHOOK_FORMAT` | `json` | `json`, `ntfy`, `slack` or `discord`. |
| `RUNNERHUB_ALERT_WEBHOOK_TOKEN` | empty | Sent as `Authorization: Bearer <token>`. |
| `RUNNERHUB_ALERT_WEBHOOK_SIGNING_SECRET` | empty | Signs each request with HMAC-SHA256. |
| `RUNNERHUB_ALERT_WEBHOOK_MIN_SEVERITY` | `warning` | `warning` or `critical`. |
| `RUNNERHUB_ALERT_WEBHOOK_KINDS` | empty (all) | Comma-separated [kinds of alert](#kinds-of-alert) to send. |
| `RUNNERHUB_ALERT_WEBHOOK_DELAY` | `5m` | How long a problem must last before it is sent, from `2m` to `24h`. |
| `RUNNERHUB_ALERT_WEBHOOK_ALLOW_HTTP` | `false` | Allows an `http://` URL with a public address or a host name. |
| `RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS` | empty | More destinations, as described below. |

The URL, token, signing secret and list of destinations can each come from a file instead: add `_FILE` to the name. The TrueNAS template passes these through, and the file can go in its secrets directory. In the TrueNAS catalog app, add these variables under **Additional Environment Variables**. An invalid setting stops the control plane at startup.

### More than one destination

`RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS` is a JSON list of up to 10 destinations, counting the one in `RUNNERHUB_ALERT_WEBHOOK_URL` if that is set too. In `.env`, keep it on one line in single quotes:

```bash
RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS='[{"name":"on-call","url":"https://ntfy.example.com/my-secret-topic","format":"ntfy","minSeverity":"critical"},{"name":"hosts","url":"https://discord.com/api/webhooks/...","format":"discord","kinds":["host_offline","lost_cleanup_full"]}]'
```

| Field | Default | Meaning |
| --- | --- | --- |
| `name` | required | Up to 32 lowercase letters, digits, `-` or `_`. Shown on the dashboard to every viewer. `default` is taken by `RUNNERHUB_ALERT_WEBHOOK_URL`. |
| `url` | required | As above. |
| `format`, `token`, `signingSecret`, `minSeverity` | as above | The same as the variables, for this destination only. |
| `kinds` | all | List of [kinds of alert](#kinds-of-alert) to send. |

An alert must pass both `minSeverity` and `kinds`. `RUNNERHUB_ALERT_WEBHOOK_DELAY` and `RUNNERHUB_ALERT_WEBHOOK_ALLOW_HTTP` apply to every destination.

Each destination has its own queue, retries and record of what it was sent, kept under its name. One that is down does not delay the others. A new or renamed destination is told about problems that are already open. Notifications still waiting for a removed one are kept for seven days, in case it was removed by mistake, and then dropped. If a problem ends while its destination is missing, that destination is not told.

### Kinds of alert

| Kind | Problem |
| --- | --- |
| `host_offline` | A host stopped sending heartbeats. |
| `lost_cleanup_full` | A host takes no jobs because too many lost workers need cleanup. |
| `listener_error`, `listener_heartbeat_stale` | One pool's listener fails or stopped reporting. |
| `listener_outage`, `no_ready_listeners` | Several listeners fail together, or none is ready. |
| `runtime_degraded` | Workers of a pool failed since its last successful job. |
| `runner_startup_failures` | Runners of a pool repeatedly fail before a job starts. This includes [repeated pauses on one host](DIAGNOSTICS.md#runners-keep-failing-to-start) for about ten minutes. |
| `worker_cleanup_backlog` | Workers of a pool are stuck in cleanup. |
| `shared_machine_placement_domain` | Two hosts may be the same machine, counted twice. |
| `egress_isolation_lost` | A host cannot restore the firewall rules of its internet-only workers, or stopped them for that reason. |
| `host_wake_failed` | A host did not come online after a [wake request](#waking-a-sleeping-host), or the packet could not be sent. |
| `runner_version_refused`, `runner_version_support` | GitHub refuses the [runner version](#updating-the-runner-image) of some pools, or its support ends within 21 days, may end soon or has ended. |
| `runners_exposed` | GitHub reports that a pool's repository is public, or that its runner group allows more than the pool. It is only a warning for the first 15 minutes if the extra access is limited to private repositories. See [what RunnerHub does then](PUBLIC_REPOSITORY_SECURITY_GATE.md#when-a-connected-repository-becomes-public). |
| `pool_repository_not_found` | An organization pool allows a repository that the GitHub App cannot see, so RunnerHub cannot tell whether it is public. Remove or correct it. |

A problem can change between the two kinds in one row, so list both. A destination that was told about a problem is always told when it is over, even if its kind has changed.

### What is sent

- One `open` notification once a problem has lasted for the delay, and one `resolve` after it has been gone for five minutes. A problem that clears before its `open` is sent sends nothing. If an attempt to send the `open` may have arrived, such as one that timed out, only the `resolve` is sent once the problem clears.
- A second `open` for the same incident if its severity rises from warning to critical and stays there for the delay. If the severity keeps going up and down, a critical notification repeats at most every four hours.
- Another `open` for a `runners_exposed` incident when a further repository becomes public, also if the alert was acknowledged.
- Otherwise nothing new for an acknowledged alert, unless its severity rises later. If the `open` was already sent, its `resolve` still is.
- Nothing while an alert is muted. If the alert is still active when the mute ends, it is sent then. A resolve waits for the mute to end.
- One incident when three or more listeners fail together, or when none is ready, instead of one alert per pool. It lists the affected pools. A pool that already had its own active alert keeps it. If one pool is still failing when the others recover, it continues as its own alert and keeps the acknowledgement and mute.

While RunnerHub is paused for maintenance, open alerts are kept as they are and nothing is sent. Pausing or resuming, however briefly, also withdraws any `open` still waiting to be sent. Afterwards, an incident that continues stays quiet, one that is over sends its `resolve`, and a problem not yet sent must last for the full delay again. After a restart, nothing is sent until alerts have been checked once. If maintenance hasn't ended after two hours, alerts resume anyway, so an interrupted redeploy can't silence them for good.

### Delivery

Pending notifications are stored in the database, so they survive a restart. The last 500 finished ones are kept, and always the last one for each destination. A failed delivery is tried up to 10 times over about two hours, starting 30 seconds apart. Any response other than 2xx counts as a failure, including a redirect, which is never followed. After the last attempt, RunnerHub gives up on that notification and shows the failure on the dashboard.

A notification can arrive twice, for example if RunnerHub restarts during a request. Use `eventId` to ignore repeats. ntfy, Slack and Discord may show the message twice.

RunnerHub can't report its own outage. Use an external uptime check on `/healthz` for that.

### Slack and Discord formats

A message shows the title, detail, severity, kind, affected host or pools, repository and when the problem was first seen. With `RUNNERHUB_PUBLIC_URL` set, it links to the dashboard. Long text is shortened to fit the service's limits. Names and details are escaped, so they can't add formatting or links, or mention anyone, including `@everyone`, `@here` and `@channel`.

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
- `incidentId` is the same for every event of one incident, at every destination. `eventId` differs between destinations.
- `affectedPools` has at most 50 entries; `affectedPoolCount` is the full count.
- `repository`, `affectedType`, `affectedId`, the pool fields and `url` are left out when they don't apply. New fields may be added within version 1.

Every request also has `X-RunnerHub-Event` and `X-RunnerHub-Event-Id` headers. With a signing secret, `X-RunnerHub-Signature` is `sha256=` followed by the hex HMAC-SHA256 of the `X-RunnerHub-Timestamp` value, a `.`, and the raw body. To prevent replays, reject old timestamps.

### Security

Notifications contain host, pool and repository names, so send them only to a service you trust with those. Treat the URL as a secret: anyone who knows an ntfy topic may be able to read it, and anyone with a Slack or Discord webhook URL can post to the channel. RunnerHub never logs or shows the token, signing secret, or the URL's path and query. Admins see only its scheme and host.

`http://` sends the alert and token unencrypted. It is accepted only for `localhost` or a loopback or private IP address, unless you set `RUNNERHUB_ALERT_WEBHOOK_ALLOW_HTTP=true`. That includes container names such as `http://ntfy/topic`. RunnerHub connects directly, ignoring proxy variables, and refuses link-local addresses such as cloud metadata services.

## Audit and retention

Viewers can read the audit log, worker failures and listener states. RunnerHub therefore gives a fixed reason there and in API responses when the network, the disk, the database, GitHub, Docker or a script fails. The full error, which can name addresses and server paths, goes to the control plane's log with known secret formats removed. To find it, look for the worker, pool or app that the reason is about at the same time. An agent's error is shown only when it is one of RunnerHub's own fixed messages. A pool whose security check keeps failing for the same reason is logged at most once every 10 minutes. Two things aren't covered:

- A runner container's own output, shown with a worker that fails before its job starts, has secrets removed but can name addresses and paths. MCP clients get it with those masked.
- Setup steps that an admin starts (installing or repairing the deployer, reading an SSH host key) show that admin the error with only secrets removed. It isn't logged.

**After an upgrade from a version without this**, audit entries and worker records written earlier keep their old text until retention removes them. To remove old audit entries sooner, lower `RUNNERHUB_AUDIT_RETENTION_DAYS` for a while.

The reconciler periodically prunes historical `audit_events` and `provider_delete_results` rows in bounded batches (preserving rolled-up totals in `provider_delete_summary`). Defaults are conservative and can be tuned or disabled (`0`) via environment variables on the control plane:

- `RUNNERHUB_AUDIT_RETENTION_DAYS`: days to retain general `audit_events` rows (default `90`, `0` disables).
- `RUNNERHUB_AUDIT_MAX_ROWS`: maximum general `audit_events` rows to keep (default `100000`, `0` disables; `provider_delete_result` rows are excluded from this cap and governed by `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS`).
- `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS`: days to retain `provider_delete_results` and `provider_delete_result` audit rows (default `90`, `0` disables).
- `RUNNERHUB_DELETE_RESULT_MAX_ROWS`: maximum `provider_delete_results` rows to keep (default `100000`, `0` disables).
- `RUNNERHUB_JOB_DIAGNOSTICS_RETENTION_DAYS`: days to keep opt-in [job failure diagnostics](DIAGNOSTICS.md#job-failure-diagnostics) (default `14`, `0` disables the age limit). Only the newest 500 are kept in any case.

Both delete-result limits preserve deduplication records for unacknowledged commands. These records can temporarily exceed the row cap so retries cannot count the same deletion twice.

The day limits only apply once the control plane has run for a while without a break of more than 5 minutes or a clock change: 20 hours for `RUNNERHUB_AUDIT_RETENTION_DAYS`, 6 hours for `RUNNERHUB_DELETE_RESULT_RETENTION_DAYS` and `RUNNERHUB_JOB_DIAGNOSTICS_RETENTION_DAYS`. A clock that is suddenly far ahead would otherwise make every record look old. The log says once when they have to wait. The row limits always apply. See [Deletion and the clock](#deletion-and-the-clock).

**If the control plane never runs for 20 hours without a break**, for example because its machine is off every night, `RUNNERHUB_AUDIT_RETENTION_DAYS` has no effect. The newest `RUNNERHUB_AUDIT_MAX_ROWS` entries are then kept, however old they are. With `RUNNERHUB_AUDIT_MAX_ROWS=0` the audit log grows without end.

### Delete old history

By default RunnerHub keeps finished workers, operations, alerts and CI records forever, so the database grows with every job. To delete old ones, set `RUNNERHUB_HISTORY_RETENTION_DAYS` on the control plane to the number of days to keep them, at least `150`. With a smaller value the control plane refuses to start, because its own reports read that far back. `0`, the default, keeps everything. The Compose files pass the setting on. In the TrueNAS catalog app, add it under **Additional Environment Variables**.

**Deleting can't be undone.** [Make a backup](#backups) first, and keep a copy outside the backup folder, because old snapshots are removed. Setting the value back to `0` stops further deletion but restores nothing. The age is measured with the control plane's clock, so [keep that clock right](#deletion-and-the-clock).

These are deleted once they, and every time recorded in them, are older than the limit:

- workers whose clean-up is confirmed, with their job, usage and failure details
- operations that succeeded or failed
- resolved alerts
- completed CI runs, CI findings, closed pull requests and recorded CI read failures

These are kept at any age:

- anything still running or unresolved: workers with a pending or unconfirmed clean-up, lost workers, and operations that ended as blocked or unknown
- workers on a host that is offline, draining, enrolling or in error; archive a host that won't return
- each pool's newest 50 workers
- for every host that supplies its own runner, the latest worker in each pool that names the runner's version, separately for native, microVM and VM workers. The [warning before support ends](#updating-the-runner-image) needs it. This includes pools that are turned off, because they can be turned on again; a pool can't be deleted
- alerts that are open, acknowledged or muted, and those with a stored notification
- workers and alerts that an audit entry or a retry refers to, so a long `RUNNERHUB_AUDIT_RETENTION_DAYS`, or `0`, delays their deletion
- CI validation certificates, hosts and pools
- workers from versions that didn't record how the clean-up ended, if their container or VM is still noted
- records with an unreadable time, or without a time that every record of their kind has, such as when it was created. A time before 2020 counts as missing. Times that can rightly be empty, such as the start of a job that never started, don't matter

RunnerHub deletes once a day, and not in the first hour after a start. It checks about 10,000 old rows an hour, so a large backlog takes several hours. The control plane's log and an audit entry (`prune_history`) show how many records of each kind were deleted. The database file doesn't shrink; RunnerHub reuses the free space.

After a rollback, an earlier RunnerHub version can use the same database and ignores the setting.

#### Deletion and the clock

If the control plane's clock is far ahead, recent records look old. So RunnerHub deletes old history only after it has run for 20 hours without a break of more than 5 minutes. A clock that changes by more than 5 minutes counts as a break too. When a deletion has to wait, the log says "deleting nothing yet", and the dashboard says so above the worker history. The day limit for audit entries waits just as long. The day limits for provider delete results and job diagnostics, and the automatic retries' own records, wait only 6 hours, so that they also work on a machine that is off every night. That leaves these cases:

- **A clock that stays wrong for longer than that** still deletes records that are too new. Use time synchronization (NTP) on the control plane's machine.
- **Records written while the clock was behind** look older than they are once it is corrected, and can be deleted too early.
- **The automatic retries' own records** get a corrected date if theirs is in the future. RunnerHub also keeps the date from before, and deletes a record only once both are older than 35 days. So a record written while the clock was far ahead can stay that much longer. An earlier RunnerHub version ignores the second date, and drops it from records it changes.
- **A control plane that never runs for 20 hours without a break** never deletes old history. One short stop every night is fine. The same goes for the day limit for audit entries. The other day limits need 6 hours.

## Monitoring with Prometheus

RunnerHub serves Prometheus metrics to API keys with the viewer role. See [Prometheus metrics](METRICS.md) for the key, a scrape configuration, a Grafana dashboard and alert rules.

## Upgrading

**Stricter checks.** Look at these before you upgrade from a release without `RUNNERHUB_HOST_ENROLLMENT`. A refused start leaves the database as it was.

- **API keys need at least 16 characters.** Older releases accepted shorter ones. The control plane no longer starts with a shorter admin, scaler or other API key, and its log names the setting. Keys generated by `init-env.sh` are long enough. If you chose your own, check `RUNNERHUB_ADMIN_KEY`, `RUNNERHUB_SCALESET_KEY` and `RUNNERHUB_API_KEYS`, and make new keys with `openssl rand -hex 32`.
- **`RUNNERHUB_API_KEYS` must contain a usable key if it is set.** Each entry is `key:role` or `key:role:name`, separated by commas, and the role is `admin`, `operator`, `viewer` or `scaler`. The control plane no longer starts if no entry is usable, for example with `my-secret` (no role), `my-secret:admni` (misspelled role), `:admin:local-admin` (empty key), `,` or only spaces. An empty or unset variable is still fine, and so is a list where at least one entry is usable. `RUNNERHUB_ADMIN_KEY` and `RUNNERHUB_SCALESET_KEY` must not hold only spaces either.
- **Without any API key, GitHub sign-in or proxy sign-in**, RunnerHub accepts only requests made on its own machine to `localhost` or a loopback IP such as `127.0.0.1`. Requests that show they came through a reverse proxy get `401`, and so do requests to any other name, even one that leads back to the same machine, such as its own host name. The log says why. Open `http://localhost:8080` instead, or set an API key.
- **With proxy sign-in (`RUNNERHUB_TRUST_OIDC_HEADERS=true`)**, changes made in the dashboard can fail with `403` if you open it over plain `http://`, the proxy replaces the host name or drops the port, and `RUNNERHUB_PUBLIC_URL` isn't the address you open. See [Reaching the dashboard from other machines](#reaching-the-dashboard-from-other-machines). You can now set `RUNNERHUB_PUBLIC_URL` without `RUNNERHUB_GITHUB_CLIENT_SECRET` when proxy sign-in is on.
- **If `RUNNERHUB_PUBLIC_URL` ends in `:443` with `https://` or `:80` with `http://`**, RunnerHub now leaves that port out, as browsers do, also in the callback URL it sends to GitHub. If your GitHub App's callback URL has the port, remove it there. This was not tried against GitHub. Other addresses are used as written.

Releases are tagged `vX.Y.Z`. Each release has its own `compose.yaml`, and a setting in `.env` reaches a container only if `compose.yaml` passes it on. With an old `compose.yaml`, newer settings are ignored without any warning. So to upgrade:

1. Download and unpack the new release bundle, as in [step 1](#1-download-the-release-bundle).
2. Copy the new `start.sh` and `init-env.sh` into your installation folder. Replace your `compose.yaml` with the new one, but keep a copy of the old one, for example as `compose.yaml.previous`, in case you go back. Keep your `.env`, and don't run `init-env.sh` again. `start.sh` refuses to run without the old `.env`, because new secrets would lock out your agents. If you edited `compose.yaml`, for example to mount a disk for snapshots, make the same edits in the new one.
3. Set `RUNNERHUB_IMAGE_TAG` in `.env` to the new version.
4. In the folder with your `.env` and the new `compose.yaml`:

   ```bash
   docker compose --env-file .env -f compose.yaml pull
   docker compose --env-file .env -f compose.yaml up -d
   ```

   If this fails because the port is taken, free it and run the second command with `--force-recreate`. Without it, the containers can start with no port published.

Read the release notes first. While v0.x, minor versions may contain breaking changes.

Upgrade the control plane, listener and agent images together. An older listener for an organization pool is refused by a newer control plane. If you set `RUNNERHUB_TRUST_OIDC_HEADERS=true`, the control plane now also needs `RUNNERHUB_OIDC_PROXY_UNIX_SOCKET` or `RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE` to start; see [Security](SECURITY.md).

If you use restricted network profiles and have renamed or transferred repositories, some open pools can stop after an upgrade until an admin reconnects or restricts them, and their jobs wait. See [Network access of Docker jobs](SECURITY.md#network-access-of-docker-jobs) under "After the upgrade, some open pools can stop".

Releases from before December 2026 gave agents an older credential format. The control plane accepts it and replaces it the first time each agent checks in, so agents don't need to re-enroll. An agent that has been offline for more than 24 hours does.

RunnerHub tries to save a database snapshot before the first start of a new version. Check that it succeeded before relying on it. See [Restore a snapshot](#restore-a-snapshot).

**Keep the runner image current when rolling back RunnerHub.** At startup, the control plane changes pools that use a retired built-in runner image to the current pin. It leaves custom images alone. If you roll back the service images and keep the upgraded database, those pools still use the newer pin. An older control plane and agent may reject it even when the host shows as online.

Before taking jobs, include the full runner image reference and digest used by the pools in the older control plane's `RUNNERHUB_ALLOWED_IMAGES`. Keep the other required images in that list. Set `RUNNERHUB_RUNNER_IMAGE` on each affected container agent to the same pin and restart the affected services. If you restored an older database, check the stored pool images too. [Update any unsupported image](#updating-the-runner-image) before testing a job on each affected host. Confirm that GitHub assigned the job and that RunnerHub removed the worker afterward.

**Rolling back is not symmetrical.** The older control plane doesn't understand the replaced credential. After going back to one of those releases, every agent that had checked in needs a new enrollment token.

A release without `RUNNERHUB_HOST_ENROLLMENT` ignores it: after going back, every admin with an access grant can enroll hosts again.

To go back to a release without [Wake-on-LAN](#waking-a-sleeping-host):

1. Set **Wake for queued jobs** to **Only by hand** on every host, so that no new wake starts.
2. Wait until no host shows **Waking…** or **Waking automatically…**, then two more minutes. An unanswered wake command is withdrawn only at the next check after its timeout, up to a minute later.
3. If you list `host_wake_failed` in `RUNNERHUB_ALERT_WEBHOOK_KINDS` or in the `kinds` of a [destination](#more-than-one-destination), remove it. An older control plane refuses to start with a kind it doesn't know.

If a wake command is still queued, the older control plane keeps delivering it, about once a minute, and answers the agent's result with `401`. What happens next depends on the sending agent:

- An agent that supports Wake-on-LAN logs the error and carries on. It sends no packet, because the older control plane drops the MAC address.
- An agent from a release without Wake-on-LAN takes the `401` as a rejected credential and cancels its running creates. What it does then depends on how it was started:
  - **Without an enrollment token:** it exits. Its credential file is still valid, so it reconnects when systemd or Docker restarts it, and exits again at the next delivery.
  - **With an enrollment token that is still valid**, as in the release Compose file and the TrueNAS app: it enrolls again as a new host. An agent that has been running since it first enrolled exits once first, and enrolls again at the next delivery after its restart.
  - **With a token that has expired or was for one use:** it can't enroll again. An agent that has been running since it first enrolled exits once first. After that, the next delivery leaves it trying to enroll, offline. Restarting it loads the credential file again, but only until the next delivery.

Upgrading the control plane again withdraws the command. The older version also removes the saved wake settings, unless you restore a snapshot; set them again after you upgrade.

To go back to a release that has Wake-on-LAN but only by hand, steps 1 and 2 are enough. That version drops the automatic wake setting and the count of attempts, so set it again after you upgrade.

To go back to a release without [idle sleep](#putting-idle-hosts-to-sleep), first turn it off for every host and wake the hosts that are sleeping. The older version drops the setting and the verification, and shows a host that is still asleep as offline.

To go back to a release without the runner version check, first remove `runner_version_refused` and `runner_version_support` from your lists of alert kinds, for the same reason as in step 3 above.

### Updating the runner image

Each worker runs GitHub's Actions runner from the pool's runner image. GitHub supports a runner version for a limited time. RunnerHub turns the runner's automatic updates off, because every job gets a fresh container. GitHub then asks you to update [within 63 days](https://docs.github.com/en/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners) of a newer version becoming available, or sooner after a critical security update. After that it gives the runner no jobs.

**Runner versions** under Hosts on the dashboard shows each pool's version, its age, the latest version and the end of support. RunnerHub opens a warning 21 days before the end. The alert becomes critical once a date that GitHub gave has passed, or when GitHub refuses a worker. If you upgrade RunnerHub regularly and use its built-in image, you usually have nothing else to do.

The warning stays open while RunnerHub can't tell which version is in use, for example because the last 50 workers of each pool with a custom image named none. It closes once a worker names a version that isn't about to lose support, or no pool uses the image any more.

If you chose your own image:

1. Build or pick an image with the latest [runner release](https://github.com/actions/runner/releases). Note its full reference, including the digest: `ghcr.io/you/runner:2.339.1@sha256:...`.
2. Add it to `RUNNERHUB_ALLOWED_IMAGES` on the control plane, next to the old one. Set `RUNNERHUB_RUNNER_IMAGE` to it on each host, then restart both. A host runs only this one image, so it refuses workers of pools that still use the old one.
3. Set it on each pool with an admin key. The dashboard cannot change the image of an existing pool:

   ```bash
   curl -X PUT "$RUNNERHUB_URL/api/v1/pools/$POOL_ID/image" \
     -H "Authorization: Bearer $RUNNERHUB_ADMIN_KEY" -H "Content-Type: application/json" \
     -d '{"image":"ghcr.io/you/runner:2.339.1@sha256:...","requireDigest":true}'
   ```

4. Run a job, then remove the old image from `RUNNERHUB_ALLOWED_IMAGES`.

Where the host supplies the runner (native, Firecracker, Proxmox), update it there: in the runner folder, the root filesystem or the VM template. The list has one row for each such host, once a worker ran there.

If GitHub already refuses the version, see [Workers exit at once](DIAGNOSTICS.md#workers-exit-at-once-because-the-runner-version-is-too-old).

#### How the check works

Once a day the control plane reads the public list of [actions/runner releases](https://github.com/actions/runner/releases), without credentials. It also asks GitHub, with the App's token, for the end date of each version in use. If a request fails, RunnerHub tries again up to three times, about an hour apart, and then once a day.

If GitHub gives no answer about a version, RunnerHub estimates the date: 63 days after the release that followed it. For 2.336.0, 2.337.0 and 2.338.0, GitHub's real date was one to two and a half weeks later than that. An estimate therefore only gives a warning, never a critical alert.

**GitHub Enterprise Server:** RunnerHub makes no estimate if `RUNNERHUB_GITHUB_API_URL` points to your own server, because the limit there is different. The [documentation for 3.19](https://docs.github.com/en/enterprise-server@3.19/actions/reference/runners/self-hosted-runners#runner-software-updates-on-self-hosted-runners), for example, says 30 days. The latest version still comes from github.com, so check which version your server supports before you update. You get a warning ahead only if your server gives an end date, which has not been tested. RunnerHub still notices when a version is refused.

Without internet access nothing fails and no alert opens; the last answer is kept. The answers are saved in `runner-versions.json` next to the database. To turn the check off, add `RUNNERHUB_RUNNER_VERSION_CHECK: "false"` under `services.control.environment` in `compose.yaml` and run `docker compose up -d`. RunnerHub still notices when GitHub refuses a version.

Asking for the end date with a GitHub App token has not been tried against the real GitHub.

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

The commands use `--pull never`, so they use the images already on this machine and work when the registry can't be reached.

1. List the snapshots:

   ```bash
   docker compose --env-file .env -f compose.yaml run --rm --no-deps --pull never --entrypoint runnerhub-restore control
   ```

2. Stop RunnerHub. The restore refuses to run while the control plane is using the database.

   ```bash
   docker compose --env-file .env -f compose.yaml stop
   ```

3. Restore one by name:

   ```bash
   docker compose --env-file .env -f compose.yaml run --rm --no-deps --pull never --entrypoint runnerhub-restore control runnerhub-20261222T030000.000Z-scheduled.db
   ```

4. To undo an upgrade, set `RUNNERHUB_IMAGE_TAG` to the old version now and put the old `compose.yaml` back. Otherwise the new version upgrades the restored database again. Do this after step 3, because versions from before this feature don't have the restore command.
5. Start RunnerHub:

   ```bash
   docker compose --env-file .env -f compose.yaml up -d --force-recreate --pull never
   ```

   If you went back to an older version and its images are no longer on this machine, leave out `--pull never`.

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
| Access grants (`github-access-grants.json`) | `runnerhub_runnerhub-data` volume | Only the owner can sign in until you add them again |
| Browser sessions (`github-sessions.json`) | `runnerhub_runnerhub-data` volume | Everyone signs in again |
| MCP access grants (`mcp_access.json`) | `runnerhub_runnerhub-data` volume | MCP clients pair again |
| Redeployer settings (`deployer-bootstrap`), if you use it | `runnerhub_runnerhub-data` volume | Set up the redeployer again |
| The GitHub App created from the dashboard | `runnerhub_runnerhub-github-app` volume | Create a new App |
| An App's private key and client secret, if you created it by hand | The two files you set in `.env` | Generate new ones on GitHub |
| `.env` (enrollment token, agent secret, admin key) | Beside `compose.yaml` | Every agent enrolls again |
| The agent's credential and state | `RUNNERHUB_STATE_DIR` on the host | That agent enrolls again |
| The listener's unfinished runner registrations | `runnerhub_scaleset-state` volume | A runner can stay listed on GitHub |

To recover on a new machine, you need both volumes, `.env` and any App secret files. Restore the data and GitHub App volumes as a pair, because the owner record is in the data volume.

Stop RunnerHub before copying the data volume. A copy taken while it's running can catch the database halfway through a change. If you can't stop it, include the `backups` directory in the copy and restore the newest snapshot from it.

#### Copy both volumes

The backup recreates the containers, so their logs so far are gone. To keep them, run `docker compose logs >runnerhub.log` first.

In the folder with `compose.yaml`:

```bash
backup=runnerhub-volumes-$(date -u +%Y%m%dT%H%M%SZ).tar.gz
docker compose --env-file .env -f compose.yaml stop &&
  (umask 077; docker compose --env-file .env -f compose.yaml run --rm --no-deps --pull never -T --entrypoint tar control -C / -czf - data github-app </dev/null >"$backup.partial") &&
  gzip -t "$backup.partial" &&
  mv "$backup.partial" "$backup"
docker compose --env-file .env -f compose.yaml up -d --force-recreate --pull never; up=$?
if [ -f "$backup" ]; then echo "Backup written to $backup"; else rm -f "$backup.partial"; echo "BACKUP FAILED, see the errors above. Earlier backups are unchanged."; fi
[ $up = 0 ] || echo "RunnerHub is NOT RUNNING. Fix the error above, then start it with: docker compose --env-file .env -f compose.yaml up -d --force-recreate --pull never"
[ $up = 0 ] && [ -f "$backup" ]
```

Each run writes a new file, and only a complete one gets that name. Keep it, `.env` and any App secret files on another machine. Together they give full control of this RunnerHub and its GitHub App.

The `scaleset-state` volume isn't copied. It only lists runner registrations that the listener hadn't finished setting up or removing, and it starts empty on a new machine. A runner that was in that state can stay listed on GitHub: remove any offline one under **Settings → Actions → Runners**.

#### Recover on a new machine

**Keep RunnerHub on the old machine off.** Two installs with the same data would compete for the same GitHub listeners and runners. If you can still reach it, run `docker compose down` there, so that it doesn't start again at the next boot.

Use a machine where RunnerHub has never run, so that the volumes are empty. Unpack the release bundle of the same version, then put your saved `.env` and backup file in that folder and any App secret files at the paths `.env` names. If the new machine has another address, change `RUNNERHUB_PUBLIC_URL` and the GitHub App's URLs.

Put the name of your backup file in the first line. The block checks that the file can be read, then stops RunnerHub, which must not run while you recover:

```bash
backup=runnerhub-volumes-20261222T030000Z.tar.gz
gzip -t "$backup" &&
  docker compose --env-file .env -f compose.yaml stop &&
  docker compose --env-file .env -f compose.yaml pull &&
  docker compose --env-file .env -f compose.yaml run --rm --no-deps -T --entrypoint sh control -c '
    for f in /data/runnerhub.db*; do
      [ ! -e "$f" ] || { echo "NOT RECOVERED: $f already exists. Recover only into empty volumes." >&2; exit 1; }
    done
    tar -C / --numeric-owner -xzpf - || exit 1
    [ -e /data/runnerhub.db ] || { echo "NOT RECOVERED: that backup file holds no database. Check its name and run the block again." >&2; exit 1; }' <"$backup" &&
  sudo mkdir -p /var/lib/runnerhub &&
  docker compose --env-file .env -f compose.yaml up -d --force-recreate ||
  { echo "RECOVERY DID NOT FINISH, see the errors above. If tar reported an error, delete the partly unpacked data with 'docker compose --env-file .env -f compose.yaml down -v' and run the block again. Otherwise fix the error and run it again, or start RunnerHub as it was with 'docker compose --env-file .env -f compose.yaml up -d --force-recreate'."; false; }
```

If it says `NOT RECOVERED` because a file already exists, nothing was changed, but this machine already has RunnerHub data. To go on using that data, start RunnerHub again with `docker compose up -d --force-recreate`. To replace it, first delete it with `docker compose down -v`, which can't be undone, and run the block again.

The files in both volumes must belong to user and group ID `10001`, which the commands above keep. If you copied them another way, fix it before starting:

```bash
docker compose --env-file .env -f compose.yaml run --rm --no-deps --entrypoint chown control -R 10001:10001 /data /github-app
```

## Uninstalling

First disable your pools or disconnect the repositories, and let running jobs finish. Then stop RunnerHub and remove its containers. The data stays:

```bash
docker compose --env-file .env -f compose.yaml down
```

**Deleting the data can't be undone.** The next command also deletes the volumes: the database and the snapshots beside it, the owner record, access grants and sign-ins, the GitHub App credentials created from the dashboard, and the listener's state. [Copy what you want to keep](#what-a-full-recovery-needs) first.

```bash
docker compose --env-file .env -f compose.yaml down -v
```

If you turned on the local image cache, set `RUNNERHUB_DOCKER_REGISTRY_MIRROR=false` and run `docker compose up -d` a minute or two before `down`, so the agent removes it. To remove it by hand instead:

```bash
docker rm -f $(docker ps -aq --filter label=io.runnerhub.role=registry-mirror)
docker volume rm $(docker volume ls -q --filter label=io.runnerhub.role=registry-mirror)
```

`down -v` removes only what Compose created. Depending on what you used, these are left:

| Left over | Remove it with |
| --- | --- |
| Job containers that were still running (this also matches those of another RunnerHub install on the machine) | `docker rm -f -v $(docker ps -aq --filter label=io.runnerhub.worker)`. `-v` also deletes their anonymous volumes, including everything in a job's Docker-in-Docker daemon |
| Networks of `internet-only` workers | `docker network rm $(docker network ls -q --filter label=io.runnerhub.egress)` |
| Their `RH-EGRESS-…` chains in the host's `raw` iptables table | A reboot, unless you save iptables rules across reboots |
| The agent's credential and state | `sudo rm -rf /var/lib/runnerhub` (or your `RUNNERHUB_STATE_DIR`) |
| Downloaded images | `docker image rm` (see `docker image ls`) |
| `.env`, App secret files and any snapshot disk | Delete them; they hold credentials |
| Agents on [other machines](#add-another-machine) | On each: `docker rm -f runnerhub-agent`, then the rows above |

On GitHub:

- Uninstall the GitHub App, then delete it under **Developer settings → GitHub Apps** of the account that owns it.
- RunnerHub doesn't delete the runner scale sets it created. Remove any still listed under **Settings → Actions → Runners** of each repository or organization.
- Change `runs-on: runnerhub` in your workflows, or their jobs wait for a runner that never comes.

## Security model in one paragraph

The Docker host agent mounts the host's Docker socket, so it has root-level access to that machine. Job containers never receive that socket. Long-lived GitHub credentials stay with the control plane and scale-set listener. Each runner receives only a short-lived, single-use registration. RunnerHub is built for **your own trusted private code**: it is not a sandbox for untrusted pull requests.

## Troubleshooting

If a job is queued, open **Diagnostics** and [inspect pending GitHub jobs](DIAGNOSTICS.md#inspect-a-specific-queued-github-actions-job). If a worker failed to start, check [Worker history](DIAGNOSTICS.md#a-worker-failed-before-registration).

If the dashboard won't open, run these in the bundle folder.

```bash
docker compose --env-file .env -f compose.yaml ps
docker compose --env-file .env -f compose.yaml logs --tail=100 control
```

If `control` keeps restarting, its last log line says why, for example a setting with an invalid value. If `up` reports that port 8080 is already allocated, see [Use another port](#use-another-port). If you free the port instead, run `up -d --force-recreate`: after such a failure a plain `up -d` can start the containers without publishing the port. If a machine doesn't appear under **Hosts**, run `docker compose logs --tail=100 agent`. If a repository never shows **Listener ready**, run `docker compose logs --tail=100 scaleset`.

## Getting help

Include the version from `RUNNERHUB_IMAGE_TAG`, the output of `docker compose ps` and relevant lines from `docker compose logs --tail=200`. Remove secrets, setup links and private details before sharing. You can also [copy a support bundle](DIAGNOSTICS.md#copy-a-support-bundle).
