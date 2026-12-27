#!/usr/bin/env bash
set -euo pipefail

root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
app="$root/ix-dev/community/runnerhub"

for path in \
  "$app/app.yaml" \
  "$app/ix_values.yaml" \
  "$app/questions.yaml" \
  "$app/README.md" \
  "$app/templates/docker-compose.yaml" \
  "$app/templates/test_values/basic-values.yaml" \
  "$app/templates/test_values/github-dashboard-values.yaml" \
  "$app/templates/test_values/github-host-path-values.yaml"; do
  test -s "$path" || {
    echo "missing catalog file: $path" >&2
    exit 1
  }
done

template="$app/templates/docker-compose.yaml"
values="$app/ix_values.yaml"

if grep -niE 'midclt|RUNNERHUB_PROVIDER[^[:space:]]*truenas' "$template"; then
  echo "catalog template must not use the TrueNAS middleware provider" >&2
  exit 1
fi

if grep -niE 'RUNNERHUB_ALLOW_PRIVILEGED_WORKERS.*(true|1)|set_privileged' "$template"; then
  echo "catalog template must not enable privileged workers" >&2
  exit 1
fi

if grep -niE 'tag:[[:space:]]*["'\'' ]*latest|runnerhub-(control|agent|bootstrap|scaleset):latest' "$values" "$template"; then
  echo "catalog package must not use moving RunnerHub latest tags" >&2
  exit 1
fi

grep -Fq 'RUNNERHUB_PROVIDER", "docker"' "$template"
grep -Fq 'agent.add_docker_socket()' "$template"
grep -Fq 'tpl.notes.declare_risk("docker_access")' "$template"
grep -Fq 'RUNNERHUB_ALLOW_PRIVILEGED_WORKERS", "false"' "$template"
python3 - "$template" <<'PY'
from pathlib import Path
import sys
expected = """scaleset.x.healthcheck.set_custom_test(["CMD-SHELL", 'grep -azFxq /usr/local/bin/runnerhub-scaleset /proc/1/cmdline'])"""
if expected not in Path(sys.argv[1]).read_text():
    raise SystemExit("missing scaleset process liveness healthcheck")
PY
grep -Fq 'RUNNERHUB_ADMISSION_FAIRNESS", values.runnerhub.admission_fairness' "$template"
grep -A8 -F 'variable: admission_fairness' "$app/questions.yaml" | grep -Fq 'default: false'
grep -Fq 'private: true' "$app/questions.yaml"
# The metrics key is a secret, and blank must leave the control plane unchanged.
metrics_key="$(sed -n '/variable: metrics_key/,/valid_chars_error/p' "$app/questions.yaml")"
grep -Fq 'private: true' <<<"$metrics_key"
grep -Fq 'default: ""' <<<"$metrics_key"
grep -A1 -F '{% if values.runnerhub.metrics_key %}' "$template" | grep -Fq 'RUNNERHUB_VIEWER_KEY", values.runnerhub.metrics_key'
grep -Fq 'host_path: /var/run/docker.sock' "$app/app.yaml"
grep -Fq 'lib_version: 2.3.24' "$app/app.yaml"

# Upstream conventions that reviewers check: a new app starts at 1.0.0, offers
# the standard form fields and keeps its README short.
grep -Fxq 'version: 1.0.0' "$app/app.yaml"
for variable in TZ additional_envs networks additional_storage; do
  grep -Eq "^ *- variable: $variable\$" "$app/questions.yaml" || {
    echo "catalog form is missing $variable" >&2
    exit 1
  }
done
for name in control agent scaleset; do
  grep -Fq -- "- value: runnerhub-$name" <<<"$(sed -n '/variable: networks/,/variable: storage$/p' "$app/questions.yaml")"
done
# Without a shared network, adding only one service to another network cuts it off.
grep -Fq 'tpl.networks.create_internal("runnerhub-net")' "$template"
for service in control agent scaleset.x; do
  grep -Fq "do $service.add_network(runnerhub_net)" "$template"
done
test "$(sed '/x-readme:warnings:start/,$d' "$app/README.md" | wc -l)" -le 8


