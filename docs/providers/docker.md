# Docker provider

For a first install, follow the [self-hosting guide](../SELF_HOSTING.md). The Docker agent needs the host Docker socket, so only run jobs from trusted private repositories. Use `runs-on: runnerhub` for ordinary jobs. For Docker builds, service containers or container actions, [enable a publisher runner](../SELF_HOSTING.md#jobs-that-need-docker).

If Docker reports that a process in the runner container ran out of memory, RunnerHub records that, even if the runner itself finished normally. A job that GitHub reports as passed still counts as passed. If the job failed, check its memory use or raise the pool's memory limit.

## `container-trusted` — default

This is the default and preferred mode when workflows do not require Docker container actions, service containers, or `container:` jobs.

It uses exact container IDs, an image allowlist, resource limits, a tmpfs work directory, `no-new-privileges`, no published ports, and **no Docker socket inside the workflow runner**. JIT configuration is stored under a host-private `0700` worker directory. Before the worker starts, RunnerHub explicitly assigns the JIT file to the official runner identity (`1001:1001`) and makes it owner-read-only (`0400`) instead of relying on file-creation mode bits surviving host ACL inheritance. This is required on TrueNAS/ZFS datasets where inherited ACLs can narrow a requested mode such as `0444` to `0440`. The file is still bind-mounted read-only and `run.sh --jitconfig` consumes it inside the isolated worker container.

The pool's `diskBytes` value is the **maximum tmpfs workdir size** in this mode. It is not charged against host filesystem capacity by the scheduler because Docker backs tmpfs with memory/swap and the runner container's memory cgroup remains the hard memory envelope. Disk-backed isolation modes continue to reserve host disk normally.

Because the workflow runner has no Docker daemon, shell, JavaScript, and composite actions work but GitHub workflow features that require Docker do not.

## `container-dind` — explicit trusted-workload opt-in

GitHub self-hosted runners need Docker for Docker container actions, service containers, and containerized jobs. RunnerHub supports those features without mounting the TrueNAS/host Docker socket into workflow jobs by creating a **private Docker-in-Docker sidecar for each worker**.

For the **release bundle**, [enable publisher runners](#publisher-runners) and use `runs-on: runnerhub-publisher`. The standard runner keeps its original isolation.

For the **single-repository source setup** only, set both values in `deploy/docker/.env` before running `bash scripts/start-docker.sh` to give the standard pool Docker access.

```dotenv
RUNNERHUB_POOL_ISOLATION=container-dind
RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true
```

Both settings are required. The control plane rejects a DinD pool when privileged workers are disabled, and the Docker agent independently refuses and does not advertise `container-dind` unless the same privileged-worker flag is enabled on that host. This keeps a misconfigured control plane from silently turning a default Docker host into a privileged execution host.

The private DinD daemon is started with Google's documented `mirror.gcr.io` Docker Hub cache as a registry mirror. Cached public Docker Hub pulls avoid Docker Hub pull-rate quota, while uncached images can fall back to Docker Hub.

A host can also run its own cache in front of `mirror.gcr.io`; see [Local registry mirror](#local-registry-mirror).

For every DinD worker, RunnerHub creates:

- the normal ephemeral Actions runner container;
- a separate `docker:29.8.1-dind@sha256:3f3c01aaaebf7cce837356b688b7c059a4749f10bd7660dec7c58fc454a283f0` sidecar dedicated to that worker;
- a private shared Unix-socket directory exposed to the runner as `DOCKER_HOST=unix:///var/run/docker.sock`;
- shared work and runner-externals paths so the inner Docker daemon can launch GitHub container actions correctly;
- a shared **runner network namespace** (`--network container:<runner-id>`) so service-container ports published by the inner Docker daemon are reachable from normal runner steps at the expected host-style addresses.

The host's `/var/run/docker.sock` is still **not** mounted into the workflow runner or into nested workload containers.

The sidecar is labeled with the exact RunnerHub worker/pool identity and its parent runner container ID. RunnerHub can therefore recover the sidecar for inspection/cleanup even if local worker-state files are missing. Because the DinD sidecar joins the runner's network namespace, cleanup stops/removes the sidecar **before** the runner container that owns that namespace.

The runner container leaves out `no-new-privileges`, so that steps such as `sudo apt-get install` work. A job that controls the privileged daemon gains nothing from it. If the machine's own Docker settings turn on `no-new-privileges` for every container (in `daemon.json`), `sudo` stays blocked.

The DinD sidecar itself uses Docker `--privileged`. Docker treats privileged containers as highly elevated, so this is a materially weaker host-isolation boundary than `container-trusted`; it is not equivalent to a VM or microVM sandbox.

The infrastructure image is configurable:

```dotenv
RUNNERHUB_DIND_IMAGE=docker:29.8.1-dind@sha256:3f3c01aaaebf7cce837356b688b7c059a4749f10bd7660dec7c58fc454a283f0
```

For reproducible installations, pin this to a tested Docker DinD version/digest rather than relying indefinitely on the moving tag.

### Local registry mirror

Off by default. With it on, the agent runs one pull-through cache of Docker Hub on the host, so DinD workers pull a given image over the internet once instead of once per job.

```dotenv
RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true          # required: only DinD workers use the mirror
RUNNERHUB_DOCKER_REGISTRY_MIRROR=true
RUNNERHUB_DOCKER_REGISTRY_MIRROR_MAX_GIB=20      # default
# RUNNERHUB_DOCKER_REGISTRY_MIRROR_IMAGE=registry:3.1.5@sha256:...   # optional override, must be digest-pinned
```

**Who benefits.** Docker Hub images pulled by a DinD worker's private daemon: `services:`, `container:`, Docker actions, `docker pull` and `docker build` base images. Nothing else can use it:

- `container-trusted` workers have no Docker daemon, so they pull no images.
- Workers with a bridge of their own cannot reach it: those with the [`internet-only`](#network-profiles) profile, and all workers when [jobs are isolated from each other](#isolating-jobs-from-each-other). They use `mirror.gcr.io`, then Docker Hub.
- The agent's own pulls go through the host's Docker daemon, whose mirrors are set in the host's `daemon.json`. RunnerHub does not change that file. The default runner image is on `ghcr.io`, which Docker's mirror setting does not cover, and it is pinned by digest, so it is downloaded once per host anyway.
- Images from `ghcr.io`, `quay.io` and other registries are pulled directly, as before.

These pulls happen while a job runs. Expect shorter jobs, not a shorter queue-to-start time.

**Fallback.** When a worker starts, the agent checks that the mirror is running and healthy. If not, the worker starts exactly as it would with the feature off. A worker that has the mirror tries it first, then `mirror.gcr.io`, then Docker Hub, so losing the mirror mid-job slows pulls but does not fail them. If the mirror container is removed while a worker is running, each request to its old address waits about 3 seconds first; in a test, pulling a small image took about a minute.

**What the agent creates.** A container and a volume, both named `runnerhub-registry-mirror-<id>` and labeled `io.runnerhub.role=registry-mirror`, plus `registry-mirror/` in the agent's state directory. The agent checks them about once a minute, adopts a running mirror after a restart, and starts a stopped one again. If the mirror stays broken, the agent restarts it in place, then also empties its cache, then replaces the container; after that it waits an hour before trying again. It also replaces a container that cannot start or whose configuration is out of date, which keeps the cache unless too little disk is free. It never touches a container or volume with that name that lacks its labels. Setting the variable back to `false` and restarting the agent removes all three.

**Size limit.** Images expire a week after they were cached, even if they are still used. The agent empties the whole cache when it passes the limit, or when less than 10 GiB is free on its disk. After that, or after an agent restart, new workers get the mirror only once 15 GiB is free. With less than 15 GiB free, the agent does not start the mirror; it deletes any old cache and checks again every 10 minutes. If the cache size or free space cannot be measured, new workers start without the mirror. The checks run once a minute while the agent is running, so a burst of pulls can go past them for a moment. The scheduler does not reserve disk for the cache.

**Exposure.** No host port is published. The mirror listens only on Docker's default bridge, where other containers on that bridge can also reach it. It is read-only for them and holds no Docker Hub credentials, so it only ever contains public images; private images skip it and are pulled from Docker Hub with the job's own login. Those containers can also list which images are cached. It runs without privileges or capabilities, with a read-only root filesystem and with CPU, memory and process limits. Connections use TLS, because containers on one bridge can spoof each other's addresses and could otherwise feed images to another job. The certificate authority that workers trust is limited to the mirror's name, and its key is discarded after use. Each worker gets its own copy of that certificate, because a privileged DinD job can write to files mounted into it. If the bridge blocks traffic between containers (`icc=false`), the mirror stays off.

**Status.** The host tag `docker.registry-mirror` is `healthy`, `starting`, `low-disk-space` or `unavailable`; the agent log has the reason. The Docker resource audit reports the same status, the container state, cache size and limit under `registryMirror`, and flags a mirror container or volume that is still there after being turned off.

The trust rules for caches that hold job output are in [Job cache trust model](../JOB_CACHE_TRUST_MODEL.md).

### Aggregate DinD resource budgets

For `container-dind` workers, `RunnerPool.Resources` is the intended **total logical-worker CPU/RAM budget** when the Docker host passes RunnerHub's aggregate-cgroup capability probe.

On a verified cgroup-v2 host using Docker's `systemd` or `cgroupfs` driver, RunnerHub:

- creates a bounded parent cgroup or transient systemd slice for the logical worker, limiting CPU, memory and swap (swap is capped at the memory limit, matching Docker's per-container default; an unbounded swap limit fails verification);
- launches both the Actions runner and privileged DinD sidecar with the same Docker `--cgroup-parent`;
- verifies both outer containers use that parent;
- launches a disposable nested container through the private DinD daemon during capability probing and requires it to remain below the bounded hierarchy (the sidecar, whose PID namespace contains the nested container, reports that container's actual cgroup and its inode; the agent requires the same cgroup, matched by inode, below the bounded parent in the host hierarchy. Namespace-relative paths can climb out with `/../`, so they are never trusted on their own);
- samples aggregate CPU/RAM, memory peak, and cgroup OOM evidence from the logical-worker parent;
- reserves one configured CPU/RAM envelope in scheduler capacity.

For example, a publisher configured for 2.5 CPU and 8 GiB reserves 2.5 CPU / 8 GiB for one active verified worker and 5 CPU / 16 GiB for two active verified workers.

When the probe fails, the Docker agent publishes a sanitized `docker.aggregate-fallback-reason` system tag. The dashboard shows it beside `legacy x2` after the agent reports its capabilities. A parent creation failure includes the failing stage and, when available, the cgroup control filename and kernel errno. For example, `parent_creation_failed (enable root controllers cgroup.subtree_control: errno 30, read-only file system)` identifies the controller write before the first worker cgroup is created.

The capability is fail-closed. If RunnerHub cannot prove the supported cgroup-v2 hierarchy, cannot create/read the bounded parent, or cannot verify nested-container containment, the host does **not** advertise aggregate resource groups. DinD remains available there, but the scheduler keeps the legacy conservative two-envelope reservation. If an aggregate-marked running worker later loses access to its aggregate cgroup, RunnerHub fails that worker rather than silently falling back to unverified x1 accounting.

Historical/fallback DinD jobs used independent per-container envelopes. RunnerHub therefore excludes those samples from the new DinD resource-learning cohort instead of attempting to reinterpret them as total-worker measurements.

The Docker agent is trusted/root-equivalent infrastructure because it controls the host Docker socket. **Image-based deployments do not grant host-cgroup administration by default.** On `cgroupfs`-driver hosts an agent that cannot write the host hierarchy can opt in with `RUNNERHUB_DOCKER_BUDGET_CONTAINER=true`, so that Docker creates the bounded parent through a per-worker budget container (see below). The opt-in is off by default. An agent that is explicitly given a writable host cgroup-v2 hierarchy at `RUNNERHUB_CGROUP_ROOT`, the host cgroup namespace and the required host-cgroup privileges manages `/runnerhub/worker-*` itself instead. On `systemd`-driver hosts only a read-only host cgroup view is needed (see below). Without that setup, the probe must fail and the scheduler must keep the conservative two-envelope reservation. Do not enable a writable host-cgroup mount or `SYS_ADMIN` solely to make dashboard reservations look smaller; evaluate the added host privilege and verify the containment probe first. Workflow containers do not receive the host Docker socket or host cgroup mount.

#### Systemd-driver hosts

When Docker uses the `systemd` cgroup driver, the agent never writes cgroup files itself: a short-lived helper container chroots into the host root and runs `systemd-run` / `systemctl`, and PID 1 creates and limits the per-worker slice. The helper runs with `--pid host`: `systemctl`/`systemd-run` validate the private-bus peer with `SO_PEERCRED`, and from a private PID namespace PID 1 is invisible, so the call fails with `Failed to connect to system scope bus via local transport: No data available`, which surfaces as `parent_creation_failed (create systemd slice)`. Sharing the host PID namespace also lets this short-lived, network-less helper see host processes and signal them through Docker's default `CAP_KILL`; the trusted agent already holds equivalent host authority through the Docker socket and the helper's chroot into the host root.

The agent still has to *read* the slice (`cpu.max`, `memory.max`, `memory.current`, `cpu.stat`, `memory.events`). With Docker's default private cgroup namespace it only sees its own subtree, so the probe then fails at `locate systemd slice`. On systemd hosts the minimum extra agent configuration is the host cgroup namespace with Docker's default **read-only** `/sys/fs/cgroup` mount (`cgroup: host` in Compose, `--cgroupns=host` for `docker run`); no writable cgroup mount or `SYS_ADMIN` is needed. Treat this as the explicit opt-in described above and verify the containment probe before relying on x1 accounting. A successful probe shows up as the `feature.aggregateResourceGroups` host feature and the `docker.aggregate-fallback-reason` tag disappears. The standalone agent updater preserves this configuration (host cgroup namespace, no added capabilities, no extra cgroup mount) when it recreates the agent.

#### Cgroupfs-driver hosts: budget containers

The stock TrueNAS Compose agent gets the Docker socket and a private, read-only cgroup namespace (Docker's default for an unprivileged container). It cannot create `/runnerhub/worker-*`; the first write fails with `parent_creation_failed (enable root controllers cgroup.subtree_control: errno 30, read-only file system)`.

**Budget containers are an explicit opt-in.** Set `RUNNERHUB_DOCKER_BUDGET_CONTAINER=true` in the agent's environment. When the variable is unset or false, the agent behaves as before budget containers existed: it starts no budget container and keeps legacy x2 accounting with the host-cgroup fallback reason above. Enable it on a host only after recording the security decision and completing the acceptance checklist below on that host.

With the opt-in set, the probe lets the Docker daemon, which already owns the host hierarchy, create the bounded parent instead:

1. A per-worker **budget container** (`runnerhub-<worker>-budget`, label `io.runnerhub.role=budget`) is started from the pinned DinD image with `--cgroup-parent /runnerhub`, the worker's `--cpus` and `--memory`, `--network none`, `--read-only`, no mounts and `--oom-score-adj -1000`. Docker writes `cpu.max`, `memory.max` and `memory.swap.max` (equal to the memory limit, Docker's default) on its cgroup `/runnerhub/<budget container ID>`.
2. Its only process moves itself into a `keeper` child cgroup, enables all available controllers in `cgroup.subtree_control` and sets `memory.oom.group=1`. Cgroup v2's no-internal-processes rule requires the limited cgroup to hold no processes before other cgroups can nest below it with controllers; the `docker:dind` entrypoint does the same inside every DinD sidecar. Writing its own cgroup namespace root needs Docker's writable cgroup mount, which Docker gives only to `--privileged` containers. The budget container is the only extra privileged container, and it has no network, no mounts and runs nothing but `sleep`.
3. The runner and DinD sidecar are started with `--cgroup-parent /runnerhub/<budget container ID>`. The sidecar also gets an explicit `--cgroupns private`, never the daemon default, so its writable cgroup view and its nested containers stay below the budget cgroup. The kernel charges them and everything nested in the sidecar to, and caps them at, the budget container's limits. Each keeps its own per-container ceiling as a defensive bound.
4. The agent reads the limits, usage and OOM counters with `docker exec` into the budget container, whose `/sys/fs/cgroup` is exactly the bounded parent. Before starting the runner it requires `cpu.max`, `memory.max` and `memory.swap.max` to be bounded by the requested envelope. After starting both containers it requires their cgroups to be populated directly below the budget cgroup. The capability probe additionally requires the nested sleeper's cgroup, matched by inode, to be `<sidecar ID>/<nested path>` below the budget cgroup.
5. Deletion removes the sidecar, then the runner, then the budget container. Removing the budget container first would leave its still-limited cgroup directory behind until its children exit. Once started, the budget container is addressed only by the container ID recorded in the worker's marker, for every exec, inspect and removal; a different container that later takes the name never stands in for it. It is removed only after `docker inspect` confirms its `io.runnerhub.role=budget` and `io.runnerhub.worker` labels; a missing or foreign container is left alone. If removal fails, Delete returns an error and keeps the worker's local state for the retry. For a runner ID handle on a `cgroupfs` host, Delete can look up `runnerhub-<worker>-budget` by name when the worker marker is missing. With the opt-in off and no budget marker, Delete skips writing the handle-to-worker mapping and treats the lookup as best effort. It logs lookup errors and continues. It takes the worker ID from the sidecar's label when the runner and local state are gone. The Docker resource audit reports running budget containers without a live runner, ignoring ones younger than 10 minutes, as `orphanBudgetContainers`.

The agent needs no writable cgroup mount, no `SYS_ADMIN`, no host cgroup namespace and no Compose change. Workflow processes cannot see or change the budget cgroup's limit files: the sidecar's cgroup namespace root is one level below it. Like the rest of `container-dind`, this is a resource budget for trusted workloads, not a sandbox. A privileged DinD sidecar can already escape to the host.

After an agent crash, a replayed Create can reuse the running budget container with the recorded ID and ownership labels, along with the existing runner and sidecar. Before an ID has been recorded, the pending marker allows recovery by name and ownership labels. If the recorded keeper is missing or stopped, or if verification fails, the agent reports a failed Create with a deterministic cleanup handle and preserves the containers and marker for Delete. The controller queues Delete before acknowledging the failed Create. Delete uses the worker identity to find the owned runner and sidecar and uses the marker to release the keeper. A same-named replacement for a recorded keeper is left alone.

On an aggregate OOM the group kill stops the runner, the sidecar and nested containers while the keeper survives, so the worker fails with OOM evidence. Usage is telemetry, so a failed budget read never fails a running worker by itself. Inspect checks the runner's state before treating a failed budget read as lost containment:

- If the runner is not running, for example after a Docker daemon restart stopped all three containers, the runner's exit status decides the outcome and the host keeps advertising aggregate groups.
- If Docker confirms the budget container is missing, stopped or not RunnerHub's, Inspect re-checks the runner. Only if the runner is still running does the worker fail, and the host stops advertising aggregate groups until the agent restarts.
- Otherwise, including when Docker cannot answer, the limits are presumed in force. Inspect reports the worker as running with usage marked unavailable ("aggregate usage sample unavailable, retrying"). After 5 minutes of failed reads the detail becomes degraded ("aggregate usage unavailable for over 5m, budget container limits still enforced"); the worker is still not failed.

Every budget `docker exec` times out after 15 seconds and each removal after 1 minute. A verified host shows `feature.aggregateResourceGroups` and the `docker.aggregate-mode=budget-container` tag. When both modes fail, the fallback reason lists both, for example `parent_creation_failed (...); budget_container_failed (delegate budget controllers)`.

An even split of the envelope between the runner and the sidecar, with no shared parent, was rejected. It would make the 1x reservation honest only by halving the CPU and memory that a Docker build in the sidecar or the runner's own steps can use, and it would OOM jobs that previously fit.

#### Diagnosing agent-managed `cgroupfs` parents

The probe first reads `cgroup.controllers` in the agent's namespace and tries to enable `cpu` and `memory` in `cgroup.subtree_control` before creating `/runnerhub/worker-*`. These cgroup file operations run directly in the agent's mount and cgroup namespaces; the Docker socket only gives the agent access to Docker API operations. [Docker's default OCI mounts](https://github.com/moby/moby/blob/master/daemon/pkg/oci/defaults.go)

Collect the deployed agent revision, namespace mode, explicit mounts and daemon settings with `scripts/collect-host-evidence.sh OUTPUT_DIRECTORY EXACT_AGENT_CONTAINER_NAME` on the physical host. Compare the cgroup mount and mount root visible to the agent in `/proc/self/mountinfo` with the daemon's host hierarchy. Use the detailed fallback from a fresh agent process to identify the failing operation. The older `parent_creation_failed` tag alone leaves the following cases unresolved.

- **`EROFS` (read-only file system), `EACCES` or `EPERM`.** Expected for the stock agent; the opt-in budget-container mode above applies. If it is enabled and also fails, its `budget_container_failed (<stage>)` suffix names the stage. Otherwise check the agent's cgroup mount, host namespace alignment and permissions. An approved agent-managed `cgroupfs` deployment needs a trusted agent with permission to enable controllers at `RUNNERHUB_CGROUP_ROOT` and manage its `runnerhub` subtree. That subtree must resolve to the same host `/runnerhub` passed to Docker as part of `--cgroup-parent`.
- **`EBUSY` on `cgroup.subtree_control`.** Check the target's `cgroup.procs`. A non-root domain cgroup needs an empty `cgroup.procs` before it can distribute domain controllers. Place the agent and other processes in separate leaf groups through the host's cgroup manager. The agent's private namespace root can correspond to a populated, non-root host cgroup.
- **Missing CPU or memory controllers.** Check `cgroup.controllers` and ancestor `cgroup.subtree_control` files. The host's cgroup manager must distribute both controllers down to the RunnerHub parent. [Linux cgroup v2 controller rules](https://docs.kernel.org/admin-guide/cgroup-v2.html#controlling-controllers)

Keep legacy x2 admission until a staging setup verifies the shared CPU and memory limit for the runner, DinD sidecar and nested workloads through load, cancellation, restart and cleanup. For budget containers this was exercised against a `cgroupfs` Docker 29 daemon from an agent with a read-only private cgroup namespace: the probe advertised the feature, four busy loops split across the runner and a nested container used 996 mCPU of a 1 CPU budget, a memory overrun triggered a group OOM kill with memory peaking at the 512 MiB budget and the keeper surviving, and deletion left no containers or cgroup directories. That run did not cover the TrueNAS daemon itself, real jobs, cancellation or daemon restart.

Budget-container acceptance checklist, per host, before setting `RUNNERHUB_DOCKER_BUDGET_CONTAINER=true` in production:

- [ ] The security decision accepting one extra privileged, network-less budget container per DinD worker is recorded.
- [ ] Read-only evidence is captured with `scripts/collect-host-evidence.sh`: cgroup v2, the `cgroupfs` driver, the daemon's `cgroup-parent` and `default-cgroupns-mode`, no rootless mode or userns-remap, and the deployed agent image digest.
- [ ] In staging with the opt-in set, the dashboard shows `aggregate (budget container)` and no `docker.aggregate-fallback-reason`.
- [ ] CPU pressure split across the runner and nested containers stays at the single configured CPU budget.
- [ ] A memory overrun produces a group OOM at the memory budget; the worker fails with OOM evidence and the budget container survives until Delete.
- [ ] A real Docker build, service containers and a private-repository job succeed under the shared budget.
- [ ] Cancelling a job, then restarting the agent and the Docker daemon, leaves no failed-closed flapping to x2 and no running `runnerhub-*-budget` containers or `/runnerhub/<id>` cgroup directories after cleanup. The resource audit's `orphanBudgetContainers` is 0.
- [ ] Rollback is tested: unsetting the variable and restarting the agent returns the host to legacy x2 with the host-cgroup reason.

DinD work and daemon storage remain bind-backed and are reserved against host disk capacity; hard aggregate per-worker disk quotas are not part of this CPU/RAM change. This remains a trusted-workload compatibility mode, not an untrusted-code sandbox.

## Network profiles

Each Docker pool has a network profile. An admin sets it as **Network access** on the pool, publisher or runner-profile form in the dashboard, or through the pool API:

| `egressPolicy` | A job can reach |
| --- | --- |
| `open` (default) | Everything the Docker host can reach, including the LAN, and [other jobs' containers](#isolating-jobs-from-each-other) on that host |
| `internet-only` | Public IPv4 addresses, plus the pool's `egressAllow` list |

```json
{"egressPolicy": "internet-only", "egressAllow": ["192.168.1.10:5000", "10.0.5.0/24"]}
```

Send this to `PATCH /api/v1/pools/{id}/resources`. An entry is an IPv4 address or CIDR (`/8` or smaller) with an optional port; a port covers TCP and UDP. A pool can have 32 entries. Host names and IPv6 are not accepted. Leaving `egressPolicy` out of an update keeps the current profile, so set `open` explicitly to lift a restriction.

Only an exact `address:port` entry can open the Docker host itself, including ports published on it. A broader entry such as `192.168.1.0/24`, or an address without a port, does not include the host's own addresses. If the control plane or another service on the host must be reachable, list it as `192.168.1.10:8080`.

An operator cannot create a pool that gives a repository more access than one of its restricted pools; RunnerHub answers `403` and names that pool. Ask an admin to create it.

A changed profile applies to newly created runners. When it becomes stricter, the listener also replaces the pool's idle runners that have the looser one. It first removes them from GitHub, which refuses if a runner has a job. Busy runners keep their profile until the job ends. This needs a `runnerhub-scaleset` image of the same release as the control plane: an older listener leaves the idle runners in place, and the pool's row in the dashboard keeps showing how many there are.

There is no "no network" profile, because a runner has to reach GitHub to receive its job. [Network access of Docker jobs](../SECURITY.md#network-access-of-docker-jobs) lists what `internet-only` blocks and what it cannot protect against.

### Isolating jobs from each other

Workers with the `open` profile share Docker's default bridge, so a job can connect to ports that other jobs open on the same host. To prevent that, set this in the agent's environment and restart the agent:

```yaml
RUNNERHUB_DOCKER_ISOLATE_WORKERS: "true"
```

Every new worker then gets a bridge network of its own, named `runnerhub-worker-*`. Docker's own rules block traffic between bridges; RunnerHub adds none. The internet, the LAN and the host stay reachable. Workers that are already running stay on the shared bridge until their job ends, so drain the host first if that matters. `internet-only` workers always have their own bridge.

It is off by default because it changes how jobs are connected:

- **Number of workers:** each worker needs a network from Docker's address pools. The default pools have room for about 29 isolated workers per host, minus one for every other network on it, such as those of Compose projects and `internet-only` workers. When none is left, creating a worker fails; it never falls back to the shared bridge. From its next heartbeat on, the host gets no more jobs that need a network, and its card says why. While that lasts, the agent tries to create a network and removes it again at once, first after 30 seconds and then less and less often, up to every four minutes. The host takes jobs again as soon as that works. For a moment, such a try can take the last free network from other software on the host. Running workers are not affected. Several jobs can still arrive together for the last free network; those that find none fail and their runners are replaced. [Make the pools larger](#larger-address-pools) if the host can run that many workers.
- **Overlapping subnets:** Docker picks each subnet from its address pools and avoids only networks that the host has a route for. If your LAN has private subnets that the host reaches through its default gateway, [use a range that you do not use elsewhere](#larger-address-pools). Otherwise a worker's bridge can hide such a subnet while it exists.
- **Registry mirror:** workers cannot reach the [local image cache](#local-registry-mirror), which is on the default bridge.
- **IPv6:** the bridges are IPv4 only.
- **Host firewall:** rules on the host that name `docker0` do not match these bridges.
- **Docker must manage iptables**, which is its default. With `"iptables": false` nothing blocks traffic between bridges.

The network is removed with its worker, also after you turn the setting off. The agent also looks every ten minutes for networks of its own whose worker is gone, whatever the setting, and removes them. That covers a network that Docker created late. If several agents use one Docker daemon, give each a different `RUNNERHUB_HOST_NAME`, because agents with the same name can remove each other's new networks.

**Drain the host before you roll back** to an agent version without this setting. An older agent deletes a worker but leaves its network, which keeps using an address pool. A newer agent removes those leftovers when you upgrade again. To remove them by hand, run this on the drained host. It also matches unused networks of other RunnerHub agents on the same Docker daemon, so drain those hosts too:

```bash
docker network prune --filter label=io.runnerhub.worker-network
```

It can only remove networks with that label, which RunnerHub gives only to these networks, and only those without a running container.

This has been tested with real workers on a disposable Docker 29 daemon, not on TrueNAS and not with real GitHub jobs.

#### Larger address pools

Add this to the Docker daemon's configuration, usually `/etc/docker/daemon.json`, and restart Docker. That can stop running containers, so drain the host first. Choose a range that is free in your network:

```json
{"default-address-pools": [{"base": "10.201.0.0/16", "size": 24}]}
```

This example gives 256 networks and replaces Docker's default pools. Networks that already exist keep their subnets. On TrueNAS, set **Address Pools** in the Apps settings instead.

### How `internet-only` is enforced

RunnerHub creates a bridge network for each restricted worker. The DinD sidecar and nested containers share the runner's network namespace, so all of their traffic enters the host through that bridge.

The agent then adds one chain per worker to the host's `raw` iptables table, attached to that bridge only. The `raw` table runs before Docker's, Tailscale's and the host's own filter rules, and also sees traffic to the host itself. An `ip6tables` chain drops all IPv6.

To change the host's rules, the agent starts a short-lived helper container with the host's network and the `NET_ADMIN`, `NET_RAW` and `SYS_CHROOT` capabilities, and runs the host's own `iptables` in it. The helper does not use `--privileged`, but it is as trusted as the agent: it runs as root on the host's network, sees the host's file system read-only and can write to `/run`, so it could use the Docker socket. Its image comes from the agent's own configuration and must be pinned by digest. A pool or workflow cannot change it.

Everything RunnerHub adds is recognizable: networks are named `runnerhub-egress-*` and chains `RH-EGRESS-*`. Both are removed with the worker. RunnerHub never changes or removes other rules.

### Host requirements

The host needs `/bin/sh`, `iptables` and `iptables-restore`, plus `ip6tables` and `ip6tables-restore` if it has IPv6. The agent checks this by installing and removing a test rule. If that works, the host reports `feature.egressInternetOnly=true`.

The check runs only on hosts that need it:

- **A restricted pool could use the host:** every ten minutes while the pool is enabled.
- **An admin saves a restricted runner profile and no host is verified yet:** the save is refused and the hosts that match are checked. Try again after a minute.
- **Restricted workers exist on the host:** every minute, which also restores their rules after a firewall reload.
- **Workers were stopped because their rules could not be restored:** every minute until the host can enforce the profile again.
- **Docker did not answer while creating a worker's network:** every ten minutes for an hour, to remove the network if it still appears.
- **Rules of a removed worker could not be deleted:** every minute for ten minutes, then every ten minutes. Such rules no longer match any traffic.

It runs in the background and never delays enrollment or heartbeats. The first check can take longer, because it may have to pull the runner image.

If the rules of running workers are missing, the check restores them and the agent log names the workers. If restoring fails three times in a row, the agent stops the restricted workers that are still running on that host. Restricted workers that are just starting are not created. Their running jobs fail with `network isolation lost`. From the first failure until the host can enforce the profile again, the host's row shows `isolation lost` and a critical incident is raised after the usual five minutes, even if the workers have been stopped by then. If every job had already ended, nothing is stopped and the incident ends.

Until a check succeeds, restricted pools are not placed on that host. The host's row in the dashboard and the pool's placement reason show why:

| Reason | Meaning |
| --- | --- |
| `not_checked` | No restricted pool needed this host recently, or its first check is still running. |
| `iptables_not_found_on_host`, `ip6tables_not_found_on_host` | Install the missing tool on the host. |
| `iptables_raw_table_unavailable`, `ip6tables_raw_table_unavailable` | The kernel has no `raw` table, or access was denied. |
| `iptables_rules_rejected`, `ip6tables_rules_rejected` | The host's iptables refused the rules. |
| `no_pinned_helper_image` | Neither the runner image nor the DinD image is pinned by digest. |
| `firewall_helper_failed` | The helper container did not run. See the agent log. |
| `docker_address_pools_exhausted` | Docker has no free network for another restricted worker. The agent tries to create a network every 30 seconds to four minutes and removes it again at once. The host is used again as soon as that works, or when one of the agent's own worker networks is removed. The agent log has Docker's error. |
| `docker_test_network_name_taken` | A Docker network that is not RunnerHub's has the name of the agent's test network, so the agent can't tell whether a network is free. The agent log names it. Remove it. |
| `worker_records_unreadable` | The agent cannot tell which restricted workers exist, because it can read neither their state directory nor Docker's network list. |

### DNS and other limits

- **DNS:** restricted workers use `1.1.1.1` and `8.8.8.8`, because the host's resolver is usually on the LAN. Set `RUNNERHUB_EGRESS_DNS` on the agent to a comma-separated list of IPv4 addresses to change this. A resolver on a private address also needs an exact exception on each pool, such as `192.168.1.1:53`. A broader one such as `192.168.1.0/24` is not enough, because it leaves out the Docker host, which may be the resolver. Without the exact entry, the pool's runners are not created. The agent refuses to start with a loopback, link-local or multicast resolver.
- **Search domains:** restricted workers do not get the host's DNS search domains, so use full names.
- **Timeouts:** blocked connections are dropped, so a job sees a timeout, not a refusal.
- **Number of workers:** each restricted worker needs a network from Docker's address pools. The default pools allow about 30 networks per host, including those of your other containers. For more, [make them larger](#larger-address-pools).

## Publisher runners

RunnerHub can expose a second, repository-scoped runner class for Docker/image work without changing the normal `runnerhub` pool. In the dashboard, connect the repository normally, then enable **Publisher runner**. Publisher jobs use:

```yaml
runs-on: runnerhub-publisher
```

The publisher pool is always created with `container-dind`, a private Docker daemon, and a default concurrency of one. The normal `runnerhub` pool remains `container-trusted`.

A registered idle publisher still occupies its full host reservation while it waits for an assignment. The scale-set listener queues excess idle runners for cleanup when GitHub demand and the pool's warm target allow it. It first removes the runner from GitHub, which refuses if the runner has a job, and only then stops the worker. On job completion or provider exit, a terminal worker leaves the pool concurrency count. Its host reservation lasts until the agent confirms provider deletion, including DinD sidecar cleanup. A failed GitHub deregistration is recorded by reconciliation and the provider cleanup can still proceed.

Publisher support is intentionally gated twice. The control plane must allow privileged workers and the Docker host must advertise DinD support. For the release bundle, set this in `.env` and run `docker compose up -d` from the bundle folder.

```dotenv
RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true
```

On TrueNAS, [generate the YAML with privileged workers enabled](../../deploy/truenas/README.md#enable-a-publisher-runner-for-a-repository).

This setting permits creation of publisher pools; it does not make ordinary `runnerhub` workers privileged. Disabling a publisher pool removes it from dynamic scale-set configuration, stops its listener, and leaves the standard repository runner unchanged.

Use publisher runners only for trusted private repositories. The DinD sidecar is privileged and remains a weaker isolation boundary than the standard pool.

## Live DinD acceptance fixture

`tests/fixtures/runner-dind-smoke.yml` is intended for the real GitHub/TrueNAS acceptance pass. It verifies:

- the runner sees only the private Docker Unix socket;
- the private Docker daemon is operational;
- a GitHub Redis service container is actually reachable from a normal runner step on `127.0.0.1:6379`;
- a `docker://` container action executes successfully.

That live fixture complements provider unit tests for host gating, socket non-exposure, sidecar failure, orphan recovery, shared networking, and cleanup order.

## Runner image refresh

Unless the pull policy is `never`, the Docker agent downloads its pinned runner image in the background at startup if it is missing. This includes upgrades that change the built-in pin. A pool edit alone does not tell the agent to download an image. The agent still checks the pool's image against its allowlist before starting a worker.

The download at startup may take up to 30 minutes, so a slow connection can finish it. The Docker-in-Docker image is not downloaded in advance.

A worker waits for any download of the same pin already in progress. It waits at most eight minutes in total for the runner and Docker-in-Docker images, within the normal ten-minute provisioning window, and then fails. A download that started with the agent continues, so a later worker can use it. If the exact image is already on the host, a worker waits at most 15 seconds for such a download and then uses the local copy.

A timed-out download [pauses new starts for this pool on the host](../DIAGNOSTICS.md#runners-keep-failing-to-start). If workers keep failing because the download does not finish, check the host's connection to the registry. If the connection works, the download may be stuck: restart the RunnerHub agent on that host. Running `docker pull` does not help, because Docker joins it to the stuck download. On a connection below about 2 Mbit/s, the image does not finish within 30 minutes. Once the agent's own download has ended, run `docker pull` for the image there by hand. The agent renews the command lease every 15 seconds. The 30-second timeout for requests to the control plane does not limit a download.

- `always` checks the registry for each worker. If the registry is temporarily unreachable, limits the number of requests or takes more than 15 seconds to answer, the agent can use the **exact same digest** already on the host. With no local copy, it retries the download once after one second. A rejected login, a bad certificate or a missing manifest still fails the worker. With Docker's classic image store, Docker itself accepts a digest that is already on the host without checking the login.
- `missing` uses the local image first and downloads it only if needed.
- `never` skips the download. Load the images on the host before starting workers.

The worker and its setup containers use the checked images without another refresh. Mutable tags keep Docker's usual pull behavior. RunnerHub release validation advances the default digest only after a real JIT acceptance run succeeds.

Override the pull behavior only when image lifecycle is managed separately:

```dotenv
RUNNERHUB_DOCKER_PULL_POLICY=always   # default
# RUNNERHUB_DOCKER_PULL_POLICY=missing
# RUNNERHUB_DOCKER_PULL_POLICY=never
```

Production policy requires a digest-pinned runner image. Do not replace the default with a moving tag such as `:latest`; advance the tested digest and validate a real job before rolling it out.

## Single-host Docker Compose

The Compose stack under `deploy/docker/` starts the RunnerHub control plane, a trusted Docker host agent, and—under the `autoscale` profile—the outbound GitHub scale-set listener.

These commands build from a source checkout. For published images, use the [release bundle](../SELF_HOSTING.md#1-download-the-release-bundle). From the repository root, run the initializer.

```bash
bash scripts/init-docker-env.sh
```

Fill in the GitHub App ID, client ID, App slug, installation ID, absolute PEM path, and repository URL in `deploy/docker/.env`, then run:

```bash
bash scripts/start-docker.sh
```

The bootstrap starts control + agent, waits for the Docker host to become online, creates the repository-scoped pool, and then starts the scale-set listener. The control plane listens only on host loopback (`127.0.0.1:8080`) in this single-machine profile, so GitHub does not need inbound access to RunnerHub.

The agent container mounts `/var/run/docker.sock` (in `deploy/docker/compose.yaml`, `RUNNERHUB_DOCKER_SOCKET_PATH` changes the host path) because the agent is trusted infrastructure that creates and deletes ephemeral worker containers. **The workflow worker containers do not receive the host Docker socket.** The agent also bind-mounts `/var/lib/runnerhub` at the same absolute path inside and outside the container; this is required because the host Docker daemon must resolve JIT/DinD bind paths created by the agent.

Check the complete stack:

```bash
docker compose \
  --env-file deploy/docker/.env \
  -f deploy/docker/compose.yaml \
  --profile autoscale ps
```

To stop it without deleting the persistent control-plane volume:

```bash
docker compose \
  --env-file deploy/docker/.env \
  -f deploy/docker/compose.yaml \
  --profile autoscale down
```

See [`../QUICKSTART.md`](../QUICKSTART.md) for GitHub App permissions and the first automatic workflow.

## Running the Docker agent under a dedicated systemd account

For native agents serving trusted Docker workers, install the optional
systemd drop-in at
/etc/systemd/system/runnerhub-agent.service.d/docker-only.conf. Create the
runnerhub-agent system account first and keep /etc/runnerhub/agent.env owned
by root with mode 0600.

    sudo useradd --system --no-create-home --shell /usr/sbin/nologin --user-group runnerhub-agent
    sudo install -D -m 0644 deploy/systemd/runnerhub-agent.service.d/docker-only.conf /etc/systemd/system/runnerhub-agent.service.d/docker-only.conf

For an existing service, drain its workers before restarting to apply the
drop-in. systemd manages ownership of the service state directory.

    sudo systemctl daemon-reload
    sudo systemctl restart runnerhub-agent

Keep the base unit for Docker-in-Docker and configurations that require the
agent to write to the host cgroup hierarchy. The docker group grants
root-equivalent access through the Docker socket.
