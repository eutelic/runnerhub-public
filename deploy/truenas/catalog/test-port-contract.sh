#!/usr/bin/env bash
# Regression tests for the staged TrueNAS catalog port contract.
set -euo pipefail
root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf -- "$tmp"' EXIT
mkdir -p "$tmp/catalog"
cp "$root/validate.sh" "$tmp/catalog/validate.sh"
cp -a "$root/ix-dev" "$tmp/catalog/ix-dev"
fixture="$tmp/catalog/ix-dev/community/runnerhub/templates/test_values/basic-values.yaml"
questions="$tmp/catalog/ix-dev/community/runnerhub/questions.yaml"
cp "$fixture" "$tmp/original-fixture"
cp "$questions" "$tmp/original-questions"

expect_pass() {
  if ! bash "$tmp/catalog/validate.sh" >"$tmp/output" 2>&1; then
    cat "$tmp/output" >&2
    echo "expected valid catalog to pass: $1" >&2
    exit 1
  fi
}
expect_fail() {
  if bash "$tmp/catalog/validate.sh" >"$tmp/output" 2>&1; then
    echo "expected invalid catalog to fail: $1" >&2
    exit 1
  fi
}
reset_fixture() {
  cp "$tmp/original-fixture" "$fixture"
  cp "$tmp/original-questions" "$questions"
}
mutate() {
  python3 - "$fixture" "$1" "$2" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1])
original, replacement = sys.argv[2:]
text = p.read_text()
if text.count(original) != 1:
    sys.exit(f"expected exactly one occurrence of {original!r}")
p.write_text(text.replace(original, replacement))
PY
}

expect_pass baseline
mutate 'port_number: 30694' 'port_number: 30605'
expect_fail mismatched_fixture_port
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30605'
expect_fail mismatched_callback_port
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://user:password@127.0.0.1:30694'
expect_fail callback_credentials
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30694/extra'
expect_fail callback_path
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:not-a-port'
expect_fail malformed_callback_port
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30694?token=secret'
expect_fail callback_query
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30694#fragment'
expect_fail callback_fragment
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30694?'
expect_fail empty_callback_query
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30694#'
expect_fail empty_callback_fragment
reset_fixture
python3 - "$questions" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1])
text = p.read_text()
needle = '                  default: 30694'
if text.count(needle) != 1:
    sys.exit("unexpected catalog schema structure")
p.write_text(text.replace(needle, '                  default: 65536'))
PY
expect_fail out_of_range_schema_port
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1'
expect_fail missing_callback_port
reset_fixture
mutate 'http://127.0.0.1:30694' 'ftp://127.0.0.1:30694'
expect_fail unsupported_callback_scheme
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://example.com:30694'
expect_fail callback_host_mismatch
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:030694'
expect_fail noncanonical_callback_port
reset_fixture
mutate 'http://127.0.0.1:30694' 'http://127.0.0.1:30694/?'
expect_fail callback_empty_query_with_slash
reset_fixture
python3 - "$fixture" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1])
text = p.read_text()
needle = '    port_number: 30694'
if text.count(needle) != 1:
    sys.exit("unexpected fixture port structure")
p.write_text(text.replace(needle, needle + '\n' + needle))
PY
expect_fail duplicate_fixture_port
reset_fixture
python3 - "$questions" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1])
text = p.read_text()
needle = '                  default: 30694'
if text.count(needle) != 1:
    sys.exit("unexpected catalog schema structure")
p.write_text(text.replace(needle, needle + '\n' + needle))
PY
expect_fail duplicate_schema_default_port
reset_fixture
python3 - "$questions" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1])
text = p.read_text()
needle = '              - variable: port_number'
if text.count(needle) != 1:
    sys.exit("unexpected catalog schema structure")
# A duplicate variable declaration must fail, even when both defaults agree.
start = text.index(needle)
end = text.find('              - variable: ', start + len(needle))
if end < 0:
    sys.exit("missing following catalog schema variable")
block = text[start:end]
p.write_text(text[:end] + block + text[end:])
PY
expect_fail duplicate_schema_port_variable
reset_fixture
python3 - "$questions" <<'PY'
from pathlib import Path
import sys
p = Path(sys.argv[1])
text = p.read_text()
needle = ('              - variable: port_number\n'
          '                label: Port Number\n'
          '                schema:\n'
          '                  type: int\n')
if text.count(needle) != 1:
    sys.exit("unexpected catalog port schema type structure")
p.write_text(text.replace(needle, needle + '                  type: int\n'))
PY
expect_fail duplicate_schema_port_type
echo "[ ok ] TrueNAS catalog port regression cases"
