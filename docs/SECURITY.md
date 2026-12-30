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

Public repositories are not supported. If a connected repository becomes public, or a runner group starts to allow public repositories, RunnerHub removes the pool's idle runners and raises an alert. If a group allows more private repositories or workflows than its pool, this happens after 15 minutes. See [what happens when a connected repository becomes public](PUBLIC_REPOSITORY_SECURITY_GATE.md#when-a-connected-repository-becomes-public).

## Credentials

The control plane refuses to start with a secret short enough to guess: an API key or enrollment token under 16 characters, or an agent secret or metrics key under 32. An API key setting of only spaces is refused too. `openssl rand -hex 32` makes a good one.

Long-lived GitHub App credentials remain in trusted control components; they are never delivered to job workers. In the default automatic Docker deployment, both `runnerhubd` and the scale-set listener need GitHub App authentication. The App PEM is mounted read-only, copied to an owner-only runtime path, and both processes drop root privileges before normal operation. Workers receive only short-lived JIT configuration.

On the TrueNAS appliance path, RunnerHub's enrollment token, agent secret, admin API key, and scale-set API key are generated once into the dedicated secrets dataset. Services consume them through file-backed `*_FILE` inputs, so those values do not need to be embedded in Custom App Compose YAML. Existing non-empty secret files are preserved across restart/update; empty secret files fail closed rather than silently rotating credentials.

The scale-set listener uses a separate RunnerHub `scaler` API credential rather than the local admin key. That role is restricted to reading pool/worker state and posting scale-worker requests and scale lifecycle events; it cannot read hosts/audit data, drain hosts, modify pools, access cache mutation endpoints, or request direct-JIT workers.

A holder of that credential submits the JIT configuration that a worker starts with. RunnerHub checks its runner name, runner ID, scale set and runner group against the pool, and its GitHub URL if there is one. For a repository pool it compares only the owner and repository in that URL, not the server: a listener can be set up for GitHub Enterprise Server, and the control plane is not told which server a listener uses. An organization pool accepts only `github.com`. **It cannot prove which repository issued the configuration.** GitHub's scale-set configurations contain no repository or organization URL, only server addresses with an opaque tenant, and none of it is signed in a way that RunnerHub can check. So whoever has the `scaler` credential could start a runner registered to a repository of their own on your hosts, and run that repository's jobs there. Protect it like the admin key, and rotate it if it leaks.

