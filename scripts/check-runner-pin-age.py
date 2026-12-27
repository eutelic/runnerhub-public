#!/usr/bin/env python3
"""Fail when an Actions runner that RunnerHub pins is falling behind.

GitHub gives no jobs to runner versions it no longer supports. This compares each
version in PINS with the published actions/runner releases and fails once a newer
one has been out for more than --max-age-days days.

Exit codes: 0 all recent enough, 1 at least one too old, 2 could not check, for
example because a pin was moved. GITHUB_TOKEN is optional. It only raises
GitHub's rate limit.
"""
import argparse
from datetime import datetime, timezone
import json
import os
from pathlib import Path
import re
import sys
import urllib.request

RELEASES_URL = 'https://api.github.com/repos/actions/runner/releases?per_page=30'
ROOT = Path(__file__).resolve().parent.parent
# What uses the pin, its file, and the one line that sets it.
PINS = (
    ('Built-in runner image', 'internal/images/images.go',
     r'^const DefaultRunnerImage = "[^":]+:v?(\d+\.\d+\.\d+)@sha256:[0-9a-f]{64}"$'),
    ('Native Android runner', 'internal/machinebootstrap/android_native.go',
     r'^RUNNER_VERSION=(\d+\.\d+\.\d+)$'),
)


def parse(version):
    if not re.fullmatch(r'v?\d+\.\d+\.\d+', version):
        raise ValueError(f'not a runner version: {version!r}')
    return tuple(int(part) for part in version.removeprefix('v').split('.'))


def pinned_version(root, name, path, pattern):
    found = re.findall(pattern, (root / path).read_text(), re.M)
    if len(found) != 1:
        raise ValueError(f'{name}: expected one pinned version in {path}, found {len(found)}')
    return found[0]


def newer_releases(version, releases):
    """Return (published, version) of each newer stable release, oldest first."""
    stable = [r for r in releases if not r['draft'] and not r['prerelease']]
    if not stable:
        raise ValueError('GitHub returned no releases')
    return sorted((datetime.fromisoformat(r['published_at'].replace('Z', '+00:00')), r['tag_name'].removeprefix('v'))
                  for r in stable if parse(r['tag_name']) > parse(version))


def check(version, releases, max_age_days, now):
    """Return whether the version is recent enough, and a sentence about it."""
    newer = newer_releases(version, releases)
    if not newer:
        return True, f'{version} is the latest release.'
    published, first = newer[0]
    latest = max((v for _, v in newer), key=parse)
    days = (now - published).days
    text = f'{version} was superseded by {first} {days} days ago; the latest is {latest}.'
    if days <= max_age_days:
        return True, text
    return False, f'{text} The limit is {max_age_days} days. See "Runner image upgrades" in docs/RELEASE.md.'


def fetch():
    request = urllib.request.Request(RELEASES_URL, headers={
        'Accept': 'application/vnd.github+json', 'User-Agent': 'runnerhub-pin-check'})
    if token := os.environ.get('GITHUB_TOKEN'):
        request.add_unredirected_header('Authorization', f'Bearer {token}')
    with urllib.request.urlopen(request, timeout=30) as response:
        return json.load(response)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    parser.add_argument('--max-age-days', type=int, default=30)
    parser.add_argument('--releases', type=Path, help='read the releases from this JSON file instead of GitHub')
    parser.add_argument('--root', type=Path, default=ROOT, help='the RunnerHub checkout to read the pins from')
    args = parser.parse_args(argv)
    try:
        pins = [(name, pinned_version(args.root, name, path, pattern)) for name, path, pattern in PINS]
        releases = json.loads(args.releases.read_text()) if args.releases else fetch()
        now = datetime.now(timezone.utc)
        results = [(name, *check(version, releases, args.max_age_days, now)) for name, version in pins]
    except (OSError, ValueError, KeyError, TypeError) as error:
        print(f'Could not check the runner versions: {error}', file=sys.stderr)
        return 2
    for name, ok, text in results:
        print(f'{name}: {text}', file=sys.stdout if ok else sys.stderr)
    return 0 if all(ok for _, ok, _ in results) else 1


if __name__ == '__main__':
    sys.exit(main())
