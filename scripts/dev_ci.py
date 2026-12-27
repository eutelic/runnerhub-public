"""Run the bundled smoke workflow on a trusted private GitHub repository."""
import argparse
import base64
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import time

WORKFLOW = ".github/workflows/runnerhub-smoke.yml"
TEMPLATE = Path(__file__).resolve().parents[1] / WORKFLOW


def say(*text):
    """Print, but never let a closed terminal end the command or change its exit status."""
    try:
        print(*text, flush=True)
    except OSError:
        try:
            sys.stdout.flush()
        except OSError:
            # The unsent text stays buffered, and Python would exit with status 120 for it.
            os.dup2(os.open(os.devnull, os.O_WRONLY), sys.stdout.fileno())


def api(path, payload=None):
    command = ["gh", "api", "--hostname", "github.com",
               "-H", "X-GitHub-Api-Version: 2026-03-10", path]
    if payload is not None:
        command.extend(["--method", "POST", "--input", "-"])
    result = subprocess.run(command, text=True, stdout=subprocess.PIPE,
                            input=json.dumps(payload) if payload is not None else None,
                            check=True, timeout=30)
    data = json.loads(result.stdout or "null")
    if not isinstance(data, dict):
        if payload is not None:
            raise ValueError("No dispatch details. Check Actions before dispatching again.")
        raise ValueError("Expected a GitHub API object.")
    return data


def read(path):
    """GET that survives a short GitHub or network error. Never use it to change anything."""
    for delay in (5, 10, 20):
        try:
            return api(path)
        except (OSError, subprocess.SubprocessError, ValueError):
            say(f"GitHub did not answer. Trying again in {delay} seconds.")
            time.sleep(delay)
    return api(path)


def preflight(repo, path=WORKFLOW, template=TEMPLATE):
    metadata = api(repo)
    if not metadata["private"] or metadata["archived"]:
        raise ValueError("Use a private, unarchived tester repository.")
    if metadata["full_name"].lower() != repo.removeprefix("repos/").lower():
        raise ValueError("Repository moved. Specify its current owner and name.")
    branch = metadata["default_branch"]
    remote = api(f"{repo}/contents/{path}")
    if base64.b64decode(remote["content"]) != template.read_bytes():
        raise ValueError(f"Expected an unchanged copy of {path} on {branch}.")
    workflow = api(f"{repo}/actions/workflows/{Path(path).name}")
    if workflow["state"] != "active" or workflow["path"] != path:
        raise ValueError(f"Enable {path} on {branch} first.")
    say(f"{metadata['full_name']} @ {branch} • {Path(path).stem} workflow active • runs-on: runnerhub")
    return branch


DEV_CONTAINER = "runnerhub-dev-docker"


def dev_daemon():
    result = subprocess.run([
        "docker", "inspect", "--type", "container", "--format",
        '{{.State.Running}} {{index .Config.Labels "io.runnerhub-dev.instance"}} {{.Id}}',
        DEV_CONTAINER,
    ], text=True, stdout=subprocess.PIPE, timeout=10)
    fields = result.stdout.split()
    if result.returncode or len(fields) != 3 or fields[:2] != ["true", "true"]:
        raise ValueError("Start the isolated dev instance before using --local.")
    return fields[2]