The global enrollment token is a bootstrap credential. After reading it at startup (and again after enrollment), `runnerhub-agent` removes `RUNNERHUB_ENROLLMENT_TOKEN` and `RUNNERHUB_ENROLLMENT_TOKEN_FILE` from its process environment, drops its in-memory enrollment token, and persists only its rotating per-host token in an owner-only (`0600`) credential file inside a `0700` state directory so it can restart without the enrollment token. Per-host tokens expire after 24 hours and are refreshed during normal heartbeats. The only exception is a host that RunnerHub [put to sleep](#idle-sleep).

SSH bootstrap issues a fresh, single-use token bound to the requested host name. The control plane keeps the grant in memory for up to ten minutes for Docker or five minutes for native Android. Cancelling the bootstrap immediately invalidates an unused grant, even if the remote shell keeps running. Each Docker attempt uses a separate owner-only file that stays available until finalization or rollback. A later Docker bootstrap by the same SSH user sweeps private token files older than ten minutes. The previous agent container is stopped before the new one starts and deleted only after the new one is confirmed; see [Run setup again](SELF_HOSTING.md#run-setup-again-on-a-docker-host).

SSH enrollment starts with scheduling disabled until setup succeeds. If an exchange completes during failure or cancellation, the operation shows **Blocked** with the host ID. Check that ID in Operations and inspect the remote agent before enabling scheduling. The host record and rotating credential are retained. Revoke the credential separately if the agent should no longer authenticate.

Setup can also run again on a machine that is already enrolled, with Docker or native Android. The host then keeps its identity and operator settings. The new agent authenticates with its stored credential and proves, with an HMAC, that it was given this setup's one-time token. A heartbeat without that proof doesn't complete the setup. If the stored credential has expired, the one-time token and the host's last credential together give the same host a new credential. If the answer with a newer credential was lost, the one before works instead, as long as nobody has used the newer one. Renewing it cancels the one that was lost, so only one credential of a host is good at a time, apart from the five-minute overlap of a normal rotation. The old credential itself stays expired. A revoked or replaced credential is refused, and no second host is created. To enroll such a machine as a new host, archive the old one first. The shared enrollment token still enrolls a new host. Each renewal is in the audit log as `renew_host_credential`, and the host card shows who ran the last one. Setup reports success only after the agent has used the new credential.

There is no age limit for this renewal. It also needs a one-time token that an admin has just issued for that host's name, and that RunnerHub has just placed on the machine over SSH, so an old credential alone is worth nothing. Revoking the host's credentials always wins. This differs from a host that comes back from idle sleep: no admin is present then, so its old credential alone lets it in and is limited to 30 days. After that, setup is the way back. If only the owner may enroll hosts, only the owner can renew a credential.

If you will not retry, check the remote machine after the start script exits. Look for a temporary `runnerhub-agent` container with the `io.runnerhub.enrollment` label. Verify the attempt against its bind source `/tmp/runnerhub-enrollment.<label value>.<suffix>`, remove only that container by ID and delete its expired token file. Leave unlabelled permanent agents and other attempts alone.

Durable create commands must briefly retain JIT material while an agent is offline. RunnerHub encrypts those command payloads with AEAD using a key derived from the control-plane agent secret, decrypts them only for delivery to the authenticated host, scrubs the stored payload after acknowledgment, and prunes old acknowledged rows.

Outbound alert notifications are off unless an administrator sets `RUNNERHUB_ALERT_WEBHOOK_URL` or `RUNNERHUB_ALERT_WEBHOOK_DESTINATIONS` in the environment; no API can change a destination. URLs, tokens and signing secrets are never logged, audited or returned. Redirects and proxies are not used, link-local destinations are refused after DNS resolution, and cleartext HTTP needs a loopback or private address or an explicit opt-in. See [Alert notifications](SELF_HOSTING.md#alert-notifications).

API keys are hashed in memory before comparison. If `RUNNERHUB_API_KEYS` is set but names no usable key, or contains only spaces, the control plane refuses to start.

Without API keys, trusted-proxy headers or GitHub sign-in, RunnerHub is in keyless mode, meant only for local development. Every program on the same machine is an admin without a credential, and the control plane logs a warning at startup.

**Never put a reverse proxy in front of keyless mode: it can make every visitor an admin.** To RunnerHub, the proxy is a program on the same machine. RunnerHub refuses what it can recognize: requests for a host name other than `localhost` or a loopback IP, requests with a `Forwarded` or `X-Forwarded-*` header, and requests that a page on another website sends through your browser. That isn't enough by itself. nginx, for example, replaces the host name and adds no such header unless you configure it, and a visitor can send `Host: localhost` through a proxy that passes the name on. Configure an API key or GitHub sign-in first.

A refused visitor isn't told that RunnerHub is in keyless mode. The control plane's log says why it refused a request, at most once a minute.

When `RUNNERHUB_TRUST_OIDC_HEADERS=true` is enabled, trusted identity headers (`X-RunnerHub-User`, `X-RunnerHub-Role`) are accepted only over a permission-restricted (`0600`) Unix domain socket (`RUNNERHUB_OIDC_PROXY_UNIX_SOCKET`) or an mTLS-authenticated reverse proxy (`RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE`), never from arbitrary loopback peers. The reverse proxy must strip any incoming `X-RunnerHub-User` and `X-RunnerHub-Role` headers from external clients before forwarding authenticated requests.

A browser adds a proxy sign-in or a session cookie to every request, even one that another website makes it send. RunnerHub therefore refuses API requests that change something with `403` if the browser says they come from another web address. API keys, agents, the scale-set listener and MCP devices send their own token and are not affected, and neither are command-line clients. RunnerHub recognizes its own dashboard by the browser's `Sec-Fetch-Site` header, or by an `Origin` that matches the `Host` header or `RUNNERHUB_PUBLIC_URL`. See [Reaching the dashboard from other machines](SELF_HOSTING.md#reaching-the-dashboard-from-other-machines) if your own dashboard is refused. This was tested with constructed requests, not with a real sign-in proxy.

A control plane bound beyond loopback requires native TLS unless the operator deliberately enables the insecure-HTTP override for a separately protected network.

## Who can sign in with GitHub

One GitHub account owns RunnerHub. Its login is recorded in `github-owner` and its numeric GitHub user ID in `github-owner-id` (see [The owner's identity](#the-owners-identity)). Until the owner adds an access grant, nobody else can sign in with GitHub.

A grant gives one GitHub user, or the members of one organization or team, the `viewer`, `operator` or `admin` role. If several grants match, the highest role applies.

- **Owner.** A grant counts only while the account that added it is still the recorded owner. Grants record the owner's GitHub user ID, so they keep working when the owner renames their account. Once the owner's ID is recorded, a grant in the file without a matching `createdById` is inactive. If `github-owner` is changed to another account, older grants stop working and their sessions end on the next request. The grants stay in the file and show as inactive under **Repositories → Access**; the new owner adds the ones they want again. They become active again only if the same account becomes the owner again, so remove the ones you no longer want. If the owner record is missing, empty or unreadable, no grant works until it is repaired.
- **Identity.** Grants store GitHub's numeric user, organization and team IDs. Renaming a login doesn't lose access, and registering someone's old login doesn't gain it. After an *organization* is renamed, remove its organization grant and add it again, because GitHub answers that membership question by name. Team grants keep working.
- **Membership.** RunnerHub asks GitHub with the person's own token. Pending invitations and billing managers don't count. A team grant needs GitHub to report an active `member` or `maintainer` role in that team. Assume that a team grant also admits every owner of the organization: GitHub reports owners as `maintainer`, its documentation doesn't say what it answers for an owner outside the team, and an owner can join any team anyway. The GitHub App must be installed on the organization and have the organization permission **Members: read**. RunnerHub requests it for a new App only if you tick **Let RunnerHub read the organization's members** during setup, because an install without organization or team grants doesn't need it. If the App lacks the permission, is suspended or isn't installed there, adding a grant fails with that reason, and **Repositories → Access** shows it for existing grants. Those grants admit nobody until it is fixed.
- **SAML single sign-on.** If the organization requires it, people need an active SSO session when they sign in to RunnerHub. Without one GitHub refuses the membership check, and so does RunnerHub. They open `https://github.com/orgs/<organization>/sso`, then sign in to RunnerHub again.
- **Re-checks.** RunnerHub checks again after each GitHub token refresh, after a restart, and at least every 15 minutes while the session is in use. Each check picks the highest matching role again, so a new higher grant or a lost membership changes the role without a new sign-in.
- **When a check fails.** If GitHub can't be reached, has a server error or answers with a rate limit, requests are refused until a later check succeeds. RunnerHub asks again after 30 seconds. After a rate limit it waits as long as GitHub asks (`Retry-After` or `X-RateLimit-Reset`), or a minute if GitHub doesn't say, up to 15 minutes. If only a higher grant could not be checked, the person continues with the highest role GitHub did confirm, and RunnerHub asks again after the same wait instead of 15 minutes. If GitHub refuses the check, for example because the App lost its permission or the person revoked it, the session ends. A rejected token that can still be refreshed is refused until the refresh settles it.
- **Removing a grant** takes effect immediately. Sessions that used it end, unless GitHub confirms that another grant admits the same person; they then continue with that grant's role. If GitHub can't answer at that moment, the session ends and the person signs in again. To change a role, remove the grant and add it again.
- **Not tried against live GitHub.** The answers for a missing permission, a removed App, required SAML sign-on, rate limits and an organization owner outside the team are tested only with responses written from GitHub's documentation. RunnerHub refuses access for every answer it doesn't recognize.
- **Storage.** Grants are in `github-access-grants.json` beside the owner record, written atomically under the same lock with mode `0600`. If the file is damaged, only the owner can sign in, and RunnerHub won't overwrite it. Repair it, or delete it to remove every grant.

### Other people's GitHub tokens

Once you add a grant, RunnerHub also stores the GitHub tokens of the people who sign in through it. Before, it only held the owner's.

- **Where.** In `github-sessions.json` in the same directory, readable only by RunnerHub's system user (mode `0600`). The tokens are **not encrypted**, so anyone who can read that volume or its backups can use them. They carry the GitHub App's permissions, limited to what that person can access.
- **When they are deleted.** On sign-out, when the same browser signs in again, and when RunnerHub ends the session: at a failed membership check, when its grant is removed, or, for an owner's session, when the owner record names another account. A session that is never used again is not checked, so its token can stay until the session expires, at most 90 days after sign-in, and RunnerHub next saves the file. Deleting a token here does not revoke it at GitHub.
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
| Enroll hosts over SSH, if you set `RUNNERHUB_HOST_ENROLLMENT=owner` | The owner, or an admin API key or trusted-proxy admin |
| See which hosts were enrolled by someone who lost admin access | The owner's GitHub session only |
| Create the GitHub App, or reissue an ownership claim | An admin API key or setup link, as before |

MCP devices are on this list because a paired device keeps working after the person who approved it loses access. Installing the redeployer is on it because the redeployer sends the control plane's admin key to the address chosen during installation.

An `operator` can start workers, so they can also approve a single MCP worker start through the API.

### Who can enroll hosts

By default every admin can enroll machines, including people whose `admin` role comes from an access grant. A host they enroll keeps receiving jobs after their grant is removed. To keep enrollment to yourself, set `RUNNERHUB_HOST_ENROLLMENT=owner` for the control plane and restart it. Any value other than `admin` or `owner` stops the control plane at startup.

With `owner`:

- **Admins with an access grant** can't scan SSH host keys, bootstrap a machine or re-enroll one, in the dashboard or through the API. They can still manage hosts that are already enrolled.
- **Admin API keys and trusted-proxy admins** can still enroll. RunnerHub never gives a key to someone who signs in through a grant, so whoever holds one got it from you. It can't tell the holder from you.
- **The shared enrollment token** (`RUNNERHUB_ENROLLMENT_TOKEN`) still works for any agent that has it. It is a server secret, and the agent on the RunnerHub machine needs it to join. Rotate it if a former admin may have seen it.
- **Hosts that are already enrolled** are not affected.

Two limits:

- **Privileged jobs on the RunnerHub machine.** If you allow them there, an admin with a grant could probably run one that reads the shared enrollment token from that machine, and enroll a host with it. This has not been tested. Don't allow privileged jobs on that machine if you rely on this setting.
- **Going back to an older version.** A version without this setting ignores it, so every admin with a grant can enroll hosts again. Remove admin grants before you go back if that matters.

### After removing an admin

An `admin` grant is powerful: it can enroll machines over SSH and redeploy apps. Give it only to people you would trust with those hosts.

**Removing the grant stops that person's sign-in. It does not undo what they set up.** An enrolled host has its own credentials and keeps receiving jobs, including the secrets those jobs use. Check these:

- **Hosts.** The Hosts page shows **Enrolled by** for machines added over SSH. **Repositories → Access** lists the ones added, or [given a new credential](#credentials) through setup, by a GitHub user who has no admin grant now, under **Hosts to check**. If an organization or team grant for admins might still admit them, it says **Unknown**. The list compares GitHub logins, so someone who renamed their account can appear in it, and someone who took over an old login can be missing from it. The list names who enrolled a host and who last renewed its credential, not everyone in between: each renewal replaces the credential and the agent, so the latest admin vouches for the machine. Earlier renewals are in the audit log as `renew_host_credential`. An agent that joined with the shared enrollment token has no name, so check any you don't recognize. Disable a host you don't trust, revoke its credentials with `POST /api/v1/hosts/{id}/revoke-credentials`, and archive it.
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

## Unfinished requests

The control plane's standard JSON endpoints accept one object up to 1 MiB, including whitespace. For an agent update, send an object up to 4 KiB or leave the body empty for a graceful update. A request over the limit can receive `413`. Remove extra data before retrying. These limits were tested locally without GitHub or a live agent.

A client has one minute to send a request to the control plane or the TrueNAS deployer. After that RunnerHub ends the request. Over HTTP/1.1 it also closes the connection, so a client that never finishes cannot keep it open. This includes requests without a credential. If RunnerHub was still reading a JSON request, it answers with status `408` and asks to try again. An authenticated upload to the cache API may take longer.

## Docker privilege boundary

The trusted Docker host agent mounts `/var/run/docker.sock` because it creates and removes ephemeral workers. The agent is therefore root-equivalent trusted infrastructure. The host socket is never mounted directly into workflow runner containers.

`container-trusted` is the safer Docker mode. Workers publish no ports, run with `no-new-privileges`, receive explicit CPU/memory/workdir limits, and have no Docker daemon available.

`container-dind` exists only for GitHub workflow features that require Docker. RunnerHub creates a dedicated Docker daemon sidecar for that worker and shares only a private Unix-socket directory, work directory, and runner externals with the workflow runner. The runner container runs without `no-new-privileges`, so `sudo` works; the job's control of the privileged daemon already gives it more than that. The sidecar uses Docker `--privileged`; Docker documents privileged containers as highly elevated, so this is not equivalent to a VM or microVM boundary. The control-plane policy rejects a DinD pool unless privileged workers have been explicitly enabled by the administrator.

DinD CPU/RAM is treated as one logical-worker budget only after the Docker host passes RunnerHub's aggregate cgroup-v2 containment probe. On those hosts, RunnerHub puts the runner and privileged DinD sidecar under one bounded parent cgroup and verifies a nested DinD container remains below that hierarchy; telemetry and OOM detection are read from the aggregate cgroup. If that proof is unavailable, RunnerHub fails closed to the legacy conservative two-envelope reservation rather than under-accounting the host. The trusted agent needs host-cgroup administration for this feature; it is already root-equivalent infrastructure because it controls the host Docker socket. Workflow containers never receive that host cgroup mount. DinD work/daemon storage is bind-backed and is reserved against host disk capacity, but hard per-worker disk quotas are not currently enforced. This remains a trusted-workload compatibility mode, not an untrusted-code sandbox.

The default GitHub Actions runner image is pinned to an immutable multi-architecture digest and production policy requires digest-pinned runner images. Pulling the configured digest before startup is safe because the identity cannot move. Runner image upgrades are deliberate release changes and must pass the live JIT acceptance gate before the deployment-facing image set is promoted. The privileged DinD infrastructure image is also digest-pinned by default, and Docker hosts refuse to enable privileged workers with a moving DinD tag.

Firecracker and Proxmox remain experimental until their target-host firewall, guest image/template, storage, teardown and privilege assumptions have been validated on real infrastructure.

## Network access of Docker jobs

By default a Docker job can reach everything its host can: the internet, the LAN, the host itself and any private network the host routes to. It can also reach the containers of other jobs on the same host. This is the `open` profile, and every pool has it unless an admin changes it.

**Other jobs on the same host.** Workers with the `open` profile share Docker's default bridge, where containers can connect to each other. A hostile job can scan it and reach any port that another job opens at that moment, such as a test database in a service container with a weak password. Two settings prevent this:

- The `internet-only` profile below. Each of its workers has a bridge of its own.
- `RUNNERHUB_DOCKER_ISOLATE_WORKERS=true` on the agent. It gives `open` workers a bridge of their own too, and leaves the internet, the LAN and the host reachable. It is off by default; read [its limits](providers/docker.md#isolating-jobs-from-each-other) first.

Neither makes a trusted pool safe for untrusted code. A `container-dind` job is privileged and can get around both.

The `internet-only` profile limits a pool to public IPv4 destinations. It blocks:

- private (RFC 1918), CGNAT (including Tailscale), link-local (including cloud metadata), loopback, multicast and reserved ranges;
- every address of the Docker host, including the bridge gateway, its public addresses and ports published on it;
- all IPv6.

An admin can add exceptions as IPv4 addresses, CIDRs or `address:port` pairs. Only an exact `address:port` can open the Docker host itself. A broader exception, such as the whole LAN, leaves the host's own addresses blocked. The rules are on the host, outside the worker, and cover the runner, its DinD sidecar and every nested container.

RunnerHub fails closed:

- The scheduler places a restricted pool only on hosts that recently proved they can enforce the profile. Other providers refuse restricted pools.
- The Docker agent refuses to start a worker whose rules it cannot install.
- If the agent cannot restore the rules of running workers three times in a row, it stops those workers and their jobs fail. The host raises an incident and gets no restricted work until it can enforce the profile again.

Only an admin can set or change a profile. An operator can't add a pool, publisher or runner profile that gives a repository more access than one of its restricted pools, even a disabled one, can't give new labels to an open pool next to a restricted one, and can't move a restricted pool to another repository. An admin can. Open pools that already exist when you restrict another pool of the same repository stay open, so restrict or disable those too. Nobody can start a runner from a disabled pool.

If a pool is edited or disabled while a runner for it is being prepared, that runner is not started and its GitHub registration is removed. For a scale set the listener asks again within seconds, so waiting jobs keep their place. For a runner started by hand you have to try again; if GitHub does not confirm the removal, the audit log has a `remove_refused_runner` entry with the runner's ID.

**Renamed and transferred repositories stay restricted.** RunnerHub saves GitHub's ID of each repository, which does not change with the name:

- An operator can't connect the new name with an open pool. If they connect it with the form, RunnerHub moves the restricted pool to the new name and keeps its profile. That is refused while a pool with more network access already has the new name: restrict or disable that pool first.
- A new repository that takes over the old name counts as restricted too, until an admin connects it. That gives the pool to the new repository, so first check that the old one still has a restricted pool under its new name.
- If a restricted repository gets the name that an open pool was saved with, that pool starts no more runners. To keep the restriction, restrict or disable that pool. If an admin reconnects the repository instead, its jobs get the open pool's network access. This covers repository pools only: a shared organization pool that lists the name keeps running, and only shows a note.

Admins are not refused, but the preflight and the reply to a save tell them when a change would get around a restriction.

Pools from an older version have no ID yet. RunnerHub looks the IDs up in the background after the upgrade, one pool every ten seconds. Open pools wait until every restricted pool has its IDs. Until then RunnerHub asks GitHub where the old name leads. If GitHub does not answer, only an admin can connect a repository that might be restricted. A repository that GitHub does not find is looked up less and less often, down to once a day, or once an hour for a restricted pool.

**After the upgrade, some open pools can stop.** An open pool without an ID starts no more runners if its repository is restricted under an older name. Its jobs wait until an admin decides: reconnect the repository to keep the open network access, or restrict the pool. Each such pool needs this once. A rollback keeps the restrictions, but the older version drops the ID of every pool that it saves. After the next upgrade the IDs are looked up again, and a pool that an admin had reconnected can stop once more.

What remains:

- **A restricted pool whose ID can't be read** protects its repository only by name. The repository may be deleted, or transferred to an account without the GitHub App. If any pool is restricted, a pool whose ID can't be read shows a note. If the repository still exists, an open pool under its new name keeps running, so have an admin restrict that one.
- **An old name that was reused before the ID was saved** can't be noticed: the pool then gets the ID of the new repository, or no ID if the GitHub App can't access that one. In both cases an operator can add an open pool for the renamed repository. If that may have happened, check your restricted pools after the upgrade.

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

## Idle sleep

An agent started with `RUNNERHUB_ALLOW_IDLE_SLEEP=true` gives the control plane permission to suspend its machine while no RunnerHub worker is on it. Anyone who controls the control plane, or an admin account, can then take that machine offline, including its other services. It is off by default, the agent looks for workers itself, and the command can only suspend: it carries no program or argument. See [Putting idle hosts to sleep](SELF_HOSTING.md#putting-idle-hosts-to-sleep).

A sleeping host can't refresh its credential, which normally expires after 24 hours. So when RunnerHub allows a host to sleep, the credential that the host has at that time gets a longer life, within these limits:

- It is valid for 30 days from the permission, for the same host only, and only until RunnerHub hears from the host after its sleep. Heartbeats in the first 90 seconds don't end it, because the machine may still be going down; if they renew the credential, the new one gets the longer life. RunnerHub can't see whether the machine really went to sleep: one that was allowed to and then lost power or its network has the 30 days too. A host that had no permission keeps the 24 hours.
- Without a new setup, it only works for a heartbeat, and once: the answer carries a new credential, and normal rotation continues. If that answer is lost, the same new credential is sent again for up to 5 minutes, until the host has used it.
- If the machine went to sleep before a rotated credential reached it, the one before works instead, as long as nobody has used the rotated one.
- Revoking the host's credentials or archiving the host ends it at once. A failed wake doesn't, so that the host can still come back when someone starts it by hand.

This means that a credential copied from a host's state directory while it sleeps can be used for up to 30 days instead of 24 hours. Whoever uses it first gets the new one, and the real agent is then refused, at the latest after 5 minutes, and needs a new setup. Each such return is in the audit log as `rejoin_host`. Revoke the credential if a sleeping machine is lost or stolen.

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
