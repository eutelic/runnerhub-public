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

Outbound alert notifications are off unless an administrator sets `RUNNERHUB_ALERT_WEBHOOK_URL` in the environment; no API can change the destination. The URL, token and signing secret are never logged, audited or returned. Redirects and proxies are not used, link-local destinations are refused after DNS resolution, and cleartext HTTP needs a loopback or private address or an explicit opt-in. See [Alert notifications](SELF_HOSTING.md#alert-notifications).

API keys are hashed in memory before comparison. When `RUNNERHUB_TRUST_OIDC_HEADERS=true` is enabled, trusted identity headers (`X-RunnerHub-User`, `X-RunnerHub-Role`) are accepted only over a permission-restricted (`0600`) Unix domain socket (`RUNNERHUB_OIDC_PROXY_UNIX_SOCKET`) or an mTLS-authenticated reverse proxy (`RUNNERHUB_OIDC_PROXY_CLIENT_CA_FILE`), never from arbitrary loopback peers. The reverse proxy must strip any incoming `X-RunnerHub-User` and `X-RunnerHub-Role` headers from external clients before forwarding authenticated requests. A control plane bound beyond loopback requires native TLS unless the operator deliberately enables the insecure-HTTP override for a separately protected network.

## Docker privilege boundary

The trusted Docker host agent mounts `/var/run/docker.sock` because it creates and removes ephemeral workers. The agent is therefore root-equivalent trusted infrastructure. The host socket is never mounted directly into workflow runner containers.

`container-trusted` is the safer Docker mode. Workers publish no ports, run with `no-new-privileges`, receive explicit CPU/memory/workdir limits, and have no Docker daemon available.

`container-dind` exists only for GitHub workflow features that require Docker. RunnerHub creates a dedicated Docker daemon sidecar for that worker and shares only a private Unix-socket directory, work directory, and runner externals with the workflow runner. The sidecar uses Docker `--privileged`; Docker documents privileged containers as highly elevated, so this is not equivalent to a VM or microVM boundary. The control-plane policy rejects a DinD pool unless privileged workers have been explicitly enabled by the administrator.

DinD CPU/RAM is treated as one logical-worker budget only after the Docker host passes RunnerHub's aggregate cgroup-v2 containment probe. On those hosts, RunnerHub puts the runner and privileged DinD sidecar under one bounded parent cgroup and verifies a nested DinD container remains below that hierarchy; telemetry and OOM detection are read from the aggregate cgroup. If that proof is unavailable, RunnerHub fails closed to the legacy conservative two-envelope reservation rather than under-accounting the host. The trusted agent needs host-cgroup administration for this feature; it is already root-equivalent infrastructure because it controls the host Docker socket. Workflow containers never receive that host cgroup mount. DinD work/daemon storage is bind-backed and is reserved against host disk capacity, but hard per-worker disk quotas are not currently enforced. This remains a trusted-workload compatibility mode, not an untrusted-code sandbox.

The default GitHub Actions runner image is pinned to an immutable multi-architecture digest and production policy requires digest-pinned runner images. Pulling the configured digest before startup is safe because the identity cannot move. Runner image upgrades are deliberate release changes and must pass the live JIT acceptance gate before the deployment-facing image set is promoted. The privileged DinD infrastructure image is also digest-pinned by default, and Docker hosts refuse to enable privileged workers with a moving DinD tag.

Firecracker and Proxmox remain experimental until their target-host firewall, guest image/template, storage, teardown and privilege assumptions have been validated on real infrastructure.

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

RunnerHub deliberately does **not** retain provider stdout/stderr after a job has started and does not ingest workflow job logs, because those streams can contain repository secrets and sensitive build output. The startup diagnostic tail is supplementary evidence, not a general-purpose log archive; operators should still use GitHub's normal job logs and an explicitly designed external diagnostics sink for broader retention.
