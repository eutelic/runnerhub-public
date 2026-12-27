# Shared organization pools

A shared pool is one GitHub runner scale set for several private repositories of
one organization. The repositories share its concurrency limit. It changes which
jobs may use your machines, not how much the machines can run.

**Not yet tried against real GitHub:** no shared pool has run real jobs. The
behaviour below is tested against a fake GitHub. Start with one unimportant
repository.

## Choose how to connect a repository

The guided preflight on the Repositories page offers three choices:

| Choice | Use it for | Offered when |
| --- | --- | --- |
| Shared organization standard | Normal CI. Recommended when available. | The repository is private and owned by an organization, the GitHub App has the permission below, and a suitable runner group exists. |
| Restricted shared publisher | Docker builds and publishing for selected trusted repositories. Its runners are privileged. Never recommended automatically. | As above, and privileged workers are turned on. |
| Dedicated repository pool | Special hardware, separate capacity or isolation. | The repository is private. |

If GitHub can't confirm something, the choice is not available. Only the RunnerHub
owner, signed in with GitHub, can create, move or disable shared pools.

## Before you start

1. Give the GitHub App the organization permission **Self-hosted runners: Read and
   write**. An organization owner must approve it.
2. In the organization's settings on GitHub, create a runner group. Limit it to
   selected repositories and don't allow public repositories.
3. Add exactly the repositories that will share the pool. RunnerHub never edits the
   group. If the group and the pool's repository list differ, the shared pool takes
   no new jobs.

A standard and a publisher pool need separate runner groups. Each organization has
its own pools, group and installation; a pool never serves another organization.

## Move repositories to a shared pool

On the Repositories page, open **Shared organization runner pool**, choose the
organization, label and repositories, then select **Preview move to shared pool**.
The preview changes nothing. It lists each pool that would be created, changed or
disabled, the running jobs, and anything that blocks the move.

The label decides what happens:

- **Same label as the dedicated pools** (usually `runnerhub`): workflows stay as
  they are. The dedicated pools on that label are disabled in the same step, so a
  label never has two pools. Their settings are kept.
- **A different label** (such as `runnerhub-org`): the dedicated pools keep running.
  Jobs move when you change `runs-on` in a workflow yourself, which lets you try one
  workflow at a time.

A move never cancels or re-runs a job, and never edits a workflow. Running jobs
finish on the runners they have. Publisher and other pools on their own labels are
not affected.

A move is refused if:

- a repository is public, unknown to the installation, or in another organization;
- the runner group doesn't list exactly the pool's repositories, or GitHub can't be
  reached;
- another enabled pool would answer the same label, or the dedicated pool also
  answers a label the shared pool doesn't;
- the dedicated and shared pools use different isolation;
- a pool changed after the preview.

For an existing shared pool, the preview lists the settings that pool really uses and
marks each value in the form that differs. A move never applies the form's settings to
an existing pool.
The workflow list includes a limit that only the runner group on GitHub sets.

