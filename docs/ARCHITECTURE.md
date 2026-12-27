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

Docker on Linux is the default provider. The TrueNAS, Proxmox, Firecracker and process providers implement the same contract. Some capabilities are limited to particular providers, and the scheduler checks for that.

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

Set `RUNNERHUB_MACHINE_FINGERPRINT_DISABLED=true` to report nothing. The control plane keeps at most one hash per source and never returns hashes from its API; clients see only derived findings. The evidence is agent-reported and unverified. Live (online or draining) hosts that share a fingerprint form a group; if any source has more than one hash anywhere in the group (for example a bridge host linking two hosts with different DMI UUIDs), the whole group is ambiguous and is not reported. If the group spans more than one placement domain, the control plane raises the `shared_machine_placement_domain` fleet alert and adds `sharedMachine` to `GET /api/v1/hosts`. Without fingerprints, the Compute page still points out two agents with different providers and separate domains that report the same CPU, RAM and GPUs and free disk within 1%; that is only a hint. It is not shown when both agents have a configured domain, or when a fingerprint source that both report disagrees (`separateMachineHostIds` in `GET /api/v1/hosts`, host IDs only). Never give separate machines one domain: the scheduler would then use only one machine's capacity. Nothing changes until an admin calls `POST /api/v1/hosts/shared-machines/{group}/placement-domain` (body `{}` for the suggested ID, or `{"placementDomainId":"..."}`), or uses the Compute panel button. The suggested ID reuses a member's explicit domain only when no host outside the group uses it; otherwise it is derived from the group's host IDs, skipping any ID another host uses, so separate groups never get the same suggestion. The call runs as one store write transaction: it re-reads hosts (with stored fingerprints) and live workers, re-derives the group from its ID (404 if it no longer exists), refuses (409) any domain used by a host outside the group or any move that would leave a domain still shared with outside hosts holding workers or reservations, and then moves all members or none. Enrollments, heartbeats and reservations commit entirely before (and are seen) or after (and are accounted under the new domains). Omit `placementDomainId` to let the server choose the suggestion inside the transaction. Heartbeats never change a stored placement domain; only host PATCH and this action do. Also set `RUNNERHUB_PLACEMENT_DOMAIN_ID` on each agent so the domain survives re-enrollment. A cloned VM image can share `/etc/machine-id`; regenerate it instead of grouping.

## Host availability schedules and maintenance windows

An operator can restrict when a host takes new work, on the Hosts page (**Capacity and scheduling settings**) or through the API. A host with neither setting is always available.

```
PUT /api/v1/hosts/{id}/availability-schedule
{"timeZone":"Europe/Berlin","windows":[{"days":["mon","tue","wed","thu","fri"],"start":"22:00","end":"06:00"}]}

PUT /api/v1/hosts/{id}/maintenance-window
{"start":"2027-01-09T20:00:00Z","end":"2027-01-09T23:00:00Z","reason":"Replace a disk"}
```

`DELETE` on the same path removes the setting. A host has at most one maintenance window; saving another replaces it, and it takes precedence over the schedule.

