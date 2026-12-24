#!/usr/bin/env python3
"""Break one part of the isolated dev instance around real GitHub jobs.

Checks and prints the plan by default. --apply dispatches one run on the tester
repository and stops a dev-instance container. See docs/FAILURE_TESTS.md.

Every change goes through the Docker daemon inside runnerhub-dev-docker. This
machine's own containers are never listed, stopped or started.
"""
from __future__ import annotations

import argparse
import datetime as dt
import fcntl
import json
import math
from pathlib import Path
import re
import signal
import subprocess
import sys
import time
from typing import NamedTuple, Optional

import dev_ci

LOCK = Path.home() / ".cache" / f"{dev_ci.DEV_CONTAINER}.lock"  # shared with dev-instance.sh
RUNNERS = ["ps", "--all", "--no-trunc", "--quiet", "--filter", "label=io.runnerhub.role=runner"]
DRILL_WORKFLOW = ".github/workflows/runnerhub-drill.yml"
DRILL_TEMPLATE = Path(__file__).resolve().parents[1] / "tests/fixtures/runnerhub-drill.yml"


class Scenario(NamedTuple):
    service: Optional[str]  # the container to stop, if any
    summary: str
    jobs: int = 0  # 0 dispatches the smoke workflow, otherwise the drill workflow
    job_seconds: int = 0
    timeout: int = 600
    settle: int = 300  # seconds to wait for cleanup once the run has completed


SCENARIOS = {
    "listener-queued": Scenario("scaleset", "stop the listener, dispatch, start it again; the queued job must run"),
    "listener-running": Scenario("scaleset", "dispatch, kill the listener once the runner exists, start it again; the job must succeed"),
    "host-queued": Scenario("agent", "stop the host's agent, dispatch, start it again; the queued job must run"),
    "burst": Scenario(None, "dispatch many jobs at once; each must succeed on its own runner", 12, 5, 900),
    "cancel": Scenario(None, "fill the fleet, cancel the run with jobs queued and running; nothing may be left", 12, 120),
    "control-running": Scenario("control", "stop the control plane with jobs queued and running, start it again; all must succeed", 12, 45, 1200),
    "agent-running": Scenario("agent", "kill the host's agent in the middle of a job, start it again; the job must succeed", 1, 150),
    # GitHub alone decides when a silent runner's job has failed, after about 10 minutes. Until
    # then it refuses to delete the runner, and RunnerHub doubles its delay after each attempt:
    # 30s, 60s, 120s, 240s, 480s, 960s (githubDeregistrationBackoff in
    # internal/reconcile/github_deregistration.go). So up to 960s can pass between the end of
    # the run and the next attempt, plus the 15s reconcile interval.
    "host-lost": Scenario("agent", "kill the agent and the runner in the middle of a job, start the agent again; "
                                   "the job must fail and nothing may be left", 1, 600, 1800, 1200),
}
ERRORS = (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError)


class TimedOut(ValueError):
    pass


class Untested(Exception):
    """The jobs never reached the state that the scenario is about."""


def say(*text):
    """Print, but never let a closed terminal stop the drill from starting the container again."""
    try:
        print(*text, flush=True)
    except OSError:
        pass


def describe(error):
    if isinstance(error, subprocess.CalledProcessError):
        return f"{error.cmd[0]} failed with exit status {error.returncode}"
    if isinstance(error, subprocess.TimeoutExpired):
        return f"{error.cmd[0]} did not finish in {error.timeout} seconds"
    return f"{type(error).__name__}: {error}" if isinstance(error, (KeyError, TypeError)) else str(error) or type(error).__name__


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


def wait(what, seconds, ready, interval=1):
    deadline = time.monotonic() + seconds
    while not ready():
        if time.monotonic() >= deadline:
            raise TimedOut(f"Timed out waiting for {what}.")
        time.sleep(interval)


def runners(outer):
    return docker("exec", outer, "docker", *RUNNERS).split()


def verified_runner(outer, name):
    """Return the full ID of the one runner container with this GitHub runner name, or refuse."""
    ids = docker("exec", outer, "docker", *RUNNERS, "--filter", f"label=io.runnerhub.runner-name={name}").split()
    if not name or len(ids) != 1:
        raise ValueError(f"Expected one container for runner {name}, found {len(ids)}. Refusing.")
    found = json.loads(docker("exec", outer, "docker", "inspect", "--type", "container", ids[0]))[0]
    labels = found["Config"]["Labels"] or {}
    if (found["Id"] != ids[0] or labels.get("io.runnerhub.role") != "runner"
            or labels.get("io.runnerhub.runner-name") != name or not labels.get("io.runnerhub.worker")):
        raise ValueError(f"The container of runner {name} is not clearly a dev-instance worker. Refusing.")
    return found["Id"]


