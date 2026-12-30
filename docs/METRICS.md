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
  comma-separated `RUNNERHUB_API_KEYS`. Every key there needs at least 16 characters, or the control plane refuses to start.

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
| `host_schedule_available` | gauge | 0 while the host's availability schedule or maintenance window keeps new work off it. |
| `host_sleeping` | gauge | 1 while the host is offline because RunnerHub [put it to sleep](SELF_HOSTING.md#putting-idle-hosts-to-sleep). |
| `host_capacity_*`, `host_reserved_*` | gauge | `cpu_cores`, `memory_bytes`, `disk_bytes` and `gpus`. |
| `open_alerts` | gauge | Open RunnerHub alerts by `severity` and `state`. |
| `runner_requests_total` | counter | Runners requested. |
| `provider_deletions_total` | counter | Worker deletions reported by agents, by `result`. |

- The histogram and counters start at zero when the control plane restarts.
  Use `rate()` or `increase()`, which handle that.
- A job that never starts adds nothing to `queue_delay_seconds`. Alert on
  `pool_waiting_seconds` to catch it. Demand is reported by the listener, so it
  reads 0 when the listener is down; alert on `listener_state` too.
- After a minute without a heartbeat, an online agent appears offline in
  `host_state`. Its last capacity reading no longer counts. Worker reservations
  remain until released.
- Agents that share a machine have the same `domain` label and report the same
  capacity and reservations. If no agent can supply capacity, the group reports
  zero capacity. Count each domain once:
  `sum(max by (domain) (runnerhub_host_reserved_cpu_cores))`.

## Dashboard and alert rules

RunnerHub ships a Grafana dashboard and example alert rules for these metrics.

**Dashboard:** in Grafana, open **Dashboards > New > Import**, upload
[`deploy/grafana/runnerhub.json`](../deploy/grafana/runnerhub.json) and import
it. Then pick your Prometheus server under **Data source** at the top of the
dashboard. **Pool** and **Host** filter the panels. "Reserved" panels show what
RunnerHub set aside for workers, not measured CPU, memory or disk use.
They can pass 100%: with CPU overcommit, after a host's capacity is lowered, or
for an agent that is not taking work but shares a machine with a larger one.

**Alert rules:** copy
[`deploy/prometheus/alerts.yaml`](../deploy/prometheus/alerts.yaml) next to your
Prometheus configuration and load it there:

```yaml
rule_files:
  - alerts.yaml
```

Check it with `promtool check rules alerts.yaml`, then reload Prometheus.
`RunnerHubDown` also fires when Prometheus has no scrape job named `runnerhub`.
If yours has another name, change it in both places in that rule. The
thresholds and `severity` labels are starting points, so adjust them to your
fleet and Alertmanager routes.

The rules cover an unreachable control plane, a pool without a ready listener,
an offline host, repeated startup failures, slow or stuck queues and a
self-redeploy that pauses CI too long.

The scale-set manager starts listeners one after another, so a large fleet can
take several minutes to be ready after a restart. Keep the listener alert's
`for` above that.
