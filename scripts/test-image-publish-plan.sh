#!/usr/bin/env bash
set -euo pipefail

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
repo="$tmp/repo"
mkdir -p "$repo"
git -C "$repo" init -q
git -C "$repo" config user.name "Image plan test"
git -C "$repo" config user.email "image-plan-test@example.invalid"
printf 'FROM scratch\n' > "$repo/deploy.Dockerfile"
git -C "$repo" add deploy.Dockerfile
git -C "$repo" commit -qm baseline
baseline="$(git -C "$repo" rev-parse HEAD)"

make_head() {
  local path="$1"
  git -C "$repo" checkout -q --detach "$baseline"
  mkdir -p "$repo/$(dirname "$path")"
  printf 'changed\n' > "$repo/$path"
  git -C "$repo" add "$path"
  git -C "$repo" commit -qm "change $path"
  git -C "$repo" rev-parse HEAD
}

assert_plan() {
  local baseline_sha="$1" head_sha="$2" rebuild_all="$3" builds="$4" reuse="$5"
  local output="$tmp/output"
  : > "$output"
  (cd "$repo" && GITHUB_OUTPUT="$output" bash "$root/scripts/image-publish-plan.sh" "$baseline_sha" "$head_sha" "$rebuild_all")
  python3 - "$output" "$builds" "$reuse" <<'PY'
import json
import sys

values = {}
for line in open(sys.argv[1], encoding="utf-8"):
    key, value = line.rstrip("\n").split("=", 1)
    values[key] = value

matrix = json.loads(values["matrix"])["include"]
actual_builds = [row["target"] for row in matrix if row["build"]]
actual_reuse = values["reuse_images"].split() if values["reuse_images"] else []
expected_builds = sys.argv[2].split() if sys.argv[2] else []
expected_reuse = sys.argv[3].split() if sys.argv[3] else []
assert actual_builds == expected_builds, (actual_builds, expected_builds)
assert actual_reuse == expected_reuse, (actual_reuse, expected_reuse)
assert all(row["build"] is False for row in matrix) if not expected_builds else True
PY
}

all_targets="control agent bootstrap scaleset deployer updater"
all_images="runnerhub-control runnerhub-agent runnerhub-bootstrap runnerhub-scaleset runnerhub-deployer runnerhub-agent-updater"
assert_plan "" "$baseline" false "$all_targets" ""

control_head="$(make_head web/dashboard.js)"
assert_plan "$baseline" "$control_head" false "control" "runnerhub-agent runnerhub-bootstrap runnerhub-scaleset runnerhub-deployer runnerhub-agent-updater"

agent_head="$(make_head cmd/runnerhub-agent/main.go)"
assert_plan "$baseline" "$agent_head" false "agent updater" "runnerhub-control runnerhub-bootstrap runnerhub-scaleset runnerhub-deployer"

docs_head="$(make_head docs/quickstart.md)"
assert_plan "$baseline" "$docs_head" false "" "$all_images"
assert_plan "$baseline" "$docs_head" true "$all_targets" ""

for path in deploy/grafana/runnerhub.json deploy/prometheus/alerts.yaml; do
  monitoring_head="$(make_head "$path")"
  assert_plan "$baseline" "$monitoring_head" false "" "$all_images"
done

unknown_head="$(make_head new-build-input.bin)"
assert_plan "$baseline" "$unknown_head" false "$all_targets" ""

echo "image publish plan checks passed"
