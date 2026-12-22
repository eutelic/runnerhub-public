//go:build !localtest

package api

import (
	"context"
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

func TestWorkerLifecycleEvidenceUsesExactWorkerAndHost(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC().Truncate(time.Second)
	for _, entry := range []struct {
		host    string
		command agent.Command
	}{
		{"host-2", agent.Command{ID: "wrong-host", WorkerID: "worker-1", Type: agent.CommandCreate, CreatedAt: now.Add(-time.Hour)}},
		{"host-1", agent.Command{ID: "create", WorkerID: "worker-1", Type: agent.CommandCreate, CreatedAt: now,
			Spec: &provider.WorkerSpec{JITConfig: "must-not-be-exposed"}}},
		{"host-1", agent.Command{ID: "delete", WorkerID: "worker-1", Type: agent.CommandDelete, CreatedAt: now.Add(time.Minute)}},
		// Replayed commands must not replace the first retained request timestamp.
		{"host-1", agent.Command{ID: "create-retry", WorkerID: "worker-1", Type: agent.CommandCreate, CreatedAt: now.Add(2 * time.Minute)}},
		{"host-1", agent.Command{ID: "delete-retry", WorkerID: "worker-1", Type: agent.CommandDelete, CreatedAt: now.Add(3 * time.Minute)}},
		{"host-1", agent.Command{ID: "other-worker-create", WorkerID: "worker-2", Type: agent.CommandCreate, CreatedAt: now.Add(-2 * time.Hour)}},
		{"host-1", agent.Command{ID: "other-worker-delete", WorkerID: "worker-2", Type: agent.CommandDelete, CreatedAt: now.Add(-time.Minute)}},
		// A worker ID that extends the target ID must not contribute retained timestamps.
		{"host-1", agent.Command{ID: "prefix-worker-create", WorkerID: "worker-1-extra", Type: agent.CommandCreate, CreatedAt: now.Add(-3 * time.Hour)}},
		{"host-1", agent.Command{ID: "prefix-worker-delete", WorkerID: "worker-1-extra", Type: agent.CommandDelete, CreatedAt: now.Add(-3 * time.Hour)}},
	} {
		if entry.command.Type == agent.CommandDelete {
			if entry.command.ID == "delete-retry" {
				if err := db.AckCommand(ctx, "delete", now.Add(2*time.Minute)); err != nil {
					t.Fatal(err)
				}
			}
			seedDeleteCommand(t, db, entry.host, entry.command)
			continue
		}
		if err := db.EnqueueCommand(ctx, entry.host, entry.command); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.UpsertWorker(ctx, core.Worker{ID: "worker-1", HostID: "host-1", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}
	// An unrelated worker on the same host must not contribute delete evidence.
	if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "provider_delete_result", ResourceType: "worker",
		ResourceID: "worker-2", Result: "agent_reported_failure", SafeDetail: "must-not-be-exposed"}); err != nil {
		t.Fatal(err)
	}
	// A provider-delete event for another resource type must not be mistaken
	// for this worker merely because its resource ID and host actor match.
	if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "provider_delete_result", ResourceType: "host",
		ResourceID: "worker-1", Result: "agent_reported_failure", SafeDetail: "must-not-be-exposed"}); err != nil {
		t.Fatal(err)
	}
	// A non-provider event for this worker must not be interpreted as a delete result.
	if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "worker_deleted", ResourceType: "worker",
		ResourceID: "worker-1", Result: "agent_reported_failure", SafeDetail: "must-not-be-exposed"}); err != nil {
		t.Fatal(err)
	}
	// Only allowlisted agent outcomes may be returned. In particular, a
	// provider error string must never become public lifecycle evidence.
	if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "provider_delete_result", ResourceType: "worker",
		ResourceID: "worker-1", Result: "must-not-be-exposed", SafeDetail: "must-not-be-exposed"}); err != nil {
		t.Fatal(err)
	}
	// Host IDs sharing a prefix must not be treated as the same agent.
	for _, actor := range []string{"agent:host-2", "agent:host-1-extra", "agent:host-1"} {
		if err := db.AppendAudit(ctx, core.AuditEvent{Actor: actor, Action: "provider_delete_result", ResourceType: "worker",
			ResourceID: "worker-1", Result: "agent_reported_success", SafeDetail: "must-not-be-exposed"}); err != nil {
			t.Fatal(err)
		}
	}
	mgr := auth.New(auth.Config{APIKeys: map[string]auth.Principal{
		"viewer": {Role: auth.RoleViewer}, "scaler": {Role: auth.RoleScaler},
	}})
	handler := (&Service{Store: db, Auth: mgr}).Handler()
	call := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workers/worker-1/lifecycle", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}
	rec := call("viewer")
	var evidence store.WorkerLifecycleEvidence
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "must-not-be-exposed") {
		t.Fatalf("unexpected response status %d", rec.Code)
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &evidence); err != nil {
		t.Fatal(err)
	}
	if evidence.CreateRequestedAt == nil || !evidence.CreateRequestedAt.Equal(now) ||
		evidence.DeleteRequestedAt == nil || !evidence.DeleteRequestedAt.Equal(now.Add(time.Minute)) ||
		len(evidence.DeleteReports) != 1 || evidence.DeleteReports[0].Outcome != "agent_reported_success" {
		t.Fatalf("unexpected evidence %+v", evidence)
	}
	if rec := call("scaler"); rec.Code != http.StatusForbidden {
		t.Fatalf("scaler access status %d", rec.Code)
	}
	for _, tc := range []struct {
		path, token string
		want        int
	}{
		{"/api/v1/workers/missing/lifecycle", "viewer", http.StatusNotFound},
		{"/api/v1/workers/worker-1/lifecycle", "", http.StatusUnauthorized},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != tc.want {
			t.Fatalf("%s: status %d, want %d", tc.path, rec.Code, tc.want)
		}
		if strings.Contains(rec.Body.String(), "must-not-be-exposed") {
			t.Fatal("lifecycle response leaked command or audit details")
		}
	}
}

