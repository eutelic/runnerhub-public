package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

const (
	// prometheusCacheTTL bounds database reads however many scrapers ask.
	prometheusCacheTTL = 15 * time.Second
	prometheusTimeout  = 5 * time.Second
	// prometheusFailureWindow is the look-back of runnerhub_recent_worker_failures.
	prometheusFailureWindow = time.Hour
)

type prometheusCache struct {
	mu   sync.Mutex
	at   time.Time
	body string
	err  error
}

// prometheusText accumulates the Prometheus text exposition format, 0.0.4.
type prometheusText struct{ strings.Builder }

var prometheusLabelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)

func (p *prometheusText) family(name, kind, help string) {
	fmt.Fprintf(p, "# HELP %s %s\n# TYPE %s %s\n", name, help, name, kind)
}

// sample writes one value. labels alternate names and values.
func (p *prometheusText) sample(name string, value float64, labels ...string) {
	p.WriteString(name)
	for i := 0; i+1 < len(labels); i += 2 {
		separator := ","
		if i == 0 {
			separator = "{"
		}
		p.WriteString(separator + labels[i] + `="` + prometheusLabelEscaper.Replace(strings.ToValidUTF8(labels[i+1], "\uFFFD")) + `"`)
	}
	if len(labels) > 0 {
		p.WriteString("}")
	}
	p.WriteString(" " + strconv.FormatFloat(value, 'g', -1, 64) + "\n")
}

// gauge writes a family with exactly one unlabeled value.
func (p *prometheusText) gauge(name, help string, value float64) {
	p.family(name, "gauge", help)
	p.sample(name, value)
}

func oneIf(condition bool) float64 {
	if condition {
		return 1
	}
	return 0
}

