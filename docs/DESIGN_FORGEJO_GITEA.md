# Design note: Forgejo and Gitea Actions

**Status: deferred. Nothing here is built.** Evaluated on December 22, 2026 by
reading tagged source and documentation of Forgejo 17.0.4, Forgejo Runner
13.3.0, Gitea 28.5.0 and Gitea Runner 6.2.1 (formerly `act_runner`). None of it
was run. Issue #528.

## Recommendation

Build it only when a real user asks and will test it, Forgejo first. Nothing in
the protocol blocks it, but it is a large change to a GitHub-shaped control
plane.

It matters because NAS, home-lab and small-team users, RunnerHub's audience,
often self-host Forgejo or Gitea.

## When to start

Start when RunnerHub's own reliability tests on real hosts pass and both are
true:

- at least one external user with a Forgejo fleet commits to testing it; and
- a short spike against a live Forgejo proves repository-scoped registration,
  `--handle` binding, cancellation and safe removal of an unused runner.

Until then, do not refactor for it. The `githubrunner.Backend` interface is a
usable starting point, and an abstraction designed without a second
implementation would probably be wrong.

## How the forges work

| | Forgejo | Gitea |
| --- | --- | --- |
| Registration | `POST …/actions/runners` returns `id`, `uuid` and `token` ([source][fj-reg]) | Reusable registration token, exchanged through the runner `Register` RPC ([docs][gt-reg]) |
| One-job runner | `ephemeral: true`, enforced by the server ([docs][fj-docs]) | `Ephemeral` flag on `Register`, enforced by the server ([source][gt-task]) |
| Queued jobs | `GET …/actions/runners/jobs`: waiting and running jobs with labels | `GET …/actions/jobs?status=queued` |
| Webhook | `workflow_job_waiting` | `workflow_job` |
| Bind to one job | `one-job --handle <handle>` (Forgejo 15 and later) | Not found; jobs are matched by scope and labels |

Runners poll `FetchTask` for work. The runner declares its labels, not the
server. A runner's scope is the instance, an owner or a repository.

Equivalents of what RunnerHub uses on GitHub:

- **JIT configuration: yes, in effect.** Forgejo's API mints a one-job
  credential directly. For Gitea, RunnerHub would call `Register` itself and
  give the worker only the resulting `.runner` file.
- **Scale sets: no.** There is no message session, job acquisition or assigned
  demand count. The closest approach is to poll queued jobs, reserve capacity,
  mint one runner per job and reconcile. Polling keeps RunnerHub outbound-only;
  webhooks could later reduce latency.

Without `--handle`, a Gitea runner may take a different matching job from the
one it was created for. RunnerHub must record the job actually taken.

## Fit with RunnerHub

Mostly neutral: `internal/scheduler`, host enrollment, the agent channel and the
`provider.Provider` lifecycle.

The boundary is `githubrunner.Backend` (`internal/githubrunner/backend.go`):
`GenerateJITConfig`, `GetRunner` and `DeleteRunner`. The three operations map
well. Their types and behaviour do not:

- Requests take `core.GitHubScope` and require a positive `RunnerGroupID`.
  Neither forge has runner groups.
- `api.Service` and the reconciler each hold one backend, so pools and workers
  would need a forge instance ID to select one.
- GitHub can refuse to delete a busy runner, and `internal/reconcile` relies on
  that answer (`ErrRemovalRefused`). Both forges' delete handlers have no busy
  check, so removing an idle runner could race with job assignment.
- A runner's "active" status means recent activity, not "has a job". Busy state
  must come from the jobs API.

GitHub-specific:

- `scaleset/` is built on `actions/scaleset`. A second forge needs its own
  demand controller.
- `internal/api/scale_jit_validation.go` decodes GitHub's JIT payload.
- Every provider starts GitHub's runner: Docker, TrueNAS, Proxmox and
  Firecracker pass `--jitconfig` to `run.sh`, and the process provider launches
  the runner directly. `provider.WorkerSpec` would need a runner kind and a
  generic bootstrap secret, plus new images.
- `githubauth`, `githubappsetup`, `githubqueue`, the catalog and security
  checks, CI analytics and the job retries (`stuckjobs`, `infraretry`) are
  GitHub-only. A first release should leave out analytics and retries.

## Credentials

Workers can meet today's standard in [SECURITY.md](SECURITY.md): they would hold
only a one-job runner credential. Forgejo warns that
[host-mode jobs can read the runner token][fj-sec]. The server's one-job limit
contains that, but does not replace a disposable worker.

The control plane would be weaker than with a GitHub App:

- No equivalent of short-lived App installation tokens was found. RunnerHub
  would store a long-lived access token from an owner or administrator account.
- Organization-level registration needs organization write scope, which is
  broader than runner management.
- Forgejo's repository-specific tokens would narrow this. The
  [documentation][fj-scope] bars them from administrative operations, while the
  17.0.4 permission code appears to allow repository runner registration.
  **Unconfirmed; test this first.**
- Gitea's registration token can create any number of runners until it is reset,
  so it must never reach a worker.

Without runner groups, the safest substitute is to check the job's repository
against the pool allowlist and register the runner **at that repository's
scope**. The server then enforces the repository boundary. Workflow allowlists
would have no server-side enforcement.

## Size: large

1. **Medium:** forge identity on pools, workers and scopes; backend selection;
   compatibility with stored data.
2. **Medium:** Forgejo client, token storage, repository checks and setup UI.
3. **Large:** demand controller with capacity limits, deduplication, restart
   recovery and orphan cleanup.
4. **Medium:** runner-neutral bootstrap and images. Start with
   `container-trusted` on Docker; leave out DinD, VMs, macOS, Windows and warm
   runners.
5. **Medium:** live acceptance tests, security review and documentation.

Gitea would then be a **medium** follow-up. The lifecycle is similar, but
registration, job binding and API responses differ, so it should be a separate
adapter.

[fj-reg]: https://codeberg.org/forgejo/forgejo/src/tag/v17.0.4/routers/api/v1/shared/runners.go
[fj-docs]: https://forgejo.org/docs/v17.0/admin/actions/registration/
[fj-sec]: https://forgejo.org/docs/v17.0/admin/actions/security/
[fj-scope]: https://forgejo.org/docs/v17.0/user/token-scope/
[gt-reg]: https://docs.gitea.com/runner/registration/
[gt-task]: https://github.com/go-gitea/gitea/blob/v28.5.0/services/actions/task.go
