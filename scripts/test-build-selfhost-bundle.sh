#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

fail() { printf '[fail] %s\n' "$*" >&2; exit 1; }

if bash "$repo_root/scripts/build-selfhost-bundle.sh" latest "$tmp/out" 2>/dev/null; then
  fail "non-semver tag was accepted"
fi

bundle="$(bash "$repo_root/scripts/build-selfhost-bundle.sh" v1.2.3-rc.1 "$tmp/out")"
[ -f "$bundle" ] || fail "bundle not created"
tar -C "$tmp" -xzf "$bundle"
dir="$tmp/runnerhub-selfhost-v1.2.3-rc.1"
for f in compose.yaml init-env.sh start.sh README.md; do
  [ -f "$dir/$f" ] || fail "missing $f"
done
[ -x "$dir/init-env.sh" ] && [ -x "$dir/start.sh" ] || fail "scripts are not executable"
grep -q 'runnerhub-control:${RUNNERHUB_IMAGE_TAG:-v1.2.3-rc.1}' "$dir/compose.yaml" || fail "compose not pinned"
# "Add machine" installs the agent of the pinned version, not the latest one.
grep -qF 'RUNNERHUB_MACHINE_AGENT_IMAGE: ${RUNNERHUB_MACHINE_AGENT_IMAGE:-ghcr.io/eutelic/runnerhub-agent:${RUNNERHUB_IMAGE_TAG:-v1.2.3-rc.1}}' \
  "$dir/compose.yaml" || fail "added machines are not pinned"

# Relative links lead to the public docs of this release.
docs_url=https://github.com/eutelic/runnerhub-public/blob/v1.2.3-rc.1
grep -qF "]($docs_url/docs/MCP.md#pairing-rate-limits-and-reverse-proxies)" "$dir/README.md" || fail "README link not rewritten"
if grep -oE '\]\([^)]+\)' "$dir/README.md" | grep -vE '^\]\((https?://|#)'; then
  fail "README still has relative links"
fi

# Try other kinds of links in a small copy of the source.
source="$tmp/source"
mkdir -p "$source/scripts" "$source/docs" "$source/deploy/docker"
cp "$repo_root/scripts/build-selfhost-bundle.sh" "$source/scripts/"
cp "$repo_root/deploy/docker/compose.release.yaml" "$repo_root/deploy/docker/init-release-env.sh" \
  "$repo_root/deploy/docker/start-release.sh" "$source/deploy/docker/"
cp "$repo_root/LICENSE" "$source/"
touch "$source/docs/MCP.md"
cat >"$source/docs/SELF_HOSTING.md" <<'DOC'
[up](../LICENSE) [`code`](./MCP.md#a "Title") [page](#here) [web](https://example.com/a.md) `[x](code.md)`
[ref]: MCP.md
```
[x](fenced.md)
```
DOC
cat >"$tmp/expected.md" <<DOC
[up]($docs_url/LICENSE) [\`code\`]($docs_url/docs/MCP.md#a "Title") [page](#here) [web](https://example.com/a.md) \`[x](code.md)\`
[ref]: $docs_url/docs/MCP.md
\`\`\`
[x](fenced.md)
\`\`\`
DOC
bash "$source/scripts/build-selfhost-bundle.sh" v1.2.3-rc.1 "$tmp/links" >/dev/null
tar -xzOf "$tmp/links/runnerhub-selfhost-v1.2.3-rc.1.tar.gz" runnerhub-selfhost-v1.2.3-rc.1/README.md |
  diff "$tmp/expected.md" - || fail "links were not rewritten as expected"
for target in missing.md ../../source/LICENSE; do
  echo "[bad]($target)" >"$source/docs/SELF_HOSTING.md"
  if bash "$source/scripts/build-selfhost-bundle.sh" v1.2.3-rc.1 "$tmp/bad" 2>/dev/null; then
    fail "link to $target was accepted"
  fi
done
[ -z "$(ls "$tmp/bad")" ] || fail "a bundle with a broken link was written"

# The generated .env pins the release tag and is private.
next="$(cd "$dir" && bash ./init-env.sh "$tmp/env")"
grep -qF " -f compose.yaml up -d" <<<"$next" || fail "bundle instructions name the wrong compose file"
# A checkout has no release compose.yaml.
checkout="$(bash "$repo_root/deploy/docker/init-release-env.sh" "$tmp/checkout-env")"
grep -qF " -f $repo_root/deploy/docker/compose.release.yaml up -d" <<<"$checkout" || fail "checkout instructions name the wrong compose file"
grep -qx 'RUNNERHUB_IMAGE_TAG=v1.2.3-rc.1' "$tmp/env" || fail "env not pinned"
[ "$(stat -c %a "$tmp/env")" = 600 ] || fail "env mode is not 0600"
if bash "$dir/init-env.sh" "$tmp/env" 2>/dev/null; then
  fail "existing env was overwritten"
fi

# The pinned compose file resolves with the generated env once GitHub values exist.
if command -v docker >/dev/null 2>&1 && docker compose version >/dev/null 2>&1; then
  touch "$tmp/key.pem" "$tmp/client-secret"
  sed -i \
    -e "s|^RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=.*|RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=$tmp/key.pem|" \
    -e "s|^RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=.*|RUNNERHUB_GITHUB_CLIENT_SECRET_FILE=$tmp/client-secret|" \
    "$tmp/env"
  resolved="$(docker compose --env-file "$tmp/env" -f "$dir/compose.yaml" config)"
  grep -q 'ghcr.io/eutelic/runnerhub-control:v1.2.3-rc.1' <<<"$resolved" || fail "resolved image tag is wrong"
  grep -q 'host_ip: 127.0.0.1' <<<"$resolved" || fail "dashboard is not loopback-only by default"
  grep -q 'RUNNERHUB_MACHINE_AGENT_IMAGE: ghcr.io/eutelic/runnerhub-agent:v1.2.3-rc.1' <<<"$resolved" || fail "added machines get another version"
  resolved="$(RUNNERHUB_MACHINE_AGENT_IMAGE=example/agent:1 docker compose --env-file "$tmp/env" -f "$dir/compose.yaml" config)"
  grep -q 'RUNNERHUB_MACHINE_AGENT_IMAGE: example/agent:1' <<<"$resolved" || fail "the machine agent image cannot be overridden"
fi

# Deterministic output for identical inputs.
second="$(bash "$repo_root/scripts/build-selfhost-bundle.sh" v1.2.3-rc.1 "$tmp/out2")"
cmp -s "$bundle" "$second" || fail "bundle is not reproducible"

echo "[ ok ] self-host bundle"
