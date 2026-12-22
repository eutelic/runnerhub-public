# Archive and link superseded host enrollments

RunnerHub identifies hosts by enrollment ID. Re-enrolling an agent may
create a second row named `builder` or `truenas-docker` even when it is the
same machine. Distinct physical machines can also share a hostname.

## Dashboard actions

An administrator has two options on an offline host card.

- **Archive old host** to retire the enrollment and hide it from the default
  Hosts list. The old record remains visible under the **Archived** filter.
- **Merge into active host** when an online host with the same recorded name and
  provider exists. This archives the old enrollment and links its ID to the
  chosen live enrollment. The live card shows **Previous enrollments**.

Both actions require typing the **full old enrollment ID**. Merge requires the
administrator to confirm these records represent the same physical machine.
Check the machine identity independently of the hostname.

A normal archive or merge preserves worker records, GitHub run IDs, audit
entries, agent commands and host IDs. A merge links enrollment history without
moving workers, jobs, resources or credentials. Only the newer agent remains
active. The old agent token stops authenticating.

## Backend safety checks

`POST /api/v1/hosts/{oldHostID}/archive` requires an admin principal.

Use `{}` for a standalone archive or `{"targetHostId":"host-CURRENT"}` to
link a previous enrollment. Dashboard sessions require the CSRF header for
this request and for cleanup resolution.

SQLite checks the following conditions and commits a normal archive in one
transaction.

1. The old host is **offline**, with a known last heartbeat at least 5 minutes ago.
2. Every associated worker is **deleted**, with no unconfirmed create or
   unresolved `pendingLostCleanup` entry.
3. No unacknowledged agent commands remain for that host.
4. For merge, the destination is a *different*, online, recently heartbeating
   host with the same name and provider. The server rejects unknown, stale,
   self, mismatched or offline destinations.

A failure returns HTTP 409 with a blocker explanation and makes no archival
change. RunnerHub retains the old identity and its history. Archives
are idempotent only when retried with the original merge target.

## Dead hosts

**Automatic release frees pool concurrency. Physical capacity stays reserved
for unverified resources in the placement domain.** This also protects other
hosts sharing the domain while the lost host is offline, draining or disabled.

The reconciler acts when a host is no longer online, has a known last heartbeat
and has been unseen for `RUNNERHUB_HOST_LOST_AFTER` (a Go duration, default
`2h`, minimum `10m`). It rechecks host and worker state before marking a worker
lost, recording the quarantine and expiring undeliverable commands together.
The worker gets `hostLostAt` and `cleanupOutcome=unverified`. A live worker
without a prior failure or job result gets the reason “host unreachable;
worker lost”. Existing job results and failures survive, and GitHub runner
deregistration continues to retry.

A leased create can leave a resource behind even if the worker timed out and
was marked deleted before host loss. Its reservation survives command expiry
and pruning. Once the lease grace period expires, the reconciler transfers
the reservation to `pendingLostCleanup` on a reachable host, including one
that reconnects before the loss threshold. On an offline host the transfer
happens at host loss or reconnect. The handle may be empty.

An authenticated failure without a handle for the expired create releases
its reservation, even after quarantine. Once the command is pruned, use
manual resolution. RunnerHub never automatically deletes a quarantined
resource on reconnect because a VMID or PID can be reused.

Each host holds up to 256 entries. A full quarantine prevents scheduling on
that host and raises the critical `lost_cleanup_full` fleet alert. Additional
lost workers retain their reservations in `cleanup_pending` without sending
deletes. The reconciler moves them into quarantine as entries become available.

### Resolve a reservation

Verify the resource's identity on the physical machine and remove it if it
still exists. An administrator can then call
`POST /api/v1/hosts/{id}/lost-cleanup/{workerId}/resolve` with a cleanup note.

```json
{"providerId":"proxmox","providerHandle":"104","note":"Verified the VM was removed"}
```

Match the recorded provider and handle exactly. Send `"providerHandle":""` if
the entry has no handle. The reservation release and `resolve_lost_cleanup`
audit event commit together. If the audit write fails, the reservation remains.

### Retire an unreachable host with unresolved cleanup

A normal archive or merge returns HTTP 409 until cleanup is resolved. To
explicitly accept the risk of unverified resources, an administrator can send
`{"force":true}` to `POST /api/v1/hosts/{id}/archive`, optionally including
`targetHostId`. The offline, heartbeat-age and merge-target checks still apply.
The transaction marks remaining workers lost, expires pending commands and
records the actor and counts in a `force_archive_host` audit event.

Archived hosts keep their quarantine entries as read-only history and release
all placement reservations. Archiving does **not** verify physical removal.
Check the machine before reusing its capacity.

## Failed provider cleanup

A failed provider delete keeps the worker in `cleanup_pending` with
`cleanupOutcome=failed` and the error in `cleanupError`. Existing `failureReason`,
`failedAt` and `jobResult` are not changed. Retries are persisted on the worker
(`cleanupRetry`) and back off from 30 seconds, doubling to a 30-minute cap.
Repeated identical failures produce one `command_result` error event. Each
provider attempt keeps its own `provider_delete_result` record.

## Deployment

The change requires **new control-plane and dashboard images** from the same
release. It is not a YAML configuration change. Preserve all existing
TrueNAS RunnerHub datasets and secrets and do not manually edit the database.
