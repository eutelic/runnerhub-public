# RunnerHub standalone redeployer recovery and verification

The `publish-images.yml` workflow builds, signs, and publishes all six GHCR
images before it requests a coordinated self-redeploy. A green image matrix is
not proof that TrueNAS received a deploy request. The manual
`redeploy_runnerhub=true` input opts into a production deployment.

## Images published, redeploy rejected

A publish run can complete all six images and promote their tags, then fail in
the optional self-redeploy step at its read-only capabilities check:

```text
GET /api/v1/deployments/runnerhub/capabilities
HTTP 405 Method Not Allowed
```

The current server registers an authenticated **GET** handler for this path.
An older deployer only has the POST-only catch-all and returns 405 for GET.
A successful `/healthz` from that old process proves *liveness*, not support
for async draining. The publishing workflow now checks this route and the
maintenance gate **before** any expensive build when redeployment is requested.

## Repair an existing bootstrap from the dashboard

When **Deployments** reports that the standalone deployer is outdated, an
administrator can click **Repair deployer**. The repair reads the saved
bootstrap and TrueNAS API key, enables coordinated self-redeployment, writes
the current control-plane maintenance key, and updates the existing TrueNAS
Custom App. Keep the existing GitHub Actions secret `RUNNERHUB_DEPLOY_TOKEN`.
The repair preserves its token hash, other deployment targets, managed apps,
and automatic publishing rules.

The same operation is available to admins as
`POST /api/v1/deployer/repair` with an empty body. Rerunning a completed repair
with the same configuration avoids rewriting the files or restarting the app.
A failed update restores the previous bootstrap files and restores the old
Compose if the failed job had already replaced it. If TrueNAS may still be
working when the request ends, RunnerHub retains the files for its mounts.
Check the TrueNAS job before retrying an interrupted repair.

Older state only records the deployer's published URL. Repair first tries the
same hostname over TLS at `wss://HOST/api/current`, using the saved API key
to recover the existing connection settings from TrueNAS. For a legacy install
that used a different API port or path, a private CA, or a TrueNAS release that
requires an explicit username, set the applicable non-secret settings on
RunnerHub control before repairing.

| Environment variable | Purpose |
| --- | --- |
| `RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_URL` | Original TrueNAS API WebSocket URL on the saved deployer hostname. |
| `RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_USERNAME` | Existing TrueNAS service user when key-only login is unavailable. |
| `RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_CA_FILE` | Path to the trusted CA file in the control container. |
| `RUNNERHUB_DEPLOYER_REPAIR_TRUENAS_INSECURE` | Set to `true` only if the existing installation explicitly used unverified TrueNAS TLS and a trusted CA is unavailable. |

The read-only MCP tool `runnerhub_deployer_status` reports bootstrap status,
outdated reasons, the deployer URL, and recent terminal audit outcomes when
readable. Its capability flags come from local files. Verify live readiness
with the authenticated capabilities check below before dispatching a workflow.

## Safely recover the standalone deployer from TrueNAS

1. In TrueNAS, identify the **separate** Custom App named
   `runnerhub-deployer`. Verify its image source references
   `ghcr.io/eutelic/runnerhub-deployer:latest` (not an obsolete digest).
   Do not redeploy the `runnerhub` control app to fix an outdated deployer.
2. In a **TrueNAS shell**, refresh just this app:

   ```sh
   sudo midclt call -job app.redeploy runnerhub-deployer
   ```

   On TrueNAS 25.10, `app.redeploy` stops, pulls configured latest images,
   and restarts the selected app. Do not use `docker restart` alone: that does
   not pull a newer image. Preserve the Custom App, its data volume, policy,
   and file-backed secrets.
3. Check the unauthenticated route (replace host/port with the saved deployer
   URL from RunnerHub > Deployments):

   ```sh
   curl -sS -o /dev/null -w 'HTTP %{http_code}\n' \
     http://192.0.2.10:8791/api/v1/deployments/runnerhub/capabilities
   ```

   - `401`: the new route exists and correctly requires authentication;
     continue to the authenticated check.
   - `405`: old server still running, or traffic targets the wrong listener.
   - `404`: wrong target/path or an incompatible process.
   - `000`: connectivity, DNS, port publishing or TLS problem.

4. Verify that the **authenticated** capabilities response contains both
   `"async_self_redeploy": true` and `"maintenance_gate": true`. Use the
   existing GitHub secret `RUNNERHUB_DEPLOY_TOKEN` privately; do not print it
   in logs. A 200 with either capability false means the standalone service
   is newer but **not ready**. Check:
   - The bootstrap policy's `runnerhub` target has
     `"self_redeploy": true` and a correct `maintenance_url`.
   - The standalone app's file-backed `RUNNERHUB_MAINTENANCE_TOKEN_FILE`
     is mounted and readable with correct permissions. It is a trusted
     **admin maintenance** credential, distinct from the workflow token.
   - In the default `latest` mode, the RunnerHub app's `control` service uses
     `ghcr.io/eutelic/runnerhub-control:latest` and the TrueNAS credential has
     `APPS_READ`/`APPS_WRITE`. Pinned mode needs a custom Compose update, which
     TrueNAS reserves for `FULL_ADMIN`. Pinned mode is used when it is set
     explicitly with `"self_redeploy_mode": "pinned"`, or when the mode is
     unset and the control image is already pinned (`@sha256:…` or
     `:sha-<commit>`). Do not silently escalate the key's privileges. A `200` capability response does **not** prove the TrueNAS
     update authorization, so the async status still needs monitoring.
   - Check the `scaleset` image separately. In pinned mode the workflow
     submits only the control digest, and the deployer changes only the
     control image. A separately pinned `runnerhub-scaleset` keeps its
     previous digest across that redeploy. If the release includes listener
     fixes, plan an approved update of that pin during a drained window.
