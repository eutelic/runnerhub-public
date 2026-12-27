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
HISTORY_OFFSET_LIMIT = 100000  # the largest offset the history API accepts
LIST_PAGE_LIMIT = 100  # 10,000 items, GitHub's limit of runners for one repository
say = dev_ci.say  # a closed terminal must not stop the drill from starting the container again
ERRORS = (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError)


class TimedOut(ValueError):
    pass


class Refused(ValueError):
    pass


class Untested(Exception):
    """The jobs never reached the state that the scenario is about."""


def describe(error):
    if isinstance(error, subprocess.CalledProcessError):
        return f"{error.cmd[0]} failed with exit status {error.returncode}"
    if isinstance(error, subprocess.TimeoutExpired):
        return f"{error.cmd[0]} did not finish in {error.timeout} seconds"
    return f"{type(error).__name__}: {error}" if isinstance(error, (KeyError, TypeError, AttributeError)) else str(error) or type(error).__name__


def docker(*args, **options):
    return subprocess.run(["docker", *args], text=True, stdout=subprocess.PIPE, check=True, timeout=90, **options).stdout.strip()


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
    """Restart the container, retrying once. Return the problem instead of raising
    it, so that it cannot hide the error that ended the drill.

    restart, unlike start, waits for a stop that is still under way. docker gets
    its own session so that Ctrl+C does not reach it.
    """
    for _ in range(2):
        try:
            docker("exec", outer, "docker", "restart", target, start_new_session=True)
            found = json.loads(docker("exec", outer, "docker", "inspect", "--type", "container", target,
                                      start_new_session=True))[0]
            if not found["State"]["Running"]:
                raise ValueError("it is not running")
            say(f"started {target[:12]}")
            return None
        except (OSError, subprocess.SubprocessError, ValueError, KeyError, IndexError, TypeError) as error:
            say(f"Could not start {target[:12]}: {describe(error)}")
    say(f"{target[:12]} IS STILL STOPPED. Start it with: {command}")
    return f"The container is still stopped. Start it with: {command}"


def control_get(outer, control, path):
    """Read the dev control plane's API. The key stays inside its container."""
    return json.loads(docker("exec", outer, "docker", "exec", control, "sh", "-ec", """
        printf 'Authorization: Bearer %s\\n' "$RUNNERHUB_ADMIN_KEY" |
          curl -fsS --max-time 20 --header @- "http://127.0.0.1:8080$1"
        """, "get", path))


def timeless(worker):
    created = worker["createdAt"]
    return not created or created.startswith("0001-")  # Go's zero time


def workers_since(outer, control, started):
    """Every worker created since started, including those that never got a job."""
    found = []
    for offset in range(0, HISTORY_OFFSET_LIMIT + 1, 100):
        page = control_get(outer, control, f"/api/v1/workers/history?limit=100&offset={offset}&excludeDiagnostics=true")
        found += [worker for worker in page["items"] or [] if timeless(worker) or worker["createdAt"][:19] >= started]
        if not page["hasMore"]:
            return found
    raise ValueError("The worker history has more records than its API can page through.")


def leftovers(workers, repository):
    """What RunnerHub has not confirmed as removed."""
    bad = []
    for worker in workers:
        outcome = worker.get("cleanupOutcome")
        # A worker that was given up before it had a container or a job has nothing to confirm.
        never_created = not outcome and not worker.get("jobId") and not worker.get("unconfirmedCreate")
        if timeless(worker):
            bad.append(f"{worker.get('id')} has no creation time, so it may be this drill's")
        if worker.get("state") != "deleted" or worker.get("hostLostAt"):
            bad.append(f"{worker.get('id')} is {worker.get('state')}{', host lost' if worker.get('hostLostAt') else ''}")
        elif outcome not in ("removed", "already-gone") and not never_created:
            bad.append(f"{worker.get('id')} has cleanup outcome {outcome or 'none'}")
        if worker.get("githubRunnerId") and not worker.get("githubDeregistered"):
            bad.append(f"{worker.get('id')} may still be registered on GitHub")
        scope = worker.get("scope") or {}
        if f"{scope.get('owner')}/{scope.get('repository')}".lower() != repository.lower():
            bad.append(f"{worker.get('id')} is not registered with the repository, so its runner cannot be checked on GitHub")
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
    for page in range(1, LIST_PAGE_LIMIT + 1):
        data = dev_ci.read(f"{path}?per_page=100&page={page}")
        if not data[key] and len(found) < data["total_count"]:
            time.sleep(5)
            data = dev_ci.read(f"{path}?per_page=100&page={page}")
            if not data[key] and len(found) < data["total_count"]:
                raise ValueError(f"GitHub listed {len(found)} of {data['total_count']} {key}.")
        found += data[key]
        if not data[key] or len(found) >= data["total_count"]:
            return found
    raise ValueError(f"GitHub lists more {key} than the drill reads.")


