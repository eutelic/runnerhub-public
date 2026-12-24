# Job cache trust model

This covers three caches from issue #522. Only the first exists. The other two must meet the conditions below before anyone builds them.

| Cache | Status | Who writes it | Main risk |
| --- | --- | --- | --- |
| 1. [Local registry mirror](providers/docker.md#local-registry-mirror) | Built, off by default | The mirror, from Docker Hub | Low through its API, which is read-only. See below for what it relies on |
| 2. Persistent tool cache per pool | Not built | Jobs | One job plants a tool that a later job runs |
| 3. Local Actions cache backend | Not built | Jobs, through an API | One repository or branch poisons another |

The difference that matters is who writes. The registry mirror accepts no uploads or deletes from jobs. Caches 2 and 3 store what jobs produce, so **anyone who can write to the cache can run code in every job that reads it.**

## What the registry mirror relies on

- **All DinD pools on a host share it, whatever their trust level.** This is acceptable only because it holds public images and jobs cannot upload to it. Any container on the default bridge can see which images are cached.
- **The mirror decides which image a tag means**, and nothing outside it checks the answer. If the mirror were tampered with, every DinD pool on the host could get a wrong image for a tag. Pulling by digest avoids this.
- So its cache volume, TLS key and shared CA file must stay out of reach of jobs, and none of them is mounted into a worker. A worker gets only its own copy of the CA certificate.
- **A DinD job is privileged and can break out to the host.** These measures stop easy or accidental tampering, not a determined job. Run only trusted code in DinD pools.

## Rules for any cache that jobs write

1. **The control plane sets the scope.** It comes from the pool and the job's verified GitHub identity, never from a value the job sends.
2. **Different trust levels never share.** Isolation mode, repository set and runner group are all part of the scope. A `container-trusted` pool and a `container-dind` pool do not share, even for the same repository.
3. **Changing a pool's trust starts an empty cache.** That includes adding a repository or changing isolation. Old content is deleted, not carried over.
4. **Untrusted code gets no cache.** RunnerHub refuses public repositories today. If that changes, their jobs get neither read nor write access.
5. **No secrets.** Caches are readable by every job in scope, so credentials, `.npmrc`, Docker logins and the like must stay out.
6. **Off by default, limited in size per host, and shown in the Docker resource audit.** A missing, full or broken cache makes a job slower, never failed.

A checksum does not prevent poisoning. It shows that content did not change after it was written, not that the writer was honest.

## Step 2: persistent tool cache per pool

A volume holding `RUNNER_TOOL_CACHE`, kept between a pool's jobs.

**Scope:** one volume per pool and host, never shared between pools.

**Risks**

- `setup-node`, `setup-go` and similar actions run whatever they find in the tool cache, without checking it again. A job that can write there can replace `node` for every later job.
- In a pool with several repositories, that crosses repositories. In a pool with one, a pull request branch can still reach a release job on `main`.
- Two jobs writing at once can leave a half-written tool behind.
- A DinD worker is privileged and can reach other volumes on its host. A volume boundary does not contain it, and it can remount a read-only mount as writable.

**Before building it**

- [ ] The first version is for `container-trusted` pools only, where a job cannot undo a read-only mount.
- [ ] DinD pools stay excluded until each worker gets its own copy or snapshot, thrown away with the worker, and tests prove that a privileged job cannot change what the next job sees.
- [ ] Jobs mount the cache **read-only**. Only a separate fill step that runs no repository code writes to it, from a list the operator approves and with checksums checked against the publisher.
- [ ] If job-writable caches are ever offered, they are limited to pools with exactly one repository, are a separate opt-in, and warn that any branch can affect any other.
- [ ] New content is swapped in as a whole, so a job never sees a partial fill.
- [ ] Deleting or changing a pool deletes its volume, including after an agent crash, and tests prove it.
- [ ] The scheduler counts the size limit against the host's disk.
- [ ] Measurements show that tool setup takes enough job time to be worth it.

`internal/cache` stores content by hash with an object size limit. It could hold the files, but it has no scopes, eviction or total limit, so it does not meet these conditions alone.

## Step 3: local Actions cache backend

A service on the local network that answers `actions/cache` in place of GitHub.

**Scope:** GitHub's rules are the minimum. An entry belongs to one repository and one branch or tag ref. A job can read its own ref, the pull request's base branch and the default branch, and can write only to its own ref. RunnerHub adds the pool's trust level.

**Risks**

- If the backend trusts a repository or branch name sent by the job, any job can write to `main`'s cache.
- `restore-keys` matches by prefix, so a planted entry can win without an exact key match.
- The runner token used for cache calls reaches the backend. Leaking or logging it exposes the job's other GitHub access.
- The cache protocol is internal to GitHub and can change without notice.
- Without TLS, another container on the host or machine on the network can change a restored archive.

**Before building it**

- [ ] Repository, ref and pool come from a credential that RunnerHub issues for one job and that expires with it. The backend checks it on every request.
- [ ] A finished entry cannot be changed or overwritten.
- [ ] Tests prove that these fail: reading or writing another repository, writing to `main` from a pull request, reading across pools of different trust, and using an expired job credential.
- [ ] All traffic uses TLS, and tokens never reach logs, diagnostics or the audit.
- [ ] Size limits apply per repository as well as per host, so one repository cannot push out everyone else's entries.
- [ ] If the backend is down or the protocol changes, jobs carry on with GitHub's cache or a cache miss.
- [ ] A security review by someone other than the author signs off on the design before code is written.

Build step 2 first. It is smaller, and its read-only form avoids most of these risks.