def local_preflight(daemon, repository):
    # Keep the controller key inside the control container. The repository
    # travels as a JSON argument, separate from the fixed shell command.
    command = [
        "docker", "exec", daemon, "docker", "exec", "runnerhub-control-1",
        "sh", "-ec", r"""
        printf 'Authorization: Bearer %s\n' "$RUNNERHUB_ADMIN_KEY" |
          curl -fsS --max-time 20 --header @- --header 'Content-Type: application/json' \
            --data-binary "$1" http://127.0.0.1:8080/api/v1/onboarding/preflight
        """, "preflight", json.dumps({"repository": repository}),
    ]
    result = subprocess.run(command, text=True, stdout=subprocess.PIPE, timeout=25)
    if result.returncode:
        raise ValueError("Cannot check the local controller. Check dev-instance.sh status and logs control.")
    report = json.loads(result.stdout)
    if report["repository"].lower() != repository.lower():
        raise ValueError("Local preflight returned a different repository.")
    routes = [route for route in report["labelRoutes"] if route["label"].lower() == "runnerhub"]
    if not routes or (len(routes) == 1 and routes[0]["status"] == "missing"):
        raise ValueError("Connect this repository in the dev dashboard with the runnerhub label first.")
    if len(routes) != 1 or routes[0].get("conflict"):
        raise ValueError("Multiple local pools match runnerhub. Resolve the label conflict before dispatch.")
    route = routes[0]
    if route.get("disabled") or route["status"] == "disabled":
        raise ValueError("Enable the runnerhub pool in the dev dashboard before dispatch.")
    if route.get("listenerState") != "ready":
        raise ValueError("Local runnerhub listener is not ready. Check dev-instance.sh logs scaleset.")
    if route["status"] != "ready" or not route.get("poolId") or not route.get("eligibleHostCount"):
        raise ValueError("Local runnerhub route is blocked. Check eligible hosts in the dev dashboard.")
    say(f"Local runnerhub listener ready for {repository}.")


def verify_local(daemon, runner, since):
    # A warm runner can start before dispatch. Its exit also establishes
    # that this ephemeral worker was present during the run.
    result = subprocess.run([
        "docker", "exec", daemon, "docker", "events",
        "--since", since, "--until", str(time.time()),
        "--filter", "type=container", "--filter", "event=start", "--filter", "event=die",
        "--filter", "label=io.runnerhub.role=runner",
        "--format", '{{index .Actor.Attributes "io.runnerhub.runner-name"}}',
    ], text=True, stdout=subprocess.PIPE, timeout=15, check=True)
    if runner not in result.stdout.splitlines():
        raise ValueError("No matching local runner event. Check dev pool routing or retry --watch after worker exit.")
    say(f"Verified {runner} in the isolated dev daemon.")


def watch(repo, run_id, timeout, daemon=None):
    path = f"{repo}/actions/runs/{run_id}"
    say(f"https://github.com/{repo.removeprefix('repos/')}/actions/runs/{run_id}")
    deadline = time.monotonic() + timeout
    previous = None
    while True:
        run = read(path)
        if run["path"] != WORKFLOW or run["event"] != "workflow_dispatch":
            raise ValueError("Expected a manually dispatched RunnerHub smoke run.")
        if run["status"] != previous:
            previous = run["status"]
            say(previous)
        if previous == "completed":
            jobs = read(f"{path}/jobs")["jobs"]
            for job in jobs:
                say(f"{job['name']}: {job['conclusion']} (runner: {job['runner_name'] or 'unassigned'})")
            if run["conclusion"] != "success":
                return 1
            for job in jobs:
                if (job["name"] == "smoke" and job["conclusion"] == "success"
                        and job["runner_name"] and "runnerhub" in job["labels"]):
                    if daemon:
                        verify_local(daemon, job["runner_name"], run["created_at"])
                    return 0
            return 1
        remaining = deadline - time.monotonic()
        if remaining <= 0:
            raise ValueError("Watch timed out. The run is still on GitHub. Check pool connectivity and capacity.")
        time.sleep(min(5, remaining))


