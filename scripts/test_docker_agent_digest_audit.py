#!/usr/bin/env python3
"""Deterministic tests for read-only deployed-image evidence."""
import unittest
import docker_agent_digest_audit as audit

class DigestAuditTests(unittest.TestCase):
    def test_exact_image_identity_and_digest_caveat(self):
        calls = []
        def fake(*args):
            calls.append(args)
            if args == ("--type", "container", "runnerhub-agent"):
                return {"Name": "/runnerhub-agent", "Image": "sha256:abc", "Id": "container1",
                        "Config": {"Image": "example/agent:latest"}, "State": {"Running": True}}
            return {"Id": "sha256:abc", "RepoDigests": ["example/agent@sha256:def"]}
        result = audit.evidence(inspect_fn=fake)
        self.assertEqual(result["containerImageId"], "sha256:abc")
        self.assertEqual(result["localImageRepoDigests"], ["example/agent@sha256:def"])
        self.assertIn("not proof", result["limitations"][0])
        self.assertEqual(calls[1], ("--type", "image", "sha256:abc"))

    def test_records_valid_oci_revision_and_allowlisted_cgroup_settings(self):
        def inspect(kind, target_type, target):
            if target_type == "container":
                return {
                    "Name": "/runnerhub-agent", "Image": "sha256:abc",
                    "Config": {"Image": "agent:latest", "Env": ["SECRET=excluded"]},
                    "State": {"Running": True},
                    "HostConfig": {"CgroupnsMode": "private", "Privileged": False},
                    "Mounts": [{"Destination": "/sys/fs/cgroup", "RW": False, "Source": "/private/path"}],
                }
            return {"Id": "sha256:abc", "Config": {"Labels": {
                "org.opencontainers.image.revision": "a" * 40, "unrelated": "excluded",
            }}}

        result = audit.evidence(inspect_fn=inspect)
        self.assertEqual(result["imageOCIRevision"], "a" * 40)
        self.assertEqual(result["containerCgroup"], {
            "namespace": "private", "privileged": False,
            "explicitMountWritable": False, "explicitMountPresent": True,
        })
        self.assertNotIn("excluded", str(result))
        self.assertNotIn("/private/path", str(result))

    def test_image_mismatch_fails_closed(self):
        def fake(*args):
            if args == ("--type", "container", "runnerhub-agent"):
                return {"Name": "/runnerhub-agent", "Image": "sha256:abc", "Config": {"Image": "example/agent:latest"}, "State": {"Running": True}}
            return {"Id": "sha256:other", "RepoDigests": []}
        with self.assertRaisesRegex(ValueError, "does not match"):
            audit.evidence(inspect_fn=fake)

    def test_name_mismatch_fails_closed(self):
        with self.assertRaisesRegex(ValueError, "name mismatch"):
            audit.evidence(inspect_fn=lambda *args: {"Name": "/other", "Image": "sha256:abc"})

    def test_malformed_digest_fails_closed(self):
        def fake(*args):
            if args == ("--type", "container", "runnerhub-agent"):
                return {"Name": "/runnerhub-agent", "Image": "sha256:abc"}
            return {"Id": "sha256:abc", "RepoDigests": ["mutable:latest"]}
        with self.assertRaisesRegex(ValueError, "invalid image repository digest"):
            audit.evidence(inspect_fn=fake)

    def test_missing_configured_reference_rejected(self):
        def fake(*args):
            if args == ("--type", "container", "runnerhub-agent"):
                return {"Name": "/runnerhub-agent", "Image": "sha256:abc",
                        "Config": {"Image": "  "}, "State": {"Running": True}}
            return {"Id": "sha256:abc", "RepoDigests": []}
        with self.assertRaisesRegex(ValueError, "configured container image"):
            audit.evidence(inspect_fn=fake)

    def test_nonboolean_running_state_rejected(self):
        def fake(*args):
            if args == ("--type", "container", "runnerhub-agent"):
                return {"Name": "/runnerhub-agent", "Image": "sha256:abc",
                        "Config": {"Image": "example/agent:latest"}, "State": {"Running": "false"}}
            return {"Id": "sha256:abc", "RepoDigests": []}
        with self.assertRaisesRegex(ValueError, "boolean container running state"):
            audit.evidence(inspect_fn=fake)

if __name__ == "__main__":
    unittest.main()
