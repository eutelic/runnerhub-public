package api

import (
	"encoding/json"
	"errors"
	"net/http/httptest"
	"testing"
	"time"

	"context"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/store"
)

type brokenStuckJobStore struct{ *store.SQLite }

func (brokenStuckJobStore) ListStuckJobActions(context.Context) ([]store.StuckJobAction, error) {
	return nil, errors.New("database is locked")
}

func TestListenerConfigCarriesLatestSessionRefresh(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	svc.Catalog, svc.Policy = apiFakeCatalog{}, policy.Engine{}
	if err := db.UpsertPool(t.Context(), trustedRepository()); err != nil {
		t.Fatal(err)
	}
	refresh := func() string {
		t.Helper()
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/scalesets/configs", nil))
		var got []scaleSetConfigResponse
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || len(got) != 1 {
			t.Fatalf("configs: %s %v", w.Body, err)
		}
		return got[0].SessionRefresh
	}
	if got := refresh(); got != "" {
		t.Fatalf("refresh = %q before any request", got)
	}
	at := time.Now()
	for i, a := range []store.StuckJobAction{
		{ID: "refresh/p/1", Kind: store.StuckJobRefresh, PoolID: "p"},
		{ID: "refresh/p/2", Kind: store.StuckJobRefresh, PoolID: "p"},
		{ID: "refresh/other/3", Kind: store.StuckJobRefresh, PoolID: "other"},
		{ID: "run/x", Kind: store.StuckJobRerun, PoolID: "p"},
	} {
		a.CreatedAt = at.Add(time.Duration(i) * time.Minute)
		if ok, err := db.ClaimStuckJobAction(t.Context(), a); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if got := refresh(); got != "refresh/p/2" {
		t.Fatalf("refresh = %q, want the pool's latest", got)
	}
	// The clock was a year ahead when the first of these was written.
	for _, a := range []store.StuckJobAction{
		{ID: "refresh/p/9", CreatedAt: at.AddDate(1, 0, 0)},
		{ID: "refresh/p/4", CreatedAt: at.Add(5 * time.Minute)},
	} {
		a.Kind, a.PoolID = store.StuckJobRefresh, "p"
		if ok, err := db.ClaimStuckJobAction(t.Context(), a); err != nil || !ok {
			t.Fatal(ok, err)
		}
	}
	if got := refresh(); got != "refresh/p/4" {
		t.Fatalf("refresh = %q, want the one written last", got)
	}
	// Dropping the value would restart every refreshed listener.
	svc.Store = brokenStuckJobStore{db}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/scalesets/configs", nil))
	if w.Code != 500 {
		t.Fatalf("status = %d with an unreadable store, want 500", w.Code)
	}
}

func TestStuckJobListenerTracksReadySince(t *testing.T) {
	svc := &Service{}
	if got := svc.StuckJobListener("p"); got.State != "" || !got.UpdatedAt.IsZero() {
		t.Fatalf("unknown pool: %+v", got)
	}
	svc.setScaleSetStatus("p", "starting", "")
	if !svc.StuckJobListener("p").ReadySince.IsZero() {
		t.Fatal("a starting listener has a ready time")
	}
	svc.setScaleSetStatus("p", "ready", "")
	first := svc.StuckJobListener("p")
	time.Sleep(time.Millisecond)
	svc.setScaleSetStatus("p", "ready", "")
	again := svc.StuckJobListener("p")
	if first.ReadySince.IsZero() || !again.ReadySince.Equal(first.ReadySince) || !again.UpdatedAt.After(first.UpdatedAt) {
		t.Fatalf("first %+v, again %+v", first, again)
	}
	svc.setScaleSetStatus("p", "backing_off", "")
	svc.setScaleSetStatus("p", "ready", "")
	if !svc.StuckJobListener("p").ReadySince.After(first.ReadySince) {
		t.Fatal("a reconnect did not reset the ready time")
	}
}

func TestStuckJobWaitReason(t *testing.T) {
	svc := &Service{}
	pool, now := trustedRepository(), time.Now()
	reason := func(p core.RunnerPool) string { return svc.StuckJobWaitReason(p, []core.RunnerPool{p}, nil, nil, now) }
	if got := reason(pool); got != "none" {
		t.Fatalf("no reported demand: %q", got)
	}
	svc.recordAdmissionIntent("p", 1, now)
	if got := reason(pool); got != "missing_listener" {
		t.Fatalf("no listener: %q", got)
	}
	svc.setScaleSetStatus("p", "ready", "")
	if got := reason(pool); got == "none" {
		t.Fatal("no host, but no wait reason")
	}
	pool.ScaleSetDisabled = true
	if got := reason(pool); got != "pool_disabled" {
		t.Fatalf("disabled: %q", got)
	}
}

func TestStuckJobsEndpointIsReadOnlyHistory(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	for _, e := range []core.AuditEvent{{Actor: "admin", Action: "x"}, {Actor: store.StuckJobActor, Action: "stuck_job", Result: "detected"}} {
		if err := db.AppendAudit(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	var got struct {
		Mode   string
		Events []core.AuditEvent
	}
	get := func() {
		t.Helper()
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/stuck-jobs", nil))
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if get(); got.Mode != "off" || len(got.Events) != 1 || got.Events[0].Result != "detected" {
		t.Fatalf("got %+v", got)
	}
	svc.StuckJobMode = "retry"
	if get(); got.Mode != "retry" {
		t.Fatalf("mode = %q", got.Mode)
	}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/stuck-jobs", nil))
	if w.Code != 405 {
		t.Fatalf("POST = %d, want 405", w.Code)
	}
}

func TestInfraRetriesEndpointIsReadOnlyHistory(t *testing.T) {
	svc, db := setupScaleJITTestService(t)
	for _, e := range []core.AuditEvent{{Actor: "admin", Action: "x"}, {Actor: store.InfraRetryActor, Action: "infra_retry_decision", Result: "skipped"}} {
		if err := db.AppendAudit(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	var got struct {
		Mode   string
		Events []core.AuditEvent
	}
	get := func() {
		t.Helper()
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/api/v1/infra-retries", nil))
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != 200 {
			t.Fatalf("%d %s", w.Code, w.Body)
		}
	}
	if get(); got.Mode != "off" || len(got.Events) != 1 || got.Events[0].Result != "skipped" {
		t.Fatalf("got %+v", got)
	}
	svc.InfraRetryMode = "retry"
	if get(); got.Mode != "retry" {
		t.Fatalf("mode = %q", got.Mode)
	}
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, httptest.NewRequest("POST", "/api/v1/infra-retries", nil))
	if w.Code != 405 {
		t.Fatalf("POST = %d, want 405", w.Code)
	}
}
