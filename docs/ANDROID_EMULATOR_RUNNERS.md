# Dedicated KVM-backed Android emulator workers

A passing prerequisite probe is **not** proof of a booted emulator. Accept a host only after a real workflow boots the emulator, launches your app and exercises touch input, with the evidence uploaded as artifacts.

## Why the TrueNAS Docker worker cannot be reused

The standard `container-trusted` worker does not expose host devices, and its agent itself is Docker-contained on TrueNAS. `container-dind` is **not** a safe workaround: it enables an isolated daemon but does not grant access to `/dev/kvm`. Do not mount the host Docker socket or grant `--privileged` to normal CI jobs to solve this.

Use a **dedicated native Linux x86_64 machine or VM** that has KVM exposed to the unprivileged runner account. Nested virtualization requires an explicit hypervisor setting if the worker is itself a VM. Keep this machine isolated from production NAS data and credentials. Only connect private, trusted repositories; native `host-persistent` workers execute directly under the runner account and are not container-isolated.

## Recommended: provision from the RunnerHub console

The dashboard now supports **Hosts → Add machine → Runner type: Native Android emulator / KVM agent**. This installs the runner for you over pinned SSH; the operator does not need to copy installation commands to the host.

SSH bootstrap uses the supplied address, port, user, and credentials directly.
It isolates host-key verification from SSH configuration files and global
known-hosts files. SSH aliases, ProxyJump, and other settings from user or
system SSH configuration are therefore unavailable during bootstrap.


1. Keep the existing `builder` **Docker agent online**. Enter the host's SSH/Tailscale address (for example `192.0.2.20`), existing SSH user (`builder`), and a **distinct RunnerHub name** (`builder-android`). Select **Native Android emulator / KVM agent**, not Standard Docker CI. The wizard adds `android-emulator` to the host placement tags.
2. Click **Scan host key**, compare it with the host's independently verified `ssh-keygen -lf /etc/ssh/ssh_host_ed25519_key.pub -E sha256`, and supply the required SSH/sudo authentication. Docker must be installed on the machine; the installer uses it only to obtain a trusted RunnerHub native agent binary, **not** to run Android jobs or give the native account Docker access. The installer does not remove, restart, or reconfigure the existing `runnerhub-agent` Docker container. It keeps the reusable GitHub runner distribution root-owned under `/usr/local/share/runnerhub-android/actions-runner`; only the per-job copy under the native agent's state is writable by the unprivileged runner.
3. Click **Set up Android KVM agent**. The server validates Linux/amd64, KVM ioctl 12 under the dedicated `runnerhub-android` system account, 4 CPU cores, 8 GiB available RAM, and 20 GiB free disk. It downloads official GitHub Actions runner **2.339.1**, verifies its published SHA-256, extracts the agent binary from the configured RunnerHub image, and enables an independent `runnerhub-android-agent` systemd service. A short-lived enrollment token is deleted after the control plane confirms a heartbeat.
4. Confirm that RunnerHub shows both `builder` (Docker) and `builder-android` (native process) online. On the native record, `hardware.kvm=true` must be a **system-verified capability**. If setup fails, consult the inline error and the native agent's own `journalctl -u runnerhub-android-agent` logs; the standard Docker host should remain intact.
5. In your repository's custom profiles, click **Fill Android emulator profile** and save `android-emulator`. Confirm that its listener is ready, then trigger the real emulator smoke test twice.

### Run setup again on the same host

Run setup again to update the runner and the agent. The host keeps its identity, tags, priority, scheduling setting and history.

1. **Drain the host.** Under **Hosts**, click **Disable host** and wait until it shows 0 busy workers. Stopping the service also stops a running job. Don't use the API's `drain` action here: a host in that state stays **draining** after its agent stops and never shows as offline.
2. On the machine, run `sudo systemctl stop runnerhub-android-agent`. Wait until RunnerHub shows the host as **offline**, which takes about a minute. Setup refuses to continue while the agent runs.
3. Click **Repair / re-enroll** on the host, enter the SSH details and run setup with the **same name**. It succeeds once the same host has checked in again with the agent that this setup started. An earlier heartbeat, or another host with the same name, doesn't count.
4. Click **Enable host**.

Setup unpacks the new runner beside the old one and swaps it in when it is complete. If setup fails or the machine restarts before that, the old runner stays as it was, and the next run removes the unfinished copy. On a filesystem that can't exchange two directories in one step, a restart at the moment of the swap can leave no runner; run setup again.

If the host was offline for more than 24 hours, its stored credential has expired. Setup then gives the same host a new one. Setup fails, without creating a second host, in these cases:

