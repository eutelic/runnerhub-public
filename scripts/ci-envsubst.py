#!/usr/bin/env python3
"""Minimal unprivileged envsubst for Cosign's installer directory expansion.

Supports the `$NAME` and `${NAME}` forms that the pinned installer uses.
It does not evaluate shell code, read files, or expand arbitrary expressions.
Prefer a system gettext envsubst when present; this fallback is used only by
the restricted ephemeral RunnerHub publishing worker.
"""

import os
import re
import sys

_VARIABLE = re.compile(r"\$(?:\{([A-Za-z_][A-Za-z_0-9]*)\}|([A-Za-z_][A-Za-z_0-9]*))")


def substitute(value: str) -> str:
    return _VARIABLE.sub(
        lambda match: os.environ.get(match.group(1) or match.group(2), ""),
        value,
    )


def main() -> int:
    if len(sys.argv) != 1:
        print("envsubst fallback supports stdin with no arguments only", file=sys.stderr)
        return 2
    sys.stdout.write(substitute(sys.stdin.read()))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
