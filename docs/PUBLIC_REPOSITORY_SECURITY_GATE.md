# Public-repository / untrusted PR execution gate

**Public execution remains blocked.** RunnerHub can stage a disabled untrusted
organization pool. No current provider can start a worker for it.
Keep `eutelic/sample-app-public` on GitHub-hosted runners until this
entire gate is satisfied.

## Assignment is a security boundary

A GitHub runner-group restriction can constrain **which repository/workflow**
receives a runner, but it is **not proof that a particular job was initiated by a
trusted actor**. A workflow triggered by `pull_request` may execute code
provided by a fork. Label selection, a local allowlist, a trusted repository
name, a job's `if:` expression, or a supposed private Docker daemon alone
does not turn that code into trusted code.

Assume a contributor controls the checkout, dependency scripts, actions,
artifacts and outbound traffic. A malicious job may try to steal credentials,
reach internal services, exhaust the host or persist into another job. A public
push and a same-repository PR stay in the untrusted lane too. Trusted private
repositories must independently prevent arbitrary fork code from reaching
their trusted workflows. RunnerHub cannot attest the initiating actor.

## Pool assignment and labels

| Pool trust class | Eligible repositories | Workflow routing |
| --- | --- | --- |
| `trusted` (default) | Vetted private repositories only | Existing trusted labels such as `runs-on: runnerhub` |
| `untrusted` (staging only) | Explicit selections in a dedicated organization group | Reserved for a future reviewed deployment, for example `runs-on: runnerhub-untrusted-app` |

The example untrusted label is **not operational**. Keep public workflows on
`runs-on: ubuntu-latest`. Never add trusted, publisher, Vercel or custom labels
as alternatives. Labels control routing. The GitHub assignment boundary and
worker isolation must hold even if a workflow requests the wrong label.

Treat any public-repository workflow as untrusted unless a separate, verifiable
trust decision can be enforced **before GitHub assigns the runner**. Do not
attempt to fix a late trust determination by changing the worker's privileges
after code has started. In particular, do not add the trusted `runnerhub`
label to a workflow accepting arbitrary fork commits.

## What the foundation enforces

- Existing SQLite pool documents migrate to `trustClass: trusted`. New pools
  default to the same class. A pool ID cannot switch classes. The down
  migration aborts atomically if any pool would lose a non-trusted class.
- Repository-scoped onboarding remains private-only. The organization endpoint
  and general pool API can stage `trustClass: untrusted` with a single matching
  `scaleSetName` and label of the form `runnerhub-untrusted-<name>`.
  RunnerHub always saves that pool with `scaleSetDisabled: true`.
