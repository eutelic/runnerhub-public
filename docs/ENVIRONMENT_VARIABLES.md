# Environment variables not covered by the other guides

RunnerHub's binaries read these `RUNNERHUB_*` variables, but no other guide explains them. To set up RunnerHub, start with [Self-hosting RunnerHub](SELF_HOSTING.md). You need this page only to change a default or to run a binary without the Compose files.

- The defaults are the binaries' own. The container images and the Compose files under `deploy/` set some of these variables to other values.
- **Required** means the binary refuses to start without the variable.
- **None** means the variable is optional and has no default.

## Control plane (`runnerhubd`)

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_HTTP_ADDR` | `127.0.0.1:8080` | Address the control plane listens on. |
| `RUNNERHUB_DB` | `runnerhub.db` | Path of the SQLite database. The container image requires a path under `/data`. RunnerHub creates a new one readable only by its own user. An existing file keeps its mode, and one created through a `file:` URI gets the process's umask, so use a plain path or restrict the folder. |
| `RUNNERHUB_AGENT_SECRET` | Required | Secret of at least 32 characters. The key that encrypts queued commands, including runner credentials, comes from it. |
| `RUNNERHUB_ALLOW_INSECURE_HTTP` | `false` | Set to `true` to listen on a non-loopback address without TLS. Use it only on a separately protected network. |
| `RUNNERHUB_MACHINE_AGENT_IMAGE` | `ghcr.io/eutelic/runnerhub-agent:latest` | Agent image installed when you add a machine over SSH from the dashboard. |
| `RUNNERHUB_AGENT_UPDATE_ENABLED` | `false` | Set to `true` to allow updating a Docker host agent from the dashboard. It needs the three variables below. Not yet tried on a real host. |
| `RUNNERHUB_AGENT_UPDATE_IMAGE` | None | New agent image, as `ghcr.io/eutelic/runnerhub-agent@sha256:...`. |
| `RUNNERHUB_AGENT_UPDATE_REVISION` | None | Full 40-character source commit of that image. |
| `RUNNERHUB_AGENT_UPDATE_HELPER_IMAGE` | None | Updater image, as `ghcr.io/eutelic/runnerhub-agent-updater@sha256:...`. |
| `RUNNERHUB_GITHUB_API_URL` | `https://api.github.com` | Base URL of the GitHub API. For GitHub Enterprise Server 3.19 or later, `https://HOST/api/v3`; see [what works there](QUICKSTART.md#github-enterprise-server). |
| `RUNNERHUB_GITHUB_CLIENT_SECRET` | None | Client secret of the GitHub App. With the container image, set `RUNNERHUB_GITHUB_CLIENT_SECRET_FILE` instead and the entrypoint fills this in. |
| `RUNNERHUB_GITHUB_OWNER` | None | The only GitHub account that can become the owner while RunnerHub has none, however you create the GitHub App. Required for the first sign-in if you configure the App with environment variables, unless you [use the admin key](QUICKSTART.md#recover-an-expired-or-lost-claim). Use a personal account name, not an organization. It does not change an owner that is already recorded. A value that cannot be an account name stops the control plane at startup. See [Who can become owner?](QUICKSTART.md#who-can-become-owner). |
| `RUNNERHUB_GITHUB_APP_ISSUER` | None | Legacy. Stands in for `RUNNERHUB_GITHUB_APP_ID` or `RUNNERHUB_GITHUB_APP_CLIENT_ID` when either is empty. While it is set, a GitHub App counts as configured, so `runnerhubd setup-link` refuses to create a link. |
| `RUNNERHUB_HOST_ENROLLMENT` | `admin` | Who may enroll hosts through the dashboard and API: `admin` (every admin) or `owner` (not admins whose role comes from an access grant). Admin API keys count as the owner. Any other value stops the control plane at startup. Older versions ignore this setting. See [Who can enroll hosts](SECURITY.md#who-can-enroll-hosts). |
| `RUNNERHUB_ALLOWED_IMAGES` | The built-in runner image | Comma-separated runner images that pools may use. The list must name at least one image. A pool's image must match an entry exactly, including its tag and digest. An entry that is exactly an earlier built-in image counts as the current one, because GitHub refuses old runner versions. |
| `RUNNERHUB_REQUIRE_PINNED_IMAGES` | `true` | When true, a pool's image must be pinned by digest (`@sha256:...`). |
| `RUNNERHUB_INFRA_RETRY` | `off` | Whether to re-run jobs that failed because their host or worker was lost: `off`, `dry-run` (only record them) or `retry`. Any other value stops the control plane at startup. See [Infrastructure retries](INFRASTRUCTURE_RETRIES.md). |
| `RUNNERHUB_INFRA_RETRY_REPOSITORIES` | None | Comma-separated `owner/repo` names whose lost jobs may be re-run in `retry` mode. When empty, nothing is re-run. A re-run repeats anything the job had already deployed or published. |
| `RUNNERHUB_CACHE_DIR` | None | Folder where the cache API (`/api/v1/cache`) stores objects. Without it, the API answers `503`. |
| `RUNNERHUB_CACHE_MAX_OBJECT_BYTES` | `8589934592` (8 GiB) | Largest object the cache API accepts, in bytes. |
| `RUNNERHUB_RUNNER_VERSION_CHECK` | `true` | Whether to ask GitHub once a day which Actions runner versions exist and how long it supports the ones in use. See [Updating the runner image](SELF_HOSTING.md#updating-the-runner-image). |
| `RUNNERHUB_WAKE_TIMEOUT` | `3m` | How long a host may take to send a heartbeat after a Wake-on-LAN request before it is reported as not woken. A Go duration such as `90s` or `5m`; `0` means the default. |
| `RUNNERHUB_AUTO_WAKE_COOLDOWN` | `15m` | How long [automatic wake](SELF_HOSTING.md#waking-a-host-automatically) leaves a host alone after it did not wake, counted from the end of `RUNNERHUB_WAKE_TIMEOUT`, or after it woke but no job started on it, counted from its last heartbeat. A Go duration; `0` means the default. |
| `RUNNERHUB_MACHINE_ID_FILE` | None | Path of a read-only mount of the host's `/etc/machine-id`, for a control plane in a container. RunnerHub uses it only to keep [idle sleep](SELF_HOSTING.md#putting-idle-hosts-to-sleep) from suspending its own machine. Without it, such a control plane puts no host to sleep. |
| `RUNNERHUB_DEPLOYER_ENABLED` | `true` | Whether the dashboard offers the TrueNAS redeployer. When `false`, the control plane never calls the TrueNAS API, does no automatic redeploys, and hides the **Deployments** page (except while new jobs are paused, because that page resumes them). A redeployer that is already installed keeps running; remove its app in TrueNAS. |
| `RUNNERHUB_DEPLOYER_BOOTSTRAP_ROOT` | `/data/deployer-bootstrap` | Folder where the control plane saves the TrueNAS deployer's setup: its state, its automatic-publishing rules and its secrets. |

## Host agent (`runnerhub-agent`)

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_HOST_NAME` | The machine's hostname | Name the host registers under. |
| `RUNNERHUB_CREDENTIAL_FILE` | `agent-credentials.json` in `RUNNERHUB_STATE_DIR` | File where the agent keeps its per-host credential. |
| `RUNNERHUB_ALLOW_INSECURE_HTTP` | `false` | Set to `true` to allow a plain `http://` control plane address that is not loopback. |
| `RUNNERHUB_AGENT_UPDATER_IMAGE` | None | Docker provider: digest-pinned updater image. It lets a standalone agent container offer [dashboard updates](#control-plane-runnerhubd). Agents run by Compose or a TrueNAS app are updated there instead. |
| `RUNNERHUB_RUNNER_IMAGE` | The built-in runner image | Docker and TrueNAS providers: the only runner image this host runs. It refuses workers that ask for any other image. A value or request that is exactly an earlier built-in image is replaced with the current one. |
| `RUNNERHUB_DOCKER_PULL_POLICY` | `always` | Docker provider. Check the registry for each worker (`always`), download only missing images (`missing`), or use local images only (`never`). See [runner image refresh](providers/docker.md#runner-image-refresh) for startup downloads and recovery when the registry is unavailable. |
| `RUNNERHUB_PORT_PROBE_IMAGE` | None | Docker provider: the image the agent starts briefly to check whether a host port is free. It must be an official `ghcr.io/eutelic/runnerhub-agent` tag or digest that is already on the host. When empty, the agent uses the image of the container named `runnerhub-agent`. |
| `RUNNERHUB_DOCKER_ISOLATE_WORKERS` | `false` | Docker provider: when true, every worker gets a bridge network of its own, so jobs cannot reach each other's containers. See [Isolating jobs from each other](providers/docker.md#isolating-jobs-from-each-other) for the limits. |
| `RUNNERHUB_DOCKER_BINARY` | `docker` | Docker provider: the Docker command used to collect worker startup diagnostics, when `RUNNERHUB_DIAGNOSTICS_ENABLED` is true. It does not change the command that runs workers. |
| `RUNNERHUB_ALLOW_IDLE_SLEEP` | `false` | Experimental. When true, the control plane may ask this agent to suspend the whole machine while it is idle, if an admin also turns that on for the host. Linux with systemd only, and not for an agent in a container. See [Putting idle hosts to sleep](SELF_HOSTING.md#putting-idle-hosts-to-sleep). |
| `RUNNERHUB_ANDROID_EMULATOR_ONLY` | `false` | Process provider: when true, the host runs only Android emulator jobs and refuses other native jobs. |

### Firecracker provider

`RUNNERHUB_FIRECRACKER_BRIDGE` is required too. See [Firecracker provider](providers/firecracker.md).

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_FIRECRACKER_KERNEL` | Required | Path of the kernel image the microVMs boot. |
| `RUNNERHUB_FIRECRACKER_ROOTFS` | Required | Path of the root filesystem image. The agent copies it for each worker. |

### Proxmox provider

See [Proxmox provider](providers/proxmox.md) for what the template must contain.

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_PROXMOX_URL` | Required | Address of the Proxmox API. Must use `https`. |
| `RUNNERHUB_PROXMOX_TOKEN_ID` | Required | ID of the Proxmox API token. |
| `RUNNERHUB_PROXMOX_TOKEN_SECRET` | Required | Secret of that token. |
| `RUNNERHUB_PROXMOX_NODE` | Required | Proxmox node that runs the workers. |
| `RUNNERHUB_PROXMOX_TEMPLATE_VMID` | Required | VM ID of the template each worker is cloned from. |
| `RUNNERHUB_PROXMOX_SNIPPET_DIR` | Required | Folder where the agent writes each worker's cloud-init file. It must be the `snippets` folder of the storage named in `RUNNERHUB_PROXMOX_SNIPPET_STORE`. The files hold runner credentials, so keep the folder private. |
| `RUNNERHUB_PROXMOX_SNIPPET_STORE` | `local` | Proxmox storage that Proxmox reads those cloud-init files from. |

## Scale-set manager (`runnerhub-scaleset`)

The manager runs in one of two modes:

- **Dynamic mode** gets its scale sets from the control plane. The release and TrueNAS Compose files use it.
- **Fixed mode**, the binary's default, serves the one scale set described by its own variables.

Both modes require `RUNNERHUB_CONTROL_URL`, and fixed mode also requires `RUNNERHUB_GITHUB_URL`.

These apply in both modes:

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_DYNAMIC_CONFIG` | `false` | Turns dynamic mode on. |
| `RUNNERHUB_ALLOW_INSECURE_HTTP` | `false` | Set to `true` to allow plain `http://` for the control plane or GitHub address when it is not loopback. |
| `RUNNERHUB_CONTROL_TOKEN` | None | Token for calling the control plane. Required unless `RUNNERHUB_CONTROL_URL` is a loopback address. With the container image, you can set `RUNNERHUB_CONTROL_TOKEN_FILE` instead. |
| `RUNNERHUB_GITHUB_TOKEN` | None | Personal access token for GitHub, used only when GitHub App credentials are missing or incomplete. One of the two is required. In dynamic mode, leave this unset to use the App created from the dashboard: while a token is set, the manager does not load that App. Organization pools that RunnerHub manages always need the App. |
| `RUNNERHUB_READY_FILE` | None | File that marks the manager as ready, for health checks. Dynamic mode removes it whenever a listener is not ready. Fixed mode only creates it, so delete an old one before you start the binary. The container image sets this variable and clears the old file itself. |

These apply only in fixed mode:

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_SCALESET_NAME` | Required | Name of the scale set. |
| `RUNNERHUB_POOL_ID` | Required | ID of the RunnerHub pool it serves. |
| `RUNNERHUB_SCALESET_LABELS` | None | Comma-separated labels for the scale set. |
| `RUNNERHUB_RUNNER_GROUP` | `default` | GitHub runner group for the scale set. |
| `RUNNERHUB_MIN_RUNNERS` | `0` | Minimum number of runners. Cannot be above the maximum. |
| `RUNNERHUB_MAX_RUNNERS` | `10` | Maximum number of runners. Must be at least 1. |

## Deployer (`runnerhub-deployer`)

Give secret files as absolute paths. Each must be a regular file that only its owner can access, such as mode `0600`.

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_DEPLOY_HTTP_ADDR` | `0.0.0.0:8080` | Address the deployer listens on. |
| `RUNNERHUB_DEPLOY_POLICY_FILE` | Required | Path of the JSON deployment policy, which must define at least one target. |
| `RUNNERHUB_DEPLOY_AUDIT_FILE` | `/data/deployments.jsonl` | Path of the deployment audit log. |
| `RUNNERHUB_MANAGED_APPS_FILE` | `/data/managed-apps.json` | File where the deployer saves which TrueNAS apps are turned on as managed apps. |
| `RUNNERHUB_TRUENAS_URL` | Required | Address of the TrueNAS API. Must be a `wss://` URL. |
| `RUNNERHUB_TRUENAS_USERNAME` | Required | TrueNAS user the API key belongs to. |
| `RUNNERHUB_TRUENAS_API_KEY_FILE` | Required | Secret file with the TrueNAS API key. |
| `RUNNERHUB_GHCR_USERNAME` | None | GHCR user for one check: when the deployer redeploys RunnerHub itself from the `latest` tag, that the tag still points to the expected control-plane image. Updates pinned to a digest do not use it. Without it, the check is skipped. Set it together with `RUNNERHUB_GHCR_TOKEN_FILE`. |
| `RUNNERHUB_GHCR_TOKEN_FILE` | None | Secret file with that user's GHCR token. |

## MCP server (`runnerhub-mcp`)

See [MCP.md](MCP.md) for setup.

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_ALLOW_HTTP` | `false` | Set to exactly `true` to allow a plain `http://` address for a RunnerHub on another machine. Everything sent to it, including the API token, is then unencrypted. |
| `RUNNERHUB_MCP_CREDENTIALS_FILE` | A file for each RunnerHub address, in `runnerhub-mcp` under the user's config folder | File where device pairing saves its credential. |
| `RUNNERHUB_MCP_DEVICE_NAME` | `RunnerHub MCP · <hostname>` | Device name sent when `runnerhub-mcp login` asks for access. At most 80 bytes. |

## Agent updater (`runnerhub-agent-updater`)

The agent sets these when it starts the updater, so you normally do not set them yourself.

| Variable | Default | What it does |
| --- | --- | --- |
| `RUNNERHUB_UPDATE_HOST_ID` | Required | Host being updated. |
| `RUNNERHUB_UPDATE_OPERATION_ID` | Required | ID of the update operation. |
| `RUNNERHUB_UPDATE_TARGET_IMAGE` | Required | Digest-pinned new agent image. |
| `RUNNERHUB_UPDATE_TARGET_REVISION` | Required | Source commit of that image. |
| `RUNNERHUB_CONTROL_PLANE_URL` | Required | Control plane address. |
| `RUNNERHUB_CREDENTIAL_FILE` | `/var/lib/runnerhub/agent-credentials.json` | The agent's per-host credential. |
| `RUNNERHUB_ALLOW_INSECURE_HTTP` | `false` | As for the host agent. |
| `RUNNERHUB_UPDATE_RECOVERY_ONLY` | `false` | The exact value `true` restores the old agent after an interrupted update. An operator sets this by hand. |
| `RUNNERHUB_UPDATE_WATCHDOG` | None | The exact value `true` runs the updater in watchdog mode. It cannot be combined with `RUNNERHUB_UPDATE_RECOVERY_ONLY`. |
| `RUNNERHUB_UPDATE_RECOVERY_OWNER` | None | Recovery owner for watchdog mode, which refuses to start without it. |
