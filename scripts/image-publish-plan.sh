#!/usr/bin/env bash
set -euo pipefail

baseline="${1:-}"
head="${2:-HEAD}"
rebuild_all="${3:-false}"
out="${GITHUB_OUTPUT:-/dev/stdout}"
summary="${GITHUB_STEP_SUMMARY:-}"

targets=(control agent bootstrap scaleset deployer updater)
images=(runnerhub-control runnerhub-agent runnerhub-bootstrap runnerhub-scaleset runnerhub-deployer runnerhub-agent-updater)

all=false
control=false
agent=false
bootstrap=false
scaleset=false
deployer=false
updater=false

all_targets() {
  all=true
}

if [[ "$rebuild_all" == true ]] || [[ -z "$baseline" ]] || ! git cat-file -e "$baseline^{commit}" 2>/dev/null || ! git cat-file -e "$head^{commit}" 2>/dev/null; then
  all_targets
else
  changed_file="$(mktemp)"
  trap 'rm -f "$changed_file"' EXIT
  if ! git diff --name-only -z "$baseline" "$head" > "$changed_file"; then
    all_targets
  else
    mapfile -d '' -t changed < "$changed_file"
    for path in "${changed[@]}"; do
      case "$path" in
        .dockerignore|.github/*|deploy/docker/Dockerfile)
          all_targets
          ;;
        go.mod|go.sum|internal/*)
          control=true
          agent=true
          deployer=true
          updater=true
          ;;
        cmd/runnerhubd/*|web/*)
          control=true
          ;;
        cmd/runnerhub-agent/*|cmd/runnerhub-agent-updater/*)
          # These images are verified and released as one revision-pinned pair.
          agent=true
          updater=true
          ;;
        cmd/runnerhub-mcp/*)
          # The standalone MCP binary is published as a GitHub release asset.
          ;;
        cmd/runnerhub-deployer/*)
          deployer=true
          ;;
        scaleset/*|deploy/docker/scaleset-entrypoint.sh)
          scaleset=true
          ;;
        deploy/docker/secret-file.sh)
          control=true
          agent=true
          bootstrap=true
          scaleset=true
          ;;
        deploy/docker/control-entrypoint.sh|deploy/docker/runnerhub-setup-link|deploy/docker/runnerhub-restore)
          control=true
          ;;
        deploy/docker/agent-entrypoint.sh)
          agent=true
          ;;
        deploy/docker/bootstrap-entrypoint.sh|deploy/docker/init-secrets.sh)
          bootstrap=true
          ;;
        deploy/docker/compose*|deploy/docker/test-*|deploy/docker/*.md)
          # Deployment configuration and tests do not enter the published images.
          ;;
        migrations/*)
          control=true
          ;;
        deploy/grafana/*|deploy/prometheus/*|deploy/truenas/*|docs/*|scripts/*|tests/*|README.md|ROADMAP.md|.gitignore)
          # These files are not copied into any published image.
          ;;
        *)
          # A new or unmapped build-context input may affect any target.
          all_targets
          ;;
      esac
    done
  fi
fi

if [[ "$all" == true ]]; then
  control=true
  agent=true
  bootstrap=true
  scaleset=true
  deployer=true
  updater=true
fi

matrix='{"include":['
separator=''
reuse_images=''
build_count=0
for index in "${!targets[@]}"; do
  target="${targets[$index]}"
  image="${images[$index]}"
  if [[ "${!target}" == true ]]; then
    matrix+="${separator}{\"target\":\"$target\",\"image\":\"$image\",\"build\":true}"
    separator=','
    ((build_count += 1))
  else
    if [[ -n "$reuse_images" ]]; then
      reuse_images+=" "
    fi
    reuse_images+="$image"
  fi
done

if ((build_count == 0)); then
  # GitHub requires at least one matrix entry. This no-op row keeps downstream
  # verification jobs runnable when every verified image can be reused.
  matrix+='{"target":"noop","image":"noop","build":false}'
fi
matrix+=']}'

{
  printf 'matrix=%s\n' "$matrix"
  printf 'reuse_images=%s\n' "$reuse_images"
} >> "$out"

if [[ -n "$summary" ]]; then
  baseline_label="$baseline"
  if [[ -z "$baseline_label" ]]; then
    baseline_label='none (all targets build)'
  fi
  {
    printf '### Image publish plan\n\n'
    printf '%s\n' "- Baseline commit: $baseline_label"
    if [[ "$rebuild_all" == true ]]; then
      printf '%s\n' '- Rebuild override: enabled'
    fi
    printf '%s\n' "- Targets to build: ${build_count}"
    printf '%s\n' "- Unchanged images to carry forward: ${reuse_images:-none}"
  } >> "$summary"
fi
