package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestHostAvailabilityAPI(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	st.Now = func() time.Time { return now }
	for _, h := range []core.Host{{ID: "h1", Name: "nas", State: core.HostOnline}, {ID: "old", Name: "old", State: core.HostArchived}} {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	handler := (&Service{Store: st, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("op:operator,view:viewer")})}).Handler()
	request := func(token, method, path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "/api/v1/hosts"+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr
	}
	const schedule = `{"timeZone":"UTC","windows":[{"days":["tue"],"start":"22:00","end":"06:00"}]}`
	const window = `{"start":"2026-01-05T10:00:00Z","end":"2999-01-01T00:00:00Z","reason":"scrub"}`
	for _, tc := range []struct {
		token, method, path, body string
		status                    int
		contains                  string
	}{
		{"view", "PUT", "/h1/availability-schedule", schedule, 403, ""},
		{"view", "DELETE", "/h1/maintenance-window", "", 403, ""},
		{"op", "PUT", "/missing/availability-schedule", schedule, 404, ""},
		{"op", "PUT", "/old/availability-schedule", schedule, 409, ""},
		{"op", "PUT", "/h1/availability-schedule", `{}`, 400, "time zone"},
		{"op", "PUT", "/h1/availability-schedule", `{"timeZone":"Mars/Olympus","windows":[{"days":["tue"],"start":"22:00","end":"06:00"}]}`, 400, "unknown time zone"},
		{"op", "PUT", "/h1/availability-schedule", `{"timeZone":"UTC","windows":[{"days":["tue"],"start":"22:00","end":"06:00"},{"days":["wed"],"start":"05:00","end":"07:00"}]}`, 400, "overlap"},
		{"op", "PUT", "/h1/maintenance-window", `{"start":"2999-01-02T00:00:00Z","end":"2999-01-01T00:00:00Z","reason":"scrub"}`, 400, "end after it starts"},
		{"op", "PUT", "/h1/maintenance-window", `{"start":"2000-01-01T00:00:00Z","end":"2000-01-02T00:00:00Z","reason":"scrub"}`, 400, "in the future"},
		{"op", "PUT", "/h1/availability-schedule", schedule, 200, `"kind":"schedule"`},
		{"op", "PUT", "/h1/maintenance-window", window, 200, `"kind":"maintenance"`},
		{"view", "GET", "", "", 200, `(scrub)`},
		{"op", "DELETE", "/h1/maintenance-window", "", 200, `"kind":"schedule"`},
	} {
		rr := request(tc.token, tc.method, tc.path, tc.body)
		if rr.Code != tc.status || !strings.Contains(rr.Body.String(), tc.contains) {
			t.Fatalf("%s %s as %s %s: %d %s", tc.method, tc.path, tc.token, tc.body, rr.Code, rr.Body.String())
		}
		if tc.body == window && tc.status == 200 {
			var saved core.Host
			if err := json.Unmarshal(rr.Body.Bytes(), &saved); err != nil || saved.MaintenanceWindow == nil {
				t.Fatalf("backdated window: %s", rr.Body.String())
			}
			at := time.Now()
			saved.State, saved.LastSeenAt = core.HostOffline, at.Add(-10*time.Minute)
			if len(detectHostAlerts([]core.Host{saved}, at)) != 1 {
				t.Fatal("backdated maintenance hid an existing outage")
			}
		}
	}
	rr := request("op", "DELETE", "/h1/availability-schedule", "")
	var h core.Host
	if err := json.Unmarshal(rr.Body.Bytes(), &h); err != nil || rr.Code != 200 || h.AvailabilitySchedule != nil || h.MaintenanceWindow != nil || h.Unavailable != nil {
		t.Fatalf("settings not removed: %d %s", rr.Code, rr.Body.String())
	}
	if audits, err := st.ListAudit(ctx, 10); err != nil || len(audits) != 4 {
		t.Fatalf("want 4 audit events: %+v %v", audits, err)
	}
}

