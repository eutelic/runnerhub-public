package api

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

var (
	promName   = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	promSample = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(?:\{(.*)\})? (\S+)$`)
	promLabel  = regexp.MustCompile(`^([a-zA-Z_][a-zA-Z0-9_]*)="((?:[^"\\\n]|\\["\\n])*)"(?:,|$)`)
)

// parsePrometheus strictly checks the text format and returns series -> value.
func parsePrometheus(t *testing.T, body string) map[string]float64 {
	t.Helper()
	if !strings.HasSuffix(body, "\n") {
		t.Fatal("exposition must end with a newline")
	}
	series, kinds := map[string]float64{}, map[string]string{}
	family := ""
	for line := range strings.Lines(body) {
		line = strings.TrimSuffix(line, "\n")
		if rest, ok := strings.CutPrefix(line, "# HELP "); ok {
			family, _, _ = strings.Cut(rest, " ")
			if _, dup := kinds[family]; dup || !promName.MatchString(family) {
				t.Fatalf("invalid or repeated family: %q", line)
			}
			kinds[family] = ""
			continue
		}
		if rest, ok := strings.CutPrefix(line, "# TYPE "); ok {
			name, kind, _ := strings.Cut(rest, " ")
			if name != family || kinds[name] != "" || (kind != "gauge" && kind != "counter" && kind != "histogram") {
				t.Fatalf("invalid type line: %q", line)
			}
			if (kind == "counter") != strings.HasSuffix(name, "_total") {
				t.Fatalf("only counters end in _total: %q", line)
			}
			kinds[name] = kind
			continue
		}
		m := promSample.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("invalid sample: %q", line)
		}
		name := m[1]
		if kinds[family] == "histogram" {
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				name = strings.TrimSuffix(name, suffix)
			}
		}
		if name != family {
			t.Fatalf("sample outside its family %s: %q", family, line)
		}
		seen := map[string]bool{}
		for rest := m[2]; rest != ""; {
			l := promLabel.FindStringSubmatch(rest)
			if l == nil || seen[l[1]] {
				t.Fatalf("invalid labels: %q", line)
			}
			seen[l[1]] = true
			rest = rest[len(l[0]):]
		}
		value, err := strconv.ParseFloat(m[3], 64)
		if err != nil || math.IsNaN(value) || value < 0 {
			t.Fatalf("invalid value: %q", line)
		}
		key := strings.TrimSuffix(line, " "+m[3])
		if _, dup := series[key]; dup {
			t.Fatalf("repeated series: %q", key)
		}
		series[key] = value
	}
	return series
}

func prometheusFixture(t *testing.T) *Service {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	ctx, now := t.Context(), time.Now().UTC()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(st.UpsertPool(ctx, core.RunnerPool{ID: "p1", Name: "quote\" slash\\ line\nbreak", MaxConcurrency: 4}))
	check(st.UpsertPool(ctx, core.RunnerPool{ID: "p2", Name: "off", ScaleSetDisabled: true}))
	check(st.UpsertHost(ctx, core.Host{ID: "h1", Name: "nas", State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30}}))
	check(st.UpsertHost(ctx, core.Host{ID: "h2", Name: "old", State: core.HostOffline, LastSeenAt: now.Add(-time.Hour)}))
	res := core.Resources{CPUMillis: 1500, MemoryBytes: 2 << 30}
	for _, w := range []core.Worker{
		{ID: "worker-busy", JobID: "job-secret", State: core.WorkerBusy, HostID: "h1", ProviderHandle: "c", Resources: res, StartedAt: now},
		{ID: "worker-startup-failed", State: core.WorkerDeleted, FailedAt: now.Add(-time.Minute)},
		{ID: "worker-job-failed", State: core.WorkerDeleted, StartedAt: now.Add(-time.Hour), FailedAt: now.Add(-time.Minute), JobResult: "failure"},
		{ID: "worker-crashed", State: core.WorkerDeleted, StartedAt: now.Add(-time.Hour), FailedAt: now.Add(-time.Minute), CompletedAt: now, JobResult: "completed"},
		{ID: "worker-cleanup-failed", State: core.WorkerDeleted, StartedAt: now.Add(-time.Hour), FailedAt: now.Add(-time.Minute), JobResult: "success"},
		{ID: "worker-failed-long-ago", State: core.WorkerDeleted, FailedAt: now.Add(-2 * time.Hour)},
	} {
		w.PoolID = "p1"
		check(st.UpsertWorker(ctx, w))
	}
	check(st.UpsertFleetAlert(ctx, store.FleetAlert{ID: "a", Severity: "critical", State: "active"}))
	check(st.UpsertFleetAlert(ctx, store.FleetAlert{ID: "b", Severity: "warning", State: "resolved"}))
	svc := &Service{Store: st, Metrics: &telemetry.Metrics{}, ControlPlaneRevision: "abc123",
		Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("viewer:viewer:metrics,scaler:scaler:listener,admin:admin:local")})}
	for _, d := range []time.Duration{0, 5 * time.Second, 20 * time.Second, 3 * time.Hour} {
		svc.Metrics.Queue("p1", d)
	}
	svc.Metrics.ProviderDeletion(true, 0)
	svc.Metrics.ProviderDeletion(false, 0)
	svc.setScaleSetStatus("p1", "ready", "")
	svc.admissionIntents = map[string]admissionIntent{"p1": {
		AdmissionDemand: scheduler.AdmissionDemand{Target: 3, WaitingSince: now.Add(-90 * time.Second)}, expires: now.Add(time.Hour)}}
	return svc
}

func TestPrometheusExposition(t *testing.T) {
	body, err := prometheusFixture(t).prometheusBody(t.Context(), time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	series := parsePrometheus(t, body)
	const p1 = `{pool_id="p1",pool="quote\" slash\\ line\nbreak"`
	for key, want := range map[string]float64{
		`runnerhub_maintenance_paused`:                                                0,
		`runnerhub_queue_delay_seconds_bucket` + p1 + `,le="5"}`:                      2,
		`runnerhub_queue_delay_seconds_bucket` + p1 + `,le="15"}`:                     2,
		`runnerhub_queue_delay_seconds_bucket` + p1 + `,le="30"}`:                     3,
		`runnerhub_queue_delay_seconds_bucket` + p1 + `,le="3600"}`:                   3,
		`runnerhub_queue_delay_seconds_bucket` + p1 + `,le="+Inf"}`:                   4,
		`runnerhub_queue_delay_seconds_count` + p1 + `}`:                              4,
		`runnerhub_queue_delay_seconds_sum` + p1 + `}`:                                10825,
		`runnerhub_queue_delay_seconds_count{pool_id="p2",pool="off"}`:                0,
		`runnerhub_pool_waiting_workers` + p1 + `}`:                                   2,
		`runnerhub_workers` + p1 + `,state="busy"}`:                                   1,
		`runnerhub_workers` + p1 + `,state="ready"}`:                                  0,
		`runnerhub_pool_max_workers` + p1 + `}`:                                       4,
		`runnerhub_recent_worker_failures` + p1 + `,phase="startup"}`:                 1,
		`runnerhub_recent_worker_failures` + p1 + `,phase="job"}`:                     2,
		`runnerhub_listener_state` + p1 + `,state="ready"}`:                           1,
		`runnerhub_listener_state` + p1 + `,state="stale"}`:                           0,
		`runnerhub_host_state{host_id="h1",host="nas",state="online"}`:                1,
		`runnerhub_host_state{host_id="h2",host="old",state="offline"}`:               1,
		`runnerhub_host_scheduling_enabled{host_id="h1",host="nas"}`:                  1,
		`runnerhub_host_schedule_available{host_id="h1",host="nas"}`:                  1,
		`runnerhub_host_capacity_cpu_cores{host_id="h1",host="nas",domain="host:h1"}`: 8,
		`runnerhub_host_reserved_cpu_cores{host_id="h1",host="nas",domain="host:h1"}`: 1.5,
		`runnerhub_open_alerts{severity="critical",state="active"}`:                   1,
		`runnerhub_open_alerts{severity="warning",state="active"}`:                    0,
		`runnerhub_provider_deletions_total{result="ok"}`:                             1,
		`runnerhub_provider_deletions_total{result="failed"}`:                         1,
	} {
		if got, ok := series[key]; !ok || got != want {
			t.Errorf("%s = %v (present %v), want %v", key, got, ok, want)
		}
	}
	if got := series[`runnerhub_pool_waiting_seconds`+p1+`}`]; got < 90 || got > 120 {
		t.Errorf("waiting seconds = %v", got)
	}
	if !strings.Contains(body, `runnerhub_build_info{version="abc123",goversion="go`) {
		t.Error("missing build info")
	}
	for _, private := range []string{"worker-", "job-secret", `listener_state{pool_id="p2"`} {
		if strings.Contains(body, private) {
			t.Errorf("exposition contains %q", private)
		}
	}
}

