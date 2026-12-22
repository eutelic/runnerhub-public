#!/usr/bin/env bash
set -euo pipefail

usage() {
  echo "Usage: $0 RUNNERHUB_URL [--allow-http] [--from-source | --version vX.Y.Z]" >&2
  exit 2
}

[[ $# -ge 1 ]] || usage
url="${1%/}"
shift
allow_http=false
from_source=false
release=latest
while [[ $# -gt 0 ]]; do
  case "$1" in
    --allow-http) allow_http=true ;;
    --from-source) from_source=true ;;
    --version)
      [[ $# -ge 2 && "$2" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[A-Za-z0-9.-]+)?$ ]] || usage
      release="$2"
      shift
      ;;
    *) usage ;;
  esac
  shift
done
[[ "$from_source" == false || "$release" == latest ]] || usage

if [[ ! "$url" =~ ^https?://[^/@?#[:space:]]+$ ]]; then
  echo "Use a RunnerHub origin such as https://runnerhub.example.net." >&2
  exit 2
fi
if [[ "$url" == http://* && "$allow_http" == false ]] &&
   [[ ! "$url" =~ ^http://(localhost|127\.[0-9]+\.[0-9]+\.[0-9]+|\[::1\])(:[0-9]+)?$ ]]; then
  echo "Use HTTPS or pass --allow-http for your trusted LAN." >&2
  exit 2
fi
if ! command -v codex >/dev/null; then
  echo "Install the Codex CLI on this machine and put it on PATH." >&2
  exit 1
fi

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT
licence_files=(LICENSE runnerhub-mcp-THIRD_PARTY_NOTICES)
if [[ "$from_source" == true ]]; then
  repo_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
  (cd "$repo_root" && go build -o "$tmp/runnerhub-mcp" ./cmd/runnerhub-mcp &&
    cp LICENSE "$tmp/LICENSE" &&
    sh deploy/docker/third-party-notices.sh ./cmd/runnerhub-mcp > "$tmp/runnerhub-mcp-THIRD_PARTY_NOTICES")
else
  case "$(uname -s)" in
    Linux) platform=linux ;;
    Darwin) platform=darwin ;;
    *) echo "RunnerHub publishes MCP binaries for Linux and macOS." >&2; exit 1 ;;
  esac
  case "$(uname -m)" in
    x86_64|amd64) architecture=amd64 ;;
    aarch64|arm64) architecture=arm64 ;;
    *) echo "RunnerHub publishes MCP binaries for amd64 and arm64." >&2; exit 1 ;;
  esac
  asset="runnerhub-mcp-${platform}-${architecture}"
  release_url=https://github.com/eutelic/runnerhub-public/releases
  if [[ "$release" == latest ]]; then
    download="$release_url/latest/download"
  else
    download="$release_url/download/$release"
  fi
  fetch() { curl --fail --silent --show-error --location --proto '=https' --proto-redir '=https' --max-time 90 "$@"; }
  fetch -o "$tmp/$asset" "$download/$asset"
  # The checksum list covers only the binaries.
  for file in "${licence_files[@]}"; do
    fetch -o "$tmp/$file" "$download/$file"
  done
  fetch -o "$tmp/SHA256SUMS" "$download/runnerhub-mcp-SHA256SUMS"
  awk -v asset="$asset" '$2 == asset {print; found++} END {if (found != 1) exit 1}' \
    "$tmp/SHA256SUMS" > "$tmp/checksum"
  if command -v sha256sum >/dev/null; then
    (cd "$tmp" && sha256sum -c checksum)
  else
    (cd "$tmp" && shasum -a 256 -c checksum)
  fi
  mv "$tmp/$asset" "$tmp/runnerhub-mcp"
fi

chmod 700 "$tmp/runnerhub-mcp"
env -u RUNNERHUB_API_TOKEN RUNNERHUB_URL="$url" RUNNERHUB_MCP_PAIR=true \
  RUNNERHUB_ALLOW_HTTP="$allow_http" "$tmp/runnerhub-mcp" login

data_dir="${XDG_DATA_HOME:-$HOME/.local/share}/runnerhub-mcp"
bin="$data_dir/runnerhub-mcp"
launcher="${RUNNERHUB_MCP_BIN_DIR:-$HOME/.local/bin}/runnerhub-mcp"
mkdir -p "$data_dir" "$(dirname -- "$launcher")"
install_file() (
  incoming="$(mktemp "$(dirname -- "$2")/.runnerhub-mcp.XXXXXX")"
  trap 'rm -f "$incoming"' EXIT
  install -m "$3" "$1" "$incoming"
  mv -f "$incoming" "$2"
)
for file in "${licence_files[@]}"; do
  install_file "$tmp/$file" "$data_dir/$file" 600
done
install_file "$tmp/runnerhub-mcp" "$bin" 700
{
  printf '%s\n' '#!/usr/bin/env bash' 'set -euo pipefail' 'unset RUNNERHUB_API_TOKEN'
  printf 'export RUNNERHUB_URL=%q\n' "$url"
  printf '%s\n' 'export RUNNERHUB_MCP_PAIR=true'
  printf 'export RUNNERHUB_ALLOW_HTTP=%q\n' "$allow_http"
  printf 'exec %q "$@"\n' "$bin"
} > "$tmp/launcher"
install_file "$tmp/launcher" "$launcher" 700
codex mcp add runnerhub -- "$launcher"
echo "RunnerHub MCP is ready. In Codex, ask it to run runnerhub_diagnose."