func TestWorkerLifecycleEvidenceEmptyAndOrderedDeleteReports(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, id := range []string{"worker-empty", "worker-reports"} {
		if err := db.UpsertWorker(ctx, core.Worker{ID: id, HostID: "host-1", State: core.WorkerDeleted}); err != nil {
			t.Fatal(err)
		}
	}
	mgr := auth.New(auth.Config{APIKeys: map[string]auth.Principal{"viewer": {Role: auth.RoleViewer}}})
	handler := (&Service{Store: db, Auth: mgr}).Handler()
	read := func(id string) store.WorkerLifecycleEvidence {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v1/workers/"+id+"/lifecycle", nil)
		req.Header.Set("Authorization", "Bearer viewer")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s: status %d: %s", id, rec.Code, rec.Body.String())
		}
		var evidence store.WorkerLifecycleEvidence
		if err := json.Unmarshal(rec.Body.Bytes(), &evidence); err != nil {
			t.Fatal(err)
		}
		return evidence
	}
	empty := read("worker-empty")
	if empty.CreateRequestedAt != nil || empty.DeleteRequestedAt != nil || len(empty.DeleteReports) != 0 {
		t.Fatalf("empty worker unexpectedly has lifecycle evidence: %+v", empty)
	}
	for _, outcome := range []string{"agent_reported_failure", "agent_reported_success"} {
		if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "provider_delete_result", ResourceType: "worker", ResourceID: "worker-reports", Result: outcome}); err != nil {
			t.Fatal(err)
		}
	}
	evidence := read("worker-reports")
	if len(evidence.DeleteReports) != 2 || evidence.DeleteReports[0].Outcome != "agent_reported_success" || evidence.DeleteReports[1].Outcome != "agent_reported_failure" {
		t.Fatalf("delete reports must be newest-first and preserve failed attempts: %+v", evidence.DeleteReports)
	}
	if evidence.CreateRequestedAt != nil || evidence.DeleteRequestedAt != nil {
		t.Fatalf("audit events must not imply command queue timestamps: %+v", evidence)
	}
	// Retained history is bounded: an old success must not be reported as a
	// recent outcome after twenty newer failed attempts.
	for i := 0; i < 20; i++ {
		if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "provider_delete_result", ResourceType: "worker", ResourceID: "worker-reports", Result: "agent_reported_failure"}); err != nil {
			t.Fatal(err)
		}
	}
	// Reports for other workers on the same host must not displace this
	// worker's retained history before the twenty-report limit is applied.
	for i := 0; i < 25; i++ {
		if err := db.AppendAudit(ctx, core.AuditEvent{Actor: "agent:host-1", Action: "provider_delete_result", ResourceType: "worker", ResourceID: "worker-empty", Result: "agent_reported_success"}); err != nil {
			t.Fatal(err)
		}
	}
	if unrelated := read("worker-empty"); len(unrelated.DeleteReports) != 20 {
		t.Fatalf("expected independently bounded reports for unrelated worker, got %d", len(unrelated.DeleteReports))
	}
	bounded := read("worker-reports")
	if len(bounded.DeleteReports) != 20 {
		t.Fatalf("expected only twenty newest reports, got %d", len(bounded.DeleteReports))
	}
	for _, report := range bounded.DeleteReports {
		if report.Outcome != "agent_reported_failure" {
			t.Fatalf("old success leaked into bounded recent history: %+v", bounded.DeleteReports)
		}
	}
}
