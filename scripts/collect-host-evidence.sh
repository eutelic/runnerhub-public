#!/usr/bin/env bash
# Read-only physical-host evidence for RunnerHub issues #218 and #281.
set -euo pipefail

usage() {
  printf 'Usage: %s OUTPUT_DIRECTORY [EXACT_AGENT_CONTAINER_NAME]\n' "$0" >&2
  exit 2
}
[[ $# -ge 1 && $# -le 2 ]] || usage
out="$1"
agent="${2:-runnerhub-agent}"
[[ -n "$out" && -n "$agent" ]] || usage
# Avoid ambiguous output directories and avoid overwriting previous evidence.
[[ ! -e "$out" ]] || { echo 'Output path already exists; choose a new directory' >&2; exit 2; }
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
for required in docker_cleanup_audit.py docker_agent_digest_audit.py; do
  [[ -f "$script_dir/$required" ]] || { echo "Missing $required beside this script" >&2; exit 1; }
done
command -v docker >/dev/null || { echo 'Docker CLI is required on the physical host' >&2; exit 1; }
command -v python3 >/dev/null || { echo 'Python 3 is required on the physical host' >&2; exit 1; }
mkdir -m 0700 -- "$out"
out="$(cd -- "$out" && pwd)"
umask 077

# The existing audit rejects remote Docker contexts/DOCKER_HOST and records
# daemon identity before and after inventory. No Docker mutations are used.
python3 "$script_dir/docker_cleanup_audit.py" snapshot --output "$out/docker-cleanup.json"
python3 "$script_dir/docker_agent_digest_audit.py" --container "$agent" > "$out/agent-digest.json"
# Select only non-secret Docker daemon properties, not the full docker info dump.
docker info --format '{{json .}}' | python3 -c '
import json,sys
src=json.load(sys.stdin)
fields=("ID","DockerRootDir","CgroupVersion","CgroupDriver","ServerVersion","OperatingSystem")
print(json.dumps({key:src.get(key) for key in fields},indent=2,sort_keys=True))
' > "$out/daemon-cgroup.json"
# A read-only host observation; no attempt to create/write host cgroups.
python3 - "$out/cgroup-host.json" <<'PY'
import json,os,pathlib,sys
root=pathlib.Path('/sys/fs/cgroup')
paths=('cgroup.controllers','cgroup.subtree_control','cgroup.type')
report={'rootExists':root.is_dir(), 'rootReadable':os.access(root,os.R_OK)}
for name in paths:
    try:
        report[name]= (root/name).read_text(encoding='utf-8').strip()[:1024]
    except (OSError,UnicodeError):
        report[name]=None
pathlib.Path(sys.argv[1]).write_text(json.dumps(report,indent=2,sort_keys=True)+'\n',encoding='utf-8')
PY
printf '%s\n' "Saved read-only host evidence to $out" \
  'Do not publish this directory without reviewing Docker host names and paths.' \
  'This is a baseline, not proof of cleanup or single-envelope containment.'
