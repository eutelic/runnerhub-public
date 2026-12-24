import datetime as dt
import fcntl
import json
import re
import signal
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import dev_failure_drill as drill

OUTER, TARGET, CONTROL, RUNNER = "a" * 64, "b" * 64, "c" * 64, "d" * 64
REPO = "owner/tester"
AT = "2026-12-23T10:00:00Z"


def service(name, container):
    return {
        "Id": container, "Name": f"/runnerhub-{name}-1", "State": {"Running": True},
        "Config": {"Image": f"ghcr.io/eutelic/runnerhub-{name}:dev",
                   "Labels": {"com.docker.compose.project": "runnerhub", "com.docker.compose.service": name}},
    }


def job(number, status="completed", conclusion="success", runner=None):
    return {"name": f"soak ({number})", "status": status, "conclusion": conclusion,
            "runner_name": f"r{number}" if runner is None else runner, "created_at": AT, "started_at": AT}


def worker(number, **changes):
    return {"id": f"w{number}", "runnerName": f"r{number}", "state": "deleted", "cleanupOutcome": "removed", "jobId": "j",
            "githubRunnerId": number, "githubDeregistered": True, "jobResult": "succeeded",
            "scope": {"kind": "repository", "owner": "owner", "repository": "tester"},
            "createdAt": dt.datetime.now(dt.timezone.utc).isoformat(), **changes}