- The [GitHub runner group](https://docs.github.com/en/rest/actions/self-hosted-runner-groups)
  must have that exact name, its own ID in the organization, selected visibility,
  public access enabled, no existing runners and exactly the allowlisted
  repositories. Default and inherited groups are ineligible. Another pool
  cannot claim the group, even while disabled. An empty runner list is a
  staging check. Future rollout needs continuous membership and ownership checks.
- The GitHub App must return consistent repository identity, `private` and
  `visibility` fields. Unknown visibility, incomplete group responses and lookup
  failures block admission. Only scale-set discovery can reuse a private
  repository result for up to 60 seconds. Onboarding, direct JIT, listener
  preflight (including warm workers), scale-worker submission and retries
  recheck GitHub. A client-supplied `public: false` cannot authorize a worker.
  A new listener requires the controller's explicit `verified` response for
  its current registration scope. Organization pools also require a matching
  runner group ID. Repository pools have no selectable group. Upgrade the
  controller before the listener.
- The only candidate isolation modes are `microvm` and `vm-provider`. The
  profile requires positive CPU, memory and disk limits, a fixed 512-process
  ceiling, and an operator-selected `egressPolicy` such as `untrusted-ci`.
  It forbids privileged workers, DinD, Docker sockets, host mounts, custom
  images, GPU passthrough, warm workers and automatic resource tuning.
  The workspace must be disposable guest storage. The
  `workload.untrusted-only=true` host flag reserves a host for untrusted work.
  It is control-plane state, set only by an admin through the host edit API.
  The hub strips all `workload.*` labels from enrollment and heartbeats.
  Generic tag inputs reserve that namespace. Operators cannot change the
  flag, and it survives agent heartbeats. A flag
  alone never certifies a host: no provider attests isolation yet.
- An `untrusted-*` egress name is a policy reference. It installs no firewall
  rules. The enforced `internet-only` profile is for trusted Docker pools and
  cannot be used here; see
  [Docker network profiles](providers/docker.md#network-profiles).
  Neither VM provider verifies the network and process limits today. The
  controller refuses discovery and JIT, the scheduler reports zero compatible
  hosts and every provider rejects untrusted commands, even with the host tag.

Visibility checks cannot revoke credentials already issued or isolate jobs
already assigned. Drain and deregister runners and stop listeners before
changing repository visibility or runner-group policy. Live revocation,
delayed command delivery, guest isolation and rollback still need proof.

## Required implementation proof

1. **Admission:** An explicit public/untrusted execution tier, default-off
   configuration, separate runner labels and a positive host capability
   attestation; refuse unavailable/unknown capabilities. No privileged
   DinD, host-persistent process, TrueNAS app, host socket, broad host network,
   writable host mounts, or runtime secrets.
2. **Host isolation:** Real VM/microVM separation established on the deployment
   hosts; disposable disk and network namespace; pinned reviewed guest image;
   cgroup/CPU, memory, disk, process and time limits; destruction after each
   job including failure/cancellation. No guest-controlled host-side API.
3. **Network policy:** Outbound connections needed for GitHub job operation are
   allowlisted and audited. Guests cannot reach control-plane/host-agent APIs,
   NAS datasets, Docker sockets, other worker subnets, metadata/management
   endpoints or private control networks. Confirm DNS, IPv4 and IPv6 behavior
   and bypass resistance on the *actual host*.
4. **Credentials:** GitHub App PEM, installation tokens, RunnerHub agent/admin
   secrets, registry credentials and host settings never enter the guest. JIT
   credentials are short-lived and scoped to a single ephemeral worker.
   Never elevate untrusted workflows with `pull_request_target` checkout of
   fork-supplied code.
5. **Scheduler:** An untrusted job cannot be admitted to a trusted pool, including
   on reconnect/retry, name/label overlap, inherited org runner groups,
   stale GitHub visibility data, or host capability drift. Recheck assignment
   and host policy at registration/provisioning, not just UI enrollment.
6. **Operations:** Operator-visible denial reasons, auditable allow/deny
   decisions, bounded startup and cleanup, and a safe disable/rollback switch.
   The UI must not claim a successful public connection before a real job
   safely runs.

## Acceptance matrix on real RunnerHub hosts

- Public fork PR: runs on the isolated untrusted lane; verify no secrets,
  host Docker/TrueNAS access, private-network access or worker-to-worker
  access. Try malicious guest commands as negative tests.
- Same-repository PR: executes according to an explicitly proven trust policy,
  not merely the event name or the `runnerhub` label.
- Protected trusted push: completes on the intended lane without unintentionally
  sharing worker state with earlier jobs.
- Failure cases: VM boot error, interrupted job, runner registration failure,
  network-policy failure, delayed GitHub status, and host restart all deny or
  clean up correctly. Host resource and volume usage return to baseline.
- Validate `eutelic/sample-app-public/.github/workflows/ci.yml` end to
  end with artifacts and logs, then migrate its supported events away from
  `ubuntu-latest` only after the negative tests pass.

**Merge/rollout rule:** Tests of the existing fail-closed policy may merge into
trusted RunnerHub without enabling public execution. Do **not**
migrate the public workflow until the full live acceptance matrix passes.