def cancel_quietly(repo, run):
    """Do not leave a failed drill's jobs queued for the instance."""
    try:
        dev_ci.api(f"{repo}/actions/runs/{run}/cancel", {})
        say(f"Cancelled run {run}.")
    except ERRORS:
        say(f"Could not cancel run {run}. It may have finished; check it on GitHub.")


def start_again(outer, target, command):
    """Start the container, retrying once. Return the problem instead of raising
    it, so that it cannot hide the error that ended the drill."""
    interrupt = None
    for _ in range(2):
        try:
            docker("exec", outer, "docker", "start", target)
            say(f"started {target[:12]}")
            return interrupt
        except (OSError, subprocess.SubprocessError) as error:
            say(f"Could not start {target[:12]}: {error}")
        except KeyboardInterrupt as error:
            interrupt = error
    say(f"{target[:12]} IS STILL STOPPED. Start it with: {command}")
    return ValueError(f"The container is still stopped. Start it with: {command}")


def control_get(outer, control, path):
    """Read the dev control plane's API. The key stays inside its container."""
    return json.loads(docker("exec", outer, "docker", "exec", control, "sh", "-ec", """
        printf 'Authorization: Bearer %s\\n' "$RUNNERHUB_ADMIN_KEY" |
          curl -fsS --max-time 20 --header @- "http://127.0.0.1:8080$1"
        """, "get", path))


def workers_since(outer, control, started):
    """Every worker created since started, including those that never got a job."""
    found = []
    for offset in range(0, 1000, 100):
        page = control_get(outer, control, f"/api/v1/workers/history?limit=100&offset={offset}&excludeDiagnostics=true")
        found += [worker for worker in page["items"] or [] if worker["createdAt"][:19] >= started]
        if not page["hasMore"]:
            break
    return found


def leftovers(workers):
    """What RunnerHub has not confirmed as removed."""
    bad = []
    for worker in workers:
        outcome = worker.get("cleanupOutcome")
        # A worker that was given up before it had a container or a job has nothing to confirm.
        never_created = not outcome and not worker.get("jobId") and not worker.get("unconfirmedCreate")
        if worker.get("state") != "deleted" or worker.get("hostLostAt"):
            bad.append(f"{worker['id']} is {worker.get('state')}{', host lost' if worker.get('hostLostAt') else ''}")
        elif outcome not in ("removed", "already-gone") and not never_created:
            bad.append(f"{worker['id']} has cleanup outcome {outcome or 'none'}")
        if worker.get("githubRunnerId") and not worker.get("githubDeregistered"):
            bad.append(f"{worker['id']} may still be registered on GitHub")
        if not (worker.get("scope") or {}).get("repository"):
            bad.append(f"{worker['id']} is not registered with the repository, so its runner cannot be checked on GitHub")
    return bad


# GitHub does not document how it ends the job of a lost runner. Reports show "failure"
# (github.com/shader-slang/slangpy/issues/1201), and "cancelled" would mean something else ended it.
WANTED = {"success": ("success",), "cancelled": ("cancelled", "success"), "lost": ("failure",)}


def job_problems(jobs, workers, want):
    """Compare GitHub's jobs with RunnerHub's records. want is the outcome they must have."""
    bad, used = [], [job["runner_name"] for job in jobs if job["runner_name"]]
    for job in jobs:
        name, runner, result = job["name"], job["runner_name"], job["conclusion"]
        if result not in WANTED[want]:
            bad.append(f"{name} concluded {result}")
        if not runner:
            if want != "cancelled":
                bad.append(f"{name} never got a runner")
            continue
        if used.count(runner) > 1:
            bad.append(f"{name} shared runner {runner}")
        records = [worker for worker in workers if worker.get("runnerName") == runner]
        if len(records) != 1:
            bad.append(f"{name} has {len(records)} worker records")
        elif result == "success" and str(records[0].get("jobResult")).lower() not in ("success", "succeeded"):
            bad.append(f"{name} succeeded, but RunnerHub recorded {records[0].get('jobResult') or 'nothing'}")
    return bad


