#!/usr/bin/env python3
"""Read-only, coverage-aware queue latency report from exported RunnerHub workers.

Usage: python3 scripts/queue-latency-report.py workers.json
Accepts a JSON array or {"workers": [...]} exported from the control plane.
With --by-pool, combine repositories within each pool before computing percentiles.
Worker coverage and unavailable counts use started jobs in each group.
With --soak-size, coverage includes all matrix jobs in one GitHub Actions attempt.
Never substitutes worker creation time for missing GitHub queuedAt.
"""
import argparse
import datetime as dt
import json
import math
import re
import sys
from collections import Counter, defaultdict


SECOND_NS = 1_000_000_000


def timestamp(value):
    """Return UTC nanoseconds since year 1, preserving Go RFC3339Nano order."""
    if not isinstance(value, str) or not value:
        return None
    match = re.fullmatch(r"(\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2})(?:\.(\d{1,9}))?(Z|[+-]\d{2}:[0-5]\d)", value)
    if not match:
        return None
    whole, fraction, zone = match.groups()
    try:
        parsed = dt.datetime.fromisoformat(whole + zone.replace("Z", "+00:00"))
        utc = parsed.astimezone(dt.timezone.utc)
        if utc.year == 1:
            return None
        delta = utc - dt.datetime.min.replace(tzinfo=dt.timezone.utc)
        return (delta.days * 86400 + delta.seconds) * SECOND_NS + int((fraction or "").ljust(9, "0"))
    except (ValueError, OverflowError):
        return None


def percentile(values, p):
    ordered = sorted(values)
    # Match the nearest-rank percentiles used by the control plane.
    return round(ordered[math.ceil(len(ordered) * p) - 1], 3)


def queue_summary(records, *, matrix=False):
    started_jobs = 0
    durations = []
    invalid = 0
    for worker in records:
        queued = timestamp(worker.get("queuedAt"))
        started = timestamp(worker.get("startedAt"))
        if started is None:
            continue
        started_jobs += 1
        if queued is None:
            continue
        verified = timestamp(worker.get("githubStartedAt"))
        if verified and queued <= verified <= started:
            started = verified
        elapsed = (started - queued) / SECOND_NS
        completed = timestamp(worker.get("completedAt"))
        if elapsed < 0 or (completed and started > completed):
            invalid += 1
            continue
        durations.append(elapsed)
    # Pool latency counts starts. Soak replay also counts unassigned cancellations.
    denominator = len(records) if matrix else started_jobs
    return {
        "startedJobs": started_jobs,
        "measured": len(durations),
        "unavailable": denominator - len(durations),
        "invalidOrder": invalid,
        "coverage": round(len(durations) / denominator, 4) if denominator else 0,
        "queueToStartSeconds": {
            "p50": percentile(durations, 0.5) if durations else None,
            "p95": percentile(durations, 0.95) if durations else None,
        },
    }


def summarize_soak(jobs, expected):
    """Require a complete matrix from one attempt before computing throughput."""
    matrix = {}
    ids = set()
    attempts = set()
    for job in jobs:
        if not isinstance(job, dict):
            raise ValueError("job records must be objects")
        match = re.fullmatch(r"soak \(([1-9][0-9]*)\)", str(job.get("name")))
        if not match:
            continue
        index = int(match[1])
        job_id, run, attempt = (job.get(key) for key in ("id", "run_id", "run_attempt"))
        if not all(type(n) is int and n > 0 for n in (job_id, run, attempt)):
            raise ValueError("missing job, run or attempt identity")
        if index in matrix or job_id in ids:
            raise ValueError("duplicate matrix index or job ID")
        if job.get("status") != "completed" or not isinstance(job.get("conclusion"), str) or not job["conclusion"]:
            raise ValueError("all soak jobs must have finished")
        attempts.add((run, attempt))
        matrix[index] = job
        ids.add(job_id)
    if len(attempts) != 1 or set(matrix) != set(range(1, expected + 1)):
        raise ValueError("expected a complete soak matrix from one run attempt")

    run, attempt = attempts.pop()
    outcomes = Counter(job["conclusion"] for job in matrix.values())
    rows = []
    creations, starts, ends = [], [], []
    for job in matrix.values():
        # GitHub can set started_at = created_at for unassigned cancellations.
        runner = job.get("runner_name")
        assigned = isinstance(runner, str) and runner.strip()
        rows.append({"queuedAt": job.get("created_at"),
                     "completedAt": job.get("completed_at"),
                     "startedAt": job.get("started_at") if assigned else None})
        created, completed = timestamp(job.get("created_at")), timestamp(job.get("completed_at"))
        started = timestamp(job.get("started_at")) if assigned else None
        if completed and (not started or started <= completed) and (not created or created <= completed):
            ends.append(completed)
            if created:
                creations.append(created)
            if started and (not created or created <= started):
                starts.append(started)

    def window(first_times):
        if len(first_times) != expected or len(ends) != expected:
            return None, None
        seconds = (max(ends) - min(first_times)) / SECOND_NS
        rate = round(outcomes["success"] * 60 / seconds, 3) if seconds else None
        return seconds, rate

    # Match tools/compare_live_soaks.py for the execution window. Keep
    # creation-to-completion throughput distinct when pickup is delayed.
    observation, throughput = window(starts)
    elapsed, inclusive = window(creations)
    report = queue_summary(rows, matrix=True)
    report.update(runId=run, attempt=attempt, matrixJobs=expected, conclusions=dict(outcomes),
                  observationSeconds=observation, successfulJobsPerMinute=throughput,
                  queueInclusiveSeconds=elapsed, queueInclusiveSuccessfulJobsPerMinute=inclusive)
    return report


def summarize(workers, *, by_pool=False):
    groups = defaultdict(list)
    for worker in workers:
        if not isinstance(worker, dict):
            raise ValueError("worker records must be objects")
        # Repository can be absent for pre-assignment or warm workers.
        repo = worker.get("repository") or "(unassigned)"
        pool = worker.get("poolId") or "(unknown)"
        groups[(str(pool), None if by_pool else str(repo))].append(worker)
    result = []
    for (pool, repo), records in sorted(groups.items()):
        result.append({
            "poolId": pool,
            **({} if by_pool else {"repository": repo}),
            "workers": len(records),
            **queue_summary(records),
        })
    return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("input", help="local JSON export (never uploaded)")
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--by-pool", action="store_true",
                      help="group workers by pool across all repositories")
    mode.add_argument("--soak-size", type=int, choices=(20, 50, 100),
                      help="expected matrix size for a GitHub jobs array")
    args = parser.parse_args()
    with open(args.input, encoding="utf-8") as source:
        data = json.load(source)
    key = "jobs" if args.soak_size else "workers"
    workers = data.get(key) if isinstance(data, dict) else data
    if not isinstance(workers, list):
        parser.error(f"expected a JSON array or object with {key} array")
    try:
        if args.soak_size:
            report = summarize_soak(workers, args.soak_size)
        else:
            report = {"groups": summarize(workers, by_pool=args.by_pool), "totalWorkers": len(workers)}
    except ValueError as exc:
        parser.error(str(exc))
    json.dump(report, sys.stdout, indent=2)
    sys.stdout.write("\n")


if __name__ == "__main__":
    main()
