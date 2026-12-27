# Automatic TrueNAS app publishing (latest mode)

Automatic publishing is **opt-in** per app. When the selected GitHub workflow
publishes a new image on `main`, the deployer redeploys the matching TrueNAS
app by pulling its `:latest` image. This is the same operation as the
dashboard's **Redeploy now** button.

## Manual redeploy and app discovery

After setup, open **Deployments** as an administrator. **Enable redeploy**
allows manual pulls for the selected TrueNAS app. The standalone deployer
stores this setting in its data directory. Each action checks the current
`app.query` inventory for a unique app ID. Entries with a missing or invalid
ID, duplicate IDs or a conflicting name are excluded. The deployer itself,
RunnerHub and existing workflow targets stay protected.

**Redeploy now** pulls the app's configured images and waits for the TrueNAS
job and a RUNNING app. A concurrent pull or toggle for that app returns
HTTP 409. Refresh the list to check progress and the last result before
retrying. Turning off **Enable redeploy** also removes the automatic rule
and leaves the TrueNAS app installed.

## Automatic publishing requirements

1. The app is an enabled, unprotected **custom Compose** TrueNAS app whose
   service image is exactly `ghcr.io/OWNER/REPO:latest` for the publishing
   repository.
2. The repository is connected to RunnerHub, private, and uses `main` as its
   default branch. The GitHub App needs Actions-read access.
3. The **Publishing workflow filename** is blank (auto-detect) or names the
   workflow that publishes the image. Auto-detect picks the one active
   workflow whose filename contains both "publish" and "image"/"images";
   none or several is reported. A typed file that does not exist is only
   swapped for its image/images counterpart; other typos are rejected.
4. That workflow moves `:latest` only from `main`.

## What triggers a redeploy

About every 90 seconds the control plane checks the **newest** run of the
selected workflow on `main`. It redeploys only when that run is **new**,
**completed** and **successful**, comes from a `push` or `workflow_dispatch`
of exactly that workflow, and has a full 40-character head SHA. Only the
newest run is checked, so a failed run that lands between polls can hide an
earlier success. At opt-in the control plane records the current newest run
as its baseline, so historical runs never deploy. A run still in progress at
opt-in deploys once it succeeds. A stopped app is skipped without consuming
a successful run, and that run deploys once the app is running again.

The control plane sends the standalone deployer a signed `redeploy-latest`
request naming the expected `:latest` image. The deployer takes the per-app
lock and re-reads TrueNAS, with a 30-second limit, before pulling. It refuses
with `409` in three cases: the app is busy, the app is no longer an enabled,
running custom Compose app on exactly that image, or the re-read fails. An
older deployer answers `404` for `redeploy-latest`. In all of these cases
nothing was pulled, so the run is recorded as `deferred`, the cursor is
restored, and a later poll retries it. A `404` comes with a hint to redeploy
`runnerhub-deployer`. The image tag must be exactly `:latest`; tags are
case-sensitive, so `:LATEST` does not match.

The deployer's audit log (`/data/deployments.jsonl`) names the repository,
commit, run ID and image behind each automatic redeploy. Those fields are
empty for a manual one. The control plane's own audit records who changed
the settings and which changes were refused. Requests from anyone who is not
an admin, and malformed requests, are refused without an audit entry. The
publishing status, the audit and the Deployments page give a fixed reason for
GitHub, deployer and settings file failures, without addresses or server
paths; the full error is only in the server log. **Last deployment** does the
same, and its full error is in the `runnerhub-deployer` log. A raw reason that
an older version saved is replaced when it is read. The result, and any hold on
newer releases, stays.

The redeploy calls TrueNAS `app.pull_images` with `redeploy: true`, which
pulls every image the app's Compose file names, sidecars included. It needs
only `APPS_READ`/`APPS_WRITE`. The Compose file is never rewritten, so the app
keeps tracking `:latest`. An app pinned to a digest or another tag is skipped
with `skipped-image-mismatch`, because a `:latest` pull would not change it.
Apps that the older digest-pinned implementation already pinned need their
Compose image changed back to `ghcr.io/OWNER/REPO:latest`.

