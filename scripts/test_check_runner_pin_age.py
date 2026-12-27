import contextlib
from datetime import datetime, timedelta, timezone
import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest

spec = importlib.util.spec_from_file_location('pin_age', Path(__file__).with_name('check-runner-pin-age.py'))
pin_age = importlib.util.module_from_spec(spec)
spec.loader.exec_module(pin_age)

NOW = datetime(2026, 12, 26, tzinfo=timezone.utc)


def release(version, days_ago, now=NOW, **flags):
    published = (now - timedelta(days=days_ago)).strftime('%Y-%m-%dT%H:%M:%SZ')
    return {'tag_name': 'v' + version, 'published_at': published, 'draft': False, 'prerelease': False, **flags}


class RunnerPinAgeTests(unittest.TestCase):
    def test_latest_release_passes_however_old_it_is(self):
        ok, text = pin_age.check('2.10.0', [release('2.10.0', 400), release('2.9.1', 500)], 30, NOW)
        self.assertTrue(ok)
        self.assertIn('latest', text)

    def test_age_counts_from_the_first_newer_release(self):
        releases = [release('2.10.0', 5), release('2.9.0', 31), release('2.8.0', 90)]
        ok, text = pin_age.check('2.8.0', releases, 30, NOW)
        self.assertFalse(ok)
        self.assertIn('superseded by 2.9.0 31 days ago; the latest is 2.10.0', text)
        self.assertTrue(pin_age.check('2.8.0', releases, 31, NOW)[0])
        self.assertTrue(pin_age.check('2.9.0', releases, 30, NOW)[0])

    def test_prereleases_and_drafts_do_not_count(self):
        releases = [release('2.10.0', 90, prerelease=True), release('2.9.0', 90, draft=True), release('2.8.0', 100)]
        self.assertTrue(pin_age.check('2.8.0', releases, 30, NOW)[0])

    def checkout(self, folder, versions):
        """Write files with these pins, or without one where the version is None."""
        lines = ('const DefaultRunnerImage = "example.com/runner:{}@sha256:' + 'a' * 64 + '"', 'RUNNER_VERSION={}')
        for (_, path, _), line, version in zip(pin_age.PINS, lines, versions):
            file = Path(folder) / path
            file.parent.mkdir(parents=True)
            file.write_text(f'first\n{line.format(version)}\nlast\n' if version else 'moved elsewhere\n')

    def run_main(self, *args):
        err = io.StringIO()
        with contextlib.redirect_stdout(io.StringIO()), contextlib.redirect_stderr(err):
            return pin_age.main([str(arg) for arg in args]), err.getvalue()

    def test_finds_every_pin_in_this_repository(self):
        for name, path, pattern in pin_age.PINS:
            self.assertRegex(pin_age.pinned_version(pin_age.ROOT, name, path, pattern), r'^\d+\.\d+\.\d+$')

    def test_each_pin_is_checked_and_must_be_found(self):
        now = datetime.now(timezone.utc)
        for versions, want, named in (
            (('2.10.0', '2.10.0'), 0, ''),
            (('2.9.0', '2.10.0'), 1, 'Built-in runner image'),
            (('2.10.0', '2.9.0'), 1, 'Native Android runner'),
            ((None, '2.10.0'), 2, 'Built-in runner image'),
            (('2.10.0', None), 2, 'Native Android runner'),
        ):
            with self.subTest(versions=versions), tempfile.TemporaryDirectory() as folder:
                self.checkout(folder, versions)
                releases = Path(folder) / 'releases.json'
                releases.write_text(json.dumps([release('2.10.0', 90, now), release('2.9.0', 120, now)]))
                code, err = self.run_main('--root', folder, '--releases', releases)
                self.assertEqual(code, want, err)
                self.assertIn(named, err)

    def test_exit_codes(self):
        now = datetime.now(timezone.utc)
        for payload, want in (
            ([release('0.0.1', 90, now)], 0),
            ([release('9999.0.0', 90, now)], 1),
            ([release('9999.0.0', 1, now)], 0),
            ([], 2),
            ({'message': 'rate limited'}, 2),
        ):
            with self.subTest(payload=payload), tempfile.TemporaryDirectory() as folder:
                path = Path(folder) / 'releases.json'
                path.write_text(json.dumps(payload))
                self.assertEqual(self.run_main('--releases', path)[0], want)


if __name__ == '__main__':
    unittest.main()
