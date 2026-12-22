#!/bin/sh
# Print the licences and source links of the Go modules compiled into the given
# packages. MIT, BSD and similar licences require these notices to accompany the
# binaries, and MPL-2.0 requires saying where the source code is.
# Run it from the module that contains the packages, with the build's settings.
# NOTICE_PLATFORMS="linux/amd64 darwin/arm64" covers several platforms at once.
set -eu

[ "$#" -gt 0 ] || { echo "usage: $0 PACKAGE..." >&2; exit 2; }

modules=""
for platform in ${NOTICE_PLATFORMS:-$(go env GOOS)/$(go env GOARCH)}; do
  # Assigned on its own, so that a failing go list stops the build.
  found="$(CGO_ENABLED=0 GOOS="${platform%/*}" GOARCH="${platform#*/}" \
    go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' "$@")"
  modules="$modules
$found"
done
modules="$(printf '%s\n' "$modules" | sort -u)"
goroot="$(go env GOROOT)"
# Set NOTICE_GO_VERSION for a program that another Go version compiled.
goversion="${NOTICE_GO_VERSION:-$(go env GOVERSION)}"

echo "RunnerHub includes the third-party software listed below."
printf '\n==== Go standard library %s\nSource: https://go.dev/dl/%s.src.tar.gz\n\n' "$goversion" "$goversion"
cat "$goroot/LICENSE"

printf '%s\n' "$modules" | while read -r path version dir; do
  [ -n "$path" ] || continue
  files="$(find "$dir" -maxdepth 1 -type f \( -iname 'LICEN[SC]E*' -o -iname 'COPYING*' -o -iname 'NOTICE*' \) | sort)"
  [ -n "$files" ] || { echo "no licence file found for $path $version" >&2; exit 1; }
  # The module proxy writes an upper-case letter as ! and its lower case.
  escaped="$(printf '%s@v/%s' "$path/" "$version" | sed 's/[A-Z]/!&/g' | tr '[:upper:]' '[:lower:]')"
  printf '\n==== %s %s\nSource: https://proxy.golang.org/%s.zip\n' "$path" "$version" "$escaped"
  printf '%s\n' "$files" | while read -r file; do printf '\n'; cat "$file"; done
done
