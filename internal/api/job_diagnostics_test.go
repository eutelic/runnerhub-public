//go:build !localtest

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func jobCapture() *core.JobDiagnostics {
	code := 137
	return &core.JobDiagnostics{Trigger: core.JobDiagnosticsNonZeroExit, JobProcessSeen: true,
		Runner: core.ContainerExit{Status: "exited", ExitCode: &code}, RunnerLog: "runner-tail-marker", WorkerLog: "worker-tail-marker"}
}

func TestJobDiagnosticsAreVisibleOnlyToOperators(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	worker := core.Worker{ID: "w1", HostID: "h1", PoolID: "p1", JobID: "9001", State: core.WorkerFailed, StartedAt: time.Now(), JobDiagnostics: jobCapture()}
	if err := db.UpsertWorker(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	h := (&Service{Store: db, Auth: auth.New(auth.Config{
		APIKeys: auth.ParseKeys("viewer:viewer,scaler:scaler,operator:operator,admin:admin"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			role := map[string]auth.Role{"mcp-viewer": auth.RoleViewer, "mcp-operator": auth.RoleOperator}[token]
			return auth.Principal{ID: token, Name: token, Role: role, MCP: true}, role != auth.RoleNone
		},
	})}).Handler()
	get := func(token, path string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if strings.Contains(rec.Body.String(), "tail-marker") && rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%s GET %s: logs may be cached", token, path)
		}
		return rec.Code, rec.Body.String()
	}
	const timeline, job, mcp = "/api/v1/workers/w1/timeline", "/api/v1/jobs/9001/timeline", "/api/v1/mcp/workers/w1"
	allowed := map[string][]string{
		"operator": {timeline, job, mcp}, "admin": {timeline, job, mcp}, "mcp-operator": {mcp},
	}
	for _, token := range []string{"viewer", "scaler", "mcp-viewer", "operator", "admin", "mcp-operator"} {
		for _, path := range []string{timeline, job, mcp, "/api/v1/workers", "/api/v1/workers/history", "/api/v1/workers/w1/lifecycle",
			"/api/v1/mcp/jobs/w1/diagnostics", "/api/v1/mcp/hosts/h1/diagnostics", "/api/v1/audit"} {
			want := false
			for _, p := range allowed[token] {
				want = want || p == path
			}
			code, body := get(token, path)
			if got := strings.Contains(body, "tail-marker"); got != want || want && code != http.StatusOK {
				t.Errorf("%s GET %s: status %d, logs visible = %t, want %t", token, path, code, got, want)
			}
			if !want && strings.Contains(body, "jobDiagnostics") {
				t.Errorf("%s GET %s reveals that a capture exists", token, path)
			}
		}
	}
	// Scale events and other handlers write a worker straight to the response.
	if b, err := json.Marshal(worker); err != nil || strings.Contains(string(b), "marker") {
		t.Fatalf("worker JSON exposes the capture: %s, %v", b, err)
	}
}

func TestRecordJobDiagnostics(t *testing.T) {
	now := time.Date(2026, 12, 22, 10, 0, 0, 500, time.UTC)
	started := core.Worker{State: core.WorkerBusy, StartedAt: now}
	dropped := jobCapture()
	dropped.Drop(core.JobDiagnosticsLogsUnreadable)
	unseen := *dropped
	unseen.JobProcessSeen = false
	oversized := jobCapture()
	oversized.WorkerLog = strings.Repeat("x", core.MaxJobDiagnosticsLogBytes+1)
	unknown := jobCapture()
	unknown.Trigger = "<script>"
	had := started
	had.JobDiagnostics = jobCapture()
	hadDropped := started
	hadDropped.JobDiagnostics = dropped
	other := jobCapture()
	other.RunnerLog = "later"

	for name, tc := range map[string]struct {
		worker      core.Worker
		in          *core.JobDiagnostics
		log, reason string
		none        bool
	}{
		"nothing sent":                        {worker: started, none: true},
		"kept":                                {worker: started, in: jobCapture(), log: "runner-tail-marker"},
		"job start not reported yet":          {worker: core.Worker{State: core.WorkerReady}, in: jobCapture(), log: "runner-tail-marker"},
		"no evidence of a job":                {worker: core.Worker{State: core.WorkerRegistering}, in: &unseen, none: true},
		"control plane saw the job":           {worker: started, in: &unseen, reason: core.JobDiagnosticsLogsUnreadable},
		"first capture wins":                  {worker: had, in: other, log: "runner-tail-marker"},
		"logs replace a dropped capture":      {worker: hadDropped, in: other, log: "later"},
		"oversized log is rejected":           {worker: started, in: oversized, reason: core.JobDiagnosticsRejected},
		"unknown trigger is rejected":         {worker: started, in: unknown, reason: core.JobDiagnosticsRejected},
		"dropped does not replace good logs":  {worker: had, in: dropped, log: "runner-tail-marker"},
		"dropped does not replace a dropped ": {worker: hadDropped, in: &unseen, reason: core.JobDiagnosticsLogsUnreadable},
	} {
		wk := tc.worker
		recordJobDiagnostics(&wk, tc.in, now)
		got := wk.JobDiagnostics
		if tc.none {
			if got != nil {
				t.Errorf("%s: kept %+v", name, got)
			}
			continue
		}
		if got == nil || got.RunnerLog != tc.log || got.Dropped != tc.reason || !got.Valid() {
			t.Errorf("%s: %+v", name, got)
		}
	}
	wk := started
	recordJobDiagnostics(&wk, jobCapture(), now)
	if !wk.JobDiagnostics.CapturedAt.Equal(now.Truncate(time.Second)) {
		t.Fatalf("captured at %s", wk.JobDiagnostics.CapturedAt)
	}
}

