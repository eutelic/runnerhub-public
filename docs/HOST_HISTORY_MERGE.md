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
`2h`, minimum `10m`), during which the control plane was also listening. It
rechecks host and worker state before marking a worker
lost, recording the quarantine and expiring undeliverable commands together.
The worker gets `hostLostAt` and `cleanupOutcome=unverified`. A live worker
without a prior failure or job result gets the reason “host unreachable;
worker lost”. Existing job results and failures survive, and GitHub runner
deregistration continues to retry.

### Runners that never took a job

A runner waiting for its first job counts as supply for a queued job, so a dead
host would hold that job back for the whole threshold. After 10 minutes, not
configurable, RunnerHub therefore stops counting such a runner if all of this
holds:

- its host has been unseen, and the control plane listening, for that long
- RunnerHub knows its container and has no record of a job for it
- GitHub reports it as offline and not busy
- GitHub then deletes its registration, or says that it no longer exists

If any of this fails or is unclear, the 2-hour rule above applies. After an
error or a timeout, RunnerHub asks again with increasing delays, up to 30
minutes. It does not ask again after GitHub refuses the deletion, or if it could
not save GitHub's answer, for example because it was killed at that moment: the
runner may have a job. Only seeing the runner online without a job lifts that.

One pass spends at most 20 seconds on this, so many runners can take several
passes. The runner that was due first goes first, and other runners are polled
as usual.

The worker moves to `cleanup_pending` and frees its pool slot. It keeps its
physical reservation. If the host returns, its container is deleted, and it
can't take a job because its registration is gone. If the host stays away, the
worker is quarantined at the threshold like any other. The audit event is
`unassigned_worker_released`.

### Time the control plane was not listening

A host counts as lost only when it has been unseen for the whole threshold
**and** the control plane has been listening for that long. RunnerHub records
every 30 seconds that it is listening. A gap of more than 5 minutes starts the
count again:

- the control plane was stopped, or its machine was suspended
- the clock changed by more than 5 minutes
- an older database was restored
- a version without this record ran in between, or this is the first start
  after upgrading from one

Shorter restarts don't affect the count. After a longer gap, hosts have the
full threshold to reconnect and keep their jobs, so a host that really died is
released that much later. To release it sooner, archive it with `force`.

For the same reason, a gap restarts the 10-minute limit for a host to report a
new worker, the wait for a finished job's container to be reported, and the 5
minutes before a silent host raises an alert.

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

Moving a worker into quarantine keeps its original reservation. Docker-in-Docker
still reserves CPU and memory for both containers unless they shared an
aggregate limit. A trusted Docker or TrueNAS worker with a tmpfs work directory
still uses no disk reservation. Tests cover transfer and reconnect with a
local store and simulated hosts, without live GitHub jobs or hardware.

Each host holds up to 256 entries. A full quarantine prevents scheduling on
that host and raises the critical `lost_cleanup_full` fleet alert. Additional
lost workers retain their reservations in `cleanup_pending` without sending
deletes. The reconciler moves them into quarantine as entries become available.

### Find quarantined workers

Open **Compute → Hosts**. On each affected host card, **Capacity held**
shows how much CPU, memory, disk and GPU capacity is reserved for lost
workers. Each entry shows the worker, provider, container or VM handle
if known, and when the worker was lost. Archived hosts show history only.

The API lists the same entries under `pendingLostCleanup` for each host.
To print one line per entry, run

```bash
curl -fsS -H "Authorization: Bearer $RUNNERHUB_API_KEY" "$RUNNERHUB_URL/api/v1/hosts" |
  jq -r '.[] | .id as $h | .name as $n | .pendingLostCleanup[]? |
    [$h, $n, .workerId, .providerId, .providerHandle, .lostAt] | @tsv'
```

**Left over from a control-plane outage.** Before the listening record existed,
starting the control plane after it had been down longer than the threshold
could mark every host lost at once, including healthy ones. The signs are:

- entries on several hosts, or on a host that is online, with a `lostAt` within
  a minute of the start
- `worker_host_lost` audit events that give an `unseen since` time close to when
  the control plane stopped

Upgrading doesn't clear these entries. The host was working all along, so its
runner may have finished or may still be running a job. Check the handle on the
host first, for example with `docker ps -a --no-trunc --filter id=HANDLE`. If the
container is still running a job, wait for it to finish. Remove what is left,
including a Docker-in-Docker sidecar, and then resolve each entry.

### Resolve a reservation

Check the worker on the machine first. A handle can now belong to something
else. Wait for any job to finish and remove only the worker's own resources.

In **Compute → Hosts**, an administrator can then select **Release** next
to that worker. Enter a note for the audit log, confirm that the worker and
its resources are gone and select **Release capacity**. This lets new jobs
use the space. It does not stop or delete anything on the host.

The dashboard flow was tested with simulated hosts and API responses,
without live GitHub jobs or hardware.

To do the same through the API, an administrator can call
`POST /api/v1/hosts/{id}/lost-cleanup/{workerId}/resolve` with a cleanup note.

```json
{"providerId":"proxmox","providerHandle":"104","note":"Verified the VM was removed"}
```

```bash
curl -fsS -X POST -H "Authorization: Bearer $RUNNERHUB_API_KEY" -H 'Content-Type: application/json' \
  -d '{"providerId":"docker","providerHandle":"HANDLE","note":"Verified the container was removed"}' \
  "$RUNNERHUB_URL/api/v1/hosts/HOST_ID/lost-cleanup/WORKER_ID/resolve"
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
