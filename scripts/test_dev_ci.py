import base64
import importlib.util
import subprocess
import sys
import tempfile
from pathlib import Path
import json
import os
import unittest
from unittest.mock import call, patch

import dev_ci as ci


REPO = "repos/owner/tester"
META = dict(private=True, archived=False, full_name="owner/tester", default_branch="trunk")
CONTENT = dict(content=base64.b64encode(ci.TEMPLATE.read_bytes()).decode())
ACTIVE = dict(state="active", path=ci.WORKFLOW)
RUN = dict(status="completed", conclusion="success", event="workflow_dispatch", path=ci.WORKFLOW)
JOB = dict(name="smoke", conclusion="success", labels=["runnerhub"], runner_name="dev-1")


class SmokeTest(unittest.TestCase):
    def setUp(self):
        api = patch.object(ci, "api")
        self.api = api.start()
        self.addCleanup(api.stop)
        output = patch("builtins.print")
        output.start()
        self.addCleanup(output.stop)

    def invoke(self, *options):
        with patch("sys.argv", ["ci", "owner/tester", *options]):
            return ci.main()

    def test_check_only_reads(self):
        self.api.side_effect = [META, CONTENT, ACTIVE]
        self.assertEqual(self.invoke("--check"), 0)
        self.assertTrue(all(len(c.args) == 1 for c in self.api.call_args_list))

    def test_refuse_unexpected_target(self):
        for replies in ([dict(META, private=False)], [dict(META, archived=True)],
                        [dict(META, full_name="elsewhere/tester")],
                        [META, dict(content="")], [META, CONTENT, dict(ACTIVE, state="disabled")]):
            with self.subTest(replies=replies):
                self.api.side_effect = replies
                with self.assertRaises(ValueError):
                    self.invoke("--run")
                self.assertTrue(all(len(c.args) == 1 for c in self.api.call_args_list))

    def test_exact_dispatch_and_progress(self):
        self.api.side_effect = [META, CONTENT, ACTIVE, dict(workflow_run_id=42),
                                dict(RUN, status="queued"), RUN, dict(jobs=[JOB])]
        with patch.object(ci.time, "sleep"):
            self.assertEqual(self.invoke("--run"), 0)
        self.assertEqual(self.api.call_args_list[3:], [
            call(f"{REPO}/actions/workflows/runnerhub-smoke.yml/dispatches", {"ref": "trunk"}),
            call(f"{REPO}/actions/runs/42"), call(f"{REPO}/actions/runs/42"),
            call(f"{REPO}/actions/runs/42/jobs")])

    def test_no_guessing_run_id(self):
        self.api.side_effect = [META, CONTENT, ACTIVE, {}]
        with self.assertRaisesRegex(ValueError, "no run ID"):
            self.invoke("--run")

    def test_watch_requires_success_on_expected_worker(self):
        for run, jobs in [(dict(RUN, conclusion="failure"), [JOB]), (RUN, []),
                          (RUN, [dict(JOB, labels=["ubuntu-latest"])]),
                          (RUN, [dict(JOB, runner_name=None)]), (RUN, [dict(JOB, conclusion="skipped")])]:
            self.api.side_effect = [run, dict(jobs=jobs)]
            self.assertEqual(self.invoke("--watch", "42"), 1)

    def test_closed_terminal_does_not_fail_a_pass(self):
        self.api.side_effect = [ValueError("short outage"), dict(RUN, status="queued"), RUN, dict(jobs=[JOB])]
        with patch("builtins.print", side_effect=OSError), patch.object(ci.time, "sleep"):
            self.assertEqual(ci.watch(REPO, 42, 600), 0)

    def test_closed_pipe_keeps_the_exit_status(self):
        read, write = os.pipe()
        os.close(read)
        self.addCleanup(os.close, write)
        script = "import sys, dev_ci; dev_ci.say('lost'); dev_ci.say('lost too'); sys.exit(3)"
        done = subprocess.run([sys.executable, "-c", script], cwd=Path(ci.__file__).parent, stdout=write,
                              stderr=subprocess.PIPE, text=True)
        self.assertEqual((done.returncode, done.stderr), (3, ""))

    @patch("dev_ci.subprocess.run")
    def test_local_refuses_unmarked_or_stopped_daemon_before_dispatch(self, docker):
        docker.return_value.returncode = 0
        for state in ["true false abc", "false true abc", ""]:
            docker.return_value.stdout = state
            with self.assertRaisesRegex(ValueError, "isolated dev instance"):
                self.invoke("--local", "--run")
        self.api.assert_not_called()

    @patch("dev_ci.subprocess.run")
    def test_local_matches_exact_runner_in_pinned_daemon(self, docker):
        since = "2026-12-01T00:00:00Z"
        for events in ["dev-10\n", "", "dev-10\ndev-1\n"]:
            self.api.side_effect = [dict(RUN, created_at=since), dict(jobs=[JOB])]
            docker.side_effect = [ci.subprocess.CompletedProcess([], 0, "true true abc"),
                                  ci.subprocess.CompletedProcess([], 0, events)]
            if "dev-1" in events.splitlines():
                self.assertEqual(self.invoke("--local", "--watch", "42"), 0)
            else:
                with self.assertRaisesRegex(ValueError, "No matching local"):
                    self.invoke("--local", "--watch", "42")
            command = docker.call_args.args[0]
            self.assertEqual(command[:7], ["docker", "exec", "abc", "docker", "events", "--since", since])
            self.assertIn("label=io.runnerhub.role=runner", command)

    def test_watch_rejects_unrelated_run(self):
        self.api.return_value = dict(RUN, path="ci.yml")
        with self.assertRaisesRegex(ValueError, "smoke run"):
            self.invoke("--watch", "42")

    def test_timeout_does_not_cancel(self):
        self.api.return_value = dict(RUN, status="queued")
        with patch.object(ci.time, "monotonic", side_effect=[0, 10]):
            with self.assertRaisesRegex(ValueError, "timed out"):
                self.invoke("--watch", "42", "--timeout", "10")
        self.api.assert_called_once_with(f"{REPO}/actions/runs/42")

    @patch("dev_ci.dev_daemon", return_value="pinned")
    @patch("dev_ci.subprocess.run")
    def test_local_rejects_unavailable_routes_before_dispatch(self, docker, daemon):
        ready = dict(label="runnerhub", status="ready", listenerState="ready", poolId="p1", eligibleHostCount=1)
        cases = [[], [dict(ready, status="missing")], [dict(ready, label="runnerhub-publisher")],
                 [dict(ready, listenerState="stale")], [dict(ready, status="blocked")],
                 [dict(ready, eligibleHostCount=0)],
                 [dict(ready, status="disabled")], [dict(ready, conflict=True)], [ready, ready]]
        for routes in cases:
            with self.subTest(routes=routes):
                self.api.side_effect = [META, CONTENT, ACTIVE]
                report = dict(repository="owner/tester", labelRoutes=routes)
                docker.return_value = ci.subprocess.CompletedProcess([], 0, json.dumps(report))
                with self.assertRaises(ValueError):
                    self.invoke("--run", "--local")
                self.assertTrue(all(len(c.args) == 1 for c in self.api.call_args_list))

    @patch("dev_ci.dev_daemon", return_value="pinned")
    @patch("dev_ci.subprocess.run")
    def test_local_check_and_dispatch_use_same_ready_route(self, docker, daemon):
        route = dict(label="runnerhub", status="ready", listenerState="ready", poolId="p1", eligibleHostCount=1)
        report = dict(repository="Owner/Tester", labelRoutes=[route, dict(route, label="other")])
        docker.return_value = ci.subprocess.CompletedProcess([], 0, json.dumps(report))
        self.api.side_effect = [META, CONTENT, ACTIVE]
        self.assertEqual(self.invoke("--check", "--local"), 0)
        self.assertEqual(self.api.call_count, 3)
        command = docker.call_args.args[0]
        self.assertEqual(command[:6], ["docker", "exec", "pinned", "docker", "exec", "runnerhub-control-1"])
        self.assertEqual(json.loads(command[-1]), {"repository": "owner/tester"})
        self.api.side_effect = [META, CONTENT, ACTIVE, dict(workflow_run_id=42)]
        with patch.object(ci, "watch", return_value=0) as watch:
            self.assertEqual(self.invoke("--run", "--local"), 0)
            watch.assert_called_once_with(REPO, 42, 600, "pinned")
        self.assertEqual(docker.call_count, 2)


class OfflineSmokeTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.root = Path(temp.name)
        self.workflow = self.root / ci.WORKFLOW
        self.workflow.parent.mkdir(parents=True)
        self.workflow.write_bytes(ci.TEMPLATE.read_bytes())
        subprocess.run(["git", "init", "--quiet", str(self.root)], check=True)
        self.commit()

    def commit(self):
        subprocess.run(["git", "-C", str(self.root), "add", ci.WORKFLOW], check=True)
        subprocess.run(["git", "-C", str(self.root), "-c", "user.name=Test",
                        "-c", "user.email=test@example.invalid", "commit", "-qm", "smoke"], check=True)

    def test_refuses_modified_workflow_before_docker(self):
        self.workflow.write_text("name: changed\n")
        with self.assertRaisesRegex(ValueError, "unchanged"):
            ci.offline_smoke(self.root)
        self.commit()
        self.workflow.write_bytes(ci.TEMPLATE.read_bytes())
        with self.assertRaisesRegex(ValueError, "unchanged"):
            ci.offline_smoke(self.root)

    @unittest.skipUnless(importlib.util.find_spec("yaml"), "offline mode requires PyYAML")
    def test_offline_never_dispatches_or_mounts_checkout(self):
        run = subprocess.run
        commands = []

        def execute(cmd, **kwargs):
            if cmd[0] == "git":
                return run(cmd, **kwargs)
            commands.append(cmd)
            if cmd[:3] == ["docker", "image", "inspect"]:
                return subprocess.CompletedProcess(cmd, 0, "arm64\n")
            return subprocess.CompletedProcess(cmd, 7)

        with patch("dev_ci.subprocess.run", side_effect=execute), \
                patch("sys.argv", ["ci", str(self.root), "--offline"]):
            self.assertEqual(ci.main(), 7)
        inspect, docker = commands
        self.assertRegex(inspect[-1], r"@sha256:[0-9a-f]{64}$")
        self.assertIn(inspect[-1], docker)
        self.assertEqual(docker[:2], ["docker", "run"])
        for arg in ["--network=none", "--pull=never", "--read-only", "--rm", "RUNNER_ARCH=ARM64"]:
            self.assertIn(arg, docker)
        self.assertNotIn(str(self.root), " ".join(docker))
        self.assertIn("RunnerHub smoke test passed", docker[-1])