// The capture travels beside the provider state, so the pre-job gate on
// ProviderDiagnostics must behave the same with and without it.
func TestJobDiagnosticsLeavePreJobDiagnosticsUnchanged(t *testing.T) {
	for _, started := range []bool{false, true} {
		for _, captured := range []bool{false, true} {
			db, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			wk := core.Worker{ID: "w1", HostID: "h1", ProviderID: "docker", ProviderHandle: "c1", State: core.WorkerRegistering}
			if started {
				wk.State, wk.StartedAt = core.WorkerBusy, time.Now().UTC()
			}
			if err := db.UpsertWorker(t.Context(), wk); err != nil {
				t.Fatal(err)
			}
			code := 1
			res := agent.CommandResult{WorkerID: "w1", OK: true, State: &provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, SafeDetail: "container exited", Diagnostics: "container output"}}
			if captured {
				res.JobDiagnostics = jobCapture()
			}
			if err := (&Service{Store: db}).HandleAgentResult(t.Context(), "h1", res); err != nil {
				t.Fatal(err)
			}
			got, err := db.GetWorker(t.Context(), "w1")
			if err != nil {
				t.Fatal(err)
			}
			if (got.ProviderDiagnostics == "") != started || got.State != core.WorkerFailed || got.FailureReason != "container exited (exit code 1)" {
				t.Fatalf("started=%t captured=%t: %+v", started, captured, got)
			}
			if (got.JobDiagnostics != nil) != captured {
				t.Fatalf("started=%t captured=%t: capture %+v", started, captured, got.JobDiagnostics)
			}
			_ = db.Close()
		}
	}
}

// GitHub can report a crashed job first. The capture then arrives with the
// delete result, after the worker is already being cleaned up.
func TestJobDiagnosticsFromDeleteResult(t *testing.T) {
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	wk := core.Worker{ID: "w1", HostID: "h1", ProviderID: "docker", ProviderHandle: "c1", State: core.WorkerCleanupPending, JobResult: "failed", StartedAt: time.Now().UTC()}
	if err := db.UpsertHost(t.Context(), core.Host{ID: "h1", State: core.HostOnline}); err != nil {
		t.Fatal(err)
	}
	if err := db.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	if err := db.EnqueueCommand(t.Context(), "h1", agent.Command{ID: "d1", WorkerID: "w1", Type: agent.CommandDelete, Provider: "docker",
		Handle: &provider.WorkerHandle{ProviderID: "c1", HostID: "h1"}, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	if err := (&Service{Store: db}).HandleAgentResult(t.Context(), "h1", agent.CommandResult{CommandID: "d1", WorkerID: "w1", OK: true, JobDiagnostics: jobCapture()}); err != nil {
		t.Fatal(err)
	}
	got, err := db.GetWorker(t.Context(), "w1")
	if err != nil {
		t.Fatal(err)
	}
	if got.CleanupOutcome != core.CleanupOutcomeRemoved || got.JobResult != "failed" || got.JobDiagnostics == nil || got.JobDiagnostics.WorkerLog != "worker-tail-marker" {
		t.Fatalf("worker after delete: %+v, capture %+v", got, got.JobDiagnostics)
	}
}
