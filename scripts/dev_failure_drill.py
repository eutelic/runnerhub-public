#!/usr/bin/env python3
"""Stop one part of the isolated dev instance around a real smoke job.

Checks and prints the plan by default. --apply dispatches one smoke run on the
tester repository and stops a dev-instance container. See docs/FAILURE_TESTS.md.

Every change goes through the Docker daemon inside runnerhub-dev-docker. This
machine's own containers are never listed, stopped or started.
"""
import argparse
import fcntl
import json
from pathlib import Path
import re
import signal
import subprocess
import sys
import time

import dev_ci

LOCK = Path.home() / ".cache" / f"{dev_ci.DEV_CONTAINER}.lock"  # shared with dev-instance.sh
RUNNERS = ["ps", "--all", "--no-trunc", "--quiet", "--filter", "label=io.runnerhub.role=runner"]
SCENARIOS = {
    "listener-queued": ("scaleset", "stop the listener, dispatch, start it again; the queued job must run"),
    "listener-running": ("scaleset", "dispatch, kill the listener once the runner exists, start it again; the job must succeed"),
    "host-queued": ("agent", "stop the host's agent, dispatch, start it again; the queued job must run"),
}


def docker(*args):
    return subprocess.run(["docker", *args], text=True, stdout=subprocess.PIPE, check=True, timeout=90).stdout.strip()


def verified_daemon():
    """Return the ID of the dev instance's container, or refuse."""
    outer = dev_ci.dev_daemon()  # exact name, ownership label and running
    host, inner = docker("info", "--format", "{{.ID}}"), docker("exec", outer, "docker", "info", "--format", "{{.ID}}")
    if not host or not inner or host == inner:
        raise ValueError("The dev instance does not have its own Docker daemon. Refusing.")
    return outer


def verified_target(outer, service):
    """Return the full ID of the one container that is this instance's service, or refuse."""
    ids = docker("exec", outer, "docker", "ps", "--all", "--no-trunc", "--quiet",
                 "--filter", "label=com.docker.compose.project=runnerhub",
                 "--filter", f"label=com.docker.compose.service={service}").split()
    if len(ids) != 1:
        raise ValueError(f"Expected one {service} container in the dev instance, found {len(ids)}. Refusing.")
    found = json.loads(docker("exec", outer, "docker", "inspect", "--type", "container", ids[0]))[0]
    labels = found["Config"]["Labels"] or {}
    if (found["Id"] != ids[0] or found["Name"] != f"/runnerhub-{service}-1"
            or labels.get("com.docker.compose.project") != "runnerhub"
            or labels.get("com.docker.compose.service") != service
            or "io.runnerhub.worker" in labels
            or not found["Config"]["Image"].startswith(f"ghcr.io/eutelic/runnerhub-{service}:")):
        raise ValueError(f"The {service} container is not clearly the dev instance's. Refusing.")
    if not found["State"]["Running"]:
        raise ValueError(f"The dev instance's {service} is not running. Its owner may be working on it. Refusing.")
    return found["Id"]


def wait(what, seconds, ready):
    deadline = time.monotonic() + seconds
    while not ready():
        if time.monotonic() >= deadline:
            raise ValueError(f"Timed out waiting for {what}.")
        time.sleep(1)


def runners(outer):
    return docker("exec", outer, "docker", *RUNNERS).split()


def start_again(outer, target, command):
    """Start the container, retrying once. Return the problem instead of raising
    it, so that it cannot hide the error that ended the drill."""
    interrupt = None
    for _ in range(2):
        try:
            docker("exec", outer, "docker", "start", target)
            print(f"started {target[:12]}", flush=True)
            return interrupt
        except (OSError, subprocess.SubprocessError) as error:
            print(f"Could not start {target[:12]}: {error}", flush=True)
        except KeyboardInterrupt as error:
            interrupt = error
    print(f"{target[:12]} IS STILL STOPPED. Start it with: {command}", flush=True)
    return ValueError("The container is still stopped. Run the command above.")


def drill(scenario, repository, outer, target, branch, hold, timeout):
    repo = f"repos/{repository}"

    def dispatch():
        run = dev_ci.api(f"{repo}/actions/workflows/runnerhub-smoke.yml/dispatches", {"ref": branch}).get("workflow_run_id")
        if not run:
            raise ValueError("GitHub returned no run ID. Check Actions before trying again.")
        print(f"Dispatched https://github.com/{repository}/actions/runs/{run}", flush=True)
        return run

    # Check ownership again right before the first change.
    if verified_daemon() != outer or verified_target(outer, SCENARIOS[scenario][0]) != target:
        raise ValueError("The dev instance changed since it was checked. Refusing.")
    running = scenario.endswith("-running")
    if running:
        run = dispatch()
        wait("a runner container", 180, lambda: runners(outer))
    restore = f"docker exec {outer} docker start {target}"
    print(f"If this script is killed, start the container again with: {restore}", flush=True)
    try:
        docker("exec", outer, "docker", "kill" if running else "stop", target)
        print(f"{scenario}: stopped {target[:12]}", flush=True)
        if not running:
            run = dispatch()
        time.sleep(hold)
        if not running and dev_ci.api(f"{repo}/actions/runs/{run}")["status"] == "completed":
            raise ValueError("The job finished while the dev instance could not run it. Another runner serves this repository.")
    finally:
        problem = start_again(outer, target, restore)
    if problem:
        raise problem
    if dev_ci.watch(repo, run, timeout, outer):
        raise ValueError("The job did not succeed.")
    wait("runner containers to be removed", 180, lambda: not runners(outer))
    print(f"{scenario}: PASS")


def interrupted(*_):
    raise KeyboardInterrupt  # so SIGTERM also starts the stopped container again


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("scenario", choices=SCENARIOS)
    parser.add_argument("repository", help="private tester repository, OWNER/REPO")
    parser.add_argument("--apply", action="store_true", help="dispatch the job and stop the container")
    parser.add_argument("--hold", type=int, default=60, help="seconds the container stays down (default 60)")
    parser.add_argument("--timeout", type=int, default=600, help="seconds to wait for the job afterwards (default 600)")
    args = parser.parse_args(argv)
    if not re.fullmatch(r"[A-Za-z0-9-]+/[A-Za-z0-9_-][A-Za-z0-9_.-]*", args.repository):
        parser.error("expected OWNER/REPO")
    if not 1 <= args.hold <= 600 or args.timeout < 1:
        parser.error("hold must be 1 to 600 seconds and timeout must be positive")
    LOCK.parent.mkdir(parents=True, exist_ok=True)
    with LOCK.open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ValueError("Another command is changing the dev instance. Refusing.") from None
        service, summary = SCENARIOS[args.scenario]
        outer = verified_daemon()
        target = verified_target(outer, service)
        if runners(outer):
            raise ValueError("The dev instance has runner containers. Wait until it is idle.")
        dev_ci.local_preflight(outer, args.repository)
        branch = dev_ci.preflight(f"repos/{args.repository}")
        print(f"{args.scenario}: {summary}\ntarget: runnerhub-{service}-1 ({target[:12]}) inside {dev_ci.DEV_CONTAINER} ({outer[:12]})")
        if not args.apply:
            print("Dry run: nothing was dispatched or stopped. Add --apply to run it.")
            return 0
        signal.signal(signal.SIGTERM, interrupted)
        drill(args.scenario, args.repository, outer, target, branch, args.hold, args.timeout)
    return 0


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit("[dev-drill] interrupted; check the last lines above for the container's state")
    except (OSError, subprocess.SubprocessError, ValueError, KeyError) as error:
        sys.exit(f"[dev-drill] {error}")