A new shared pool takes over the [admission weight](ADMISSION_FAIRNESS.md#pool-weights)
of the dedicated pools it replaces. If theirs differ, it gets 1 and the preview names
the change for each.

A new shared pool gets 2.5 CPU, 4 GiB RAM and 20 GiB disk per runner; a publisher gets
8 GiB RAM and 40 GiB disk. The CPU, RAM and disk of an existing shared publisher can
only be changed through the API (`PATCH /api/v1/pools/{id}/resources`).

You must confirm less concurrency, any limit that gets weaker (see below), other
changed settings, and jobs that may already be waiting. A confirmation covers only the
warning you saw: if it changes, preview again. **Migrate when nothing is queued:**
GitHub may keep a waiting job assigned to the old pool. That has not been tested; if
it happens, move back or re-run the job.

The old dedicated scale set stays registered on GitHub with the same label. It is not
yet known whether GitHub could still give a *new* job to it, where it would wait.

When you add a repository to a shared pool that is already running, the pool pauses
from the moment you edit the group on GitHub until you apply the move. Running jobs
continue.

## Limits that get weaker

The same comparison runs in both directions. Each of these needs its own
confirmation, which names the old and new value:

- less strict network access, including a wider list of exceptions;
- network access that another pool of the repository restricts, for example one with
  another label or with the repository's earlier name;
- a required machine tag that is dropped or changed, so jobs can reach other machines;
- a workflow allowlist that is lost or widened;
- more CPU, RAM, disk or GPUs.

The change list shows how many jobs each pool runs at once.

A dedicated pool can't have a workflow allowlist, because GitHub enforces it through
the organization's runner group. Moving back therefore always loses it. That is
**refused** for publisher and other privileged runners: any workflow in the repository
could use them afterwards. This also applies if only the runner group on GitHub limits
the workflows, or if RunnerHub can't read the group. To move back anyway, first remove
the limit yourself on the shared pool (with `allowedWorkflows: []`, see [API](#api)) and
on its runner group. The dashboard form can't remove it: a blank field keeps the list,
and the message after saving says so.

**Create / update shared pool** changes only what you fill in. A blank field, or
"Keep current" for the runner group, workload class and network access, leaves an
existing pool as it is. The selected repositories always replace the pool's list. After
a restricted pool gains a repository, a notice names a pool that gives the
repository's jobs more network access, and one that restricts them further.

## Move back

Select the repositories and **Preview move back to dedicated pools**. RunnerHub
enables the dedicated pool that the move disabled, with its own settings. If there
is none, it creates one with the same label, isolation, image, size, machine tags,
network access and admission weight as the shared pool, and a limit of 2 jobs. It has no workflow allowlist
and no warm runners: minimum idle and [adaptive maximum](ADAPTIVE_WARM_RUNNERS.md) are 0.

If no repository is left, the shared pool is disabled. Otherwise remove the
repositories from the runner group on GitHub too; until both match, the shared pool
takes no new jobs for the others.

While other repositories stay in the shared pool, moving back is refused if a job is
waiting on it or one of its runners has not started a job yet. Removing a repository
at that moment could stop its job. Wait, set the pool's minimum idle and adaptive maximum to 0,
or disable the shared pool first. Disabling it always works, even when GitHub is unavailable,
and lets running jobs finish. If you then move back only some repositories, the preview
names the others that have no enabled pool.

Each move is saved in one step, so a restart leaves either the old or the new pools.

On the Repositories page, the resource settings of a moved repository are those of the
shared pool. A change there applies to all its repositories.

## Still to test on real GitHub

- Whether a *new* job can go to the old dedicated scale set, which stays registered
  with the same label.
- What happens to jobs that were already queued when the old listener stops.
- Jobs from at least three private repositories on one shared pool.
- The GitHub App's organization permission, and wait times before and after a move.

## Demand and wait times

**Load demand and wait times** shows, for each shared pool, the eligible
repositories, running jobs against the limit, and jobs waiting on GitHub. For each
repository it compares p50 and p95 queue wait on its dedicated pools before its first
shared job with the wait on the shared pool. "—" means no measurement, not zero.
The comparison doesn't correct for a different workload or limit.

## API

- `POST /api/v1/github/organization-pools` creates a shared pool, or updates the one
  with the same `organization` and `scaleSetName`. An update needs `installationId`
  and the full `allowedRepositories` list. Any other setting that you leave out keeps
  its value. For numbers, 0 means "left out": this call can't clear a CPU, RAM, disk or
  GPU value (`resources`), `maxConcurrency` or `runnerGroupId`. `minIdle: 0` does turn
  warm runners off, and `allowedWorkflows: []` removes the workflow limit, while
  leaving it out or sending `null` keeps it. Machine tags, image, extra labels,
  admission weight and automatic sizing can't be set here and never change. It needs the owner's session
  and CSRF token.
- `POST /api/v1/github/organization-pools/migration` previews a move. Send
  `direction` (`to-shared` or `to-dedicated`), `repositories`, and either `poolId`,
  or `pool` with the settings of a new shared pool. To apply, send the same request
  with `apply: true`, the preview's `previewId`, and in `acknowledge` the `id` of
  every entry in `confirmations`. `sharedPool` has the shared pool's real settings. It
  needs the owner's session and CSRF token.
- `GET /api/v1/github/organization-pools/usage?window=7d` returns demand and wait
  times, including the mean, listener overhead and job hours. `window` is `7d`, `30d`
  or `90d`, over at most 90 days of history.
