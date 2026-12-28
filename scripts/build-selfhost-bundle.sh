#!/usr/bin/env bash
# Build the source-free self-host bundle attached to each versioned release.
#
# Usage: bash scripts/build-selfhost-bundle.sh vX.Y.Z[-pre] OUTPUT_DIR
#
# Produces OUTPUT_DIR/runnerhub-selfhost-<tag>.tar.gz containing:
#   runnerhub-selfhost-<tag>/compose.yaml   release stack pinned to <tag>
#   runnerhub-selfhost-<tag>/start.sh       starts the stack and prints the setup link
#   runnerhub-selfhost-<tag>/init-env.sh    .env generator pinned to <tag>
#   runnerhub-selfhost-<tag>/README.md      self-hosting guide, linking to the public docs at <tag>
#   runnerhub-selfhost-<tag>/LICENSE        AGPL-3.0-only
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
tag="${1:-}"
out="${2:-}"

[[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]] || {
  echo "usage: $0 vX.Y.Z[-prerelease] OUTPUT_DIR" >&2
  exit 1
}
[ -n "$out" ] || { echo "OUTPUT_DIR is required" >&2; exit 1; }

name="runnerhub-selfhost-$tag"
work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/$name" "$out"

compose_src="$repo_root/deploy/docker/compose.release.yaml"
init_src="$repo_root/deploy/docker/init-release-env.sh"

grep -q 'RUNNERHUB_IMAGE_TAG:-latest' "$compose_src" || {
  echo "compose.release.yaml no longer defaults RUNNERHUB_IMAGE_TAG to latest" >&2
  exit 1
}
sed "s/RUNNERHUB_IMAGE_TAG:-latest/RUNNERHUB_IMAGE_TAG:-$tag/g" "$compose_src" >"$work/$name/compose.yaml"

grep -q 'image_tag="${RUNNERHUB_IMAGE_TAG:-latest}"' "$init_src" || {
  echo "init-release-env.sh no longer defaults image_tag to latest" >&2
  exit 1
}
sed "s/image_tag=\"\${RUNNERHUB_IMAGE_TAG:-latest}\"/image_tag=\"\${RUNNERHUB_IMAGE_TAG:-$tag}\"/" "$init_src" >"$work/$name/init-env.sh"
cp "$repo_root/deploy/docker/start-release.sh" "$work/$name/start.sh"
chmod 0755 "$work/$name/init-env.sh" "$work/$name/start.sh"

# The bundle holds no other docs, so point relative links at the public repository.
python3 - "$repo_root" "$tag" >"$work/$name/README.md" <<'PY'
import pathlib, posixpath, re, sys, urllib.parse

root, tag = pathlib.Path(sys.argv[1]), sys.argv[2]

def rewrite(match):
    start, target = match.group("start", "target")
    # Leave code, in-page anchors and absolute URLs alone.
    if start is None or re.match(r"#|//|[A-Za-z][A-Za-z0-9+.-]*:", target):
        return match.group()
    path, hash_mark, anchor = target.partition("#")
    path = posixpath.normpath(posixpath.join("docs", path))
    if path.startswith(("/", "..")) or not (root / urllib.parse.unquote(path)).exists():
        sys.exit(f"docs/SELF_HOSTING.md links to a missing file: {target}")
    return f"{start}https://github.com/eutelic/runnerhub-public/blob/{tag}/{path}{hash_mark}{anchor}"

# Match code first, then inline links and reference definitions.
pattern = r"```.*?```|`[^`\n]*`|(?P<start>\]\(\s*|^ {0,3}\[[^\]\n]+\]:\s*)(?P<target>[^)\s]+)"
text = (root / "docs/SELF_HOSTING.md").read_bytes().decode("utf-8")
text = re.sub(pattern, rewrite, text, flags=re.DOTALL | re.MULTILINE)
sys.stdout.buffer.write(text.encode("utf-8"))
PY
cp "$repo_root/LICENSE" "$work/$name/LICENSE"

if grep -q ':-latest' "$work/$name/compose.yaml" "$work/$name/init-env.sh"; then
  echo "bundle still references the latest image tag" >&2
  exit 1
fi

tar -C "$work" --owner=0 --group=0 --numeric-owner --sort=name \
  --mtime='1970-01-01 00:00:00Z' -czf "$out/$name.tar.gz" "$name"
printf '%s\n' "$out/$name.tar.gz"
