package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestAgentUpdateOperationProjectionUsesOnlyRecordedTimes(t *testing.T) {
	started := time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC)
	updated := started.Add(7 * time.Minute)
	for _, tt := range []struct {
		state, step, want string
		ended             bool
	}{
		{"draining", "waiting-for-workers", "waiting", false},
		{"replacing", "helper-launched", "working", false},
		{"succeeded", "verified-and-resumed", "succeeded", true},
		{"rolled-back", "old-agent-restored-awaiting-review", "rolled-back", true},
		{"aborted-before-swap", "drain-timed-out", "cancelled", true},
		{"review", "helper-launch-failed", "blocked", false},
		{"unknown", "rollback-unverified", "unknown", false},
	} {
		l := store.AgentUpdateLease{
			HostID: "host-compute", OperationID: "update-1", Actor: "admin",
			PreviousRevision: strings.Repeat("a", 40), TargetRevision: strings.Repeat("b", 40),
			StartedAt: started, UpdatedAt: updated, State: tt.state, Step: tt.step,
		}
		op := agentUpdateOperation(l)
		if op.Kind != operationKindAgentUpdate || op.ID != "update-1" || op.HostID != "host-compute" || op.State != tt.want {
			t.Fatalf("%s: op=%+v", tt.state, op)
		}
		if (op.EndedAt != nil) != tt.ended || (tt.ended && !op.EndedAt.Equal(updated)) {
			t.Fatalf("%s: endedAt=%v", tt.state, op.EndedAt)
		}
		if len(op.Events) != 2 || !op.Events[0].At.Equal(started) || !op.Events[1].At.Equal(updated) || op.Events[1].Step != tt.step {
			t.Fatalf("%s: events=%+v", tt.state, op.Events)
		}
		if !strings.Contains(op.Detail, "aaaaaaaaaaaa") || !strings.Contains(op.Detail, "bbbbbbbbbbbb") {
			t.Fatalf("%s: detail=%q", tt.state, op.Detail)
		}
	}
	fresh := agentUpdateOperation(store.AgentUpdateLease{
		HostID: "h", OperationID: "update-2", StartedAt: started, UpdatedAt: started,
		State: "draining", Step: "waiting-for-workers", TargetRevision: "c",
	})
	if len(fresh.Events) != 1 || fresh.EndedAt != nil {
		t.Fatalf("fresh lease must report only its start: %+v", fresh)
	}
}

func TestMergeOperationsOrdersNewestFirstAndBounds(t *testing.T) {
	at := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	tracked := []store.Operation{{ID: "op-old", UpdatedAt: at}, {ID: "op-new", UpdatedAt: at.Add(3 * time.Hour)}}
	updates := []store.Operation{{ID: "update-mid", UpdatedAt: at.Add(time.Hour)}}
	got := mergeOperations(tracked, updates, 2)
	if len(got) != 2 || got[0].ID != "op-new" || got[1].ID != "update-mid" {
		t.Fatalf("merged=%+v", got)
	}
}

func TestOperationsEndpointsIncludeAgentUpdates(t *testing.T) {
	svc, st, _ := operationService(t)
	defer st.Close()
	ctx := context.Background()
	leases, ok := any(st).(store.AgentUpdateLeaseStore)
	if !ok {
		t.Skip("store build has no agent update leases")
	}
	if err := st.UpsertHost(ctx, core.Host{ID: "host-compute", Name: "compute", Provider: "docker", State: core.HostOnline}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := leases.BeginAgentUpdateLease(ctx, store.AgentUpdateLease{
		HostID: "host-compute", OperationID: "update-abc", Actor: "test-admin",
		TargetImage:    "ghcr.io/eutelic/runnerhub-agent@sha256:" + strings.Repeat("a", 64),
		TargetRevision: strings.Repeat("b", 40),
	}); err != nil {
		t.Fatal(err)
	}
	get := func(path, secret string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+secret)
		rr := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rr, req)
		return rr
	}
	if rr := get("/api/v1/operations/update-abc", "viewer-secret"); rr.Code != http.StatusForbidden {
		t.Fatalf("viewer read status=%d", rr.Code)
	}
	rr := get("/api/v1/operations/update-abc", "admin-secret")
	if rr.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rr.Code, rr.Body.String())
	}
	var op store.Operation
	if err := json.Unmarshal(rr.Body.Bytes(), &op); err != nil {
		t.Fatal(err)
	}
	if op.Kind != operationKindAgentUpdate || op.State != "waiting" || op.Step != "waiting-for-workers" || op.HostID != "host-compute" {
		t.Fatalf("op=%+v", op)
	}
	if rr := get("/api/v1/operations/update-missing", "admin-secret"); rr.Code != http.StatusNotFound {
		t.Fatalf("missing status=%d", rr.Code)
	}
	rr = get("/api/v1/operations?limit=10", "admin-secret")
	var list []store.Operation
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("list status=%d err=%v body=%s", rr.Code, err, rr.Body.String())
	}
	found := false
	for _, item := range list {
		found = found || item.ID == "update-abc"
	}
	if !found {
		t.Fatalf("agent update missing from list: %+v", list)
	}
}
