# Security model

RunnerHub treats workflow code as arbitrary code with the privileges of its worker environment.

## Reporting a vulnerability

Report it privately through [GitHub private vulnerability reporting](https://github.com/eutelic/runnerhub-public/security/advisories/new). Please don't open a public issue.

Include:

- the RunnerHub version;
- how it is deployed, such as Docker Compose, TrueNAS or from source;
- the steps to reproduce the problem;
- its impact: what an attacker could do.

Leave out real credentials, such as tokens, private keys and `.env` contents. Replace them with placeholders in logs and configuration.

While RunnerHub is alpha, only the latest release gets security fixes.

## Supported trust tiers

- `container-trusted`: disposable Docker/TrueNAS worker for trusted private repositories. No published ports, no host Docker socket, `no-new-privileges`, and no privileged sidecar. Docker container actions, service containers, and `container:` jobs are not supported in this mode.
- `container-dind`: compatibility mode for trusted private repositories that require Docker container actions, service containers, or `container:` jobs. Each worker gets a private Docker-in-Docker daemon instead of the host Docker socket. The DinD sidecar is privileged, so this mode is a weaker host-isolation boundary and is disabled unless `RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true` is explicitly configured.
- `host-persistent`: compatibility mode for trusted special hardware, macOS, or Windows using the process provider. Workers execute directly under the agent's own OS account without per-job OS user, container, or VM isolation.
- `microvm`: Firecracker/KVM worker. The provider creates a fresh writable rootfs, per-worker TAP interface, and separate read-only seed disk containing only the short-lived JIT configuration.
- `vm-provider`: provider-created VM, currently Proxmox, bootstrapped with a generated cloud-init snippet containing only the JIT configuration.

Public/untrusted workflows are denied by default and should remain disabled until the microVM/VM path has received a dedicated live security review. `container-dind` is not an untrusted-code sandbox merely because its Docker daemon is per-worker.

## GitHub assignment boundary

A RunnerHub pool is not considered safe merely because its local configuration contains an allowlist. GitHub runner groups are the assignment boundary for organization-scoped runners. RunnerHub inspects the actual GitHub runner-group visibility, public-repository setting, selected repositories, and workflow restrictions before creating or using a pool.

Repository-scoped pools may be used for trusted private repositories. RunnerHub does not claim that a repository-scoped local workflow allowlist is enforceable at GitHub's runner assignment boundary; use an organization pool with a workflow-restricted runner group when workflow-specific access control is required.

## Credentials

Long-lived GitHub App credentials remain in trusted control components; they are never delivered to job workers. In the default automatic Docker deployment, both `runnerhubd` and the scale-set listener need GitHub App authentication. The App PEM is mounted read-only, copied to an owner-only runtime path, and both processes drop root privileges before normal operation. Workers receive only short-lived JIT configuration.

On the TrueNAS appliance path, RunnerHub's enrollment token, agent secret, admin API key, and scale-set API key are generated once into the dedicated secrets dataset. Services consume them through file-backed `*_FILE` inputs, so those values do not need to be embedded in Custom App Compose YAML. Existing non-empty secret files are preserved across restart/update; empty secret files fail closed rather than silently rotating credentials.

The scale-set listener uses a separate RunnerHub `scaler` API credential rather than the local admin key. That role is restricted to reading pool/worker state and posting scale-worker requests and scale lifecycle events; it cannot read hosts/audit data, drain hosts, modify pools, access cache mutation endpoints, or request direct-JIT workers.

The global enrollment token is a bootstrap credential. After reading it at startup (and again after enrollment), `runnerhub-agent` removes `RUNNERHUB_ENROLLMENT_TOKEN` and `RUNNERHUB_ENROLLMENT_TOKEN_FILE` from its process environment, drops its in-memory enrollment token, and persists only its rotating per-host token in an owner-only (`0600`) credential file inside a `0700` state directory so it can restart without the enrollment token. Per-host tokens expire and are refreshed during normal heartbeats.

SSH bootstrap issues a fresh, single-use token bound to the requested host name. The control plane keeps the grant in memory for up to ten minutes for Docker or five minutes for native Android. Cancelling the bootstrap immediately invalidates an unused grant, even if the remote shell keeps running. Each Docker attempt uses a separate owner-only file that stays available until finalization or rollback. A later Docker bootstrap by the same SSH user sweeps private token files older than ten minutes and replaces the previous agent container at startup.

SSH enrollment starts with scheduling disabled until setup succeeds. If an exchange completes during failure or cancellation, the operation shows **Blocked** with the host ID. Check that ID in Operations and inspect the remote agent before enabling scheduling. The host record and rotating credential are retained. Revoke the credential separately if the agent should no longer authenticate.

If you will not retry, check the remote machine after the start script exits. Look for a temporary `runnerhub-agent` container with the `io.runnerhub.enrollment` label. Verify the attempt against its bind source `/tmp/runnerhub-enrollment.<label value>.<suffix>`, remove only that container by ID and delete its expired token file. Leave unlabelled permanent agents and other attempts alone.

Durable create commands must briefly retain JIT material while an agent is offline. RunnerHub encrypts those command payloads with AEAD using a key derived from the control-plane agent secret, decrypts them only for delivery to the authenticated host, scrubs the stored payload after acknowledgment, and prunes old acknowledged rows.

Outbound alert notifications are off unless an administrator sets `RUNNERHUB_ALERT_WEBHOOK_URL` or `RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS` in the environment; no API can change a destination. URLs, tokens and signing secrets are never logged, audited or returned. Redirects and proxies are not used, link-local destinations are refused after DNS resolution, and cleartext HTTP needs a loopback or private address or an explicit opt-in. See [Alert notifications](SELF_HOSTING.md#alert-notifications).

API keys are hashed in memory before comparison. When `RUNNERHUB_TRUST_OIDC_HEADERS=true` is enabled, trusted identity headers (`X-RunnerHub-User`, `X-RunnerHub-Role`) are accepted only over a permission-restricted (`0600`) Unix domain socket (`RUNNERHUB_OIDC_PROXY_UNIX_SOCKET`) or an mTLS-authenticated reverse proxy (`RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE`), never from arbitrary loopback peers. The reverse proxy must strip any incoming `X-RunnerHub-User` and `X-RunnerHub-Role` headers from external clients before forwarding authenticated requests. A control plane bound beyond loopback requires native TLS unless the operator deliberately enables the insecure-HTTP override for a separately protected network.

## Who can sign in with GitHub

One GitHub account owns RunnerHub. Its login is recorded in `github-owner` and its numeric GitHub user ID in `github-owner-id` (see [The owner's identity](#the-owners-identity)). Until the owner adds an access grant, nobody else can sign in with GitHub.

A grant gives one GitHub user, or the members of one organization or team, the `viewer`, `operator` or `admin` role. If several grants match, the highest role applies.

- **Owner.** A grant counts only while the account that added it is still the recorded owner. Grants record the owner's GitHub user ID, so they keep working when the owner renames their account. Once the owner's ID is recorded, a grant in the file without a matching `createdById` is inactive. If `github-owner` is changed to another account, older grants stop working and their sessions end on the next request. The grants stay in the file and show as inactive under **Repositories → Access**; the new owner adds the ones they want again. They become active again only if the same account becomes the owner again, so remove the ones you no longer want. If the owner record is missing, empty or unreadable, no grant works until it is repaired.
- **Identity.** Grants store GitHub's numeric user, organization and team IDs. Renaming a login doesn't lose access, and registering someone's old login doesn't gain it. After an *organization* is renamed, remove its organization grant and add it again, because GitHub answers that membership question by name. Team grants keep working.
- **Membership.** RunnerHub asks GitHub with the person's own token. Pending invitations and billing managers don't count. A team grant needs GitHub to report an active `member` or `maintainer` role in that team; owning the organization isn't enough for RunnerHub by itself. The GitHub App must be installed on the organization and have the organization permission **Members: read**. Apps created by RunnerHub don't request it, because an install without organization or team grants doesn't need it.
- **Re-checks.** RunnerHub checks again after each GitHub token refresh, after a restart, and at least every 15 minutes while the session is in use. Each check picks the highest matching role again, so a new higher grant or a lost membership changes the role without a new sign-in.
- **When a check fails.** If GitHub can't be reached, has a server error or answers with a rate limit, requests are refused until a later check succeeds. RunnerHub asks again after 30 seconds, or after the time a rate limit's `Retry-After` gives, up to 15 minutes. If only a higher grant could not be checked, the person continues with the highest role GitHub did confirm, and RunnerHub asks again after 30 seconds instead of 15 minutes. If GitHub refuses the check, for example because the App lost its permission or the person revoked it, the session ends. A rejected token that can still be refreshed is refused until the refresh settles it.
- **Removing a grant** takes effect immediately. Sessions that used it end, unless GitHub confirms that another grant admits the same person; they then continue with that grant's role. If GitHub can't answer at that moment, the session ends and the person signs in again. To change a role, remove the grant and add it again.
- **Storage.** Grants are in `github-access-grants.json` beside the owner record, written atomically under the same lock with mode `0600`. If the file is damaged, only the owner can sign in, and RunnerHub won't overwrite it. Repair it, or delete it to remove every grant.

### Other people's GitHub tokens

Once you add a grant, RunnerHub also stores the GitHub tokens of the people who sign in through it. Before, it only held the owner's.

- **Where.** In `github-sessions.json` in the same directory, readable only by RunnerHub's system user (mode `0600`). The tokens are **not encrypted**, so anyone who can read that volume or its backups can use them. They carry the GitHub App's permissions, limited to what that person can access.
- **When they are deleted.** On sign-out, and when RunnerHub ends the session: at a failed membership check, when its grant is removed, or, for an owner's session, when the owner record names another account. A session that is never used again is not checked, so its token can stay until the session expires, at most 90 days after sign-in, and RunnerHub next saves the file. Deleting a token here does not revoke it at GitHub.
- **How to end them sooner.** Remove the grant. The person can also revoke the App under **Settings → Applications** on GitHub.

### What stays with the owner

A grant never makes someone the owner, not even an `admin` grant. These need the owner:

| Action | Who can do it |
| --- | --- |
| List, add and remove access grants | The owner's GitHub session only |
| Create or change organization runner pools | The owner's GitHub session only |
| Open the GitHub App's installation page through RunnerHub | The owner's GitHub session only |
| Approve or revoke MCP devices, and use `/mcp/connections` | The owner, or an admin API key or trusted-proxy admin |
| Install the redeployer | The owner, or an admin API key or trusted-proxy admin |
| Create the GitHub App, or reissue an ownership claim | An admin API key or setup link, as before |

MCP devices are on this list because a paired device keeps working after the person who approved it loses access. Installing the redeployer is on it because the redeployer sends the control plane's admin key to the address chosen during installation.

An `operator` can start workers, so they can also approve a single MCP worker start through the API.

### After removing an admin

An `admin` grant is powerful: it can enroll machines over SSH and redeploy apps. Give it only to people you would trust with those hosts.

**Removing the grant stops that person's sign-in. It does not undo what they set up.** An enrolled host has its own credentials and keeps receiving jobs, including the secrets those jobs use. Check these:

- **Hosts.** The Hosts page shows **Enrolled by** for machines added over SSH. An agent that joined with the shared enrollment token has no name, so check any you don't recognize. Disable a host you don't trust, revoke its credentials with `POST /api/v1/hosts/{id}/revoke-credentials`, and archive it.
- **API keys and secrets.** RunnerHub can't create API keys for people, but a key you gave them keeps working. Rotate it. If they could sign in to the machine that runs RunnerHub, rotate every secret stored there.
- **Pools and repositories.** Look for changed runner images, publisher (Docker-in-Docker) access, and repositories they connected.
- **Redeployment.** Check which apps can be redeployed and which redeploy automatically.
- **Maintenance and cache.** Check that runner admission isn't paused, and clear cache entries you don't trust.

Filter the audit log for `github:<login>` to see what they did.

### Audit events

Actions in the dashboard are recorded as `github:<login>`. Owner-only actions name the owner whose session was verified, even if the request also carried an API key. RunnerHub also records when someone signs in through a grant (`access_sign_in`), moves to another grant (`access_grant_changed`), or loses their session because of a membership or grant change (`access_session_ended`).

An owner's session that ends because the owner record names another account is recorded as `access_session_ended` too. The dashboard's audit table shows who acted in its **Who** column.

### The owner's identity

`github-owner` holds the owner's login. The first time that account signs in, or on its next request if it is already signed in, RunnerHub also writes `github-owner-id` beside it, containing the account's numeric GitHub user ID and the login it belongs to. From then on the ID decides who the owner is. An owner session created before RunnerHub stored user IDs can't prove its account, so it ends once the ID is recorded; sign in again in that browser.

- **Renaming.** If the owner renames their GitHub account, their sessions keep working and act under the recorded login. At their next sign-in RunnerHub updates `github-owner`, the ID file, their access grants and the App binding to the new login. While that is being written the ID file names both logins, so the owner is identified by ID throughout, even if RunnerHub stops halfway; the next owner sign-in finishes it. Someone who registers the old login can't sign in as the owner, and neither can an earlier owner who once used the new one.
- **Every request.** An owner's session is checked against the owner record on each request, like a granted session. If the record names another account, the session ends. If the record is missing or unreadable, requests are refused until it is repaired; the session itself is kept.
- **Handing RunnerHub to another account.** Put the new login in `github-owner` and delete `github-owner-id`. The new account's ID is recorded when it signs in. Until that first sign-in the new owner is matched by login, so do it right away. The previous owner's sessions end on their next request.
- **If the ID file is damaged**, nobody can sign in as the owner, and existing owner sessions and every access grant are refused until it is fixed. Repairing the file is safest. You can also delete it so that the owner's next sign-in records the ID again. Before deleting it, edit `github-access-grants.json` in the same directory and remove grants you don't want, especially those without `createdById` or with another account's ID; the dashboard can't do this while the ID file is damaged. Without the ID file, grants match the owner by login, so an earlier owner's grants under the same login become active, and those without `createdById` are then tied to your account for good when your ID is recorded. If you have renamed your GitHub account since you last signed in, also put your current login in `github-owner`: without the ID file the owner is whoever holds the login written there. Delete the ID file too if you remove `github-owner` to start over.
- **What is still matched by login.** Until the ID is recorded, the owner, their sessions and their grants. The binding kept with a dashboard-created App's credentials, used only when the owner record is lost, also names a login. RunnerHub sets it to the owner's current login at each owner sign-in.

Before the first sign-in after an upgrade, the owner is still matched by login. Sign in once after upgrading, and before renaming the account.

If you go back to a RunnerHub version from before `github-owner-id` existed, it matches the owner by login again and ignores that file. It also can't read grants that carry `createdById`, so only the owner can sign in, and no grant can be added, until you remove that field from `github-access-grants.json` or delete the file. Remove grants you don't want before removing the field: without it, the old version matches every grant by the owner's login. Delete `github-owner-id` as well when you roll back: if it is still there at the next upgrade, grants without `createdById` stay inactive.

## Docker privilege boundary

The trusted Docker host agent mounts `/var/run/docker.sock` because it creates and removes ephemeral workers. The agent is therefore root-equivalent trusted infrastructure. The host socket is never mounted directly into workflow runner containers.

`container-trusted` is the safer Docker mode. Workers publish no ports, run with `no-new-privileges`, receive explicit CPU/memory/workdir limits, and have no Docker daemon available.

`container-dind` exists only for GitHub workflow features that require Docker. RunnerHub creates a dedicated Docker daemon sidecar for that worker and shares only a private Unix-socket directory, work directory, and runner externals with the workflow runner. The sidecar uses Docker `--privileged`; Docker documents privileged containers as highly elevated, so this is not equivalent to a VM or microVM boundary. The control-plane policy rejects a DinD pool unless privileged workers have been explicitly enabled by the administrator.

DinD CPU/RAM is treated as one logical-worker budget only after the Docker host passes RunnerHub's aggregate cgroup-v2 containment probe. On those hosts, RunnerHub puts the runner and privileged DinD sidecar under one bounded parent cgroup and verifies a nested DinD container remains below that hierarchy; telemetry and OOM detection are read from the aggregate cgroup. If that proof is unavailable, RunnerHub fails closed to the legacy conservative two-envelope reservation rather than under-accounting the host. The trusted agent needs host-cgroup administration for this feature; it is already root-equivalent infrastructure because it controls the host Docker socket. Workflow containers never receive that host cgroup mount. DinD work/daemon storage is bind-backed and is reserved against host disk capacity, but hard per-worker disk quotas are not currently enforced. This remains a trusted-workload compatibility mode, not an untrusted-code sandbox.

The default GitHub Actions runner image is pinned to an immutable multi-architecture digest and production policy requires digest-pinned runner images. Pulling the configured digest before startup is safe because the identity cannot move. Runner image upgrades are deliberate release changes and must pass the live JIT acceptance gate before the deployment-facing image set is promoted. The privileged DinD infrastructure image is also digest-pinned by default, and Docker hosts refuse to enable privileged workers with a moving DinD tag.

Firecracker and Proxmox remain experimental until their target-host firewall, guest image/template, storage, teardown and privilege assumptions have been validated on real infrastructure.

## Network access of Docker jobs

By default a Docker job can reach everything its host can: the internet, the LAN, the host itself and any private network the host routes to. This is the `open` profile, and every pool has it unless an admin changes it.

The `internet-only` profile limits a pool to public IPv4 destinations. It blocks:

- private (RFC 1918), CGNAT (including Tailscale), link-local (including cloud metadata), loopback, multicast and reserved ranges;
- every address of the Docker host, including the bridge gateway, its public addresses and ports published on it;
- all IPv6.

An admin can add exceptions as IPv4 addresses, CIDRs or `address:port` pairs. Only an exact `address:port` can open the Docker host itself. A broader exception, such as the whole LAN, leaves the host's own addresses blocked. The rules are on the host, outside the worker, and cover the runner, its DinD sidecar and every nested container.

RunnerHub fails closed:

- The scheduler places a restricted pool only on hosts that recently proved they can enforce the profile. Other providers refuse restricted pools.
- The Docker agent refuses to start a worker whose rules it cannot install.
- If the agent cannot restore the rules of running workers three times in a row, it stops those workers and their jobs fail. The host raises an incident and gets no restricted work until it can enforce the profile again.

Know the limits before you rely on it:

- **`container-dind` is privileged.** Code that escapes the DinD sidecar controls the host and can remove the rules. There the profile stops accidental and ordinary access, not a determined attacker. It does not make DinD, or any trusted pool, safe for untrusted code.
- **Public destinations are not filtered.** A job can still send data to any public address.
- **A LAN that uses public addresses is not recognized as private.** The same goes for a public address your router forwards back into your LAN.
- **A firewall reload on the host can remove the rules.** The agent checks about once a minute, puts them back and logs which worker was open. If that fails, workers stay open for a few more minutes until they are stopped. All of this needs a running agent that is connected to the control plane: during an agent update or outage, nothing restores the rules.
- **Running jobs keep the profile they started with.** When you tighten a profile, idle runners with the looser one are replaced, but busy ones finish their job.

Setup, DNS and troubleshooting are in [Docker network profiles](providers/docker.md#network-profiles).

## Process provider isolation boundary

The `process` (`host-persistent`) provider clears inherited parent environment variables before launching the native GitHub Actions runner and passes only an explicit allowlist (`PATH`, `HOME`, locale, temp/proxy/toolchain/OS runtime variables) plus `ACTIONS_RUNNER_INPUT_JITCONFIG` and `RUNNERHUB_WORKER_ID`. `RUNNERHUB_*` agent secrets, bootstrap tokens, and arbitrary parent environment variables are never passed to the worker process.

Because the `process` provider does not enforce separate per-job OS user isolation, containerization, or VM boundaries, native workflow jobs execute under the **same OS user account** as `runnerhub-agent`. This leaves a residual same-user risk:

- Arbitrary workflow code runs with that OS user's permissions and can read files accessible to that account, including the agent's state directory (`0700`) and `agent-credentials.json` (`0600`) containing the rotating per-host agent token.
- On Linux, a same-UID child process may also be able to inspect initial process environment memory (`/proc/<pid>/environ`) or attach to the agent process depending on kernel `yama.ptrace_scope` settings.

To mitigate this boundary:

- Use `process` / `host-persistent` only for trusted private repositories on dedicated hosts and dedicated unprivileged service accounts.
- Prefer `RUNNERHUB_ENROLLMENT_TOKEN_FILE` (removed immediately after enrollment) over `RUNNERHUB_ENROLLMENT_TOKEN` in the service environment so the bootstrap token is never placed in the agent's initial process environment.
- Keep `RUNNERHUB_RUNNER_DIR` owned by a separate administrative account (e.g., `root`) and read-only to the agent user.
- Use `container-trusted`, `microvm`, or `vm-provider` whenever workflow code must be isolated from the host agent and its credentials.

## Diagnostics

GitHub recommends preserving ephemeral-runner diagnostics externally. RunnerHub retains a **bounded startup-only diagnostic tail** when a provider container fails before a job starts. For Docker workers this is limited to the last 80 container-log lines, capped to 4096 bytes, passed through credential/token redaction, and stored with the worker record before automatic cleanup. This is intended to preserve registration/bootstrap failures that would otherwise disappear with the ephemeral container.

By default, RunnerHub does not retain anything from a worker after its job has started. It never ingests workflow job logs or container stdout/stderr from a running job, because those streams can contain repository secrets and sensitive build output. The startup diagnostic tail is supplementary evidence, not a general-purpose log archive; operators should still use GitHub's normal job logs and an explicitly designed external diagnostics sink for broader retention.

### Job failure diagnostics

`RUNNERHUB_JOB_DIAGNOSTICS_ENABLED=true` on a Docker agent opts that host in to keeping evidence for workers that fail during a job. It is off by default. See [Job failure diagnostics](DIAGNOSTICS.md#job-failure-diagnostics) for triggers and limits.

**Retained**, on the worker record in the RunnerHub database:

- container status, exit code, out-of-memory flag, and start and finish times;
- up to 8 KiB each from the end of the runner's own `Runner_*.log` and `Worker_*.log`, after filtering and redaction.

**Not retained:**

- workflow step output. The runner keeps it in separate folders under `_diag`. The agent asks Docker for a copy of `_diag`, reads at most 64 MiB of it, keeps only the two logs and stops at the first step output folder;
- container stdout and stderr;
- the job message and process arguments;
- messages from any runner component outside a fixed list, because the others print environment values, action inputs or evaluated expressions. For their warnings and errors, only the time, level, component and exception type are kept;
- the script text that the runner uses as the name of a step without a name. It is stored as `Run [script omitted]`. The name of an action, such as `Run actions/checkout@v4`, is kept.

Before anything leaves the host, the agent drops those lines, removes the worker's exact JIT configuration, and redacts authorization headers, GitHub and other common tokens, JWTs, private keys, cookies, URL credentials, paths and query strings, values that follow names such as `token` or `password`, and opaque strings of 32 or more characters. It also finds GitHub tokens that were base64- or URL-encoded. It then checks the result. If any step fails, or the JIT configuration is unavailable, it discards the logs and records only that they were dropped.

**Remaining risk:** messages from the components on that list are kept, including the names that workflows give their steps, and they can quote text from the workflow. A short or unusual secret that GitHub did not mask and that matches no pattern can remain, such as a short value after `key:` or `key=`, or a long string of only lowercase letters. Leave the setting off where that is not acceptable.

**The text can be forged.** It is written inside the job's container, and workflow code runs as the same user as the runner. The agent ignores extra files that do not fit the runner's own naming and start time, but a job can still change the real logs, and with them the reported trigger. Treat a capture as evidence, not proof.

Only operators and administrators can read captures. Viewers, the scale-set listener, worker lists and the support bundle never receive them. Captures are cleared after 14 days by default, and only the newest 500 are kept. Database backups keep their own copy until you delete them.