## What the dashboard shows

**Last publishing run** is the outcome of the last run RunnerHub handled:

| Result | Meaning | What to do |
|---|---|---|
| `watching` | No new run since opt-in. | Nothing. |
| `deploying` | TrueNAS is pulling. | Wait. |
| `deployed` | The app is running after the pull. | Nothing. |
| `skipped-unverified` | The run failed, or came from another branch, event, workflow or repository. The reason is shown. | Fix the publish. The next good run deploys. |
| `skipped-image-mismatch` | The app does not run the expected `:latest` image. | Correct the Compose image, then **Redeploy now**. |
| `deferred` | The deployer refused before pulling. | Usually nothing; it is retried. If the reason says the deployer is too old for the request (`404`), redeploy `runnerhub-deployer` to update it. |
| `failed`, `recovery-required` | The pull failed or its outcome is unknown. Newer releases are held. | Check TrueNAS, then **Redeploy now**. |
| `recovered-manually` | **Redeploy now** cleared the hold. | Nothing. |

**Automatic redeploy** appears only while something is outstanding: the
publishing run has not finished, the app is not running, the app is no longer
eligible, or GitHub could not be read (for example when the workflow is
missing or the GitHub App lacks Actions-read access). RunnerHub checks again
on every poll and removes the line when the condition ends.

## Failure behavior

A persistent per-app run cursor (in
`/data/deployer-bootstrap/config/automatic-publishing.json`) prevents repeated
deploys after a restart. A release is claimed (`deploying`) before the
deployer is called:

- If the deployer refuses before pulling, the run is `deferred` and retried
  later (see above).
- If the pull or redeploy fails, the rule is marked `failed`.
- If the outcome is unknown after 15 minutes, the rule is marked
  `recovery-required`.

Either state blocks newer releases, and changing the rule's repository,
workflow or image is refused while it lasts. Saving the same settings again
keeps the cursor, the hold and the claim's 15-minute deadline. Inspect
TrueNAS, then use **Redeploy now**. If the automatic-publishing settings file
cannot be read, **Redeploy now** still pulls the app but leaves any hold in
place and reports the error.
After that succeeds, the control plane confirms that the app is RUNNING on
its `:latest` image. It then clears the hold that existed when the manual
redeploy started (`recovered-manually`). A hold that appeared or changed
during the manual pull stays in place.

## What has been tested

`TestDeploymentsEndToEnd` runs the control-plane API and the standalone
deployer over HTTP, against a fake TrueNAS WebSocket API and a fake GitHub.
It covers discovery, enabling an app, one-click and automatic redeploys,
refused runs, isolation between apps, restarts, recovery and disabling. It
does not prove behavior on a real TrueNAS release or with real GitHub runs.

## Limitations

Latest mode trusts the image TrueNAS pulls. It does not check that the
registry digest changed or that `:latest` matches a commit-specific tag.
Anonymous GHCR lookups fail for private packages, and digest verification
needs a read-only GHCR token. Publishing workflows must do their
own image validation before reporting success.

Older rules that saved a `lastImageDigest`, or that are stuck in
`blocked-image-digest`, keep working without being re-enabled. The digest is
ignored and is cleared when the rule is saved again.

## RunnerHub self-redeploy

RunnerHub's own control app uses `self_redeploy_mode: latest` when its control
service tracks `:latest` (an unset mode auto-selects it), with the same
`app.pull_images` operation and permissions. Pinned mode is used only when set
explicitly or when the control image is already pinned (`@sha256:…` or
`:sha-<commit>`). Pinned mode rewrites the stored Compose with `app.update`,
which TrueNAS reserves for `FULL_ADMIN`. Do not silently increase the
deployer credential's privileges.
