#!/usr/bin/env bash
set -euo pipefail

repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
mkdir -p "$tmp/tools" "$tmp/assets"
export PATH="$tmp/tools:$PATH"
export XDG_DATA_HOME="$tmp/data"
export RUNNERHUB_MCP_BIN_DIR="$tmp/bin"
export RUNNERHUB_MCP_TEST_DIR="$tmp"

cat > "$tmp/tools/curl" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
while [[ "$1" != -o ]]; do shift; done
cp "$RUNNERHUB_MCP_TEST_DIR/assets/${3##*/}" "$2"
MOCK

cat > "$tmp/tools/codex" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ "$1 $2 $3 $4" == 'mcp add runnerhub --' ]]
[[ -x "$5" ]]
printf '%s\n' "$*" >> "$RUNNERHUB_MCP_TEST_DIR/codex.calls"
MOCK

cat > "$tmp/assets/mock-binary" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
[[ "$RUNNERHUB_MCP_PAIR" == true ]]
[[ "$RUNNERHUB_URL" == 'https://runnerhub.example.test' ]]
[[ -z ${RUNNERHUB_API_TOKEN:-} ]]
if [[ "$1" == login ]]; then
  printf '%s\n' login >> "$RUNNERHUB_MCP_TEST_DIR/login.calls"
  exit "${RUNNERHUB_MCP_TEST_LOGIN_STATUS:-0}"
fi
[[ "$1" == doctor ]]
echo fixture-doctor
MOCK

cat > "$tmp/tools/go" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
case "$1 ${2:-}" in
  'build -o') cp "$RUNNERHUB_MCP_TEST_DIR/assets/mock-binary" "$3" ;;
  'env GOROOT') echo "$RUNNERHUB_MCP_TEST_DIR/goroot" ;;
  'env '*) echo fixture ;;
  'list '*) ;;
  *) exit 9 ;;
esac
MOCK

chmod +x "$tmp/tools/curl" "$tmp/tools/codex" "$tmp/tools/go"
case "$(uname -s)" in
  Linux) platform=linux ;;
  Darwin) platform=darwin ;;
esac
case "$(uname -m)" in
  x86_64|amd64) architecture=amd64 ;;
  aarch64|arm64) architecture=arm64 ;;
esac
asset="runnerhub-mcp-${platform}-${architecture}"
cp "$tmp/assets/mock-binary" "$tmp/assets/$asset"
(cd "$tmp/assets" && sha256sum "$asset" > runnerhub-mcp-SHA256SUMS)
echo fixture-licence > "$tmp/assets/LICENSE"
echo fixture-notices > "$tmp/assets/runnerhub-mcp-THIRD_PARTY_NOTICES"
mkdir "$tmp/goroot"
echo fixture-go-licence > "$tmp/goroot/LICENSE"

installer="$repo_root/scripts/install-codex-mcp.sh"
if bash "$installer" http://truenas.example.test; then
  echo "installer accepted unencrypted remote HTTP without the flag" >&2
  exit 1
fi
if RUNNERHUB_MCP_TEST_LOGIN_STATUS=1 bash "$installer" https://runnerhub.example.test; then
  echo "installer accepted rejected pairing" >&2
  exit 1
fi
for file in LICENSE runnerhub-mcp-THIRD_PARTY_NOTICES; do
  mv "$tmp/assets/$file" "$tmp/missing"
  if bash "$installer" https://runnerhub.example.test; then
    echo "installer accepted a release without $file" >&2
    exit 1
  fi
  mv "$tmp/missing" "$tmp/assets/$file"
done
[[ ! -e "$tmp/codex.calls" && ! -e "$tmp/data" && ! -e "$tmp/bin" ]]
[[ "$(wc -l < "$tmp/login.calls")" -eq 1 ]]
RUNNERHUB_API_TOKEN=ignored bash "$installer" https://runnerhub.example.test
RUNNERHUB_API_TOKEN=ignored bash "$installer" https://runnerhub.example.test --version v1.2.3
[[ "$(wc -l < "$tmp/codex.calls")" -eq 2 ]]
[[ "$(RUNNERHUB_API_TOKEN=ignored "$tmp/bin/runnerhub-mcp" doctor)" == fixture-doctor ]]
for file in LICENSE runnerhub-mcp-THIRD_PARTY_NOTICES; do
  cmp "$tmp/assets/$file" "$tmp/data/runnerhub-mcp/$file"
done

printf '\n# corrupt\n' >> "$tmp/assets/$asset"
if bash "$installer" https://runnerhub.example.test; then
  echo "installer accepted a checksum mismatch" >&2
  exit 1
fi
[[ "$(wc -l < "$tmp/codex.calls")" -eq 2 ]]
[[ "$(wc -l < "$tmp/login.calls")" -eq 3 ]]

# A source build takes the licence texts from the checkout and its Go modules.
bash "$installer" https://runnerhub.example.test --from-source
cmp "$repo_root/LICENSE" "$tmp/data/runnerhub-mcp/LICENSE"
grep -q fixture-go-licence "$tmp/data/runnerhub-mcp/runnerhub-mcp-THIRD_PARTY_NOTICES"
