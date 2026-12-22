#!/usr/bin/env python3
"""Verify development startup ordering does not confuse Docker with agent readiness."""

import unittest
from pathlib import Path


class DevelopmentComposeHealthTest(unittest.TestCase):
    def test_agent_health_does_not_gate_scaler_startup(self):
        # This repository's Compose tests already require PyYAML.
        import yaml

        root = Path(__file__).resolve().parents[1]
        services = yaml.safe_load((root / "deploy/docker/compose.yaml").read_text())["services"]
        self.assertEqual(services["agent"]["healthcheck"]["test"], ["CMD", "docker", "version"])
        dependency = services["scaleset"]["depends_on"]["agent"]["condition"]

        # A reachable Docker daemon can coexist with a failed enrollment, and
        # a running agent can coexist with a transient Docker daemon failure.
        # Neither case is agent readiness, so neither should gate the manager.
        for daemon_healthy, agent_enrolled in ((True, False), (False, True)):
            with self.subTest(docker_healthy=daemon_healthy, agent_enrolled=agent_enrolled):
                observed_agent_health = daemon_healthy
                manager_can_start = dependency == "service_started" or (
                    dependency == "service_healthy" and observed_agent_health
                )
                self.assertTrue(manager_can_start)
                if not agent_enrolled:
                    self.assertTrue(observed_agent_health)
        self.assertEqual(services["scaleset"]["depends_on"]["control"]["condition"], "service_healthy")


if __name__ == "__main__":
    unittest.main()
