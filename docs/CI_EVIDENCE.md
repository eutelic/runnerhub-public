# CI evidence producer

The CI Efficiency analyzer reports a job as `dependency-unaffected` only when a
receipt proves it. `runnerhub-ci-evidence` writes those receipts for jobs that
run Go commands or build an image. It is optional. Without it, that coverage
stays at zero.

## Trust

A receipt states that a job could have been skipped. The command therefore
computes it from two sources only:

- the job ledger of the control plane: which jobs passed, when, on which commit
  and in which runner context. A job whose result GitHub did not report is not
  listed;
- git objects of a local clone, at the exact commits in the ledger. The tree of
  each commit must be the one GitHub reported.

A CI job has no way to add to a receipt. It can only change the repository
content that a later commit holds. The command does not read the working tree,
workflow logs, artifacts or files that a job left behind.

No code from the repository runs. The command starts only `git cat-file`,
`git ls-tree` and `git rev-parse`, with hooks, replacement objects, global
configuration and fetching turned off. It has no network access of its own and
needs no token. It does not use `go list`: that needs every module in the module
cache, so it would download what `go.mod` names, and `go.mod` can also select
another toolchain. It reads the import clauses of the source files instead.

Keep the clone and the evidence directory where no CI job can write, for example
not on a path that is mounted into workers. Run the command as the owner of the
clone: git refuses a clone that belongs to another user.

## Run it on a schedule

Build the command with `go build ./cmd/runnerhub-ci-evidence`. It is not part of
a release image. It needs `git`.

Once, on a machine that shares the evidence directory with the control plane:

```sh
git clone --mirror https://github.com/OWNER/REPO.git /srv/ci-evidence/repo.git
mkdir -p /srv/ci-evidence/receipts
```

Mount `/srv/ci-evidence/receipts` read-only into the control plane and set
`RUNNERHUB_CI_EVIDENCE_DIR` to the path inside its container. Put a viewer API
key in a curl configuration file that only the user of the job can read:

```
header = "Authorization: Bearer VIEWER_KEY"
```

Then run this from cron or a systemd timer, for example every 15 minutes:

```sh
#!/bin/bash
set -euo pipefail
cd /srv/ci-evidence
git --git-dir=repo.git fetch --quiet --prune
curl --fail --silent --show-error --config viewer.curl \
  "https://RUNNERHUB/api/v1/repositories/OWNER/REPO/ci-executions?window=7d" |
  runnerhub-ci-evidence -git-dir repo.git -out receipts
```

`window` is `7d`, `30d` or `90d`. The command prints how many receipts it wrote
and, for the other jobs, how many had each reason. It keeps a receipt that is
already there. Delete the file to compute it again. The analyzer looks back
30 days, so older receipts can be deleted.

A commit whose files git cannot list, or that has more than 200,000 files, gives
no receipt for its jobs. The other jobs are still handled.

An image build on a base image needs one more thing from you. A base image can
hold `ONBUILD` instructions, which can copy files from the build context, and the
Dockerfile does not show them. One digest can stand for an image per platform,
and each can have other instructions. Check each base image once for every
platform that your jobs build for:

```sh
for platform in linux/amd64 linux/arm64; do
  docker pull --platform "$platform" NAME@sha256:DIGEST
  docker image inspect --platform "$platform" \
    --format '{{json .Config.OnBuild}}' NAME@sha256:DIGEST
done
```

Both commands need `--platform`. Without it, `docker image inspect` can show the
platform of your machine even after you pulled another one. If your Docker
version does not have the option there, let the Dockerfile name the digest of the
image for one platform and check that digest. `docker manifest inspect` lists
these digests.

When every platform prints `null` or `[]`, add `-base-image NAME@sha256:DIGEST`
to the command. The option can be repeated. Builds on other base images get no
receipt. Check again before your jobs build for another platform.

## What gets a receipt

The base of the comparison is the commit of the newest earlier pass of the same
job with the same runner image, isolation, operating system and architecture. A
target that no changed path reaches is known to have passed with the inputs it
has now. The network rules, the CPU and memory limits and the host are not
compared. When the result also depends on content outside the commit, such as a
toolchain from `actions/setup-go` or an image build, that pass must be at most
24 hours old.

All of these must hold:

- The run is for a push. Pull request runs test a merge commit that RunnerHub
  does not record. Scheduled and manual runs exist to get a fresh result.
- The worker was a fresh container and its image is pinned by digest.
- The workflow is classified as validation or build.
- Every step of the job is a pinned default `actions/checkout`,
  `actions/setup-go`, `docker/setup-buildx-action`, `go build`, `go vet` or
  `go test`, or one image build. The job has no condition, matrix, outputs,
  other working directory, or expression that can change what it does.

**Go.** The inputs are all source files of the named packages and of the packages
they import from the same module. Files for every platform count, so a build tag
can make a job look affected when it is not, never the reverse. A package that
uses `//go:embed` counts every file below it. `default.pgo` profiles, the fuzz
seeds in `testdata/fuzz`, the `go-version-file` of `actions/setup-go` and
anything in the place where a command writes its result count too. A symbolic
link in any of these places gives no receipt. Workspaces, vendored modules,
local `replace` directories, cgo and C or assembly files give no receipt, and
neither does a dependency that could import the repository's packages back: a
required module of the same owner, or a `go.sum` that lists the repository's own
module, as `go mod tidy` records it.

`go build` ignores the code of test files but reads the lines above it, and it
can fail when these are broken. The command notices only some of these faults,
such as a test file that does not parse or names another package. It does not
notice others, such as a wrong `//go:build` line or an invalid import path. That
does no harm: a job with such a fault fails, and the ledger lists only jobs that
passed.

A test can open any file in the repository. For `go test`, an unaffected package
graph is proof only when no reached package imports anything that can open files,
start programs, use the network or read the environment, or calls `Chdir`. In
practice most test jobs import `os` or an external module. They get a receipt
only when a changed file is in the graph. The API then counts them as evaluated,
with no saving.

**Docker.** The build context must be the repository root, base images must be
pinned by digest, and the Dockerfile may use only the instructions listed in
[CI Efficiency optimizer evidence](DIAGNOSTICS.md#ci-efficiency-optimizer-evidence).
A symbolic link in the place of a `.dockerignore` file or on the way to a copied
path gives no receipt. Neither does a build argument without a value, which comes
from the environment, or one whose name starts with `BUILDKIT_`, which can
replace the program that reads the Dockerfile.
RunnerHub does not record the version of the Docker sidecar, so an update of it
between the two runs is not noticed.

## What never gets a receipt

- **Nx.** Only Nx can produce its project graph, and it does so by running
  plugins and configuration from the repository. Commands that call Nx are also
  not classified as validation, so the analyzer would not use a receipt.
- **Duplicate artifacts.** The record needs the digest of the image that the job
  published. Only the job or the registry knows it, so it cannot be computed from
  repository content.

Both stay at zero coverage unless you supply receipts from your own trusted
source.
