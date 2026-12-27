# Public-repository / untrusted PR execution gate

**Public repositories are not supported. Use GitHub-hosted runners for them**
(`runs-on: ubuntu-latest`); standard GitHub-hosted runners are free for public
repositories. There is no plan to change this. The rest of this document says
why, what happens if a connected repository becomes public, and what a safe
version would need.

RunnerHub can stage a disabled untrusted organization pool. No current provider
can start a worker for it.

## Why "trusted events only" is not enough

It is tempting to allow a public repository but run only pushes and pull requests
from its own members. RunnerHub cannot enforce that:

- GitHub gives a job to any idle runner whose labels match. RunnerHub learns
  which job it was only after GitHub has assigned it, so a check of the event or
  the actor comes too late.
- A pull request from a fork can change the workflow file. It can use the
  RunnerHub label and drop an `if:` condition that was meant to keep it out.
- GitHub's approval for outside contributors is a setting that anyone with admin
  access can loosen. By default it asks only for some contributors, and one
  approved change is enough to run code.
- Same-repository events are not all trusted either: `pull_request_target`,
  `workflow_run` and `issue_comment` workflows can check out or run code from a
  fork.

## When a connected repository becomes public

New runners are refused as soon as GitHub reports the change. RunnerHub also
checks the pools it already has, without the listener or an open dashboard:

- A pool with registered runners is checked every minute, any other connected
  pool every 10 minutes. At most four pools are checked per 15-second pass, so
  with many pools a check can come later.
- If GitHub says that the repository is public, RunnerHub removes the pool's idle
  runners from GitHub, including warm, manually started and still starting ones,
  and then stops them. At most eight are removed per pass, and the pools take
  turns. A removal that fails is tried again after 30 seconds, then after longer
  waits of up to 2 minutes. If GitHub limits the rate, RunnerHub waits as long as
  GitHub asks before it removes more runners of that owner.
- For an organization pool the same happens if GitHub says that its runner group
  allows public repositories or includes one, or that an allowlisted repository
  is public, whichever repositories the group is open to.
- A runner group that is only wider among **private** repositories or workflows
  gets 15 minutes, because you change the group on GitHub before you change the
  pool. This is a group that includes a repository or workflow that the pool does
  not allow, or that is not limited to selected repositories or, for a pool with
  a workflow list, to selected workflows. New runners are refused at once, and a
  warning asks you to update the pool or correct the group. If GitHub still
  reports the same extra access after 15 minutes, the alert becomes critical and
  the idle runners are removed, after those of pools with public access. A
  removal that fails is tried again after waits of up to 30 minutes. The
  15 minutes start again when RunnerHub restarts. An error or an unclear answer
  neither starts nor finishes them. Public access ends them at once.
- A group that allows less than the pool only blocks new runners.
- A runner that has a job is not stopped. It takes no other job afterwards,
  because runners are ephemeral.
- A critical `runners_exposed` alert says what GitHub reported and names the
  runners that still have a job. Cancel their runs on GitHub if you do not trust
  them. Public access always raises its own alert, also if you acknowledged one
  about a wider group, which then closes. The alert closes once GitHub no longer
  reports more access than the pool allows. A repository that is private again
  gets new runners without further action. If a further repository of the pool
  becomes public, the alert is announced again and an acknowledgment ends. Each
  repository is announced once per alert.
- A repository that was renamed is recognized by the ID that RunnerHub saved for
  it. If GitHub leads from the old name to that repository and it is public, this
  counts as public access, and its idle runners are removed under the new name.
  Without a saved ID the answer is unclear.
  An organization pool that lists the old name keeps an open alert even after the
  repository is private again. Select the repository in the pool under its new
  name to settle it.
- If another repository has taken the old name, RunnerHub cannot tell whether the
  saved one is public. The answer is unclear, so an open alert stays, but no new
  one is raised. Connect the pool again to settle it.
- If GitHub does not answer, limits the rate, or gives an unclear answer, nothing
  is removed. New runners stay refused meanwhile. A repository with the
  enterprise visibility "internal" counts as unclear. A pool without a clear
  answer is checked every minute at most. There is one exception: if GitHub clearly reports public access and
  only another part of the same check fails or is unclear, RunnerHub acts on the
  public access.
- If the GitHub App cannot see a repository that an organization pool allows, for
  example because it was deleted, RunnerHub cannot tell whether it is public. That
  makes every answer about the pool unclear, so the 15 minutes do not end. A
  `pool_repository_not_found` warning names the pool and the repository after
  five minutes. Remove the repository from the pool, correct its name, or give
  the App access to it.

**Runners left under a pool's old scope are not checked.** If you point a pool at
another repository or organization, runners that it registered before stay
registered there, and RunnerHub does not look at that repository or organization
any more. They are neither removed nor reported if it becomes public. Remove them
on GitHub when you change the scope.

For a public repository this closes the gap within about a minute, not at once.
A job that GitHub assigns in between runs with the access of a trusted job.
Before you make a repository public, disable its pools and delete the runners it
still has on GitHub under **Settings → Actions → Runners**.

This was tested with a simulated GitHub, not by making a real repository public.

## Fork pull requests in private repositories

A private repository can also run workflows from fork pull requests, if this was
turned on in its settings under **Actions → General**. Everyone who can fork the
repository can then run code on your machines. The onboarding check and the pool
list warn about it. RunnerHub reads the setting once an hour and needs the GitHub
App's repository permission **Administration: read**, which is part of the
read and write access it uses to register repository runners. Without it, they say
"not checked". The warning never blocks anything.

## What a safe version would need

The sections below describe the untrusted staging pools that exist today and
what would have to be built and proven before one of them may run anything.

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

Visibility checks cannot isolate jobs already assigned. Drain and deregister
runners and stop listeners before changing repository visibility or runner-group
policy. Idle runners are removed as described
[above](#when-a-connected-repository-becomes-public). Delayed command delivery,
guest isolation and rollback still need proof.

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
