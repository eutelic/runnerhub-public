import fcntl
import json
import subprocess
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

import dev_failure_drill as drill

OUTER, TARGET = "a" * 64, "b" * 64
REPO = "owner/tester"


class DrillTest(unittest.TestCase):
    def setUp(self):
        self.calls, self.runner_lists, self.status = [], [], "queued"
        self.inner_id, self.ids = "inner", TARGET
        self.container = {
            "Id": TARGET, "Name": "/runnerhub-scaleset-1", "State": {"Running": True},
            "Config": {"Image": "ghcr.io/eutelic/runnerhub-scaleset:dev",
                       "Labels": {"com.docker.compose.project": "runnerhub", "com.docker.compose.service": "scaleset"}},
        }
        self.outer = f"true true {OUTER}\n"
        self.dispatched, self.printed, self.start_errors = 0, [], []
        folder = tempfile.TemporaryDirectory()
        self.addCleanup(folder.cleanup)
        for target, replacement in (
                ("subprocess.run", self.docker), ("time.sleep", lambda _: None), ("builtins.print", lambda *text, **_: self.printed.append(" ".join(text))),
                ("signal.signal", lambda *_: None)):
            self.start(patch(target, replacement))
        self.start(patch.object(drill, "LOCK", Path(folder.name) / "lock"))
        self.start(patch.object(drill.dev_ci, "api", self.api))
        self.start(patch.object(drill.dev_ci, "preflight", return_value="main"))
        self.start(patch.object(drill.dev_ci, "local_preflight"))
        self.watch = self.start(patch.object(drill.dev_ci, "watch", return_value=0))

    def start(self, patcher):
        self.addCleanup(patcher.stop)
        return patcher.start()

    def docker(self, command, **_):
        self.assertEqual(command[0], "docker")
        if command[1] == "inspect":
            self.assertEqual(command[-1], "runnerhub-dev-docker")
            out = self.outer
        elif command[1] == "info":
            out = "host"
        else:
            # Anything else must run inside the verified dev container.
            self.assertEqual(command[1:4], ["exec", OUTER, "docker"])
            verb = command[4]
            if verb == "info":
                out = self.inner_id
            elif verb == "inspect":
                out = json.dumps([self.container])
            elif verb == "ps" and "label=io.runnerhub.role=runner" in command:
                out = self.runner_lists.pop(0) if self.runner_lists else ""
            elif verb == "ps":
                out = self.ids
            else:
                self.assertIn(verb, ("stop", "kill", "start"))
                self.assertEqual(command[5:], [TARGET])
                self.calls.append(verb)
                if verb == "start" and self.start_errors:
                    raise self.start_errors.pop(0)
                out = ""
        return subprocess.CompletedProcess(command, 0, out)

    def api(self, _, payload=None):
        if payload is None:
            return {"status": self.status}
        self.dispatched += 1
        self.calls.append("dispatch")
        return {"workflow_run_id": 7}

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
        with self.assertRaisesRegex(ValueError, "Another runner"):
            self.run_drill("listener-queued", "--apply")
        self.assertEqual(self.calls[-1], "start")
        for error in (KeyboardInterrupt, OSError):
            self.calls.clear()
            with patch.object(drill.dev_ci, "api", side_effect=error), self.assertRaises(error):
                self.run_drill("listener-queued", "--apply")
            self.assertEqual(self.calls, ["stop", "start"])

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
            with self.assertRaisesRegex(ValueError, "still stopped"):
                self.run_drill("listener-queued", "--apply")
            self.assertEqual(self.calls, ["stop", "dispatch", "start", "start"])
            self.assertIn(restore, self.printed[-1])

        self.start_errors = [failed, failed]
        self.status = "completed"
        with self.assertRaisesRegex(ValueError, "Another runner"):
            self.run_drill("listener-queued", "--apply")
        self.assertIn(restore, self.printed[-1])

    def test_failed_job_fails_the_drill(self):
        self.watch.return_value = 1
        with self.assertRaisesRegex(ValueError, "did not succeed"):
            self.run_drill("listener-queued", "--apply")


if __name__ == "__main__":
    unittest.main()
