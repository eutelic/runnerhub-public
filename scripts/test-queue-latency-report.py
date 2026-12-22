#!/usr/bin/env python3
"""Regression coverage for read-only queue latency reporting."""
import importlib.util
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest

path = pathlib.Path(__file__).with_name("queue-latency-report.py")
spec = importlib.util.spec_from_file_location("queue_latency_report", path)
module = importlib.util.module_from_spec(spec)
spec.loader.exec_module(module)


class QueueLatencyTests(unittest.TestCase):
    def test_missing_is_not_zero_and_measured_zero_is_valid(self):
        rows = [
            {"poolId": "standard", "repository": "a/b",
             "queuedAt": "2026-11-08T12:00:00Z", "startedAt": "2026-11-08T12:00:00Z"},
            {"poolId": "standard", "repository": "a/b", "createdAt": "2026-11-08T12:00:00Z",
             "startedAt": "2026-11-08T12:00:10Z"},
        ]
        report = module.summarize(rows)[0]
        self.assertEqual((report["workers"], report["measured"], report["unavailable"]), (2, 1, 1))
        self.assertEqual(report["queueToStartSeconds"], {"p50": 0, "p95": 0})
        self.assertEqual(report["coverage"], 0.5)

    def test_by_pool_cli_combines_raw_samples_and_preserves_defaults(self):
        queued = "2026-11-08T12:00:00Z"
        base = {"poolId": "standard", "repository": "a/b", "queuedAt": queued}
        rows = [
            dict(base, startedAt=queued),
            dict(base, startedAt="2026-11-08T12:00:10Z"),
            dict(base, repository="c/d", startedAt="2026-11-08T12:00:30Z"),
            dict(base, repository="c/d", queuedAt=None, createdAt=queued, startedAt=queued),
            dict(base, repository="c/d", startedAt="2026-11-08T11:59:59Z"),
            {"poolId": "standard", "state": "ready"},
            {"startedAt": queued},
        ]
        with tempfile.TemporaryDirectory() as directory:
            source = pathlib.Path(directory) / "workers.json"
            source.write_text(json.dumps({"workers": rows}), encoding="utf-8")
            command = [sys.executable, str(path), str(source)]
            default = json.loads(subprocess.check_output(command))
            pooled = json.loads(subprocess.check_output(command + ["--by-pool"]))
            conflict = subprocess.run(command + ["--by-pool", "--soak-size", "20"],
                                      capture_output=True, text=True)
        self.assertEqual(conflict.returncode, 2)
        self.assertIn("not allowed with argument", conflict.stderr)
        self.assertEqual([g["repository"] for g in default["groups"]],
                         ["(unassigned)", "(unassigned)", "a/b", "c/d"])
        self.assertEqual(pooled["totalWorkers"], len(rows))
        unknown, standard = pooled["groups"]
        self.assertEqual(unknown["poolId"], "(unknown)")
        self.assertEqual(unknown["queueToStartSeconds"], {"p50": None, "p95": None})
        self.assertEqual(standard, {
            "poolId": "standard", "workers": 6, "startedJobs": 5,
            "measured": 3, "unavailable": 2, "invalidOrder": 1, "coverage": 0.6,
            "queueToStartSeconds": {"p50": 10, "p95": 30},
        })

    def test_distinct_pools_and_invalid_order(self):
        rows = [
            {"poolId": "standard", "repository": "a/b", "queuedAt": "2026-11-08T12:00:00Z",
             "startedAt": "2026-11-08T12:00:10Z"},
            {"poolId": "publisher", "repository": "a/b", "queuedAt": "2026-11-08T12:00:00Z",
             "startedAt": "2026-11-08T12:02:00Z"},
            {"poolId": "publisher", "repository": "a/b", "queuedAt": "2026-11-08T12:02:00Z",
             "startedAt": "2026-11-08T12:00:00Z"},
        ]
        reports = {r["poolId"]: r for r in module.summarize(rows)}
        self.assertEqual(reports["standard"]["queueToStartSeconds"]["p95"], 10)
        self.assertEqual(reports["publisher"]["queueToStartSeconds"]["p95"], 120)
        self.assertEqual(reports["publisher"]["invalidOrder"], 1)
        self.assertEqual(reports["publisher"]["unavailable"], 1)

    def test_go_zero_times_and_verified_start(self):
        zero = "0001-01-01T00:00:00Z"
        queued = "2026-12-12T05:51:36Z"
        rows = [
            {"queuedAt": zero, "startedAt": zero},
            {"queuedAt": zero, "startedAt": queued},
            {"queuedAt": queued, "startedAt": zero},
            {"queuedAt": queued, "startedAt": "2026-12-12T05:52:29Z",
             "githubStartedAt": "2026-12-12T05:51:46Z"},
            {"queuedAt": queued, "startedAt": queued, "githubStartedAt": "2026-12-12T05:52:00Z"},
        ]
        report = module.summarize(rows)[0]
        self.assertEqual(report["measured"], 2)
        self.assertEqual(report["invalidOrder"], 0)
        self.assertEqual(report["queueToStartSeconds"], {"p50": 0, "p95": 10})

    def test_worker_coverage_counts_started_attempts_including_missing_queue(self):
        base = {"poolId": "standard", "repository": "a/b", "workflowRunId": 42,
                "jobName": "build", "queuedAt": "2026-12-12T12:00:00Z"}
        rows = [
            dict(base, workflowRunAttempt=1, jobId="101", startedAt="2026-12-12T12:00:08Z"),
            dict(base, workflowRunAttempt=2, jobId="102", queuedAt=None,
                 startedAt="2026-12-12T12:05:10Z"),
            dict(base, startedAt="0001-01-01T00:00:00Z"),
            dict(base, startedAt=None, githubStartedAt="2026-12-12T12:00:01Z"),
        ]
        report = module.summarize(rows)[0]
        self.assertEqual((report["workers"], report["startedJobs"]), (4, 2))
        self.assertEqual((report["measured"], report["unavailable"]), (1, 1))
        self.assertEqual(report["coverage"], 0.5)
        warm = module.summarize([{"poolId": "standard", "state": "ready"}])[0]
        self.assertEqual((warm["startedJobs"], warm["unavailable"], warm["coverage"]), (0, 0, 0))

    def test_mixed_offsets_and_nanosecond_order(self):
        queued = "2026-12-12T12:00:00.123456789Z"
        rows = [
            {"queuedAt": queued, "startedAt": "2026-12-12T07:00:00.123456788-05:00"},
            {"queuedAt": queued, "startedAt": "2026-12-12T07:00:10.123456789-05:00",
             "githubStartedAt": "2026-12-12T12:00:00.123456788Z"},
            {"queuedAt": queued, "startedAt": "2026-12-12T12:00:20Z",
             "githubStartedAt": "2026-12-12T13:00:02.623456789+01:00"},
        ]
        report = module.summarize(rows)[0]
        self.assertEqual((report["invalidOrder"], report["measured"]), (1, 2))
        self.assertEqual(report["queueToStartSeconds"], {"p50": 2.5, "p95": 10})

    @staticmethod
    def matrix(size):
        return [{"id": i, "run_id": 42, "run_attempt": 1, "name": f"soak ({i})",
                 "status": "completed", "conclusion": "success", "runner_name": f"runner-{i}",
                 "created_at": "2026-11-21T04:06:16Z", "started_at": "2026-11-21T04:06:26Z",
                 "completed_at": "2026-11-21T04:07:16Z"} for i in range(1, size+1)]

    def test_soak_coverage_and_throughput(self):
        for size in (20, 50, 100):
            jobs = self.matrix(size)
            jobs[0].update(conclusion="cancelled", runner_name="", started_at=jobs[0]["created_at"])
            jobs[1].update(conclusion="failure")
            report = module.summarize_soak(jobs + [{"name": "Verify RunnerHub cleanup"}], size)
            self.assertEqual(report["measured"], size-1)
            self.assertEqual(report["conclusions"], {"success": size-2, "failure": 1, "cancelled": 1})
            self.assertEqual(report["queueInclusiveSuccessfulJobsPerMinute"], size-2)
            self.assertIsNone(report["successfulJobsPerMinute"])
            jobs[2]["completed_at"] = None
            self.assertIsNone(module.summarize_soak(jobs, size)["queueInclusiveSuccessfulJobsPerMinute"])

    def test_complete_retry_uses_nearest_rank_over_measured_jobs(self):
        jobs = self.matrix(50)
        for i, job in enumerate(jobs):
            job.update(run_attempt=2, started_at=f"2026-11-21T04:06:{16 + i:02d}Z")
            if i >= 40:
                job.update(conclusion="cancelled", runner_name=None, started_at=job["created_at"])
        report = module.summarize_soak(jobs[::-1], 50)
        self.assertEqual(report["attempt"], 2)
        self.assertEqual((report["measured"], report["unavailable"], report["coverage"]), (40, 10, 0.8))
        self.assertEqual(report["queueToStartSeconds"], {"p50": 19, "p95": 37})

    def test_execution_and_queue_inclusive_windows(self):
        jobs = self.matrix(20)
        report = module.summarize_soak(jobs, 20)
        self.assertEqual(report["observationSeconds"], 50)
        self.assertEqual(report["successfulJobsPerMinute"], 24)
        self.assertEqual(report["queueInclusiveSeconds"], 60)
        self.assertEqual(report["queueInclusiveSuccessfulJobsPerMinute"], 20)
        jobs[0]["created_at"] = None
        partial = module.summarize_soak(jobs, 20)
        self.assertEqual(partial["successfulJobsPerMinute"], 24)
        self.assertIsNone(partial["queueInclusiveSuccessfulJobsPerMinute"])

    def test_soak_impossible_completion_and_unassigned_zeroes(self):
        jobs = self.matrix(20)
        for job in jobs:
            job.update(conclusion="cancelled", runner_name=None, started_at=job["created_at"])
        jobs[0].update(runner_name="runner", started_at="2026-11-21T04:08:00Z")
        report = module.summarize_soak(jobs, 20)
        self.assertEqual(report["invalidOrder"], 1)
        self.assertEqual(report["measured"], 0)
        self.assertIsNone(report["queueToStartSeconds"]["p95"])
        self.assertIsNone(report["successfulJobsPerMinute"])

    def test_rejects_partial_duplicate_mixed_and_unfinished_attempts(self):
        jobs = self.matrix(20)
        with self.assertRaises(ValueError):
            module.summarize_soak(jobs[:-1], 20)
        for patch in ({"run_id": 43}, {"run_attempt": 2}, {"id": 2}, {"name": "soak (2)"},
                      {"status": "queued"}):
            with self.subTest(patch=patch), self.assertRaises(ValueError):
                module.summarize_soak([dict(jobs[0], **patch)] + jobs[1:], 20)

    def test_no_data_and_naive_timestamps(self):
        self.assertEqual(module.summarize([]), [])
        report = module.summarize([{"queuedAt": "2026-11-08T12:00:00",
                                    "startedAt": "2026-11-08T12:00:00Z"}])[0]
        self.assertIsNone(report["queueToStartSeconds"]["p95"])
        self.assertEqual(report["coverage"], 0)


if __name__ == "__main__":
    unittest.main()
