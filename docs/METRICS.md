# Prometheus metrics

The control plane serves Prometheus text metrics at
`GET /api/v1/metrics/prometheus`. Results are cached for 15 seconds, so
scraping more often adds no load and no detail.

`GET /api/v1/metrics` is a different, JSON endpoint and is unchanged.

## Give Prometheus a key

The endpoint is not public. It needs an API key with the **viewer** role, the
least privileged role that can read fleet data. The scale-set key and paired
MCP devices are refused. A viewer key can also read the rest of the RunnerHub
API, including repository and job names, so keep it private.

Generate a key of at least 32 letters, digits, `-` or `_`, different from your
other keys:

```sh
openssl rand -hex 32
```

Then add it to the control plane:

- **Docker Compose release bundle:** set `RUNNERHUB_VIEWER_KEY=<key>` in `.env`
  and run `docker compose ... up -d`.
- **TrueNAS Custom App:** save the key as `viewer-key` in the app's secrets
  directory with mode `0600`, then add this to the `control` service's
  environment:

  ```yaml
  RUNNERHUB_VIEWER_KEY_FILE: /run/runnerhub-secrets/viewer-key
  ```

- **TrueNAS catalog app:** edit the app and fill in **Prometheus Metrics Key**.
- **Running `runnerhubd` directly:** set `RUNNERHUB_VIEWER_KEY=<key>`.
- **The source Compose file:** add `<key>:viewer:metrics` to the
  comma-separated `RUNNERHUB_API_KEYS`.

`RUNNERHUB_VIEWER_KEY` must be a new key. If it is too short, has other
characters, or is also any other secret RunnerHub uses, the control plane stops
at startup and logs which setting it clashes with, never the key itself. This
includes secrets saved by the dashboard: the GitHub App's client secret and the
deployer's TrueNAS API key. A secret saved while RunnerHub is running is checked
at the next start.

## Scrape configuration

```yaml
scrape_configs:
  - job_name: runnerhub
    metrics_path: /api/v1/metrics/prometheus
    scheme: https
    scrape_interval: 30s
    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/runnerhub-viewer-key
    static_configs:
      - targets: ["runnerhub.example.com"]
```

Use `scheme: http` only on a network you trust, because the key is sent with
every scrape.

## Metrics

All names start with `runnerhub_`. Labels identify pools (`pool_id`, `pool`) and
hosts (`host_id`, `host`), never workers, jobs or repositories. Pool names you
choose may themselves contain a repository name.

| Metric | Type | Meaning |
| --- | --- | --- |
| `build_info` | gauge | Always 1. `version` and `goversion` labels. |
| `maintenance_paused` | gauge | 1 while a self-redeploy pauses new workers. |
| `queue_delay_seconds` | histogram | Time from GitHub queueing a job to its start, by pool. |
| `pool_waiting_workers` | gauge | Workers a pool's listener wants but does not have, up to the pool's limit. |
| `pool_waiting_seconds` | gauge | How long the pool has waited for its next worker. |
| `pool_max_workers` | gauge | Configured concurrency limit. 0 means no limit. |
| `workers` | gauge | Current workers by pool and `state`. |
| `recent_worker_failures` | gauge | Failures in the last hour. `phase="startup"` failed before a job; `phase="job"` includes ordinary failed workflows. |
| `listener_state` | gauge | 1 for the current `state` of each enabled pool's GitHub listener. |
| `host_state` | gauge | 1 for the current `state` of each host. |
| `host_scheduling_enabled` | gauge | 0 when an operator turned off scheduling. |
| `host_capacity_*`, `host_reserved_*` | gauge | `cpu_cores`, `memory_bytes`, `disk_bytes` and `gpus`. |
| `open_alerts` | gauge | Open RunnerHub alerts by `severity` and `state`. |
| `runner_requests_total` | counter | Runners requested. |
| `provider_deletions_total` | counter | Worker deletions reported by agents, by `result`. |

- The histogram and counters start at zero when the control plane restarts.
  Use `rate()` or `increase()`, which handle that.
- A job that never starts adds nothing to `queue_delay_seconds`. Alert on
  `pool_waiting_seconds` to catch it. Demand is reported by the listener, so it
  reads 0 when the listener is down; alert on `listener_state` too.
- Agents that share a machine have the same `domain` label and report the same
  reservations. Count each domain once:
  `sum(max by (domain) (runnerhub_host_reserved_cpu_cores))`.

## Alert rules

```yaml
groups:
  - name: runnerhub
    rules:
      - alert: RunnerHubDown
        expr: up{job="runnerhub"} == 0
        for: 5m
        annotations:
          summary: RunnerHub is unreachable or cannot read its database
      - alert: RunnerHubHostOffline
        expr: runnerhub_host_state{state="offline"} == 1
        for: 10m
        annotations:
          summary: "Host {{ $labels.host }} is offline"
      - alert: RunnerHubListenerNotReady
        expr: runnerhub_listener_state{state="ready"} == 0
        for: 15m
        annotations:
          summary: "Pool {{ $labels.pool }} is not receiving GitHub jobs"
      - alert: RunnerHubPoolWaiting
        expr: runnerhub_pool_waiting_seconds > 900 unless on () runnerhub_maintenance_paused == 1
        for: 5m
        annotations:
          summary: "Pool {{ $labels.pool }} has waited over 15 minutes for a worker"
      - alert: RunnerHubSlowQueue
        expr: histogram_quantile(0.95, sum by (le, pool_id, pool) (rate(runnerhub_queue_delay_seconds_bucket[30m]))) > 300
        for: 15m
        annotations:
          summary: "Pool {{ $labels.pool }} takes over 5 minutes to start jobs"
      - alert: RunnerHubStartupFailures
        expr: runnerhub_recent_worker_failures{phase="startup"} >= 3
        for: 5m
        annotations:
          summary: "Runners in pool {{ $labels.pool }} fail before a job starts"
      - alert: RunnerHubPausedTooLong
        expr: runnerhub_maintenance_paused == 1
        for: 5h
        annotations:
          summary: A self-redeploy has paused CI for over 5 hours
```

The scale-set manager starts listeners one after another, so a large fleet can
take several minutes to be ready after a restart. Keep the listener alert's
`for` above that.