def queue_to_start(jobs):
    """Seconds from GitHub creating each job to starting it."""
    def at(value):
        return dt.datetime.strptime(value, "%Y-%m-%dT%H:%M:%SZ")

    waits = sorted((at(job["started_at"]) - at(job["created_at"])).total_seconds() for job in jobs if job["runner_name"])
    if not waits:
        return {}
    return {name: waits[math.ceil(share * len(waits)) - 1] for name, share in (("p50", 0.5), ("p95", 0.95), ("max", 1))}


def list_all(path, key):
    found = []
    for page in range(1, 11):
        data = dev_ci.read(f"{path}?per_page=100&page={page}")
        found += data[key]
        if not data[key] or len(found) >= data["total_count"]:
            break
    return found


def registrations(repo):
    """The repository's GitHub runners by ID, with or without a RunnerHub record."""
    return {runner["id"]: runner["name"] for runner in list_all(f"{repo}/actions/runners", "runners")}


def drill(scenario, repository, outer, target, control, branch, args):
    """Run one scenario. Return its result and the records behind it.

    Once something has changed, an error becomes a problem in the result. Only
    an interrupt ends the drill early.
    """
    repo, plan = f"repos/{repository}", SCENARIOS[scenario]
    workflow = Path(DRILL_WORKFLOW if plan.jobs else dev_ci.WORKFLOW).name
    began, started = time.monotonic(), dt.datetime.now(dt.timezone.utc).isoformat()[:19]
    run, active, problems, untested = None, [], [], []
    before = scenario.endswith("-queued")
    want = {"cancel": "cancelled", "host-lost": "lost"}.get(scenario, "success")

    def dispatch():
        nonlocal run
        payload = {"ref": branch}
        if plan.jobs:
            payload["inputs"] = {"indexes": json.dumps(list(range(1, args.jobs + 1))),
                                 "max_parallel": str(args.max_parallel), "hold_seconds": str(args.job_seconds)}
        run = dev_ci.api(f"{repo}/actions/workflows/{workflow}/dispatches", payload).get("workflow_run_id")
        if not run:
            raise ValueError("GitHub returned no run ID. Check Actions before trying again.")
        say(f"Dispatched https://github.com/{repository}/actions/runs/{run}")

    def jobs():
        return list_all(f"{repo}/actions/runs/{run}/jobs", "jobs")

    def completed():
        return dev_ci.read(f"{repo}/actions/runs/{run}")["status"] == "completed"

    def in_position():
        """Note the running jobs. True once one runs and, with several jobs, another still waits."""
        nonlocal active
        found = jobs()
        active = [job for job in found if job["status"] == "in_progress" and job["runner_name"]]
        waiting = [job for job in found if job["status"] not in ("in_progress", "completed")]
        if len(found) == args.jobs and not waiting and (args.jobs > 1 or not active):
            raise Untested("The jobs finished before the drill could act." if not active else
                           "No job was left waiting for a runner. Use more --jobs than the pool can hold.")
        return active and (args.jobs == 1 or waiting)

    def outage():
        """Stop the target, wait and start it again. Return whether it runs again."""
        victim = verified_runner(outer, active[0]["runner_name"]) if scenario == "host-lost" else None
        restore = f"docker exec {outer} docker start {target}"
        say(f"If this script is killed, start the container again with: {restore}")
        try:
            docker("exec", outer, "docker", "stop" if before or plan.service == "control" else "kill", target)
            say(f"{scenario}: stopped {target[:12]}")
            if victim:
                docker("exec", outer, "docker", "kill", victim)
                say(f"{scenario}: killed runner {victim[:12]}")
            if before:
                dispatch()
            time.sleep(args.hold)
            if before and completed():
                raise ValueError("The job finished while the dev instance could not run it. Another runner serves this repository.")
            if scenario == "control-running" and not any(job["status"] not in ("in_progress", "completed") for job in jobs()):
                # Runners that existed before the outage may have taken every job.
                untested.append("No job was still queued while the control plane was down. Use more --jobs.")
            if scenario == "agent-running" and completed():
                untested.append("The job ended while the agent was down. Use a longer --job-seconds.")
        except ERRORS as error:
            problems.append(describe(error))
        finally:
            stuck = start_again(outer, target, restore)
        if isinstance(stuck, KeyboardInterrupt):
            raise stuck
        if stuck:
            problems.append(str(stuck))
        return not stuck

    # Check ownership again right before the first change.
    if (verified_daemon() != outer or verified_target(outer, "control") != control
            or target and verified_target(outer, plan.service) != target):
        raise ValueError("The dev instance changed since it was checked. Refusing.")
    registered = registrations(repo)
    works, cancelled = True, False
    try:
        try:
            if not before:
                dispatch()
            if scenario == "listener-running":
                wait("a runner container", 180, lambda: runners(outer))
            elif scenario != "burst" and not before:
                wait("jobs to run" + (" and others to queue" if args.jobs > 1 else ""), 300, in_position, 5)
            if scenario == "cancel":
                dev_ci.api(f"{repo}/actions/runs/{run}/cancel", {})
                cancelled = True
                say("cancel: requested")
            if target:
                works = outage()
        except Untested as reason:
            untested.append(str(reason))  # Nothing was stopped or cancelled. Let the jobs finish.
            want = "success"
        if not problems and plan.jobs:
            wait("the run to complete", args.timeout, completed, 5)
        elif not problems and dev_ci.watch(repo, run, args.timeout, outer):
            problems.append("The job did not succeed.")
    except ERRORS as error:
        problems.append(describe(error))
    except KeyboardInterrupt:
        if run and plan.jobs:
            cancel_quietly(repo, run)
        raise
    if problems and run and plan.jobs:
        cancel_quietly(repo, run)
    ended = time.monotonic()

    found, workers, unread = [], [], "not read"
    if run:
        try:
            found = jobs()
        except ERRORS as error:
            problems.append(f"Could not list the jobs: {describe(error)}")
    broken = bool(problems)

    def settled():
        """Read RunnerHub's and GitHub's records. True once nothing is left and every outcome is recorded."""
        nonlocal workers, unread
        try:
            workers, unread = workers_since(outer, control, started), None
        except ERRORS as error:
            unread = describe(error)
            return False
        if leftovers(workers) or not broken and job_problems(found, workers, want):
            return False
        try:
            return not registrations(repo).keys() - registered.keys()
        except ERRORS:
            return False  # Reported by the last reading below.

    # A stopped container cannot clean up, so do not wait for it. What is still
    # wrong after the wait is judged below.
    for what, seconds, ready in (("runner containers to be removed", 180, lambda: not runners(outer)),
                                 ("workers to be cleaned up", plan.settle, settled)):
        try:
            wait(what, seconds if works else 0, ready, 5)
        except TimedOut as error:
            say(str(error))
        except ERRORS as error:
            problems.append(f"{what}: {describe(error)}")
    try:
        problems += [f"runner container {each[:12]} is left" for each in runners(outer)]
    except ERRORS as error:
        problems.append(f"Could not list runner containers: {describe(error)}")
    try:
        left = registrations(repo)
        problems += [f"GitHub still lists runner {left[each]}" for each in sorted(left.keys() - registered.keys())]
    except ERRORS as error:
        problems.append(f"Could not list the repository's runners: {describe(error)}")
    if unread:
        problems.append(f"Could not read RunnerHub's worker history: {unread}")
    problems += job_problems(found, workers, want) + leftovers(workers)
    if len(found) != max(args.jobs, 1):
        problems.append(f"GitHub lists {len(found)} of {max(args.jobs, 1)} jobs")
    if cancelled and all(job["conclusion"] == "success" for job in found):
        problems.append("no job was cancelled")
    if cancelled and len(workers) >= len(found):
        untested.append("Every job already had a runner when the run was cancelled. Use more --jobs than the pool can hold.")
    result = {
        "scenario": scenario, "verdict": "fail" if problems else "incomplete" if untested else "pass",
        "problems": problems, "untested": untested, "run": run,
        "startedAt": started + "Z", "jobs": len(found), "workers": len(workers),
        "conclusions": {each: sum(str(job["conclusion"]) == each for job in found)
                        for each in sorted({str(job["conclusion"]) for job in found})},
        "queueToStartSeconds": queue_to_start(found),
        "runSeconds": round(ended - began), "cleanupSeconds": round(time.monotonic() - ended),
    }
    return result, found, workers