// Series count must depend on pools and hosts, never on workers or jobs.
func TestPrometheusCardinalityIsIndependentOfWorkers(t *testing.T) {
	svc := prometheusFixture(t)
	now := time.Now().UTC()
	before, err := svc.prometheusBody(t.Context(), now)
	if err != nil {
		t.Fatal(err)
	}
	for i := range 200 {
		if err := svc.Store.UpsertWorker(t.Context(), core.Worker{ID: fmt.Sprint("extra-", i), PoolID: "p1", State: core.WorkerReady}); err != nil {
			t.Fatal(err)
		}
	}
	after, err := svc.prometheusBody(t.Context(), now.Add(prometheusCacheTTL))
	if err != nil {
		t.Fatal(err)
	}
	if a, b := len(parsePrometheus(t, before)), len(parsePrometheus(t, after)); a != b {
		t.Fatalf("series grew from %d to %d", a, b)
	}
}

func TestPrometheusRequiresViewer(t *testing.T) {
	svc := prometheusFixture(t)
	svc.Auth = auth.New(auth.Config{
		APIKeys: auth.ParseKeys("viewer:viewer:metrics,scaler:scaler:listener"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			return auth.Principal{ID: "device", Role: auth.RoleViewer, MCP: true}, token == "paired"
		},
	})
	h := svc.Handler()
	for token, want := range map[string]int{"": 401, "wrong": 401, "scaler": 403, "paired": 403, "viewer": 200} {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/metrics/prometheus", nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != want {
			t.Errorf("token %q: status %d, want %d", token, rec.Code, want)
		}
		if want != 200 && strings.Contains(rec.Body.String(), "runnerhub_") {
			t.Errorf("token %q leaked metrics", token)
		}
		if want == 200 && rec.Header().Get("Content-Type") != "text/plain; version=0.0.4; charset=utf-8" {
			t.Errorf("content type %q", rec.Header().Get("Content-Type"))
		}
	}
}

