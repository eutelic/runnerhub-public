#!/usr/bin/env bash
set -euo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
prepare="$script_dir/prepare-compose.sh"
repo_root="$(cd -- "$script_dir/../.." && pwd)"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

trusted="$tmp/trusted.yaml"
dind="$tmp/dind.yaml"
managed="$tmp/managed.yaml"

bash -n "$prepare"

# Listener recovery must survive container recreation without sharing the
# agent state or the control database.
for manifest in "$script_dir/compose.yaml" "$repo_root/deploy/docker/compose.yaml" "$repo_root/deploy/docker/compose.release.yaml"; do
  grep -Fxq '      RUNNERHUB_ADMISSION_FAIRNESS: ${RUNNERHUB_ADMISSION_FAIRNESS:-false}' "$manifest"
  # Readiness depends on the database, so it must never drive restarts.
  if grep -Fq '/readyz' "$manifest"; then exit 1; fi
  grep -Fxq '  scaleset-state: {}' "$manifest"
  grep -Fxq '      - scaleset-state:/var/lib/runnerhub-scaleset' "$manifest"
done

bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --github-owner @octocat \
  --public-url http://truenas.local:8787 \
  --output "$trusted" 2>"$tmp/trusted.log"

grep -Fxq '      RUNNERHUB_GITHUB_OWNER: "octocat"' "$trusted"
if grep -Fq -- '--github-owner' "$tmp/trusted.log"; then exit 1; fi

grep -Fq '/mnt/tank/runnerhub/data' "$trusted"
grep -Fq '/mnt/tank/runnerhub/agent' "$trusted"
grep -Fq '/mnt/tank/runnerhub/secrets' "$trusted"
grep -Fq 'github-app-key-path: &github-app-key-path /mnt/tank/runnerhub/secrets/github-app.pem' "$trusted"
grep -Fq 'github-client-secret-path: &github-client-secret-path /mnt/tank/runnerhub/secrets/github-client-secret' "$trusted"
grep -Fq 'file: *github-app-key-path' "$trusted"
grep -Fq 'file: *github-client-secret-path' "$trusted"
grep -Fq 'RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE: /run/secrets/runnerhub-github-app' "$trusted"
grep -Fq 'RUNNERHUB_GITHUB_CLIENT_SECRET_FILE: /run/secrets/runnerhub-github-client-secret' "$trusted"
grep -Fq 'github-app-id: &github-app-id 42424242' "$trusted"
grep -Fq 'github-client-id: &github-client-id Iv1.test' "$trusted"
grep -Fq 'github-app-slug: &github-app-slug runnerhub-test' "$trusted"
grep -Fq 'public-url: &public-url http://truenas.local:8787' "$trusted"
grep -Fq 'published: "8787"' "$trusted"
grep -Fq 'pool-isolation: &pool-isolation container-trusted' "$trusted"
grep -Fq 'allow-privileged-workers: &allow-privileged-workers "false"' "$trusted"
# The generator's defaults must match the images the binaries ship with.
for name in DefaultRunnerImage DefaultDinDImage; do
  image="$(sed -n "s/^const $name = \"\(.*\)\"$/\1/p" "$repo_root/internal/images/images.go")"
  [ -n "$image" ]
  grep -Fq -- " $image" "$trusted"
done

publisher="$tmp/publisher.yaml"
bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.publisher \
  --github-app-slug runnerhub-publisher-test \
  --public-url http://truenas.local:8787 \
  --isolation container-trusted \
  --allow-privileged-workers true \
  --output "$publisher" 2>"$tmp/publisher.log"

# Without the owner the YAML stays as it was, and the note says what to do.
grep -Fxq '      RUNNERHUB_GITHUB_OWNER: ${RUNNERHUB_GITHUB_OWNER:-}' "$publisher"
grep -Fq 'run this again with --github-owner YOUR_GITHUB_LOGIN' "$tmp/publisher.log"

grep -Fq 'pool-isolation: &pool-isolation container-trusted' "$publisher"
grep -Fq 'allow-privileged-workers: &allow-privileged-workers "true"' "$publisher"
grep -Fq 'ghcr.io/eutelic/runnerhub-control:latest' "$trusted"
# Native SSH enrollment must use the same image alias as the deployed agent.
# This is especially important when an operator selects an immutable SHA tag.
grep -Fq 'RUNNERHUB_MACHINE_AGENT_IMAGE: *agent-image' "$trusted"
grep -Fq 'io.runnerhub.component: scaleset' "$trusted"
grep -Fq 'RUNNERHUB_DYNAMIC_CONFIG: "true"' "$trusted"
grep -Fq 'grep -azFxq /usr/local/bin/runnerhub-scaleset /proc/1/cmdline' "$trusted"
! grep -Fq 'test -s /run/runnerhub/scaleset-ready' "$trusted"
! grep -Eq 'CHANGE_ME|TRUENAS_HOST|/mnt/POOL/runnerhub|github-installation-id|github-url:' "$trusted"