// Free slots of an unavailable host are not advertised, running jobs still
// count, and no host alert is raised.
func TestAdvertisedCapacityExcludesUnavailableHost(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	st.Now = func() time.Time { return now }
	pool := core.RunnerPool{ID: "p", Name: "pool", Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 20}
	for _, id := range []string{"always", "nights"} {
		if err := st.UpsertHost(ctx, core.Host{ID: id, Name: id, Provider: "docker", State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.UpsertWorker(ctx, core.Worker{ID: "w", PoolID: pool.ID, HostID: "nights", State: core.WorkerBusy, Resources: pool.Resources}); err != nil {
		t.Fatal(err)
	}
	check := func(want int, reason string) {
		t.Helper()
		hosts, workers, err := st.PlacementSnapshot(ctx)
		if err != nil {
			t.Fatal(err)
		}
		health := fleet.PoolHealth(pool, hosts, workers, now)
		if health.CapacityLimit != want || fleet.EligibleCapacityCeiling(pool, hosts, workers, now) != want || !strings.Contains(strings.Join(health.Reasons, "; "), reason) {
			t.Fatalf("health %+v, want capacity %d and reason %q", health, want, reason)
		}
		if alerts := detectHostAlerts(hosts, now); len(alerts) != 0 {
			t.Fatalf("unavailable host raised alerts: %+v", alerts)
		}
	}
	check(8, "")
	setSchedule := func(id string) {
		if _, err := st.UpdateHost(ctx, id, func(h *core.Host) error {
			h.AvailabilitySchedule = &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"mon"}, Start: "22:00", End: "06:00"}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	setSchedule("nights")
	check(5, "") // Four free slots on "always" plus the running job.
	setSchedule("always")
	check(1, "always: outside its availability schedule until Mon 2026-01-05 22:00 UTC")
}

func TestIdleRunnersOnClosedHostAreNamedForRetirement(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	pool := core.RunnerPool{ID: "p", MinIdle: 2, MaxConcurrency: 4}
	svc, db := setupScaleJITTestService(t, pool)
	hosts, err := db.ListHosts(t.Context())
	if err != nil || len(hosts) != 1 {
		t.Fatalf("expected one open host: %v %v", hosts, err)
	}
	db.Now = func() time.Time { return now }
	closed := core.Host{ID: "closed", State: core.HostOnline, LastSeenAt: now,
		AvailabilitySchedule: &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"tue"}, Start: "00:00", End: "24:00"}}}}
	if err := db.UpsertHost(t.Context(), closed); err != nil {
		t.Fatal(err)
	}
	idle := core.Worker{ID: "idle", PoolID: "p", HostID: "closed", Warm: true, State: core.WorkerReady, GitHubRunnerID: 1, RegistrationObserved: true, RegisteredAt: now}
	busy, elsewhere, foreign := idle, idle, idle
	busy.ID, busy.GitHubRunnerID, busy.State, busy.StartedAt = "busy", 2, core.WorkerBusy, now
	elsewhere.ID, elsewhere.GitHubRunnerID, elsewhere.HostID = "elsewhere", 3, hosts[0].ID
	foreign.ID, foreign.GitHubRunnerID, foreign.PoolID = "foreign", 4, "q"
	for _, worker := range []core.Worker{idle, busy, elsewhere, foreign} {
		if err := db.UpsertWorker(t.Context(), worker); err != nil {
			t.Fatal(err)
		}
	}
	handler := svc.Handler()
	for _, path := range []string{"p/health", "health", "recommendations"} {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest("GET", "/api/v1/pools/"+path, nil))
		if rr.Code != 200 {
			t.Fatalf("%s: %d %s", path, rr.Code, rr.Body.String())
		}
		if path != "p/health" {
			if strings.Contains(rr.Body.String(), "retireRunners") {
				t.Fatalf("%s exposed retireRunners: %s", path, rr.Body.String())
			}
			continue
		}
		var status struct {
			WarmAllowed   bool
			RetireRunners []retireRunner
		}
		if err := json.Unmarshal(rr.Body.Bytes(), &status); err != nil || !status.WarmAllowed || len(status.RetireRunners) != 1 || status.RetireRunners[0] != (retireRunner{WorkerID: "idle", GitHubRunnerID: 1}) {
			t.Fatalf("listener health: %s", rr.Body.String())
		}
	}
}