// prometheusMetrics serves GET /api/v1/metrics/prometheus. The auth middleware
// requires the viewer role or higher and refuses the scaler.
func (s *Service) prometheusMetrics(w http.ResponseWriter, r *http.Request) {
	body, err := s.prometheusBody(r.Context(), time.Now().UTC())
	if err != nil {
		http.Error(w, "metrics are unavailable", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(body))
}

// prometheusBody renders at most once per TTL. Failures are cached too, so a
// struggling database is not queried by every scrape.
func (s *Service) prometheusBody(ctx context.Context, now time.Time) (string, error) {
	c := &s.prometheus
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && now.Sub(c.at) < prometheusCacheTTL {
		return c.body, c.err
	}
	// Other scrapers share this result, so one disconnecting must not cancel it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), prometheusTimeout)
	defer cancel()
	c.body, c.err = s.renderPrometheus(ctx, now)
	c.at = now
	if c.err != nil {
		log.Printf("prometheus metrics: %v", c.err)
	}
	return c.body, c.err
}

func (s *Service) renderPrometheus(ctx context.Context, now time.Time) (string, error) {
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return "", fmt.Errorf("list pools: %w", err)
	}
	hosts, workers, err := s.Store.PlacementSnapshot(ctx)
	if err != nil {
		return "", fmt.Errorf("read placement: %w", err)
	}
	recent, err := s.listWorkersForWindow(ctx, now.Add(-prometheusFailureWindow))
	if err != nil {
		return "", fmt.Errorf("list recent workers: %w", err)
	}
	maintenance, err := s.maintenanceState(ctx)
	if err != nil {
		return "", fmt.Errorf("read maintenance: %w", err)
	}
	var alerts []store.FleetAlert
	if st, ok := s.Store.(store.FleetAlertStore); ok {
		if alerts, err = st.ListOpenFleetAlerts(ctx); err != nil {
			return "", fmt.Errorf("list open alerts: %w", err)
		}
	}
	slices.SortFunc(pools, func(a, b core.RunnerPool) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(hosts, func(a, b core.Host) int { return strings.Compare(a.ID, b.ID) })

	p := &prometheusText{}
	p.family("runnerhub_build_info", "gauge", "Running control-plane build. Always 1.")
	p.sample("runnerhub_build_info", 1, "version", s.ControlPlaneRevision, "goversion", runtime.Version())
	p.gauge("runnerhub_maintenance_paused", "1 while new workers are paused for a self-redeploy.", oneIf(maintenance.Paused))
	s.writeQueueMetrics(p, pools, workers, now)
	writeWorkerMetrics(p, pools, workers, recent, now)
	s.writeListenerMetrics(p, pools, now)
	writeHostMetrics(p, hosts, workers, now)
	writeAlertMetrics(p, alerts)
	s.writeProcessCounters(p)
	return p.String(), nil
}

func (s *Service) writeQueueMetrics(p *prometheusText, pools []core.RunnerPool, workers []core.Worker, now time.Time) {
	const delay = "runnerhub_queue_delay_seconds"
	p.family(delay, "histogram", "Time from GitHub queueing a job to its start, for jobs started since the control plane started.")
	for _, pool := range pools {
		var snapshot telemetry.PoolSnapshot
		if s.Metrics != nil {
			snapshot = s.Metrics.PoolSnapshot(pool.ID)
		}
		var cumulative uint64
		for i, bound := range telemetry.QueueBuckets {
			cumulative += snapshot.QueueBuckets[i]
			p.sample(delay+"_bucket", float64(cumulative), "pool_id", pool.ID, "pool", pool.Name, "le", strconv.FormatFloat(bound.Seconds(), 'g', -1, 64))
		}
		p.sample(delay+"_bucket", float64(snapshot.QueueSamples), "pool_id", pool.ID, "pool", pool.Name, "le", "+Inf")
		p.sample(delay+"_sum", snapshot.QueueTotal.Seconds(), "pool_id", pool.ID, "pool", pool.Name)
		p.sample(delay+"_count", float64(snapshot.QueueSamples), "pool_id", pool.ID, "pool", pool.Name)
	}

	// A job that never starts has no delay sample, so waiting demand is separate.
	demand := s.warmDemandSnapshot(now)
	unmet := make([]int, len(pools))
	for i, pool := range pools {
		unmet[i] = max(0, demand[pool.ID].Target-scheduler.CountPoolWorkers(pool.ID, workers).ActiveWorkers)
	}
	p.family("runnerhub_pool_waiting_workers", "gauge", "Workers the pool's listener wants but does not have, up to its concurrency limit.")
	for i, pool := range pools {
		p.sample("runnerhub_pool_waiting_workers", float64(unmet[i]), "pool_id", pool.ID, "pool", pool.Name)
	}
	p.family("runnerhub_pool_waiting_seconds", "gauge", "How long the pool has waited for its next worker. 0 when it is not waiting.")
	for i, pool := range pools {
		waited := 0.0
		if since := demand[pool.ID].WaitingSince; unmet[i] > 0 && !since.IsZero() {
			waited = max(0, now.Sub(since).Seconds())
		}
		p.sample("runnerhub_pool_waiting_seconds", waited, "pool_id", pool.ID, "pool", pool.Name)
	}
}

// liveWorkerStates is every worker state except deleted.
var liveWorkerStates = []core.WorkerState{
	core.WorkerRequested, core.WorkerProvisioning, core.WorkerStarting, core.WorkerRegistering, core.WorkerReady,
	core.WorkerBusy, core.WorkerCompleted, core.WorkerFailed, core.WorkerCleanupPending, core.WorkerDeleting,
}

func writeWorkerMetrics(p *prometheusText, pools []core.RunnerPool, workers, recent []core.Worker, now time.Time) {
	type key struct{ pool, value string }
	states := map[key]int{}
	for _, w := range workers {
		states[key{w.PoolID, string(w.State)}]++
	}
	p.family("runnerhub_workers", "gauge", "Current workers by lifecycle state.")
	for _, pool := range pools {
		for _, state := range liveWorkerStates {
			p.sample("runnerhub_workers", float64(states[key{pool.ID, string(state)}]), "pool_id", pool.ID, "pool", pool.Name, "state", string(state))
		}
	}
	p.family("runnerhub_pool_max_workers", "gauge", "Configured concurrency limit. 0 means no limit.")
	for _, pool := range pools {
		p.sample("runnerhub_pool_max_workers", float64(pool.MaxConcurrency), "pool_id", pool.ID, "pool", pool.Name)
	}

	failures := map[key]int{}
	cutoff := now.Add(-prometheusFailureWindow)
	for _, w := range recent {
		// As in fleet runtime health, a cleanup failure after a successful job
		// is not a failed worker.
		if !w.CountsAsFailed() || w.FailedAt.Before(cutoff) {
			continue
		}
		phase := "startup"
		if !w.StartedAt.IsZero() || w.JobResult != "" {
			phase = "job"
		}
		failures[key{w.PoolID, phase}]++
	}
	p.family("runnerhub_recent_worker_failures", "gauge", "Workers that failed in the last hour, before a job started (startup) or after (job, including failed workflows).")
	for _, pool := range pools {
		for _, phase := range []string{"startup", "job"} {
			p.sample("runnerhub_recent_worker_failures", float64(failures[key{pool.ID, phase}]), "pool_id", pool.ID, "pool", pool.Name, "phase", phase)
		}
	}
}

func (s *Service) writeListenerMetrics(p *prometheusText, pools []core.RunnerPool, now time.Time) {
	statuses := s.scaleSetStatusSnapshot()
	p.family("runnerhub_listener_state", "gauge", "1 for the current state of each enabled pool's GitHub listener. stale: no recent report. unknown: none since the control plane started.")
	for _, pool := range pools {
		if pool.ScaleSetDisabled {
			continue
		}
		current := queueListenerEvidence(pool, statuses[pool.ID], now).ListenerState
		for _, state := range []string{"ready", "pending", "starting", "backing_off", "error", "stale", "unknown"} {
			p.sample("runnerhub_listener_state", oneIf(state == current), "pool_id", pool.ID, "pool", pool.Name, "state", state)
		}
	}
}

func writeHostMetrics(p *prometheusText, hosts []core.Host, workers []core.Worker, now time.Time) {
	hosts = scheduler.HostsWithFreshCapacity(hosts, now)
	accounting := scheduler.SummarizeHosts(hosts, workers)
	hosts = slices.DeleteFunc(hosts, func(h core.Host) bool { return h.State == core.HostArchived })
	p.family("runnerhub_host_state", "gauge", "1 for the current state of each host.")
	for _, h := range hosts {
		for _, state := range []core.HostState{core.HostEnrolling, core.HostOnline, core.HostDraining, core.HostOffline, core.HostError} {
			p.sample("runnerhub_host_state", oneIf(state == h.State), "host_id", h.ID, "host", h.Name, "state", string(state))
		}
	}
	p.family("runnerhub_host_scheduling_enabled", "gauge", "0 when an operator turned off scheduling on the host.")
	for _, h := range hosts {
		p.sample("runnerhub_host_scheduling_enabled", oneIf(!h.SchedulingDisabled), "host_id", h.ID, "host", h.Name)
	}
	p.family("runnerhub_host_schedule_available", "gauge", "0 while the host's availability schedule or maintenance window keeps new work off it.")
	for _, h := range hosts {
		p.sample("runnerhub_host_schedule_available", oneIf(h.Unavailable == nil || h.Unavailable.Kind == core.UnavailableSleep), "host_id", h.ID, "host", h.Name)
	}
	p.family("runnerhub_host_sleeping", "gauge", "1 while the host is offline because RunnerHub put it to sleep.")
	for _, h := range hosts {
		p.sample("runnerhub_host_sleeping", oneIf(h.SleepState(now) == core.SleepSleeping), "host_id", h.ID, "host", h.Name)
	}
	for _, resource := range []struct {
		name, help string
		value      func(core.Resources) float64
	}{
		{"cpu_cores", "CPU cores", func(r core.Resources) float64 { return float64(r.CPUMillis) / 1000 }},
		{"memory_bytes", "Memory", func(r core.Resources) float64 { return float64(r.MemoryBytes) }},
		{"disk_bytes", "Disk", func(r core.Resources) float64 { return float64(r.DiskBytes) }},
		{"gpus", "GPUs", func(r core.Resources) float64 { return float64(r.GPUs) }},
	} {
		// Hosts in one placement domain are the same machine and report the
		// same reservations; the domain label lets queries count them once.
		capacity, reserved := "runnerhub_host_capacity_"+resource.name, "runnerhub_host_reserved_"+resource.name
		p.family(capacity, "gauge", resource.help+" offered to workers in the host's placement domain.")
		for _, h := range hosts {
			p.sample(capacity, resource.value(accounting[h.ID].Capacity), "host_id", h.ID, "host", h.Name, "domain", accounting[h.ID].Domain)
		}
		p.family(reserved, "gauge", resource.help+" reserved in the host's placement domain, including pending cleanup.")
		for _, h := range hosts {
			p.sample(reserved, resource.value(accounting[h.ID].Reserved), "host_id", h.ID, "host", h.Name, "domain", accounting[h.ID].Domain)
		}
	}
}

func writeAlertMetrics(p *prometheusText, alerts []store.FleetAlert) {
	severities := []string{"critical", "warning"}
	counts := map[[2]string]int{}
	for _, alert := range alerts {
		counts[[2]string{alert.Severity, alert.State}]++
		if !slices.Contains(severities, alert.Severity) {
			severities = append(severities, alert.Severity)
		}
	}
	slices.Sort(severities)
	p.family("runnerhub_open_alerts", "gauge", "Open fleet alerts. observing: seen, not yet sustained. resolving: recovering.")
	for _, severity := range severities {
		for _, state := range []string{"active", "observing", "resolving"} {
			p.sample("runnerhub_open_alerts", float64(counts[[2]string{severity, state}]), "severity", severity, "state", state)
		}
	}
}

func (s *Service) writeProcessCounters(p *prometheusText) {
	var snapshot telemetry.Snapshot
	if s.Metrics != nil {
		snapshot = s.Metrics.Snapshot()
	}
	p.family("runnerhub_runner_requests_total", "counter", "Runners requested since the control plane started.")
	p.sample("runnerhub_runner_requests_total", float64(snapshot.RunnerRequests))
	p.family("runnerhub_provider_deletions_total", "counter", "Worker deletions reported by agents since the control plane started.")
	p.sample("runnerhub_provider_deletions_total", float64(snapshot.ProviderDeleteAttempts-snapshot.ProviderDeleteFailures), "result", "ok")
	p.sample("runnerhub_provider_deletions_total", float64(snapshot.ProviderDeleteFailures), "result", "failed")
}