class DrillTest(unittest.TestCase):
    def setUp(self):
        self.calls, self.runner_lists, self.status = [], [], "queued"
        self.inner_id, self.ids = "inner", TARGET
        self.container, self.control = service("scaleset", TARGET), service("control", CONTROL)
        self.control_ids, self.runner_ids, self.history_errors, self.api_errors = CONTROL, RUNNER, [], {}
        self.handlers, self.on_sleep = {}, []
        self.runner = {"Id": RUNNER, "Config": {"Labels": {
            "io.runnerhub.role": "runner", "io.runnerhub.runner-name": "r1", "io.runnerhub.worker": "w1"}}}
        self.job_lists, self.workers = [[job(1)]], [worker(1)]
        self.registered, self.earlier, self.statuses = [], [], []
        self.outer = f"true true {OUTER}\n"
        self.dispatched, self.printed, self.start_errors, self.clock = 0, [], [], 0
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        for target, replacement in (
                ("subprocess.run", self.docker), ("time.sleep", self.sleep), ("time.monotonic", lambda: self.clock), ("builtins.print", lambda *text, **_: self.printed.append(" ".join(text))),
                ("signal.signal", self.handlers.__setitem__)):
            self.start(patch(target, replacement))
        self.start(patch.object(drill, "LOCK", Path(folder.name) / "lock"))
        self.start(patch.object(drill.dev_ci, "api", self.api))
        self.preflight = self.start(patch.object(drill.dev_ci, "preflight", return_value="main"))
        self.local_preflight = self.start(patch.object(drill.dev_ci, "local_preflight"))
        self.watch = self.start(patch.object(drill.dev_ci, "watch", return_value=0))

    def start(self, patcher):
        self.addCleanup(patcher.stop)
        return patcher.start()

    def sleep(self, seconds):
        self.clock += seconds
        if self.on_sleep:
            self.on_sleep.pop(0)()

    def docker(self, command, **_):
        self.assertEqual(command[0], "docker")
        if command[1] == "inspect":
            self.assertEqual(command[-1], "runnerhub-dev-docker")
            out = self.outer
        elif command[1] == "info":
            out = "host"
        else:
            # Anything else must run inside the verified dev container.
            self.assertEqual(command[1:4], ["exec", self.outer.split()[-1], "docker"])
            verb = command[4]
            if verb == "info":
                out = self.inner_id
            elif verb == "inspect":
                out = json.dumps([self.control if command[-1] in self.control_ids else
                                  self.runner if command[-1] in self.runner_ids else self.container])
            elif verb == "exec":
                self.assertEqual(command[5], CONTROL)
                self.assertRegex(command[-1], "^/api/v1/workers/history")
                error = self.history_errors.pop(0) if self.history_errors else None
                if isinstance(error, Exception):
                    raise error
                limit, offset = (int(re.search(rf"{key}=(\d+)", command[-1])[1]) for key in ("limit", "offset"))
                out = error or json.dumps({"items": self.workers[offset:offset + limit], "hasMore": len(self.workers) > offset + limit})
            elif verb == "ps" and "label=io.runnerhub.runner-name=r1" in command:
                out = self.runner_ids
            elif verb == "ps" and "label=com.docker.compose.service=control" in command:
                out = self.control_ids
            elif verb == "ps" and "label=io.runnerhub.role=runner" in command:
                out = self.runner_lists.pop(0) if self.runner_lists else ""
            elif verb == "ps":
                out = self.ids
            else:
                self.assertIn(verb, ("stop", "kill", "start"))
                self.assertIn(command[5:], ([TARGET], [CONTROL], [RUNNER]))
                self.calls.append(verb + {CONTROL: " control", RUNNER: " runner"}.get(command[5], ""))
                if verb == "start" and self.start_errors:
                    raise self.start_errors.pop(0)
                out = ""
        return subprocess.CompletedProcess(command, 0, out)

    def api(self, path, payload=None):
        if payload is None:
            path, _, query = path.partition("?")
            for ending, errors in self.api_errors.items():
                if path.endswith(ending) and errors and (error := errors.pop(0)):
                    raise error
            page = int(re.search(r"&page=(\d+)", query)[1]) if query else 1

            def paged(key, found):
                return {key: found[(page - 1) * 100:page * 100], "total_count": len(found)}

            if path.endswith("/runners"):
                # Runners from before the dispatch, then those left at the end.
                return paged("runners", self.registered if self.dispatched else self.earlier)
            if path.endswith("/jobs"):
                return paged("jobs", self.job_lists.pop(0) if len(self.job_lists) > 1 else self.job_lists[0])
            return {"status": self.statuses.pop(0) if self.statuses else self.status}
        if path.endswith("/runs/7/cancel"):
            self.calls.append("cancel")
            return {}
        self.payload = payload
        self.dispatched += 1
        self.calls.append("dispatch")
        return {"workflow_run_id": 7}

    def result(self):
        line = [line for line in self.printed if line.startswith("DRILL_RESULT ")][-1]
        return json.loads(line.partition(" ")[2])

    def assertProblem(self, pattern, kind="problems"):
        self.assertRegex("\n".join(self.result()[kind]), pattern)

    def run_drill(self, scenario="listener-queued", *options):
        return drill.main([scenario, REPO, *options])

    def test_default_changes_nothing(self):
        self.assertEqual(self.run_drill(), 0)
        self.assertEqual(self.calls, [])

    def test_order_of_each_scenario(self):
        self.run_drill("listener-queued", "--apply")
        self.assertEqual(self.calls, ["stop", "dispatch", "start"])
        self.calls.clear()
        self.runner_lists = ["", "", "runner", "runner", ""]
        self.run_drill("listener-running", "--apply")
        self.assertEqual(self.calls, ["dispatch", "kill", "start"])
        self.calls.clear()
        self.container["Name"] = "/runnerhub-agent-1"
        self.container["Config"]["Image"] = "ghcr.io/eutelic/runnerhub-agent:dev"
        self.container["Config"]["Labels"]["com.docker.compose.service"] = "agent"
        self.run_drill("host-queued", "--apply")
        self.assertEqual(self.calls, ["stop", "dispatch", "start"])

    def test_refuse_ambiguous_ownership(self):
        def label(key, value):
            return lambda: self.container["Config"]["Labels"].update({key: value})

        for name, change in {
                "no ownership label": lambda: setattr(self, "outer", f"true <no value> {OUTER}"),
                "stopped instance": lambda: setattr(self, "outer", f"false true {OUTER}"),
                "host's own daemon": lambda: setattr(self, "inner_id", "host"),
                "no target": lambda: setattr(self, "ids", ""),
                "two targets": lambda: setattr(self, "ids", f"{TARGET}\n{'c' * 64}"),
                "other name": lambda: self.container.update(Name="/runnerhub-agent"),
                "other project": label("com.docker.compose.project", "other"),
                "a worker": label("io.runnerhub.worker", "worker-1"),
                "other image": lambda: self.container["Config"].update(Image="example/runnerhub-scaleset:dev"),
                "stopped target": lambda: self.container["State"].update(Running=False),
                "busy instance": lambda: setattr(self, "runner_lists", ["runner"])}.items():
            with self.subTest(name):
                saved = json.dumps(self.container), self.outer, self.inner_id, self.ids
                change()
                with self.assertRaises(ValueError):
                    self.run_drill("listener-queued", "--apply")
                self.assertEqual(self.calls, [])
                container, self.outer, self.inner_id, self.ids = saved
                self.container = json.loads(container)

    def test_refuse_while_instance_is_locked(self):
        with drill.LOCK.open("a") as held:
            fcntl.flock(held, fcntl.LOCK_EX)
            with self.assertRaises(ValueError):
                self.run_drill("listener-queued", "--apply")
        self.assertEqual(self.calls, [])

    def test_target_is_always_started_again(self):
        self.status = "completed"  # another runner took the job
        self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
        self.assertProblem("Another runner")
        self.assertEqual(self.calls, ["stop", "dispatch", "start"])

    def test_start_is_retried_once_and_keeps_the_first_error(self):
        restore = f"docker exec {OUTER} docker start {TARGET}"
        failed = subprocess.CalledProcessError(1, "docker")
        self.start_errors = [failed]
        self.assertEqual(self.run_drill("listener-queued", "--apply"), 0)
        self.assertEqual(self.calls, ["stop", "dispatch", "start", "start"])
        self.assertIn(restore, " ".join(self.printed))

        # An interrupt while starting still starts the container, then stops the drill.
        self.calls.clear()
        self.start_errors = [KeyboardInterrupt()]
        with self.assertRaises(KeyboardInterrupt):
            self.run_drill("listener-queued", "--apply")
        self.assertEqual(self.calls, ["stop", "dispatch", "start", "start"])

        for errors in ([failed, failed], [KeyboardInterrupt(), KeyboardInterrupt()], [failed, KeyboardInterrupt()]):
            self.calls.clear()
            self.printed.clear()
            self.start_errors = list(errors)
            self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
            self.assertEqual(self.calls, ["stop", "dispatch", "start", "start"])
            self.assertIn(restore, self.printed[-1])

        self.start_errors = [failed, failed]
        self.status = "completed"
        self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
        self.assertProblem("Another runner(.|\n)*still stopped")
        self.assertIn(restore, self.printed[-1])

    def test_failed_job_fails_the_drill(self):
        self.watch.return_value = 1
        self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
        self.assertProblem("did not succeed")

    def test_leftovers_fail_any_drill(self):
        for name, change in {
                "worker not deleted": lambda: self.workers[0].update(state="cleanup_pending"),
                "host lost": lambda: self.workers[0].update(hostLostAt=AT),
                "cleanup unverified": lambda: self.workers[0].update(cleanupOutcome="unverified"),
                "registration left": lambda: self.workers[0].update(githubDeregistered=False),
                "runner that never got a job": lambda: self.workers.append(worker(2, jobId="", githubDeregistered=False)),
                "unassigned worker's cleanup failed": lambda: self.workers.append(worker(2, jobId="", cleanupOutcome="failed")),
                "unassigned worker's create unconfirmed": lambda: self.workers.append(
                    worker(2, jobId="", cleanupOutcome="", unconfirmedCreate=True)),
                "organization runner": lambda: self.workers[0].update(scope={"kind": "organization", "owner": "owner"}),
                "GitHub still lists it": lambda: self.registered.append({"id": 1, "name": "r1"}),
                "GitHub lists a runner without a record": lambda: self.registered.append({"id": 77, "name": "leaked"}),
                "outcome not recorded": lambda: self.workers[0].update(jobResult=""),
                "no record": lambda: self.workers.clear()}.items():
            with self.subTest(name):
                self.dispatched, self.workers, self.registered = 0, [worker(1)], []
                change()
                self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
        # Earlier workers and runners are not this drill's, and a worker may never have had a container.
        self.workers = [worker(1), worker(9, state="failed", createdAt="2026-01-01T00:00:00Z"),
                        worker(2, jobId="", cleanupOutcome="", githubRunnerId=0)]
        self.registered = self.earlier = [{"id": 5, "name": "elsewhere"}]
        self.dispatched = 0
        self.assertEqual(self.run_drill("listener-queued", "--apply"), 0)

    def fleet(self, scenario, during, after, *options, workers=None):
        """Run a drill-workflow scenario whose jobs look like during, then like after."""
        self.calls.clear()
        self.dispatched, self.status = 0, "completed"
        self.job_lists = [*during, after]
        self.workers = [worker(n) for n in range(1, len(after) + 1)] if workers is None else workers
        return self.run_drill(scenario, "--apply", *options)

    def target(self, name):
        self.container = service(name, TARGET)

    def test_burst_dispatches_all_jobs_and_stops_nothing(self):
        self.assertEqual(self.fleet("burst", [], [job(n) for n in range(1, 13)]), 0)
        self.assertEqual(self.calls, ["dispatch"])
        self.assertEqual(json.loads(self.payload["inputs"]["indexes"]), list(range(1, 13)))
        self.assertEqual(self.payload["inputs"]["max_parallel"], "12")
        self.assertEqual(self.preflight.call_args.args[1:], (drill.DRILL_WORKFLOW, drill.DRILL_TEMPLATE))
        for after in ([job(1), job(2, runner="r1")], [job(1), job(2, conclusion="failure")], [job(1), job(2, runner="")], [job(1)]):
            with self.subTest(after=after):
                self.assertEqual(self.fleet("burst", [], after, "--jobs", "2"), 1)

    def test_cancel_waits_for_running_and_queued_jobs(self):
        during = [[job(1, "queued", None, ""), job(2, "queued", None, "")],
                  [job(1, "in_progress", None), job(2, "queued", None, "")]]
        after = [job(1, conclusion="cancelled"), job(2, conclusion="cancelled", runner="")]
        self.assertEqual(self.fleet("cancel", during, after, "--jobs", "2", workers=[worker(1, jobResult="canceled")]), 0)
        self.assertEqual(self.calls, ["dispatch", "cancel"])
        self.assertEqual(self.fleet("cancel", during, [job(1), job(2)], "--jobs", "2"), 1)

    QUEUED = [job(1, "in_progress", None), job(2, "queued", None, "")]
    BOTH = [job(1, "in_progress", None), job(2, "in_progress", None)]
    BUSY = [job(1, "in_progress", None)]

    def test_control_restart_with_running_and_queued_jobs(self):
        self.assertEqual(self.fleet("control-running", [self.QUEUED, self.QUEUED], [job(1), job(2)], "--jobs", "2"), 0)
        self.assertEqual(self.calls, ["dispatch", "stop control", "start control"])

    def test_no_queued_job_is_incomplete(self):
        # Every job got a runner at once: nothing is stopped or cancelled.
        for scenario in ("control-running", "cancel"):
            with self.subTest(scenario):
                self.assertEqual(self.fleet(scenario, [self.BOTH], [job(1), job(2)], "--jobs", "2"), 3)
                self.assertEqual(self.calls, ["dispatch"])
                self.assertProblem("No job was left waiting", "untested")
        # The queued job had a runner on its way, which took it during the outage.
        self.assertEqual(self.fleet("control-running", [self.QUEUED, self.BOTH], [job(1), job(2)], "--jobs", "2"), 3)
        self.assertProblem("while the control plane was down", "untested")
        after = [job(1, conclusion="cancelled"), job(2, conclusion="cancelled", runner="")]
        self.assertEqual(self.fleet("cancel", [self.QUEUED], after, "--jobs", "2"), 3)
        self.assertProblem("already had a runner", "untested")

    def test_waits_for_every_job_before_judging_the_queue(self):
        # GitHub can list the running job before it lists the one that should queue.
        self.assertEqual(self.fleet("control-running", [self.BUSY, self.BOTH], [job(1), job(2)], "--jobs", "2"), 3)
        self.assertEqual(self.calls, ["dispatch"])

    def test_agent_killed_during_a_job(self):
        self.target("agent")
        self.statuses = ["in_progress"]
        self.assertEqual(self.fleet("agent-running", [self.BUSY], [job(1)]), 0)
        self.assertEqual(self.calls, ["dispatch", "kill", "start"])
        self.assertEqual(self.fleet("agent-running", [self.BUSY], [job(1)]), 3)  # Ended during the outage.
        self.assertProblem("ended while the agent was down", "untested")
        self.assertEqual(self.fleet("agent-running", [], [job(1)]), 3)
        self.assertEqual(self.calls, ["dispatch"])
        self.assertProblem("finished before", "untested")

    def test_lost_host_kills_only_the_jobs_runner(self):
        self.target("agent")
        failed = [worker(1, jobResult="")]
        self.assertEqual(self.fleet("host-lost", [self.BUSY], [job(1, conclusion="failure")], workers=failed), 0)
        self.assertEqual(self.calls, ["dispatch", "kill", "kill runner", "start"])
        for conclusion in ("success", "cancelled"):
            self.assertEqual(self.fleet("host-lost", [self.BUSY], [job(1, conclusion=conclusion)]), 1)
            self.assertProblem(f"concluded {conclusion}")

    def test_refuse_unclear_runner_container(self):
        self.target("agent")
        for name, change in {
                "no container": lambda: setattr(self, "runner_ids", ""),
                "two containers": lambda: setattr(self, "runner_ids", f"{RUNNER}\n{'e' * 64}"),
                "other ID": lambda: self.runner.update(Id="e" * 64),
                "not a runner": lambda: self.runner["Config"]["Labels"].update({"io.runnerhub.role": "dind"}),
                "other runner": lambda: self.runner["Config"]["Labels"].update({"io.runnerhub.runner-name": "r2"}),
                "no worker": lambda: self.runner["Config"]["Labels"].update({"io.runnerhub.worker": ""})}.items():
            with self.subTest(name):
                saved = json.dumps(self.runner)
                change()
                self.assertEqual(self.fleet("host-lost", [self.BUSY], [job(1, conclusion="failure")]), 1)
                self.assertProblem("Refusing")
                self.assertEqual(self.calls, ["dispatch", "cancel"])
                self.runner, self.runner_ids = json.loads(saved), RUNNER

    def test_lost_host_waits_for_the_next_removal_attempt(self):
        self.target("agent")
        held = [worker(1, jobResult="", githubDeregistered=False)]

        def removed():
            if self.clock < 60 + 960:
                self.on_sleep.append(removed)
            else:
                held[0]["githubDeregistered"] = True

        self.on_sleep = [removed]
        self.assertEqual(self.fleet("host-lost", [self.BUSY], [job(1, conclusion="failure")], workers=held), 0)

    def test_refuse_if_the_instance_changes_after_the_check(self):
        """Every scenario checks ownership again right before its first change."""
        other = "e" * 64
        for scenario in drill.SCENARIOS:
            stops = drill.SCENARIOS[scenario].service
            changes = {"daemon": lambda: setattr(self, "outer", f"true true {other}"),
                       "control": lambda: (setattr(self, "control_ids", other), self.control.update(Id=other))}
            if stops and stops != "control":
                changes["target"] = lambda: (setattr(self, "ids", other), self.container.update(Id=other))
            for name, change in changes.items():
                with self.subTest(scenario, changed=name):
                    self.outer, self.control_ids, self.ids = f"true true {OUTER}\n", CONTROL, TARGET
                    self.control, self.container = service("control", CONTROL), service(stops or "scaleset", TARGET)
                    self.local_preflight.side_effect = lambda *_, change=change: change()
                    with self.assertRaisesRegex(ValueError, "changed since"):
                        self.fleet(scenario, [self.QUEUED], [job(1)])
                    self.assertEqual(self.calls, [])

    def test_refuse_ambiguous_control_container(self):
        for name, change in {
                "none": lambda: setattr(self, "control_ids", ""),
                "two": lambda: setattr(self, "control_ids", f"{CONTROL}\n{'e' * 64}"),
                "other name": lambda: self.control.update(Name="/runnerhub-control"),
                "other ID": lambda: self.control.update(Id="e" * 64),
                "a worker": lambda: self.control["Config"]["Labels"].update({"io.runnerhub.worker": "w"}),
                "stopped": lambda: self.control["State"].update(Running=False)}.items():
            with self.subTest(name):
                self.control, self.control_ids = service("control", CONTROL), CONTROL
                change()
                with self.assertRaisesRegex(ValueError, "Refusing"):
                    self.fleet("control-running", [self.QUEUED], [job(1), job(2)], "--jobs", "2")
                self.assertEqual(self.calls, [])

    def test_signals_start_the_stopped_container_again(self):
        """Ctrl+C, SIGTERM and a dropped SSH session, in every scenario that stops something."""
        for scenario, plan in drill.SCENARIOS.items():
            for number in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
                if not plan.service:
                    continue
                with self.subTest(scenario, signal=number.name):
                    self.target(plan.service)
                    self.handlers.clear()
                    self.handlers[signal.SIGINT] = signal.default_int_handler
                    self.runner_lists = ["", "runner"]
                    # The first sleep after the container stops is the outage.
                    self.on_sleep = [lambda: self.handlers[number](number, None)]
                    during = [self.QUEUED] if scenario == "control-running" else [self.BUSY]
                    options = ["--jobs", "2"] if scenario == "control-running" else []
                    with self.assertRaises(KeyboardInterrupt):
                        self.fleet(scenario, during, [job(1)], *options)
                    name = " control" if plan.service == "control" else ""
                    self.assertIn(self.calls[-2 if plan.jobs else -1], ["start" + name])
                    self.assertTrue(any(call in ("stop" + name, "kill") for call in self.calls))

    def test_nohup_is_respected(self):
        with patch("signal.getsignal", return_value=signal.SIG_IGN):
            self.run_drill("listener-queued", "--apply")
        self.assertNotIn(signal.SIGHUP, self.handlers)

    def test_closed_terminal_does_not_prevent_the_restart(self):
        failed = subprocess.CalledProcessError(1, "docker")
        self.start_errors = [failed]
        with patch("builtins.print", side_effect=OSError):
            self.assertEqual(self.run_drill("listener-queued", "--apply"), 0)
        self.assertEqual(self.calls, ["stop", "dispatch", "start", "start"])

    def test_waits_until_the_outcome_is_recorded(self):
        self.workers = [worker(1, jobResult="")]
        self.on_sleep = [lambda: None, lambda: None, lambda: self.workers[0].update(jobResult="succeeded")]
        self.assertEqual(self.run_drill("listener-queued", "--apply"), 0)

    def test_unreadable_history_is_a_problem(self):
        failed = subprocess.CalledProcessError(1, "docker")
        for errors in ([failed], ["not json"], ["{}"], ["[]"], ['{"items": [{}], "hasMore": false}'], [failed, "not json", failed]):
            with self.subTest(errors=errors):
                self.history_errors = list(errors)
                self.assertEqual(self.run_drill("listener-queued", "--apply"), 0)
        self.job_lists = [[job(1, runner="")]]
        for error in (failed, "not json"):
            with self.subTest(always=error):
                self.history_errors = [error] * 200
                self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
                self.assertProblem("Could not read RunnerHub's worker history")

    def test_all_pages_are_read(self):
        jobs = [job(n) for n in range(1, 101)]
        many = [worker(n) for n in range(1, 101)]
        self.assertEqual(self.fleet("burst", [], jobs, "--jobs", "100", workers=many), 0)
        self.assertEqual(self.fleet("burst", [], jobs, "--jobs", "100", workers=[*many, worker(101, state="failed")]), 1)
        self.assertProblem("w101 is failed")
        self.earlier = [{"id": n, "name": f"old{n}"} for n in range(100)]
        self.registered = [*self.earlier, {"id": 100, "name": "leaked"}]
        self.assertEqual(self.fleet("burst", [], jobs, "--jobs", "100", workers=many), 1)
        self.assertProblem("still lists runner leaked")

    def test_short_github_errors_are_survived(self):
        failed = subprocess.CalledProcessError(1, "gh")
        timeout = subprocess.TimeoutExpired("gh", 30)
        self.api_errors = {"/runs/7": [failed, timeout], "/jobs": [failed], "/runners": [None, None, failed, ValueError("bad JSON")]}
        self.assertEqual(self.fleet("burst", [], [job(1), job(2)], "--jobs", "2"), 0)
        self.assertEqual(self.calls, ["dispatch"])

    def test_errors_after_the_dispatch_are_in_the_result(self):
        failed = subprocess.CalledProcessError(1, ["gh", "api"])
        out = drill.LOCK.parent / "drill.json"
        for name, change, pattern, cancelled in (
                ("polling", lambda: self.api_errors.update({"/runs/7": [failed] * 99}), "gh failed with exit status 1", True),
                ("run never ends", lambda: self.statuses.extend(["queued"] * 999), "Timed out waiting for the run", True),
                ("jobs", lambda: self.api_errors.update({"/jobs": [failed] * 99}), "Could not list the jobs", False),
                ("runners", lambda: self.api_errors.update({"/runners": [None, None, *[failed] * 999]}), "Could not list the repository's runners", False),
                ("containers", lambda: setattr(self, "runner_lists", ["", *["left"] * 99]), "runner container left is left", False)):
            with self.subTest(name):
                self.api_errors, self.statuses, self.runner_lists = {}, [], []
                out.unlink(missing_ok=True)
                change()
                self.assertEqual(self.fleet("burst", [], [job(1), job(2)], "--jobs", "2", "--out", str(out)), 1)
                self.assertProblem(pattern)
                self.assertEqual(json.loads(out.read_text())["result"]["verdict"], "fail")
                self.assertEqual(self.calls, ["dispatch", "cancel"] if cancelled else ["dispatch"])

    def test_check_needs_the_runner_list(self):
        self.api_errors = {"/runners": [subprocess.CalledProcessError(1, "gh")] * 9}
        with self.assertRaisesRegex(ValueError, "admin access"):
            self.run_drill()

    def test_dispatch_is_never_repeated(self):
        with patch.object(drill.dev_ci, "api", side_effect=lambda path, payload=None: self.api(path) if payload is None else self.fail_dispatch()):
            self.assertEqual(self.run_drill("listener-queued", "--apply"), 1)
        self.assertEqual(self.calls, ["stop", "dispatch", "start"])
        self.assertProblem("gh failed(.|\n)*GitHub lists 0 of 1 jobs")

    def fail_dispatch(self):
        self.calls.append("dispatch")
        raise subprocess.CalledProcessError(1, ["gh"])

    def test_failed_drill_cancels_its_run(self):
        with patch.object(drill, "wait", side_effect=KeyboardInterrupt), self.assertRaises(KeyboardInterrupt):
            self.fleet("burst", [], [job(1)])
        self.assertEqual(self.calls, ["dispatch", "cancel"])

    def test_options_are_checked_before_docker(self):
        for options in (["listener-queued", "--jobs", "2"], ["host-lost", "--jobs", "2"], ["burst", "--jobs", "101"],
                        ["burst", "--max-parallel", "13"], ["agent-running", "--job-seconds", "60"],
                        ["cancel", "--jobs", "1"], ["control-running", "--jobs", "4", "--max-parallel", "2"]):
            with self.subTest(options), patch("sys.stderr"), self.assertRaises(SystemExit):
                self.run_drill(options[0], *options[1:])
        self.assertEqual(self.calls, [])

    def test_queue_to_start(self):
        jobs = [dict(job(n), started_at=f"2026-12-23T10:00:{n:02}Z") for n in range(1, 21)]
        self.assertEqual(drill.queue_to_start([*jobs, job(21, runner="")]), {"p50": 10, "p95": 19, "max": 20})
        self.assertEqual(drill.queue_to_start([]), {})

    def test_out_can_be_judged_as_a_soak(self):
        out = drill.LOCK.parent / "drill.json"
        self.fleet("burst", [], [job(n) for n in range(1, 13)], "--out", str(out))
        saved = json.loads(out.read_text())
        self.assertEqual((len(saved["jobs"]), len(saved["items"]), saved["result"]["verdict"]), (12, 12, "pass"))
        self.assertIn("name: soak (${{ matrix.index }})", drill.DRILL_TEMPLATE.read_text())


if __name__ == "__main__":
    unittest.main()
