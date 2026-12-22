#!/usr/bin/env python3
"""Regression tests for JSON string serialization used by start-docker.sh."""

import json
import subprocess
import unittest
from pathlib import Path


ROOT = Path(__file__).resolve().parent.parent
HELPER = ROOT / "scripts" / "json-quote.sh"


class JsonQuoteTest(unittest.TestCase):
    def test_round_trips_escaped_and_hostile_values(self):
        values = [
            'owner"with\\slashes',
            "repo\nwith\tcontrols",
            "pool\x01\x1f\né",
            "trailing newline\n",
        ]

        for value in values:
            with self.subTest(value=value):
                result = subprocess.run(
                    [
                        "bash",
                        "-c",
                        'source "$1"; json_quote "$2"; printf \'%s\' "$JSON_QUOTED"',
                        "test-json-quote",
                        str(HELPER),
                        value,
                    ],
                    check=True,
                    capture_output=True,
                    text=True,
                )
                self.assertEqual(json.loads(result.stdout), value)


    def test_rejects_invalid_utf8_and_clears_previous_output(self):
        for value in (b"\xff", b"\xc3", b"\xed\xa0\x80", b"\xc0\xaf"):
            with self.subTest(value=value):
                result = subprocess.run(
                    [
                        "bash",
                        "-c",
                        'source "$1"; json_quote valid || exit 2; '
                        'if json_quote "$2"; then exit 3; fi; '
                        'printf "%s" "$JSON_QUOTED"',
                        "test-json-quote",
                        str(HELPER),
                        value,
                    ],
                    check=True,
                    capture_output=True,
                )
                self.assertEqual(result.stdout, b"")


if __name__ == "__main__":
    unittest.main()