- Schedule times are wall-clock times in the given IANA time zone. An `end` before `start` is on the next day, and `24:00` is midnight at the end of the day. Windows may touch but not overlap.
- When clocks go forward, a skipped time counts as the moment of the change; a window that lies entirely in the skipped hour does not open that day. When clocks go back, a repeated time counts at its first occurrence, so a window across the change lasts an hour longer. For example, when clocks move from midnight back to 23:00, a `23:30-24:00` window lasts 90 minutes.
- When a host becomes unavailable, running jobs finish and no worker, including a warm one, is created there. The controller names the idle runners on that host, and the listener removes them once they are not needed for assigned jobs; warm runners on other hosts stay, and the reserve is rebuilt on hosts that are available. A job that GitHub assigns to an idle runner before it is retired still runs.
- If GitHub says that an idle runner is already gone, it may just have run a job. The listener stops counting it as capacity, but reports it as removed while idle only after a poll found no waiting message, or after a minute of polling on a busy pool. If the job's completion arrives even later, it replaces the `idle-removed` result once the pool, runner, repository, workflow, run and job have been checked.
- The control plane also asks GitHub for the runner of each worker that has no started job. If the runner is gone, the worker gets 5 more minutes, so that the listener can handle the messages about a job that has just ended. After that the worker fails with "exact GitHub runner registration disappeared", whether or not the listener is running. RunnerHub asks about a ready worker every 2 minutes and about a busy one every 5, so the whole wait can take 7 or 10 minutes. After the first "not found" RunnerHub asks again within about 15 seconds, so that one wrong answer doesn't matter, and then once more at the end of the wait. If GitHub doesn't answer, it asks less and less often, but at least every 5 minutes, or once a rate limit ends. Three answers don't prove that the runner was gone all the time in between. The wait ends at once if the host reports that the container has stopped. If the job's completion arrives later, it replaces that failure.
- The listener reports when it handled GitHub's started message, not when the job started. If that is after the job's end, or the message never came, RunnerHub uses GitHub's own start time if it has read it. Otherwise it estimates the start: the latest of the times the worker was created, the job was queued, GitHub assigned the job, and the runner registered, leaving out any that are not before the job's end. The worker then has `startedAtEstimated` set, and the job timeline says so. A job that failed or was cancelled without a recorded start gets no estimate, because it may never have run; it is then missing from runtime figures. The exception is a job that replaces an `idle-removed` result. A start that was handled late, but still before the job's end, is not marked: its queue time is too long and its runtime too short by the delay. An estimate is the earliest possible start, so runtimes, CI efficiency and automatic sizing use it, but queue times and the critical path leave the job out.
- Job events carry GitHub's runner ID. Events are matched by pool and runner name, because GitHub does not promise that this ID equals the one from the registration. If it differs, RunnerHub adds a `github_runner_id_mismatch` audit entry, at most one an hour for each pool. Only an `idle-removed` result is never replaced by a completion with another ID. Older listeners don't send the ID.
- The host stays `online` and raises no alert. If it goes offline during its maintenance window, the offline alert waits until the window ends; a weekly schedule does not hold that alert back. Backdating a new or existing window leaves earlier outages visible. Extending an active window or editing its reason keeps planned downtime covered. Its free capacity is left out of the capacity advertised to GitHub. Pool health and placement errors give the schedule or maintenance window as the reason, and `GET /api/v1/hosts` adds `unavailable` with `kind`, `reason` and `until`.

Runner profiles can be saved while their only matching host is closed; the response then has a `notice`. The setting applies to one agent: another agent on the same machine keeps taking work.

The store evaluates both settings each time it reads a host; the result is never saved.

## Wake-on-LAN

An admin records a host's MAC address and the host whose agent wakes it. An operator can then wake the host while it is offline, and with `autoWake` queued jobs can too. See [Waking a sleeping host](SELF_HOSTING.md#waking-a-sleeping-host) for the setup.

```
PUT /api/v1/hosts/{id}/wake-settings
{"mac":"00:11:22:aa:bb:cc","viaHostId":"<host-id>","autoWake":false}

DELETE /api/v1/hosts/{id}/wake-settings

POST /api/v1/hosts/{id}/wake
```

- The wake request queues a `wake-host` command for the sending agent and answers `202`. The command carries only the MAC address. The agent sends a fixed magic packet to UDP port 9 on the broadcast addresses of its own interfaces, so the control plane cannot use it to send anything else.
- `wakeAttempt` on the host holds the latest request, and `GET /api/v1/hosts` adds `wakeState` (`waking` or `failed`). The host's next heartbeat clears both. An error from the agent, including an agent too old to know the command, fails the attempt at once.
- The command does not wait for creates or deletes on the sending host: agents receive and run it alongside them, like an inspection.
- An agent that collects the command more than two minutes late does not get it, so a host is not woken long after the request.

Automatic wake is experimental and runs in the control plane, apart from admission:

- GitHub only assigns jobs up to the capacity a pool advertises, and a sleeping host is never part of it. A listener's target therefore misses most jobs that wait for a sleeping host. The listener also reports GitHub's `totalAvailableJobs` in its status, as `jobs.available` with `jobs.ageSeconds`, the time since GitHub last answered its poll. GitHub sends statistics only with a message, so an empty poll confirms the last ones.
- A pool needs more workers if there are more available jobs than runners without one, or if its target exceeds its workers, and no awake host fits the next worker. Runners on an offline host that never had a job don't count as supply. Admission still counts them towards the pool's limit and the host's resources, so the planner does too: such a runner serves one job if its own host is woken, and otherwise only takes up room. Without a count from the last 3 minutes and a ready listener, the need is unknown and nothing is woken. An older listener never sends the count. A listener whose report is refused with `400`, as an older control plane does with the unknown field, repeats it without `jobs`.
- It is not verified against GitHub that a scale set with a capacity of 0 gets a message when a job becomes available, or that such a job is in the count. It is also unknown whether an empty poll really confirms the last count: if GitHub sends no message when an available job is cancelled, the old count stays current. The host is then woken for nothing, and the cooldown and the limit of 3 attempts contain it. GitHub's documentation doesn't say.
- A planner places the missing workers on sleeping hosts with the scheduler's own rules, treating their last report as current. It fills hosts that are already waking before it picks another. The plan reserves nothing, and nothing in it reaches admission or the advertised capacity.
- An automatic wake uses the same attempt, command, timeout and alert as a manual one. The host's conditions are checked again when the attempt is stored. `wakeAttempt.reason` says why, and `wakeAttempt.autoAttempts` counts automatic attempts. When the host reports in, `lastAutoWake` takes over the reason and, as `attempts`, the count. The count is reset when a worker on the host first shows that a job started, from a scale event or the reconciler's poll, or when the wake settings are saved. Placing a worker or waking the host by hand is not enough. A host that is offline with a count above 0 woke for nothing. The cooldown and the limit therefore survive a restart.
- `wokeAt` is when a host last reported in after a wake request. The [stuck-job watchdog](STUCK_JOB_RETRIES.md) doesn't call a job stuck for 10 minutes after that if its pool has room only because of the host.
- The outcome appears as the pool's [wait reason](ADMISSION_FAIRNESS.md#reading-admission-diagnostics).