# Check the staged catalog's port contract without relying on optional YAML
# libraries. Upstream port_validation.py remains the authority on collisions.
python3 - "$app" <<'PY'
from pathlib import Path
import re
import sys
from urllib.parse import urlsplit

app = Path(sys.argv[1])
questions = (app / "questions.yaml").read_text()
basic = (app / "templates/test_values/basic-values.yaml").read_text()

# Restrict extraction to the named network/web_port section.
network = re.findall(r"(?ms)^  - variable: network\s*\n(.*?)(?=^  - variable: |\Z)", questions)
if len(network) != 1:
    sys.exit("expected one network section in questions.yaml")
web = re.findall(r"(?ms)^        - variable: web_port\s*\n(.*?)(?=^        - variable: |\Z)", network[0])
if len(web) != 1:
    sys.exit("expected one network.web_port section")
defaults = re.findall(
    r"(?m)^\s*- variable: port_number\s*\n\s*label: Port Number\s*\n"
    r"\s*schema:\s*\n\s*type: int\s*\n\s*default: (\d+)\s*$",
    web[0],
)
# Reject duplicate YAML keys that downstream parsers might silently accept.
port_blocks = re.findall(
    r"(?ms)^              - variable: port_number\s*\n(.*?)(?=^              - variable: |\Z)",
    web[0],
)
if len(port_blocks) != 1 or len(re.findall(r"(?m)^                  default:.*$", port_blocks[0])) != 1:
    sys.exit("expected exactly one port_number default key")
# A duplicate type key can change how different YAML parsers interpret the
# catalog schema, even when the default port itself is unambiguous.
if len(re.findall(r"(?m)^                  type:.*$", port_blocks[0])) != 1:
    sys.exit("expected exactly one port_number schema type key")
if len(defaults) != 1:
    sys.exit("expected exactly one web_port default")
port = int(defaults[0])
if not 1 <= port <= 65535:
    sys.exit("invalid catalog web_port default")

def scalar(section, key):
    # Find exactly one scalar at the requested indentation-based YAML path.
    stack = []
    found = []
    for line in basic.splitlines():
        if not line.strip() or line.lstrip().startswith("#"):
            continue
        if "\t" in line[:len(line) - len(line.lstrip())]:
            sys.exit("tabs in basic-values.yaml indentation")
        indent = len(line) - len(line.lstrip(" "))
        while stack and stack[-1][0] >= indent:
            stack.pop()
        match = re.fullmatch(r"([A-Za-z_][\w-]*):\s*(.*?)\s*", line.strip())
        if not match:
            continue
        name, value = match.groups()
        path = tuple(x[1] for x in stack) + (name,)
        if path == section + (key,):
            found.append(value)
        if not value:
            stack.append((indent, name))
    if len(found) != 1:
        sys.exit(f"expected one {'.'.join(section + (key,))}")
    return found[0]

fixture_port = scalar(("network", "web_port"), "port_number")
if fixture_port != str(port):
    sys.exit(f"catalog default {port} differs from fixture {fixture_port}")
raw_url = scalar(("github",), "public_url")
try:
    url = urlsplit(raw_url)
    url_port = url.port
except ValueError as exc:
    sys.exit(f"invalid basic fixture public_url: {exc}")
# Require a callback origin without credentials, a path, query or fragment.
if (
    url.scheme not in ("http", "https")
    or url.hostname != "127.0.0.1"  # fixture binds only to loopback
    or url_port != port
    # Require a canonical authority; urlsplit otherwise accepts zero-padded ports.
    or url.netloc != f"127.0.0.1:{port}"
    or url.username is not None
    or url.password is not None
    or url.path not in ("", "/")
    # Reject even empty query/fragment delimiters (e.g. URL? or URL#).
    or "?" in raw_url
    or "#" in raw_url
):
    sys.exit("basic fixture public_url must match catalog web_port origin")
print(f"[ ok ] TrueNAS catalog port contract ({port})")
PY

echo "[ ok ] TrueNAS catalog staging policy"
