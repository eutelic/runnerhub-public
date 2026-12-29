package agenthub

import (
	"context"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
	"strings"
	"testing"
	"time"
)

// seedDeletableWorker stores a host and a cleanup-pending worker so a delete
// command for workerID is accepted, and fills in its provider handle.
func seedDeletableWorker(t *testing.T, st store.Store, hostID, workerID string, cmd *agent.Command) {
	t.Helper()
	ctx := t.Context()
	if _, err := st.GetHost(ctx, hostID); err != nil {
		if err := st.UpsertHost(ctx, core.Host{ID: hostID, Provider: "docker"}); err != nil {
			t.Fatal(err)
		}
	}
	w := core.Worker{ID: workerID, HostID: hostID, ProviderID: "docker", ProviderHandle: "container-" + workerID, State: core.WorkerCleanupPending}
	if err := st.UpsertWorker(ctx, w); err != nil {
		t.Fatal(err)
	}
	cmd.Provider = w.ProviderID
	cmd.Handle = &provider.WorkerHandle{HostID: hostID, ProviderID: w.ProviderHandle}
}

func newTestHub(t *testing.T) (*Hub, store.Store) {
	t.Helper()
	st, _ := store.OpenSQLite(":memory:")
	h, err := New(st, "1234567890123456", "12345678901234567890123456789012")
	if err != nil {
		t.Fatal(err)
	}
	return h, st
}
func TestCommandLeaseRedeliversAndAcks(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	h.lease = time.Minute
	if err := h.Enqueue("host-1", agent.Command{Type: agent.CommandInspect, WorkerID: "worker-1"}); err != nil {
		t.Fatal(err)
	}
	first := h.Next("host-1")
	if len(first) != 1 {
		t.Fatalf("first delivery=%d", len(first))
	}
	if got := h.Next("host-1"); len(got) != 0 {
		t.Fatalf("leased command redelivered early: %d", len(got))
	}
	now = now.Add(2 * time.Minute)
	again := h.Next("host-1")
	if len(again) != 1 || again[0].ID != first[0].ID {
		t.Fatalf("expected same command after lease expiry: %#v", again)
	}
	calls := 0
	h.SetResultHandler(func(context.Context, string, agent.CommandResult) error { calls++; return nil })
	res := agent.CommandResult{CommandID: first[0].ID, WorkerID: "worker-1", OK: true}
	if err := h.HandleResult(context.Background(), "host-1", res); err != nil {
		t.Fatal(err)
	}
	if err := h.HandleResult(context.Background(), "host-1", res); err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("result handler calls=%d", calls)
	}
	now = now.Add(2 * time.Minute)
	if got := h.Next("host-1"); len(got) != 0 {
		t.Fatalf("acked command redelivered: %d", len(got))
	}
}
func TestCreateCommandEncryptsJITAtRestAndScrubsAfterAck(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	secret := "sensitive-jit-config"
	cmd := agent.Command{Type: agent.CommandCreate, WorkerID: "worker-secret", Spec: &provider.WorkerSpec{WorkerID: "worker-secret", JITConfig: secret}}
	if err := h.Enqueue("host-1", cmd); err != nil {
		t.Fatal(err)
	}
	leased, err := st.LeaseCommands(context.Background(), "host-1", time.Now().UTC(), time.Now().UTC().Add(time.Minute), 20)
	if err != nil || len(leased) != 1 {
		t.Fatalf("leased=%d err=%v", len(leased), err)
	}
	stored := leased[0].Spec.JITConfig
	if stored == secret || !strings.HasPrefix(stored, "enc:v1:") {
		t.Fatalf("jit was not encrypted at rest: %q", stored)
	}
	h.now = func() time.Time { return time.Now().UTC().Add(2 * time.Minute) }
	delivered := h.Next("host-1")
	if len(delivered) != 1 || delivered[0].Spec == nil || delivered[0].Spec.JITConfig != secret {
		t.Fatalf("decrypted delivery=%#v", delivered)
	}
	if err := h.HandleResult(context.Background(), "host-1", agent.CommandResult{CommandID: delivered[0].ID, WorkerID: "worker-secret", OK: true}); err != nil {
		t.Fatal(err)
	}
	rec, err := st.GetCommand(context.Background(), delivered[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Command.Spec != nil {
		t.Fatal("acked command retained sensitive spec")
	}
}

func TestOverlappingPollsLeaseOneCommandAndFenceOldAttempts(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	for _, id := range []string{"first", "second"} {
		if err := h.Enqueue("host", agent.Command{ID: id, Type: agent.CommandInspect, WorkerID: id}); err != nil {
			t.Fatal(err)
		}
	}
	first := h.Next("host")
	if len(first) != 1 || first[0].ID != "first" {
		t.Fatalf("initial poll: %+v", first)
	}
	now = now.Add(45 * time.Second)
	if ok, err := h.RenewCommandLease(t.Context(), "host", first[0].ID, first[0].LeaseAttempt); err != nil || !ok {
		t.Fatalf("renewal: %t, %v", ok, err)
	}
	now = now.Add(20 * time.Second)
	other := h.Next("host")
	if len(other) != 1 || other[0].ID != "second" {
		t.Fatalf("overlap poll: %+v", other)
	}
	now = now.Add(time.Minute)
	retry := h.Next("host")
	if len(retry) != 1 || retry[0].ID != "first" || retry[0].LeaseAttempt == first[0].LeaseAttempt {
		t.Fatalf("redelivery: %+v", retry)
	}
	if ok, err := h.RenewCommandLease(t.Context(), "host", first[0].ID, first[0].LeaseAttempt); err != nil || ok {
		t.Fatalf("old attempt renewed: %t, %v", ok, err)
	}
}

func TestReleasedCommandIsDeliveredAtOnceAndOnlyToItsHolder(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	if err := h.Enqueue("host", agent.Command{ID: "create", Type: agent.CommandCreate, WorkerID: "w"}); err != nil {
		t.Fatal(err)
	}
	release := func(host string, attempt int) bool {
		t.Helper()
		ok, err := h.ReleaseCommandLease(t.Context(), host, "create", attempt)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	if got := h.Next("host"); len(got) != 1 || got[0].LeaseAttempt != 1 {
		t.Fatalf("first poll: %+v", got)
	}
	if release("other", 1) || release("host", 2) || len(h.Next("host")) != 0 {
		t.Fatal("a lease that somebody else holds was released")
	}
	if !release("host", 1) {
		t.Fatal("the holder could not release its lease")
	}
	if got := h.Next("host"); len(got) != 1 || got[0].LeaseAttempt != 2 {
		t.Fatalf("poll after the release: %+v", got)
	}
	// The stopped agent's request can arrive late or twice.
	if release("host", 1) || len(h.Next("host")) != 0 {
		t.Fatal("an old attempt released the new lease")
	}
	if err := h.HandleResult(t.Context(), "host", agent.CommandResult{CommandID: "create", WorkerID: "w", SafeError: "failed"}); err != nil {
		t.Fatal(err)
	}
	if release("host", 2) || len(h.Next("host")) != 0 {
		t.Fatal("a finished command was released")
	}
}

func TestNextWithOptionsPrioritizesLifecycleAndBatchesInspects(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	base := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return base }

	for i, wid := range []string{"w1", "w2", "w3"} {
		if err := h.Enqueue("host-1", agent.Command{
			ID:        "insp-" + wid,
			Type:      agent.CommandInspect,
			WorkerID:  wid,
			CreatedAt: base.Add(time.Duration(i) * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Enqueue("host-1", agent.Command{
		ID:        "create-w4",
		Type:      agent.CommandCreate,
		WorkerID:  "w4",
		CreatedAt: base.Add(10 * time.Second),
	}); err != nil {
		t.Fatal(err)
	}
	del := agent.Command{
		ID:        "delete-w5",
		Type:      agent.CommandDelete,
		WorkerID:  "w5",
		CreatedAt: base.Add(11 * time.Second),
	}
	seedDeletableWorker(t, st, "host-1", "w5", &del)
	if err := h.Enqueue("host-1", del); err != nil {
		t.Fatal(err)
	}

	batch := h.NextWithOptions("host-1", PollOptions{Limit: 3})
	if len(batch) != 3 || batch[0].ID != "create-w4" || batch[1].ID != "insp-w1" || batch[2].ID != "insp-w2" {
		t.Fatalf("first batch=%+v, want [create-w4, insp-w1, insp-w2]", batch)
	}

	inspectOnly := h.NextWithOptions("host-1", PollOptions{Limit: 3, InspectOnly: true})
	if len(inspectOnly) != 1 || inspectOnly[0].ID != "insp-w3" {
		t.Fatalf("inspectOnly=%+v, want [insp-w3]", inspectOnly)
	}

	next := h.Next("host-1")
	if len(next) != 1 || next[0].ID != "delete-w5" {
		t.Fatalf("next=%+v, want [delete-w5]", next)
	}
}

func TestInspectWaitsForSameWorkerMutationWithoutTakingLease(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Now().UTC()
	h.now = func() time.Time { return now }
	h.lease = time.Minute
	for _, cmd := range []agent.Command{
		{ID: "earlier", Type: agent.CommandInspect, WorkerID: "busy"},
		{ID: "unrelated", Type: agent.CommandInspect, WorkerID: "other"},
		{ID: "delete", Type: agent.CommandDelete, WorkerID: "busy"},
	} {
		if cmd.Type == agent.CommandDelete {
			seedDeletableWorker(t, st, "host", cmd.WorkerID, &cmd)
		}
		if err := h.Enqueue("host", cmd); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	batch := h.NextWithOptions("host", PollOptions{Limit: 3})
	if len(batch) != 2 || batch[0].ID != "delete" || batch[1].ID != "unrelated" {
		t.Fatalf("unexpected batch: %+v", batch)
	}
	if err := st.AckCommand(t.Context(), "unrelated", now); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		now = now.Add(45 * time.Second)
		if ok, err := h.RenewCommandLease(t.Context(), "host", "delete", batch[0].LeaseAttempt); err != nil || !ok {
			t.Fatalf("renew delete: %v, %v", ok, err)
		}
		if got := h.NextWithOptions("host", PollOptions{Limit: 8, InspectOnly: true}); len(got) != 0 {
			t.Fatalf("inspect leased during delete: %+v", got)
		}
	}
	if err := st.AckCommand(t.Context(), "delete", now); err != nil {
		t.Fatal(err)
	}
	if got := h.Next("host"); len(got) != 1 || got[0].ID != "earlier" || got[0].LeaseAttempt != 1 {
		t.Fatalf("expected first inspect attempt after mutation: %+v", got)
	}
}
