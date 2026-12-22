package api

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

// A duplicate delivery of one failed delete result that races ahead of the
// hub's ack must count as a single attempt.
func TestDuplicateFailedDeleteResultCountsOneCleanupAttempt(t *testing.T) {
	ctx := context.Background()
	st := openOutcomeStore(t)
	wk := outcomeWorker(core.WorkerCleanupPending)
	wk.JobResult = "succeeded"
	wk.CleanupOutcome = core.CleanupOutcomePending
	if err := st.UpsertWorker(ctx, wk); err != nil {
		t.Fatal(err)
	}
	enqueue := func(id string) {
		t.Helper()
		if err := st.EnqueueCommand(ctx, "host-1", agent.Command{ID: id, Type: agent.CommandDelete, WorkerID: wk.ID, Provider: wk.ProviderID,
			Handle: &provider.WorkerHandle{HostID: wk.HostID, ProviderID: wk.ProviderHandle}, CreatedAt: time.Now().UTC()}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("cmd-del-1")
	svc := &Service{Store: st}
	fail := func(id string) {
		t.Helper()
		if err := svc.HandleAgentResult(ctx, "host-1", agent.CommandResult{CommandID: id, WorkerID: wk.ID, SafeError: "device busy"}); err != nil {
			t.Fatal(err)
		}
	}
	fail("cmd-del-1")
	first, _ := st.GetWorker(ctx, wk.ID)
	if first.CleanupRetry == nil || first.CleanupRetry.Attempts != 1 {
		t.Fatalf("first failure: %+v", first.CleanupRetry)
	}
	fail("cmd-del-1") // duplicate before ack
	dup, _ := st.GetWorker(ctx, wk.ID)
	if dup.CleanupRetry.Attempts != 1 || !dup.CleanupRetry.NextAttemptAt.Equal(first.CleanupRetry.NextAttemptAt) {
		t.Fatalf("duplicate must not bump attempts or backoff: %+v", dup.CleanupRetry)
	}
	cur, _ := st.GetWorker(ctx, wk.ID)
	elapsed := cur
	elapsed.CleanupRetry = &core.ProviderCleanupRetry{Attempts: cur.CleanupRetry.Attempts, NextAttemptAt: time.Now().Add(-time.Second), LastCommandID: cur.CleanupRetry.LastCommandID}
	if err := st.UpsertWorker(ctx, elapsed); err != nil { // backoff elapsed
		t.Fatal(err)
	}
	if err := st.AckCommand(ctx, "cmd-del-1", time.Now().UTC()); err != nil { // the hub finally acks
		t.Fatal(err)
	}
	enqueue("cmd-del-2")
	fail("cmd-del-2") // a genuinely new attempt still counts
	next, _ := st.GetWorker(ctx, wk.ID)
	if next.CleanupRetry.Attempts != 2 {
		t.Fatalf("new command must count: %+v", next.CleanupRetry)
	}
}