def registrations(repo):
    """The repository's GitHub runners by ID, with or without a RunnerHub record."""
    return {runner["id"]: runner["name"] for runner in list_all(f"{repo}/actions/runners", "runners")}


def drill(scenario, repository, outer, target, control, branch, args):
    """Run one scenario. Return its result, the records behind it and whether
    it was interrupted.

    After the first refusal check, an error or an interrupt becomes a problem in
    the result, so that there is always a verdict to write.
    """
    repo, plan = f"repos/{repository}", SCENARIOS[scenario]
    workflow = Path(DRILL_WORKFLOW if plan.jobs else dev_ci.WORKFLOW).name
    began, started = time.monotonic(), dt.datetime.now(dt.timezone.utc).isoformat()[:19]
    run, active, problems, untested = None, [], [], []
    found, workers, unread = [], [], "not read"
    registered, works, cancelled, judging, stopped_by_signal = None, True, False, False, False
    ended, queued_with_runner = None, set()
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

    def queued(job):
        """Whether the job still waits for a runner. GitHub can name one before the job starts."""
        return job["status"] not in ("in_progress", "completed") and not job["runner_name"]

    def jobs():
        listed = list_all(f"{repo}/actions/runs/{run}/jobs", "jobs")
        queued_with_runner.update(str(job.get("name")) for job in listed
                                  if job.get("status") == "queued" and job.get("runner_name"))
        return listed

    def completed():
        return dev_ci.read(f"{repo}/actions/runs/{run}")["status"] == "completed"

    def in_position():
        """Note the running jobs. True once one runs and, with several jobs, another still waits."""
        nonlocal active
        found = jobs()
        active = [job for job in found if job["status"] == "in_progress" and job["runner_name"]]
        waiting = [job for job in found if queued(job)]
        if len(found) == args.jobs:
            if all(job["status"] == "completed" for job in found):
                raise Untested("The jobs finished before the drill could act.")
            if args.jobs > 1 and not waiting:
                raise Untested("No job was left waiting for a runner. Use more --jobs than the pool can hold.")
        return active and (args.jobs == 1 or waiting)

    def outage():
        """Stop the target, wait and start it again. Return whether it runs again."""
        victim = verified_runner(outer, active[0]["runner_name"]) if scenario == "host-lost" else None
        restore = f"docker exec {outer} docker restart {target}"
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
            if scenario == "control-running" and not any(queued(job) for job in jobs()):
                # Runners that existed before the outage may have taken every job.
                untested.append("No job was still queued while the control plane was down. Use more --jobs.")
            if scenario == "agent-running" and completed():
                untested.append("The job ended while the agent was down. Use a longer --job-seconds.")
        except Exception as error:
            problems.append(describe(error))
        finally:
            try:
                stuck, cut_short = start_again(outer, target, restore), False
            except KeyboardInterrupt:
                # Only the first signal raises, so nothing can cut this one short.
                stuck, cut_short = start_again(outer, target, restore), True
            if stuck:
                problems.append(stuck)  # recorded even if an interrupt is on its way
        if cut_short:
            raise KeyboardInterrupt
        return not stuck

    def judged(what, check, default):
        """A record that cannot be read is a problem, never a reason to lose the result."""
        try:
            return check()
        except Exception as error:
            problems.append(f"Could not judge {what}: {describe(error)}")
            return default

    def settled():
        """Read RunnerHub's and GitHub's records. True once nothing is left and every outcome is recorded."""
        nonlocal workers, unread
        try:
            workers, unread = workers_since(outer, control, started), None
        except ERRORS as error:
            unread = describe(error)
            return False
        if leftovers(workers, repository) or not broken and job_problems(found, workers, want):
            return False
        try:
            return not registrations(repo).keys() - registered.keys()
        except ERRORS:
            return False  # Reported by the last reading below.

    try:
        try:
            # Check ownership again right before the first change.
            try:
                same = (verified_daemon() == outer and verified_target(outer, "control") == control
                        and (not target or verified_target(outer, plan.service) == target))
            except ERRORS as error:
                raise Refused(describe(error)) from None
            if not same:
                raise Refused("The dev instance changed since it was checked. Refusing.")
            registered = registrations(repo)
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
            except Exception as error:
                problems.append(describe(error))
            if problems and run and plan.jobs:
                cancel_quietly(repo, run)
            ended = time.monotonic()

            if run:
                try:
                    found = jobs()
                except Exception as error:
                    problems.append(f"Could not list the jobs: {describe(error)}")
            broken = bool(problems)

            # A stopped container cannot clean up, so do not wait for it. What is still
            # wrong after the wait is judged below.
            for what, seconds, ready in (("runner containers to be removed", 180, lambda: not runners(outer)),
                                         ("workers to be cleaned up", plan.settle, settled)):
                try:
                    wait(what, seconds if works else 0, ready, 5)
                except TimedOut as error:
                    say(str(error))
                except Exception as error:
                    problems.append(f"{what}: {describe(error)}")
            try:
                problems += [f"runner container {each[:12]} is left" for each in runners(outer)]
            except Exception as error:
                problems.append(f"Could not list runner containers: {describe(error)}")
            try:
                left = registrations(repo)
                problems += [f"GitHub still lists runner {left[each]}" for each in sorted(left.keys() - registered.keys())]
            except Exception as error:
                problems.append(f"Could not list the repository's runners: {describe(error)}")
            judging = True
            ignore_signals()  # Nothing slow is left, so nothing may stop the result from being written.
        except Refused:
            raise
        except Exception as error:
            problems.append(f"The drill could not finish: {describe(error)}")
            if run and plan.jobs:
                cancel_quietly(repo, run)
            ignore_signals()
    except KeyboardInterrupt:
        ignore_signals()
        stopped_by_signal = True
        problems.append("The drill was interrupted before it could judge the jobs and the cleanup.")
        if run and plan.jobs:
            cancel_quietly(repo, run)

    if judging:
        if unread:
            problems.append(f"Could not read RunnerHub's worker history: {unread}")
        problems += judged("the jobs", lambda: job_problems(found, workers, want), [])
        problems += judged("the workers", lambda: leftovers(workers, repository), [])
        if len(found) != max(args.jobs, 1):
            problems.append(f"GitHub lists {len(found)} of {max(args.jobs, 1)} jobs")
        if cancelled and judged("the cancel", lambda: all(job["conclusion"] == "success" for job in found), False):
            problems.append("no job was cancelled")
        if cancelled and len(workers) >= len(found):
            untested.append("Every job already had a runner when the run was cancelled. Use more --jobs than the pool can hold.")
    conclusions = judged("the conclusions", lambda: {
        each: sum(str(job["conclusion"]) == each for job in found)
        for each in sorted({str(job["conclusion"]) for job in found})}, {})
    waits = judged("the queue-to-start times", lambda: queue_to_start(found), {})
    finished = time.monotonic()
    result = {
        "scenario": scenario, "verdict": "fail" if problems else "incomplete" if untested else "pass",
        "problems": problems, "untested": untested, "run": run,
        "startedAt": started + "Z", "jobs": len(found), "workers": len(workers),
        "conclusions": conclusions, "queueToStartSeconds": waits,
        "queuedWithRunner": sorted(queued_with_runner),
        "runSeconds": round((ended or finished) - began), "cleanupSeconds": round(finished - (ended or finished)),
    }
    return result, found, workers, stopped_by_signal