## Idle sleep

An admin can let RunnerHub suspend an idle host. This is experimental and untried on real hardware. See [Putting idle hosts to sleep](SELF_HOSTING.md#putting-idle-hosts-to-sleep) for the setup, the conditions and the limits.

```
PUT /api/v1/hosts/{id}/idle-sleep
{"afterMinutes":30}

DELETE /api/v1/hosts/{id}/idle-sleep
```

`PUT` answers `409` with the reason unless the agent allows it, automatic wake is on and the wake is verified.

- **Two permissions.** The agent reports the system tag `agent.idle-sleep`: `allowed`, or why it can't. It is missing unless the agent was started with `RUNNERHUB_ALLOW_IDLE_SLEEP=true`, and such an agent refuses the command.
- **Verification.** `wakeVerified` on the host has the time, sender and MAC address of the last wake that worked: the host was offline and had been silent for at least 30 seconds, the sending agent confirmed the packet, a heartbeat arrived before the deadline, and the machine had slept. For the last point, heartbeats carry `machineClock`: a digest of the kernel's boot ID, and how long the machine has been suspended in total (`CLOCK_BOOTTIME` minus `CLOCK_MONOTONIC`). Since the last heartbeat before the wake, the suspended time must have grown by at least 10 seconds and the boot ID must be the same: a restart proves nothing about waking from sleep. An agent that just started sends it with its second heartbeat. A wake that fails or is late removes the verification, and so do a new MAC address, a new sender, and fingerprints of another machine. A failed or late wake also turns `idleSleep` off and sets `idleSleepStoppedAt` and `idleSleepStoppedReason`.
- **Request.** `sleep` on the host holds the request. While it exists and the host isn't offline, `unavailable` has the kind `sleep` and no work is placed. RunnerHub sets it under the same lock as worker admission, checks every condition again, and then queues a `sleep-host` command.
- **Permission.** The agent looks for workers and answers. Its OK is a question: RunnerHub checks every condition again under the lock, records `sleep.acceptedAt`, and only then answers `2xx`. The agent asks once, waits up to 10 seconds, and suspends only after a `2xx` and another look for workers, and only if at most 30 seconds have passed by the wall clock since it asked. A refusal, an error, a timeout or an older control plane leaves it awake. A second answer to the same command is always refused.
- **End.** The first heartbeat after the host was offline ends the request. So does a heartbeat 90 seconds after the permission, if the host stayed awake. A request without an answer ends after a minute, at the next check. `sleepEnded` has the time, from which the host must be idle for the whole time again, and the number of `failures` in a row: the agent refused or didn't answer, or the host stayed awake. From the second one on, each doubles the idle time, up to 24 hours. Work that arrives in between is not a failure.
- **Coming back.** The permission also starts a period of 30 days in which the host's last credential stays good for one heartbeat, although it has expired; see [Security](SECURITY.md#idle-sleep). Other requests with it get `503` until that heartbeat has fetched a new one.
- **State.** `state` stays `offline` for a sleeping host, so nothing else treats it as a new state. `GET /api/v1/hosts` adds `sleepState` (`going_to_sleep` or `sleeping`) and `idleSleepNote`. While the permission stands, draining the host, changing its state and updating its agent answer `409`, because only an offline host can be woken.
- **Suspend.** The agent runs `systemctl --check-inhibitors=yes suspend`, after systemd-logind's `CanSuspend` said yes. The command carries nothing the control plane could choose.

How long a host has been idle is kept in memory, so a control plane restart starts the time over.

## Security decisions for MVP

- Private/trusted repositories only.
- Ephemeral workers by default.
- Control-plane HTTP binds to loopback by default.
- No automatic Docker socket mount.
- No long-lived GitHub credential in a worker.
- No claim that containers isolate hostile workflow code.
- Public/untrusted workflows require a future VM/microVM isolation mode.

## Implementation status

See the [README](../README.md#implemented) for what is implemented and what is experimental.