type countingPoolStore struct {
	*store.SQLite
	calls int
	err   error
}

func (s *countingPoolStore) ListPools(ctx context.Context) ([]core.RunnerPool, error) {
	s.calls++
	if s.err != nil {
		return nil, s.err
	}
	return s.SQLite.ListPools(ctx)
}

func TestPrometheusCachesSuccessAndFailure(t *testing.T) {
	svc := prometheusFixture(t)
	st := &countingPoolStore{SQLite: svc.Store.(*store.SQLite)}
	svc.Store = st
	now := time.Now().UTC()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	for i := range 10 {
		if _, err := svc.prometheusBody(canceled, now.Add(time.Duration(i)*time.Second)); err != nil {
			t.Fatalf("one disconnected scraper broke the shared result: %v", err)
		}
	}
	if st.calls != 1 {
		t.Fatalf("10 scrapes read the database %d times", st.calls)
	}
	st.err = errors.New("open /data/secret.db: disk I/O error")
	now = now.Add(prometheusCacheTTL)
	for range 3 {
		if _, err := svc.prometheusBody(t.Context(), now); err == nil {
			t.Fatal("expected an error, not stale metrics")
		}
	}
	if st.calls != 2 {
		t.Fatalf("a failing database was queried %d times", st.calls-1)
	}
	rec := httptest.NewRecorder()
	svc.prometheusMetrics(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "secret") {
		t.Fatalf("failure response: %d %s", rec.Code, rec.Body)
	}
}