func TestEditActiveMaintenanceWindow(t *testing.T) {
	now := time.Now().UTC()
	start := now.Add(-time.Hour)
	for _, tc := range []struct {
		name                  string
		saved, seen, newStart time.Time
		wantAlert             bool
	}{
		{"extend planned outage", start.Add(-time.Hour), start.Add(10 * time.Minute), start, false},
		{"backdate over earlier outage", start.Add(-time.Hour), start.Add(-10 * time.Minute), start.Add(-time.Hour), true},
		{"keep original save cutoff", start.Add(20 * time.Minute), start.Add(10 * time.Minute), start, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, db := setupScaleJITTestService(t)
			host := core.Host{ID: "h", State: core.HostOffline, LastSeenAt: tc.seen, MaintenanceWindow: &core.MaintenanceWindow{
				Start: start, SavedAt: tc.saved, End: now.Add(time.Hour), Reason: "scrub"}}
			if err := db.UpsertHost(t.Context(), host); err != nil {
				t.Fatal(err)
			}
			body, err := json.Marshal(core.MaintenanceWindow{Start: tc.newStart, End: now.Add(3 * time.Hour), Reason: "extended scrub"})
			if err != nil {
				t.Fatal(err)
			}
			rr := httptest.NewRecorder()
			svc.Handler().ServeHTTP(rr, httptest.NewRequest("PUT", "/api/v1/hosts/h/maintenance-window", bytes.NewReader(body)))
			var updated core.Host
			if err := json.Unmarshal(rr.Body.Bytes(), &updated); err != nil || rr.Code != 200 {
				t.Fatalf("edit: %d %s", rr.Code, rr.Body.String())
			}
			if got := len(detectHostAlerts([]core.Host{updated}, time.Now())) != 0; got != tc.wantAlert {
				t.Fatalf("offline alert=%t after edit: %+v", got, updated.MaintenanceWindow)
			}
		})
	}
}

func TestOfflineAlertWaitsForMaintenanceToEnd(t *testing.T) {
	start := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	window := &core.MaintenanceWindow{Start: start, End: start.Add(time.Hour), Reason: "scrub"}
	closed := &core.AvailabilitySchedule{TimeZone: "UTC", Windows: []core.ScheduleWindow{{Days: []string{"tue"}, Start: "00:00", End: "24:00"}}}
	for _, tc := range []struct {
		name         string
		window       *core.MaintenanceWindow
		schedule     *core.AvailabilitySchedule
		seen, now    time.Time
		wantIncident bool
	}{
		{"went offline during maintenance", window, nil, start.Add(10 * time.Minute), start.Add(59 * time.Minute), false},
		{"stopped as maintenance began", window, nil, start.Add(-30 * time.Second), start.Add(10 * time.Minute), false},
		{"maintenance over", window, nil, start.Add(10 * time.Minute), start.Add(time.Hour), true},
		{"already offline before maintenance", window, nil, start.Add(-10 * time.Minute), start.Add(10 * time.Minute), true},
		{"weekly schedule only", nil, closed, start, start.Add(10 * time.Minute), true},
	} {
		host := core.Host{ID: "h", State: core.HostOffline, LastSeenAt: tc.seen, MaintenanceWindow: tc.window, AvailabilitySchedule: tc.schedule}
		host.Unavailable = host.UnavailableAt(tc.now)
		if got := len(detectHostAlerts([]core.Host{host}, tc.now)) == 1; got != tc.wantIncident {
			t.Errorf("%s: incident=%t", tc.name, got)
		}
	}
}

func TestPrometheusHostScheduleAvailable(t *testing.T) {
	var p prometheusText
	writeHostMetrics(&p, []core.Host{{ID: "h", Name: "nas", State: core.HostOnline, Unavailable: &core.HostUnavailability{Kind: core.UnavailableSchedule}}}, nil, time.Now())
	if want := `runnerhub_host_schedule_available{host_id="h",host="nas"} 0`; !strings.Contains(p.String(), want) {
		t.Fatalf("missing %s in:\n%s", want, p.String())
	}
}
