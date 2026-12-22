package scheduler

import (
	"context"
	"math"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestScaleCPUPerWorkerSaturatesInsteadOfOverflowing(t *testing.T) {
	if got := scaleCPUPerWorker(1000, 2000, 4000); got != 500 {
		t.Fatalf("got %d want 500", got)
	}
	if got := scaleCPUPerWorker(math.MaxInt64/2, 4, 8); got != math.MaxInt64/4 {
		t.Fatalf("got %d want %d", got, int64(math.MaxInt64/4))
	}
	if got := scaleCPUPerWorker(math.MaxInt64, 4, 2); got != math.MaxInt64 {
		t.Fatalf("got %d want saturation", got)
	}
}

func TestWarmBlockedReasonIgnoresStaleDrainingHost(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	pool := testPool()
	host := core.Host{ID: "h", Name: "h", Provider: "docker", Tags: map[string]string{"isolation.container-trusted": "true"}, State: core.HostDraining, LastSeenAt: now,
		Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 1 << 34, DiskBytes: 1 << 40}}
	if WarmBlockedReason(pool, []core.RunnerPool{pool}, []core.Host{host}, nil, nil, now) == "" {
		t.Fatal("live draining host should block warm creates")
	}
	host.LastSeenAt = now.Add(-time.Hour)
	if got := WarmBlockedReason(pool, []core.RunnerPool{pool}, []core.Host{host}, nil, nil, now); got != "" {
		t.Fatalf("stale draining host blocked warm creates: %q", got)
	}
}

func TestSelectFreshHostSkipsStaleHeartbeat(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	putHost(t, st, "stale")
	h, _ := st.GetHost(context.Background(), "stale")
	h.LastSeenAt = now.Add(-time.Hour)
	if err := st.UpsertHost(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if _, err := (Scheduler{Store: st}).SelectFreshHost(context.Background(), testPool(), now); err == nil {
		t.Fatal("stale host was selected")
	}
	h.LastSeenAt = now
	if err := st.UpsertHost(context.Background(), h); err != nil {
		t.Fatal(err)
	}
	if d, err := (Scheduler{Store: st}).SelectFreshHost(context.Background(), testPool(), now); err != nil || d.Host.ID != "stale" {
		t.Fatalf("fresh host not selected: %v %v", d.Host.ID, err)
	}
}