bash "$prepare" \
  --root /mnt/fast/apps/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.dind \
  --github-app-slug runnerhub-dind \
  --public-url https://runnerhub.example.com \
  --port 9876 \
  --isolation container-dind \
  --runnerhub-tag sha-deadbeef \
  --runner-image ghcr.io/actions/actions-runner:2.328.0 \
  --dind-image docker:28-dind@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa \
  --output "$dind"

grep -Fq 'published: "9876"' "$dind"
grep -Fq 'pool-isolation: &pool-isolation container-dind' "$dind"
grep -Fq 'allow-privileged-workers: &allow-privileged-workers "true"' "$dind"

# Publisher support alone must not silently grant the agent host-cgroup
# administration. Aggregate budgeting is opt-in and fails closed otherwise.
for generated in "$trusted" "$publisher" "$dind"; do
  if grep -Eq '(^[[:space:]]*cap_add:|SYS_ADMIN|cgroupns:|/sys/fs/cgroup)' "$generated"; then
    echo "Generated RunnerHub YAML unexpectedly grants host-cgroup privileges: $generated" >&2
    exit 1
  fi
done
grep -Fq 'runner-image: &runner-image ghcr.io/actions/actions-runner:2.328.0' "$dind"
grep -Fq 'dind-image: &dind-image docker:28-dind@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' "$dind"
grep -Fq 'public-url: &public-url https://runnerhub.example.com' "$dind"
for image in control agent bootstrap scaleset; do
  grep -Fq "ghcr.io/eutelic/runnerhub-${image}:sha-deadbeef" "$dind"
done
# A SHA-pinned deployment must keep the native SSH bootstrap agent tied
# to the same immutable agent image, not the moving default :latest.
grep -Fq 'RUNNERHUB_MACHINE_AGENT_IMAGE: *agent-image' "$dind"
grep -Fq 'agent: &agent-image ghcr.io/eutelic/runnerhub-agent:sha-deadbeef' "$dind"

# Every distributed scaleset compose template uses process liveness for
# container health; per-pool listener readiness remains visible through the API.
for health_config in \
  "$repo_root/deploy/truenas/compose.yaml" \
  "$repo_root/deploy/docker/compose.yaml" \
  "$repo_root/deploy/docker/compose.release.yaml" \
  "$repo_root/deploy/truenas/catalog/ix-dev/community/runnerhub/templates/docker-compose.yaml"; do
  grep -Fq 'grep -azFxq /usr/local/bin/runnerhub-scaleset /proc/1/cmdline' "$health_config"
  ! grep -Fq 'test -s /run/runnerhub/scaleset-ready' "$health_config"
done

managed_key='/mnt/tank/secrets/runnerhub_github_app'
managed_client_secret='/mnt/tank/secrets/runnerhub_github_client_secret'
bash "$prepare" \
  --root /mnt/tank/apps/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.managed \
  --github-app-slug runnerhub-managed \
  --public-url http://100.64.0.10:8787 \
  --github-app-key-path "$managed_key" \
  --github-client-secret-path "$managed_client_secret" \
  --output "$managed"

grep -Fq "github-app-key-path: &github-app-key-path $managed_key" "$managed"
grep -Fq "github-client-secret-path: &github-client-secret-path $managed_client_secret" "$managed"
grep -Fq 'secrets-path: &secrets-path /mnt/tank/apps/runnerhub/secrets' "$managed"
! grep -Fq 'runnerhub/secrets/github-app.pem' "$managed"
! grep -Fq 'runnerhub/secrets/github-client-secret' "$managed"


if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id not-a-number \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url http://localhost:8787 >/dev/null 2>&1; then
  echo 'invalid GitHub App ID unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --github-owner me@example.com \
  --public-url http://localhost:8787 >/dev/null 2>&1; then
  echo 'invalid GitHub owner unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /srv/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url http://localhost:8787 >/dev/null 2>&1; then
  echo 'invalid non-/mnt TrueNAS root unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug 'bad slug' \
  --public-url http://localhost:8787 >/dev/null 2>&1; then
  echo 'invalid GitHub App slug unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url ftp://runnerhub.example.com >/dev/null 2>&1; then
  echo 'invalid public URL unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url http://localhost:8787 \
  --github-app-key-path /srv/not-truenas/key.pem >/dev/null 2>&1; then
  echo 'non-/mnt GitHub App key path unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url http://localhost:8787 \
  --github-client-secret-path /srv/not-truenas/client-secret >/dev/null 2>&1; then
  echo 'non-/mnt GitHub client secret path unexpectedly succeeded' >&2
  exit 1
fi

if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url http://localhost:8787 \
  --port 70000 >/dev/null 2>&1; then
  echo 'invalid dashboard port unexpectedly succeeded' >&2
  exit 1
fi



if bash "$prepare" \
  --root /mnt/tank/runnerhub \
  --github-app-id 42424242 \
  --github-client-id Iv1.test \
  --github-app-slug runnerhub-test \
  --public-url http://localhost:8787 \
  --allow-privileged-workers true \
  --dind-image docker:dind >/dev/null 2>&1; then
  echo 'moving DinD image tag unexpectedly succeeded with privileged workers' >&2
  exit 1
fi

printf 'TrueNAS compose preparation tests passed.\n'
