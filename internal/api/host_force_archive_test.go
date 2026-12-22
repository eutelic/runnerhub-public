package api

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

func forceArchiveRequest(svc *Service, id, target, key string) *httptest.ResponseRecorder {
	b, _ := json.Marshal(map[string]any{"targetHostId": target, "force": true})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/"+id+"/archive", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, req)
	return rr
}

// A dead host's live worker, cleanup-pending worker and undeliverable command
// block a normal archive for good; an admin force archive resolves all of them.
func TestForceArchiveDeadHostReleasesWorkersAndExpiresCommands(t *testing.T) {
	st, svc, _ := setupHostArchiveTest(t)
	ctx := context.Background()
	live := core.Worker{ID: "w-ready", HostID: "host-old", PoolID: "p", ProviderID: "docker", ProviderHandle: "c1", State: core.WorkerReady, GitHubRunnerID: 7}
	busy := core.Worker{ID: "w-busy", HostID: "host-old", PoolID: "p", ProviderID: "docker", ProviderHandle: "c2", State: core.WorkerBusy, JobResult: "success"}
	cleaning := core.Worker{ID: "w-clean", HostID: "host-old", PoolID: "p", ProviderID: "docker", ProviderHandle: "c3", State: core.WorkerCleanupPending, FailureReason: "job failed", CleanupOutcome: core.CleanupOutcomePending}
	for _, w := range []core.Worker{live, busy, cleaning} {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.EnqueueCommand(ctx, "host-old", agent.Command{ID: "cmd-del", Type: agent.CommandDelete, WorkerID: cleaning.ID,
		Provider: cleaning.ProviderID, Handle: &provider.WorkerHandle{HostID: cleaning.HostID, ProviderID: cleaning.ProviderHandle}, CreatedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}

	if rr := hostArchiveRequest(svc, "host-old", "host-live", "admin-secret"); rr.Code != http.StatusConflict {
		t.Fatalf("plain archive must stay blocked, status=%d", rr.Code)
	}
	if rr := forceArchiveRequest(svc, "host-old", "host-live", "operator-secret"); rr.Code != http.StatusForbidden {
		t.Fatalf("force archive needs admin, status=%d", rr.Code)
	}
	if rr := forceArchiveRequest(svc, "host-old", "host-live", "admin-secret"); rr.Code != http.StatusOK {
		t.Fatalf("force archive status=%d body=%s", rr.Code, rr.Body.String())
	}

	for _, id := range []string{"w-ready", "w-busy", "w-clean"} {
		got, err := st.GetWorker(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.State != core.WorkerDeleted || got.ProviderHandle != "" || got.CleanupOutcome != core.CleanupOutcomeUnverified || got.HostLostAt.IsZero() ||
			scheduler.OccupiesHostResources(got) || scheduler.CountsTowardPoolConcurrency(got.State) {
			t.Fatalf("%s not released: %+v", id, got)
		}
	}
	ready, _ := st.GetWorker(ctx, "w-ready")
	if ready.FailureReason != core.HostLostReason || ready.FailedAt.IsZero() || ready.GitHubDeregistrationRetry == nil {
		t.Fatalf("lost live worker needs a failure reason and a kept GitHub deregistration duty: %+v", ready)
	}
	busy2, _ := st.GetWorker(ctx, "w-busy")
	if busy2.JobResult != "success" || busy2.FailureReason != "" || !busy2.FailedAt.IsZero() {
		t.Fatalf("recorded job outcome must not be rewritten: %+v", busy2)
	}
	clean2, _ := st.GetWorker(ctx, "w-clean")
	if clean2.FailureReason != "job failed" {
		t.Fatalf("original failure reason lost: %+v", clean2)
	}
	rec, err := st.GetCommand(ctx, "cmd-del")
	if err != nil || rec.AckedAt.IsZero() {
		t.Fatalf("undeliverable command must be expired: %+v err=%v", rec, err)
	}
	old, _ := st.GetHost(ctx, "host-old")
	if old.State != core.HostArchived || old.MergedIntoHostID != "host-live" {
		t.Fatalf("host not archived: %+v", old)
	}
	audit, _ := st.ListAudit(ctx, 50)
	found := false
	for _, e := range audit {
		if e.Action == "force_archive_host" && e.ResourceID == "host-old" && strings.Contains(e.SafeDetail, "3 workers marked lost") && strings.Contains(e.SafeDetail, "unverified") {
			found = true
		}
	}
	if !found {
		t.Fatalf("force archive audit missing: %+v", audit)
	}

	// Idempotent replay must succeed without appending a misleading second force_archive_host row.
	if rr := forceArchiveRequest(svc, "host-old", "host-live", "admin-secret"); rr.Code != http.StatusOK {
		t.Fatalf("force archive replay status=%d body=%s", rr.Code, rr.Body.String())
	}
	auditAfter, _ := st.ListAudit(ctx, 50)
	forceAuditCount := 0
	for _, e := range auditAfter {
		if e.Action == "force_archive_host" && e.ResourceID == "host-old" {
			forceAuditCount++
		}
	}
	if forceAuditCount != 1 {
		t.Fatalf("force archive replay wrote %d audit events, want 1", forceAuditCount)
	}
}

// Force never bypasses the offline/heartbeat guards: a reachable host cannot be abandoned.
func TestForceArchiveRefusesReachableHost(t *testing.T) {
	st, svc, _ := setupHostArchiveTest(t)
	ctx := context.Background()
	if err := st.UpsertWorker(ctx, core.Worker{ID: "w", HostID: "host-live", State: core.WorkerReady, ProviderHandle: "c"}); err != nil {
		t.Fatal(err)
	}
	if rr := forceArchiveRequest(svc, "host-live", "", "admin-secret"); rr.Code != http.StatusConflict {
		t.Fatalf("online host must not be force-archived, status=%d", rr.Code)
	}
	got, _ := st.GetWorker(ctx, "w")
	if got.State != core.WorkerReady || got.ProviderHandle != "c" {
		t.Fatalf("worker of a reachable host must be untouched: %+v", got)
	}
}