def offline_smoke(checkout):
    """Run only RunnerHub's bundled smoke step, without mounting the tester."""
    root = Path(checkout).resolve()
    if not (root / ".git").exists():
        raise ValueError("Specify the root of a local tester Git checkout.")
    expected = TEMPLATE.read_bytes()
    committed = subprocess.run(
        ["git", "-C", str(root), "show", "HEAD:" + WORKFLOW],
        stdout=subprocess.PIPE, timeout=10)
    if committed.returncode or committed.stdout != expected or (root / WORKFLOW).read_bytes() != expected:
        raise ValueError(f"Commit an unchanged copy of {WORKFLOW} in the tester first.")

    try:
        import yaml
    except ImportError as error:
        raise ValueError("Offline smoke requires PyYAML for Python 3.") from error
    job = yaml.safe_load(expected)["jobs"]["smoke"]
    steps = job["steps"]
    if job["runs-on"] != "runnerhub" or len(steps) != 1 or set(steps[0]) != {"name", "run"}:
        raise ValueError("Offline smoke only supports the bundled single shell step.")
    source = (TEMPLATE.parents[2] / "internal/images/images.go").read_text()
    pin = re.search(r'^const DefaultRunnerImage = "(ghcr.io/actions/actions-runner:[^"]+@sha256:[a-f0-9]{64})"$',
                    source, re.MULTILINE)
    if not pin:
        raise ValueError("Cannot find RunnerHub's pinned runner image.")
    image = pin.group(1)
    info = subprocess.run(["docker", "image", "inspect", "--format", "{{.Architecture}}", image],
                          text=True, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=10)
    if info.returncode:
        raise ValueError(f"Check Docker and cache the image first with docker pull {image}")
    arch = {"amd64": "X64", "arm64": "ARM64"}.get(info.stdout.strip())
    if not arch:
        raise ValueError("Unsupported runner image architecture.")

    say("Running the smoke step offline with simulated runner variables.")
    return subprocess.run([
        "docker", "run", "--pull=never", "--rm", "--network=none", "--read-only",
        "--cap-drop=ALL", "--tmpfs", "/tmp:rw,size=32m", "--entrypoint", "/bin/bash",
        "-e", "RUNNER_NAME=offline-tester", "-e", "RUNNER_OS=Linux", "-e", "RUNNER_TEMP=/tmp",
        "-e", "RUNNER_ARCH=" + arch, image, "-e", "-c", steps[0]["run"]],
        timeout=60).returncode


def main():
    parser = argparse.ArgumentParser(description=__doc__, prog="dev-instance.sh ci")
    parser.add_argument("repository", help="OWNER/REPO, or a tester checkout path with --offline")
    modes = parser.add_mutually_exclusive_group(required=True)
    modes.add_argument("--offline", action="store_true", help="run the bundled smoke step in local Docker")
    modes.add_argument("--check", action="store_true", help="check the default branch without dispatching")
    modes.add_argument("--run", action="store_true", help="dispatch and watch a smoke run")
    modes.add_argument("--watch", type=int, metavar="ID", help="resume watching a smoke run")
    parser.add_argument("--local", action="store_true",
                        help="check the local route before dispatch and verify the worker on completion")
    parser.add_argument("--timeout", type=int, default=600, help="seconds to watch (default 600)")
    args = parser.parse_args()
    if args.offline:
        if args.local:
            parser.error("--local verifies a GitHub job and cannot be used with --offline")
        return offline_smoke(args.repository)
    if not re.fullmatch(r"[A-Za-z0-9-]+/[A-Za-z0-9_-][A-Za-z0-9_.-]*", args.repository):
        parser.error("expected OWNER/REPO")
    if args.timeout <= 0 or (args.watch is not None and args.watch <= 0):
        parser.error("timeout and run ID must be positive")
    repo = f"repos/{args.repository}"
    daemon = dev_daemon() if args.local else None
    if args.watch:
        return watch(repo, args.watch, args.timeout, daemon)
    branch = preflight(repo)
    if daemon:
        local_preflight(daemon, args.repository)
    if args.check:
        return 0
    response = api(f"{repo}/actions/workflows/runnerhub-smoke.yml/dispatches", {"ref": branch})
    if not response.get("workflow_run_id"):
        raise ValueError("GitHub returned no run ID. Check Actions before dispatching again.")
    return watch(repo, response["workflow_run_id"], args.timeout, daemon)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, subprocess.SubprocessError, ValueError, KeyError) as error:
        sys.exit(f"[dev-ci] {error}")
