# Architecture

This document records the first implementation boundaries for RunnerHub. It is intentionally narrower than the product roadmap.

## Initial execution flow

```text
GitHub Actions
      |
      v
RunnerHub control plane
  - GitHub App auth
  - runner pool policy
  - scheduler / reconciliation
  - JIT configuration generation
      |
      | authenticated outbound agent channel
      v
RunnerHub agent on a host
  - reports capabilities
  - invokes one provider
  - creates/inspects/deletes worker
      |
      v
ephemeral worker
  - receives only JIT config
  - executes one trusted job
  - is destroyed
```

## Boundary: core

`internal/core` owns provider-independent state and validation:

- `Host`
- `RunnerPool`
- `Worker`
- `GitHubScope`
- resource requests
- isolation modes
- lifecycle transitions

Core code must not import Docker, TrueNAS, Proxmox, cloud SDKs, or GitHub HTTP clients.

## Boundary: provider

`internal/provider.Provider` is the lifecycle contract for infrastructure-specific worker implementations.

A provider is responsible for:

1. reporting capabilities;
2. validating a concrete worker request;
3. creating the execution environment;
4. inspecting it without relying on fuzzy names;
5. stopping it;
6. deleting it idempotently.

The first provider should be generic Docker on Linux. TrueNAS should implement the same contract rather than introducing TrueNAS behavior into the core scheduler.

## Boundary: GitHub runner backend

`internal/githubrunner.Backend` owns runner registration state. The first backend calls GitHub's JIT runner configuration API through a token-source abstraction so GitHub App installation tokens can be supplied without exposing long-lived credentials to workers.

The backend returns an encoded JIT configuration to the control plane. The control plane passes that short-lived value to the selected provider/worker. The worker must not receive the GitHub App private key, installation credential, or a long-lived PAT.

GitHub currently requires JIT configuration requests to include a runner name, runner-group ID and at least one label. Keep that API behind the backend interface because scale-set APIs and semantics may evolve independently of provider code.

## Reconciliation over imperative orchestration

RunnerHub should persist desired state and repeatedly reconcile it against two independent sources of actual state:

- provider/host state;
- GitHub runner state.

A provider reporting a running worker is not sufficient for health. A worker becomes usable only when GitHub reports the exact stored runner identity as online/ready.

Operations must be idempotent. Worker identity should be based on stored IDs and explicit ownership metadata, never name-prefix matching.

## Placement domains and shared machines

The scheduler shares capacity between agent identities only when they have the same placement domain (`RUNNERHUB_PLACEMENT_DOMAIN_ID`, or host PATCH); otherwise each host is its own domain `host:<id>`. Domains are never derived from hostnames.

To catch two agents on one machine (for example a Docker agent and a native KVM agent) whose capacity would otherwise be counted twice, each agent reports machine fingerprints on heartbeats once the controller advertises `X-RunnerHub-Machine-Fingerprint` (older controllers reject unknown fields, so enroll never carries them and a rollback stops them after one rejected heartbeat). Each fingerprint is an HMAC-SHA-256 of the identifier, keyed by the raw value and namespaced to RunnerHub, so the raw ID never leaves the host. Sources:

- `machine-id`: `/etc/machine-id`, read only when the agent is not containerized (`/.dockerenv` or `/run/.containerenv` absent). Inside a container that file belongs to the image, so a containerized agent reports this source only when `RUNNERHUB_MACHINE_ID_FILE` names a read-only bind mount of the host file, for example `-v /etc/machine-id:/run/runnerhub-host/machine-id:ro -e RUNNERHUB_MACHINE_ID_FILE=/run/runnerhub-host/machine-id`.
- `dmi-product-uuid`: `/sys/class/dmi/id/product_uuid`, which sysfs does not namespace and only root can read. Known firmware placeholder UUIDs are ignored.

Set `RUNNERHUB_MACHINE_FINGERPRINT_DISABLED=true` to report nothing. The control plane keeps at most one hash per source and never returns hashes from its API; clients see only derived findings. The evidence is agent-reported and unverified. Live (online or draining) hosts that share a fingerprint form a group; if any source has more than one hash anywhere in the group (for example a bridge host linking two hosts with different DMI UUIDs), the whole group is ambiguous and is not reported. If the group spans more than one placement domain, the control plane raises the `shared_machine_placement_domain` fleet alert and adds `sharedMachine` to `GET /api/v1/hosts`. Nothing changes until an admin calls `POST /api/v1/hosts/shared-machines/{group}/placement-domain` (body `{}` for the suggested ID, or `{"placementDomainId":"..."}`), or uses the Compute panel button. The suggested ID reuses a member's explicit domain only when no host outside the group uses it; otherwise it is derived from the group's host IDs, skipping any ID another host uses, so separate groups never get the same suggestion. The call runs as one store write transaction: it re-reads hosts (with stored fingerprints) and live workers, re-derives the group from its ID (404 if it no longer exists), refuses (409) any domain used by a host outside the group or any move that would leave a domain still shared with outside hosts holding workers or reservations, and then moves all members or none. Enrollments, heartbeats and reservations commit entirely before (and are seen) or after (and are accounted under the new domains). Omit `placementDomainId` to let the server choose the suggestion inside the transaction. Heartbeats never change a stored placement domain; only host PATCH and this action do. Also set `RUNNERHUB_PLACEMENT_DOMAIN_ID` on each agent so the domain survives re-enrollment. A cloned VM image can share `/etc/machine-id`; regenerate it instead of grouping.

## Security decisions for MVP

- Private/trusted repositories only.
- Ephemeral workers by default.
- Control-plane HTTP binds to loopback by default.
- No automatic Docker socket mount.
- No long-lived GitHub credential in a worker.
- No claim that containers isolate hostile workflow code.
- Public/untrusted workflows require a future VM/microVM isolation mode.

## Near-term implementation order

1. GitHub App token provider.
2. Generic Linux agent enrollment and heartbeat protocol.
3. Docker provider with explicit capability checks and no published ports.
4. End-to-end one-job private-repository smoke test.
5. Reconciliation and exact-ID cleanup.
6. Evaluate the GitHub Runner Scale Set Client behind the existing GitHub backend boundary.
7. TrueNAS provider using the same provider contract.