signalled = False


def interrupted(*_):
    """Start the stopped container again and write the result, for the first
    signal only: a second one must not cut either short."""
    global signalled
    if not signalled:
        signalled = True
        raise KeyboardInterrupt


def ignore_signals():
    for number in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(number, signal.SIG_IGN)


def save(path, result, jobs=(), workers=()):
    with open(path, "w", encoding="utf-8") as output:
        json.dump({"result": result, "jobs": list(jobs), "items": list(workers)}, output, indent=2)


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
        global signalled
        signalled = False
        signal.signal(signal.SIGTERM, interrupted)
        for number in (signal.SIGINT, signal.SIGHUP):
            if signal.getsignal(number) != signal.SIG_IGN:  # nohup keeps the drill running
                signal.signal(number, interrupted)
        if args.out:
            # Fails before any change if the file cannot be written, and replaces
            # an earlier drill's verdict in case this one is killed.
            save(args.out, {"scenario": args.scenario, "verdict": "fail", "problems": ["The drill did not finish."]})
        result, jobs, workers, stopped_by_signal = drill(
            args.scenario, args.repository, outer, target, control, branch, args)
    if args.out:
        try:
            save(args.out, result, jobs, workers)
        except (OSError, TypeError, ValueError) as error:
            result["verdict"] = "fail"
            result["problems"].append(f"Could not write {args.out}: {error}")
    # One line, so results can be collected from saved output.
    say("DRILL_RESULT " + json.dumps(result, separators=(",", ":")))
    say(f"{args.scenario}: {result['verdict'].upper()}")
    for reason in result["problems"] + result["untested"]:
        say(f"- {reason}")
    if stopped_by_signal:
        raise KeyboardInterrupt
    return {"pass": 0, "fail": 1, "incomplete": 3}[result["verdict"]]


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        sys.exit("[dev-drill] interrupted; check the last lines above for the container's state")
    except (OSError, subprocess.SubprocessError, ValueError, KeyError) as error:
        sys.exit(f"[dev-drill] {error}")