- **The credential was revoked or replaced.** Stop the agent, archive the old host in RunnerHub and run setup again. The machine then joins as a new host.
- **RunnerHub did not issue the credential.** The message says which file to delete on the machine.
- **Another setup is still running on the machine.** Wait until it has ended.
- **The machine is enrolled under another name or runner type.** Use the name in the message, or archive that host first as above.

This was tested with the setup script in a container and with simulated agents, not on a real Android KVM host.

Use an agent image from the same RunnerHub release as the control plane. An older native agent does not support this option.

### Manual installation (advanced fallback)

1. Enable Intel VT-x / AMD-V in firmware and allow `/dev/kvm` inside the VM, if applicable. Install `qemu-kvm`, `python3`, `unzip`, `curl` and Java 17 on the host. Grant only the dedicated runner account membership in the `kvm` group (log out/in to activate); do not run `chmod 666 /dev/kvm`.
2. Run `bash scripts/android-emulator-host-preflight.sh /path/to/runner-data` **as that runner account**. It fails on wrong architecture, inaccessible KVM ioctl, fewer than 4 CPUs, under 8 GiB **available** RAM (not merely installed RAM), or under 20 GiB available disk. Use an exclusive, non-production account/disk. This initial test does not boot Android.
3. Download and verify a pinned GitHub Actions runner tarball from the official `actions/runner` release. Extract to a directory owned by that account, such as `$HOME/actions-runner`. RunnerHub's native process provider launches that directory's `run.sh` with ephemeral JIT configuration; do **not** run a separately registered long-lived GitHub runner from the same directory.
4. Build or install the matching RunnerHub agent binary on the Linux host and enroll it separately with:
   
   ```bash
   export RUNNERHUB_PROVIDER=process
   export RUNNERHUB_HOST_NAME=android-host
   # Set the same operator-chosen value on another agent only when both share hardware.
   export RUNNERHUB_PLACEMENT_DOMAIN_ID=build-machine-01
   export RUNNERHUB_RUNNER_DIR="$HOME/actions-runner"
   export RUNNERHUB_STATE_DIR="$HOME/.local/state/runnerhub"
   export RUNNERHUB_CONTROL_PLANE_URL="https://YOUR-PROTECTED-RUNNERHUB-URL"
   export RUNNERHUB_ENROLLMENT_TOKEN="ISSUED-SHORT-LIVED-ENROLLMENT-TOKEN"
   runnerhub-agent
   ```

   Use TLS or a separately protected Tailscale connection and keep credentials outside your checkout. Agent heartbeat automatically advertises the **system** tag `hardware.kvm=true` only when the Linux AMD64 agent's own OS user can open `/dev/kvm` and successfully call `KVM_GET_API_VERSION` (12). If access later disappears, the next heartbeat removes the system tag.
5. In RunnerHub's **Hosts** panel, apply the **operator tag** `android-emulator` to this dedicated host. Under your repository's custom profiles, use **Fill Android emulator profile** to populate the constrained native configuration; generic profiles cannot select `host-persistent` execution. Create the custom profile `android-emulator`, using:
   
   | Setting | Required |
   |---|---|
   | GitHub `runs-on` | `runnerhub-android-emulator` |
   | Isolation | `host-persistent` (native) |
   | Required machine tags | `android-emulator`, `hardware.kvm` |
   | CPU | at least 4 cores |
   | RAM | at least 8 GiB |
   | Disk reservation | at least 20 GiB |
   | Max concurrency | 1 |
   | Auto-size | disabled |
   | Repository | your trusted private repository |

   The API rejects an incorrectly configured emulator profile, and the scheduler independently requires the native process provider, Linux/amd64, verified **SystemTags** (not user-written tags), healthy state, and available resources. A user tag `hardware.kvm` cannot trick the scheduler.

## Toolchain and acceptance

Your workflow installs the JDK, Android SDK and emulator image it needs. On the dedicated *persistent native host*, the Android SDK/toolcache are reusable across jobs; optionally preinstall them under the runner account using `sdkmanager`. Use **only disposable debug emulator keystores**; never copy the production Android signing key onto this host. Leave enough headroom beyond the reserved 8 GiB for the OS.

Before switching an emulator workflow to `runnerhub-android-emulator`, confirm the host advertises the verified system capability and the custom scale-set listener is ready. Run the workflow at least twice and check its artifacts. Never treat a test that did not run as passing.

If no compatible host is connected, RunnerHub reports **no compatible online hosts** with a KVM-specific capacity explanation. It must not run this job on a normal TrueNAS Docker worker.
