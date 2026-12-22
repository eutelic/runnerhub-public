"""Exercise real local enrollment and restart without a GitHub App or a CI job."""
import contextlib
import json
import os
from pathlib import Path
import secrets
import socket
import subprocess
import tempfile
import time
import unittest
import urllib.error
import urllib.request

ROOT = Path(__file__).resolve().parents[1]


class EnrollmentSmoke(unittest.TestCase):
    @contextlib.contextmanager
    def service(self, name, **settings):
        # Keep the developer's RunnerHub settings and Docker contexts out of the test.
        env = dict(PATH=os.environ["PATH"], HOME=str(self.root), **settings)
        with subprocess.Popen([self.root / name], cwd=self.root, env=env) as process:
            try:
                yield process
            finally:
                process.terminate()
                try:
                    process.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    process.kill()
                    process.wait()

    def wait_for(self, process, check):
        deadline = time.monotonic() + 30
        while process.poll() is None and time.monotonic() < deadline:
            try:
                value = check()
                if value:
                    return value
            except urllib.error.URLError as error:
                if not isinstance(error.reason, ConnectionRefusedError):
                    raise
            time.sleep(0.25)
        self.fail(f"{process.args[0]} failed to become ready (exit code {process.poll()})")

    def get(self, path):
        request = urllib.request.Request(self.url + path, headers={"Authorization": "Bearer " + self.key})
        with self.http.open(request, timeout=2) as response:
            return response.read()

    def heartbeat(self):
        hosts = json.loads(self.get("/api/v1/hosts"))
        if not hosts:
            return None
        self.assertEqual(len(hosts), 1)
        host = hosts[0]
        self.assertEqual(host["provider"], "docker")
        self.assertEqual(host["name"], "dev-check")
        if host["state"] == "online" and host["lastSeenAt"] != self.previous:
            self.previous = host["lastSeenAt"]
            return host["id"]

    def test_enrollment_and_restart(self):
        with tempfile.TemporaryDirectory() as directory:
            self.root = Path(directory).resolve()
            subprocess.run(["go", "build", "-o", str(self.root) + os.sep,
                            "./cmd/runnerhubd", "./cmd/runnerhub-agent"], cwd=ROOT, check=True)
            with socket.socket() as sock:
                sock.bind(("127.0.0.1", 0))
                address = f"127.0.0.1:{sock.getsockname()[1]}"
            self.url = "http://" + address
            self.http = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            self.key = secrets.token_hex(32)
            enrollment = secrets.token_hex(32)
            secret = secrets.token_hex(32)
            self.previous = None
            identity = None
            for restart in (False, True):
                with self.service(
                    "runnerhubd", RUNNERHUB_DB=str(self.root / "db"), RUNNERHUB_HTTP_ADDR=address,
                    RUNNERHUB_ENROLLMENT_TOKEN=enrollment, RUNNERHUB_AGENT_SECRET=secret,
                    RUNNERHUB_API_KEYS=self.key + ":admin:dev",
                ) as server:
                    self.wait_for(server, lambda: self.get("/healthz"))
                    if restart:
                        hosts = json.loads(self.get("/api/v1/hosts"))
                        self.assertEqual([h["id"] for h in hosts], [identity])
                        self.previous = hosts[0]["lastSeenAt"]
                    with self.service(
                        "runnerhub-agent", RUNNERHUB_CONTROL_PLANE_URL=self.url,
                        RUNNERHUB_HOST_NAME="dev-check", RUNNERHUB_PROVIDER="docker",
                        RUNNERHUB_MACHINE_FINGERPRINT_DISABLED="true",
                        RUNNERHUB_STATE_DIR=str(self.root / "agent"),
                        # A restart must succeed using the saved identity alone.
                        RUNNERHUB_ENROLLMENT_TOKEN="" if restart else enrollment,
                    ) as agent:
                        current = self.wait_for(agent, self.heartbeat)
                        if restart:
                            self.assertEqual(current, identity)
                        identity = current
                        self.assertEqual(self.wait_for(agent, self.heartbeat), identity)


if __name__ == "__main__":
    unittest.main(verbosity=2)
