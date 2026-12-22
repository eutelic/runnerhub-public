#!/bin/sh
# Print the licences and source links of Docker CLI, Buildx and Compose, which
# the docker:cli base image ships without any, and of the modules compiled into
# them. VERSIONS_FILE has one "module version package binary" line for each.
# Needs the network: it reads each program's published source.
set -eu

[ "$#" -eq 1 ] || { echo "usage: $0 VERSIONS_FILE" >&2; exit 2; }
versions="$1"
notices="$(cd "$(dirname "$0")" && pwd)/third-party-notices.sh"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

[ "$(wc -l <"$versions")" -eq 3 ] || { echo "expected Docker CLI, Buildx and Compose in $versions" >&2; exit 1; }
while read -r module version package binary; do
  goversion="$(go version "$binary" | sed -n 's/^.*: \(go[0-9.]*\)$/\1/p')"
  [ -n "$goversion" ] || { echo "no Go version found in $binary" >&2; exit 1; }
  dir="$(cd "$work" && go mod download -json "$module@$version" | sed -n 's/^\t"Dir": "\(.*\)",\{0,1\}$/\1/p')"
  [ -d "$dir" ] || { echo "no source found for $module $version" >&2; exit 1; }
  src="$work/$(basename "$module")-src"
  cp -R "$dir" "$src"
  chmod -R u+w "$src"
  # Docker CLI keeps its module files under other names.
  if [ -f "$src/vendor.mod" ]; then
    cp "$src/vendor.mod" "$src/go.mod"
    cp "$src/vendor.sum" "$src/go.sum"
  fi
  [ -s "$src/LICENSE" ] || { echo "no licence file found for $module $version" >&2; exit 1; }
  printf '\n######## %s %s, unmodified from the official docker:cli image\nSource: https://%s/tree/%s\n' \
    "$module" "$version" "$(printf '%s' "$module" | sed 's|/v[0-9]*$||')" "${version%+incompatible}"
  for file in "$src/LICENSE" "$src/NOTICE"; do
    [ ! -f "$file" ] || { printf '\n'; cat "$file"; }
  done
  (cd "$src" && GOFLAGS=-mod=mod NOTICE_GO_VERSION="$goversion" sh "$notices" "$package") >"$work/modules"
  cat "$work/modules"
done <"$versions"