def interrupted(*_):
    raise KeyboardInterrupt  # so these signals also start the stopped container again


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument("scenario", choices=SCENARIOS)
    parser.add_argument("repository", help="private tester repository, OWNER/REPO")
    parser.add_argument("--apply", action="store_true", help="dispatch the job and stop the container")
    parser.add_argument("--hold", type=int, default=60, help="seconds the container stays down (default 60)")
    parser.add_argument("--timeout", type=int, help="seconds to wait for the run afterwards (default 600 to 1800)")
    parser.add_argument("--jobs", type=int, help="jobs to dispatch at once, 1 to 100")
    parser.add_argument("--max-parallel", type=int, help="jobs GitHub may offer at once (default: all)")
    parser.add_argument("--job-seconds", type=int, help="seconds each job runs")
    parser.add_argument("--out", help="write the result with its GitHub jobs and RunnerHub workers to this JSON file")
    args = parser.parse_args(argv)
    plan = SCENARIOS[args.scenario]
    if not plan.jobs and (args.jobs or args.max_parallel or args.job_seconds):
        parser.error(f"{args.scenario} runs the smoke workflow, which has one short job")
    if plan.jobs == 1 and (args.jobs or 1) != 1:
        parser.error(f"{args.scenario} uses exactly one job")
    args.timeout = plan.timeout if args.timeout is None else args.timeout
    args.jobs = args.jobs or plan.jobs
    args.job_seconds = args.job_seconds or plan.job_seconds
    args.max_parallel = args.max_parallel or args.jobs
    if not re.fullmatch(r"[A-Za-z0-9-]+/[A-Za-z0-9_-][A-Za-z0-9_.-]*", args.repository):
        parser.error("expected OWNER/REPO")
    if not 1 <= args.hold <= 600 or args.timeout < 1:
        parser.error("hold must be 1 to 600 seconds and timeout must be positive")
    if plan.jobs and not (1 <= args.jobs <= 100 and 1 <= args.max_parallel <= args.jobs and 1 <= args.job_seconds <= 900):
        parser.error("use 1 to 100 jobs, max-parallel up to the number of jobs, and 1 to 900 job seconds")
    if args.scenario in ("cancel", "control-running") and not 2 <= args.jobs == args.max_parallel:
        parser.error(f"{args.scenario} needs several jobs offered at once, so that some wait for a runner")
    if args.scenario == "agent-running" and args.job_seconds < args.hold + 30:
        parser.error("the job must run at least 30 seconds longer than the hold")
    LOCK.parent.mkdir(parents=True, exist_ok=True)
    with LOCK.open("a") as lock:
        try:
            fcntl.flock(lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            raise ValueError("Another command is changing the dev instance. Refusing.") from None
        outer = verified_daemon()
        control = verified_target(outer, "control")
        target = verified_target(outer, plan.service) if plan.service else None
        if runners(outer):
            raise ValueError("The dev instance has runner containers. Wait until it is idle.")
        dev_ci.local_preflight(outer, args.repository)
        workflow = (DRILL_WORKFLOW, DRILL_TEMPLATE) if plan.jobs else (dev_ci.WORKFLOW, dev_ci.TEMPLATE)
        branch = dev_ci.preflight(f"repos/{args.repository}", *workflow)
        try:
            registrations(f"repos/{args.repository}")
        except ERRORS as error:
            raise ValueError(f"Cannot list the repository's runners, which needs admin access to it: {describe(error)}") from None
        where = f"inside {dev_ci.DEV_CONTAINER} ({outer[:12]})"
        say(f"{args.scenario}: {plan.summary}")
        say(f"target: runnerhub-{plan.service}-1 ({target[:12]}) {where}" if target else f"stops nothing {where}")
        if plan.jobs:
            say(f"jobs: {args.jobs}, at most {args.max_parallel} at once, {args.job_seconds}s each")
        if not args.apply:
            say("Dry run: nothing was dispatched or stopped. Add --apply to run it.")
            return 0
        signal.signal(signal.SIGTERM, interrupted)
        if signal.getsignal(signal.SIGHUP) != signal.SIG_IGN:  # nohup keeps the drill running
            signal.signal(signal.SIGHUP, interrupted)
        result, jobs, workers = drill(args.scenario, args.repository, outer, target, control, branch, args)
    # One line, so results can be collected from saved output.
    say("DRILL_RESULT " + json.dumps(result, separators=(",", ":")))
    if args.out:
        with open(args.out, "w", encoding="utf-8") as output:
            json.dump({"result": result, "jobs": jobs, "items": workers}, output, indent=2)
    say(f"{args.scenario}: {result['verdict'].upper()}")
    for reason in result["problems"] + result["untested"]:
        say(f"- {reason}")
    return {"pass": 0, "fail": 1, "incomplete": 3}[result["verdict"]]


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit("[dev-drill] interrupted; check the last lines above for the container's state")
    except (OSError, subprocess.SubprocessError, ValueError, KeyError) as error:
        sys.exit(f"[dev-drill] {error}")
