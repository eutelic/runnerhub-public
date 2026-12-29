# GitHub Runner Scale Set adapter

`scaleset/` is intentionally a nested module because GitHub's standalone `actions/scaleset` client has a newer Go requirement than the core RunnerHub module. Production and CI builds currently use Go 1.26.12 for the core module and Go 1.27.5 for `scaleset/`.

The adapter creates or reuses a GitHub runner scale set, opens the GitHub message session over outbound HTTPS, scales from the authoritative desired runner count, asks GitHub for JIT configs, and posts those configs to RunnerHub's provider-neutral worker API. Job-started/completed events are fed back to the RunnerHub lifecycle state machine with repository, workflow, job and timing metadata.

## Docker deployment

The Docker image has a dedicated `scaleset` target and the Compose file exposes it under the `autoscale` profile. The alpha quickstart uses a repository-scoped pool with a deterministic pool ID and starts the listener only after the control plane and Docker host agent are online.

```bash
bash scripts/init-docker-env.sh
# Fill in the GitHub App ID, client ID, App slug, installation ID, PEM path and repository URL.
bash scripts/start-docker.sh
```

The default control plane remains loopback-only. The scale-set listener reaches both GitHub and the local RunnerHub API using outbound/local connections, so this path does not require an inbound GitHub webhook or a public RunnerHub port.

The bootstrap does not report success merely because the listener container started. It waits for a `scale-set listener ready` signal emitted only after GitHub authentication, scale-set resolution/creation, RunnerHub pool lookup, active-worker recovery, and GitHub message-session creation have all succeeded.

## Authentication

The default Docker path uses the same GitHub App private key as the control plane plus the app client ID and installation ID required by the standalone scale-set client. The PEM is mounted as a Compose secret, copied into a mode-0600 runtime path, and the listener drops privileges before starting.

For repository-scoped scale sets, follow GitHub's current Actions Runner Controller guidance for GitHub App permissions: repository Administration read/write, Actions read-only, Pull requests read-only, and Metadata read-only. Organization-scoped scale sets require the corresponding organization self-hosted-runner permission and should use a deliberately restricted runner group.

## Shared organization pools

The Repositories page can configure a shared organization pool for selected
private repositories. First install the RunnerHub GitHub App on the
organization with organization self-hosted-runner administration and access to
the repositories that should use the pool. In GitHub, create or select a runner
group whose visibility is **selected repositories**, allow only the intended
private repositories, and disable public repository access. If workflows also
need a GitHub-enforced allowlist, restrict that runner group to the selected
workflow refs.

The organization owner must approve the GitHub App's
`organization_self_hosted_runners` write permission. RunnerHub verifies the
installation ID, organization, suspension state and approved permission when
saving the pool, publishing listener configuration and admitting workers.
It checks the selected private repositories against the installation by
name and repository ID. Missing access, an incomplete listing or a group
that differs from the pool allowlist blocks activation.

Use the RunnerHub owner's signed-in session to manage the pool, including
disable. Choose the organization, restricted group, private repositories
and a distinct label such as `runnerhub-org`. API clients may omit
`runnerGroupId` for standard container pools only if GitHub's default group
passes the same restrictions. Shared DinD publishing requires the explicit
`runnerhub-publisher` label, privileged mode and a selected group separate
from any active standard pool.

Upgrade the controller and the dynamic scale-set manager together before
enabling shared pools. The manager registers at the organization URL with
the verified numeric group ID. It rejects unknown or unlisted repositories
on job offers and assignments. GitHub can assign jobs after provisioning,
including to warm runners. The group therefore remains the access boundary
even when the controller receives only a target count. Organization JIT
runner names include the pool ID so two listeners in one group cannot
accidentally exchange registrations.

RunnerHub rejects overlapping labels in either onboarding direction. Use
distinct labels while migrating, update workflow `runs-on` deliberately,
and verify the shared listener with a smoke job. For rollback, disable the
shared pool, reconnect the dedicated pool and restore its workflow labels.
Disabling blocks new admissions and removes the listener from the next
configuration refresh. Existing workers can finish and retain their
cleanup records. Disabling does not require a live runner-group lookup.

The `runnerhub` label can be shared by approved trusted repositories. Keep
publisher and hardware-specific pools dedicated when their privilege or
placement requirements differ. Shared organization pools change routing and
do not add physical capacity. They still require a live multi-repository
smoke and migration/rollback acceptance before production reliance.

## Lifecycle behavior

In managed mode, each GitHub App installation starts one listener per configuration check (normally every 10 seconds). As soon as that listener is ready, the next pool starts, so after a restart all pools normally connect within seconds. A pool whose listener failed waits for a configuration check instead. Pools that connect and then fail get one quick first try each. After that, one failed pool tries again per check. Each start begins with the pool after the last one tried. A pool that keeps failing therefore cannot take all the turns. While a pool waits, its status says "waiting for its turn to connect to GitHub". If the pools ahead of it fail, the wait is up to about 10 seconds for each of them: about 90 seconds behind 10 pools that keep failing, or 8 minutes behind 49. A listener still waits for its retry deadline, GitHub rate limits and release of the previous session. The rotation was tested with simulated failures, not live GitHub.

If GitHub rate limits a job count check, the listener logs the rate limit and retries automatically. No restart is needed.

The adapter restores active RunnerHub workers after listener restart and clamps its configured maximum to the RunnerHub pool's `maxConcurrency` value. Completed jobs remove the corresponding in-memory scale-set worker entry, while RunnerHub independently reconciles provider cleanup.

Before every desired-runner-count decision, the adapter re-reads active workers from RunnerHub. This drops locally cached runners that have already failed or been cleaned up and recovers active workers that were not present in the listener's local map. A provider failure before GitHub assigns a job therefore cannot permanently consume the listener's local capacity count.

The adapter checks RunnerHub pool/host capacity **before** asking GitHub for a JIT runner. Capacity exhaustion is backpressure, not a listener failure: queued jobs remain queued and are retried when capacity becomes available. If capacity changes between that preflight and worker creation, RunnerHub removes the just-generated GitHub JIT runner instead of leaking it into the repository runner list. The generated GitHub runner ID is also persisted with the RunnerHub worker so later provider failures can be reconciled and deleted by the control plane.

Real burst, cancellation, listener-restart, and host-loss testing against GitHub remains an acceptance gate. The repository tests prove local state recovery behavior but cannot prove GitHub message redelivery and assignment behavior under every failure ordering.

The `actions/scaleset` client is still public preview, so the adapter remains isolated from the core lifecycle module and direct JIT registration remains available for diagnostics and explicit provisioning.
