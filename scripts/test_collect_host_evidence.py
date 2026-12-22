import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class PhysicalHostEvidenceTests(unittest.TestCase):
    def test_readonly_capture_and_unique_output(self):
        script = Path(__file__).with_name('collect-host-evidence.sh')
        with tempfile.TemporaryDirectory() as tmp:
            tmp = Path(tmp)
            docker = tmp / 'docker'
            docker.write_text('''#!/usr/bin/env python3
import json, os, sys
from pathlib import Path
args=sys.argv[1:]
with open(os.environ["DOCKER_TEST_LOG"], "a", encoding="utf-8") as f:
    f.write(json.dumps(args)+"\\n")
if args[:2] == ["context", "inspect"]:
    print(json.dumps({"docker":{"Host":"unix:///var/run/docker.sock"}}))
elif args[:2] == ["info", "--format"]:
    field=args[-1]
    if field == "{{.DockerRootDir}}": print("/tmp")
    elif field == "{{.ID}}": print("test-daemon-1")
    else: print(json.dumps({"ID":"test-daemon-1","DockerRootDir":"/tmp", "CgroupVersion":"2", "CgroupDriver":"systemd", "ServerVersion":"99.0.0", "OperatingSystem":"Linux", "RegistryConfig":{"secrets":"must-not-save"}}))
elif args[:1] in (["ps"], ["volume"]):
    print("")
elif args[:2] == ["system", "df"]:
    print(json.dumps({"Type":"Images","Size":"0B","Reclaimable":"0B"}))
elif args[:3] == ["inspect", "--type", "container"]:
    print(json.dumps([{"Name":"/runnerhub-agent", "Id":"abcdef", "Image":"sha256:"+"a"*64,"Config":{"Image":"ghcr.io/eutelic/runnerhub-agent:latest"},"State":{"Running":True}}]))
elif args[:3] == ["inspect", "--type", "image"]:
    print(json.dumps([{"Id":"sha256:"+"a"*64, "RepoDigests":["ghcr.io/eutelic/runnerhub-agent@sha256:"+"b"*64]}]))
else:
    print("unexpected Docker request: "+repr(args), file=sys.stderr)
    sys.exit(2)
''', encoding='utf-8')
            docker.chmod(0o755)
            log = tmp / 'docker-invocations.jsonl'
            out = tmp / 'evidence'
            env = os.environ.copy()
            env['PATH'] = str(tmp) + os.pathsep + env.get('PATH', '')
            env['DOCKER_TEST_LOG'] = str(log)
            run = subprocess.run(['bash', str(script), str(out)], env=env,
                                 text=True, capture_output=True, check=False)
            self.assertEqual(run.returncode, 0, run.stderr)
            self.assertEqual((out / 'agent-digest.json').exists(), True)
            self.assertEqual((out / 'docker-cleanup.json').exists(), True)
            daemon = json.loads((out / 'daemon-cgroup.json').read_text())
            self.assertEqual(daemon['CgroupDriver'], 'systemd')
            self.assertNotIn('RegistryConfig', daemon)
            self.assertEqual(json.loads((out / 'docker-cleanup.json').read_text())['dockerDaemonId'], 'test-daemon-1')
            self.assertEqual(json.loads((out / 'agent-digest.json').read_text())['containerImageId'], 'sha256:'+'a'*64)
            calls = [json.loads(line) for line in log.read_text().splitlines()]
            self.assertTrue(calls)
            self.assertTrue(all(call[0] in {'context','info','ps','volume','system','inspect'} for call in calls))
            self.assertTrue(all(call[:2] != ['volume', 'rm'] for call in calls))
            rerun = subprocess.run(['bash', str(script), str(out)], env=env,
                                   capture_output=True, text=True, check=False)
            self.assertNotEqual(rerun.returncode, 0)
            self.assertIn('already exists', rerun.stderr)


if __name__ == '__main__':
    unittest.main()