5. Once ready, manually dispatch `publish-images.yml` with
   `redeploy_runnerhub=true`. Do not rerun an older failed GitHub Actions
   attempt, because that reuses the old workflow commit. The self-deployer
   returns HTTP 202 then waits until running CI finishes. Inspect the
   authenticated `GET /api/v1/deployments/runnerhub/status` for final result,
   and check RunnerHub admission resumes.

## How a redeploy is verified

After TrueNAS reports the app running, the deployer:

1. waits for the configured health URL to return 200;
2. waits for `/readyz` on the maintenance URL to answer
   `200 {"status":"ready"}`;
3. reads the authenticated maintenance state once more. If the control plane
   only now reports readiness support, step 2 must still succeed.

These waits share the target's `timeout_seconds`. CI admissions resume only
after all of them pass. No configuration change is needed, and the health URL
still ends in `/healthz`.

- A control plane older than `/readyz` passes on the health check alone, as
  before. The deployer accepts it as older only when `/readyz` returns
  RunnerHub's own plain 404 and no answer since the update has shown readiness
  support. A proxy that replaces RunnerHub's 404 page or its `X-Frame-Options`
  header therefore stops a rollback to such a version in `recovery_required`.
- An older deployer keeps checking only `/healthz`. Update the standalone
  deployer to get the readiness check.
- Anything else ends in `recovery_required` with admissions paused. If the
  detail says `/readyz reports unready`, the control container's log has a
  `readiness: control plane is not ready` line with the reason. If it says the
  answer is `not from RunnerHub`, a reverse proxy on the maintenance URL is
  blocking or redirecting the path. Let `/readyz` through without sign-in. It
  exposes only a one-word status.

## Resuming CI after `recovery_required`

A self-redeploy that ends in `recovery_required` leaves CI admissions paused
on purpose. Once RunnerHub is healthy on the intended image, use **Resume CI**
in the Deployments maintenance banner. It sends the paused generation to
`POST /api/v1/maintenance/resume` with `"manual": true`. The server still
requires an admin and a matching generation.

The server reads the deployer's persisted status
(`data/self-redeploy-runnerhub.json` in the bootstrap directory) and allows
an ordinary manual resume only when no self-redeploy is recorded or the last
one ended in `success` or `failed`. In every other state it answers `409`
(`self_redeploy_unsettled`) unless the request also sends `"force": true`.
That covers `recovery_required` (the TrueNAS job may still be restarting
RunnerHub), any in-progress step, an unknown result, or an unreadable file.
The banner then offers **Resume CI after verifying** or **Force resume CI**.
Before using either, confirm on TrueNAS that the runnerhub app is RUNNING and
that this attempt's redeploy job has ended. Some attempts never submit a job,
for example when the pause response was lost and the deployer stopped before
touching TrueNAS. In that case, confirm instead that no job was started for
the attempt. For **Force resume CI** (an in-progress or unreadable status),
first confirm that the attempt itself is over: the deployer finished it or
was stopped or restarted. An attempt that is still running can submit the
restart at any moment, so "no job yet" is not enough on its own. Equally, a
stopped deployer alone does not prove that TrueNAS has finished.
Forced resumes are audited separately.

`manual` is caller-supplied, so this guard protects dashboard resumes only.
The deployer's own resume and a direct admin API call that omits `manual` are
not gated. GET `/api/v1/maintenance` exposes only the deployer's result and
gate, never its detail text.

## RunnerHub dashboard's Install / update redeployer button

The bootstrap form generates the initial policy, per-workflow token and trusted
maintenance secret. Updating a **currently listening** deployer is an
in-place replacement. The host port probe intentionally rejects occupied ports
on a fresh install, but an old deployer naturally occupies its *own* port.
The upgrade handler now allows that specific previously configured port to be
reused when the existing service answers health and its recognized protocol.
It still delegates TrueNAS app-identity verification to `EnsureCustomApp`
and blocks occupied ports for unrelated services.

For an in-place upgrade using the dashboard, select the correct enrolled TrueNAS
Docker host, and enter the **same original TrueNAS endpoint hostname and
deployer port** used when the bootstrap was first installed. If the endpoint
hostname has since changed (e.g., LAN IP vs Tailscale alias), use the TrueNAS
app redeploy command first; do not bypass port ownership checks.

**Important:** Running Install / update again generates a fresh workflow token;
copy it into GitHub Actions secret `RUNNERHUB_DEPLOY_TOKEN` before requesting a
new automatic redeploy.

## Release outcome checklist

- Published GHCR image digests are verified and match the intended commit.
- Compare the running `control` and `scaleset` repository digests separately
  with the corresponding published digests from the intended workflow run.
  A container restart alone provides no evidence that either image changed.
- The live deployer answers unauthenticated capabilities GET with 401, and
  authenticated GET with `async_self_redeploy=true`.
- A test CI worker remains active when the deploy request returns 202.
- No new workers admitted while the maintenance gate is paused.
- Deployer status transitions through draining, redeploying, verifying and
  resuming to success; or a visible recovery-required state is resolved.
- The control plane returns healthy, scale-set listeners recover, and a new
  runner starts successfully after the drain.

Do not claim release success solely from six green image-build jobs or from
a successful 202 submission.
