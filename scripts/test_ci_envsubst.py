"""Regression tests for the unprivileged envsubst fallback used by Cosign."""

import os
import pathlib
import subprocess
import sys
import unittest


SCRIPT = pathlib.Path(__file__).with_name("ci-envsubst.py")


class EnvsubstTests(unittest.TestCase):
    def run_substitute(self, template: str, **variables: str) -> subprocess.CompletedProcess:
        environment = {"PATH": os.environ.get("PATH", ""), **variables}
        return subprocess.run(
            [sys.executable, str(SCRIPT)],
            input=template,
            text=True,
            capture_output=True,
            env=environment,
            check=False,
        )

    def test_expands_cosign_install_dir_and_both_forms(self):
        process = self.run_substitute("$HOME/.cosign/${HOME}", HOME="/home/runner")
        self.assertEqual(process.returncode, 0, process.stderr)
        self.assertEqual(process.stdout, "/home/runner/.cosign//home/runner")

    def test_unset_variable_becomes_empty(self):
        process = self.run_substitute("a/${MISSING}/$MISSING/z")
        self.assertEqual(process.returncode, 0, process.stderr)
        self.assertEqual(process.stdout, "a///z")

    def test_never_evaluates_shell_expressions(self):
        process = self.run_substitute("$(echo unsafe) $VALUE", VALUE="$(id)")
        self.assertEqual(process.returncode, 0, process.stderr)
        self.assertEqual(process.stdout, "$(echo unsafe) $(id)")

    def test_rejects_unsupported_flags(self):
        process = subprocess.run(
            [sys.executable, str(SCRIPT), "--unexpected"],
            input="$HOME", text=True, capture_output=True, check=False,
        )
        self.assertEqual(process.returncode, 2)


if __name__ == "__main__":
    unittest.main()
