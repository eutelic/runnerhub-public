package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestPoolHealthConcurrencyLimit(t *testing.T) {
	now := time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC)
	host := core.Host{
		ID: "host", Name: "compute", Provider: "docker", State: core.HostOnline,
		LastSeenAt: now, Tags: map[string]string{"isolation.container-trusted": "true"},
		Capacity: core.Resources{CPUMillis: 4000},
	}
	for _, tc := range []struct {
		name       string
		max, work  int
		wantHealth bool
		wantReason string
		wantLimit  int
	}{
		{name: "negative max concurrency", max: -1, work: 0, wantReason: "invalid pool max concurrency: -1", wantLimit: 0},
		{name: "unlimited idle", max: 0, work: 0, wantHealth: true, wantLimit: 4},
		{name: "unlimited with active workers", max: 0, work: 2, wantHealth: true, wantLimit: 4},
		{name: "below limit", max: 3, work: 2, wantHealth: true, wantLimit: 3},
		{name: "exactly at limit", max: 2, work: 2, wantReason: "pool concurrency exhausted (2/2)", wantLimit: 2},
		{name: "above limit", max: 1, work: 2, wantReason: "active workers exceed pool concurrency", wantLimit: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := core.RunnerPool{
				ID: "pool", Isolation: core.IsolationContainerTrusted, MaxConcurrency: tc.max,
				Resources: core.Resources{CPUMillis: 1000},
			}
			var workers []core.Worker
			for i := 0; i < tc.work; i++ {
				workers = append(workers, core.Worker{
					ID: string(rune('a' + i)), PoolID: pool.ID, HostID: host.ID, State: core.WorkerBusy,
					ProviderID: "docker", ProviderHandle: "h", Isolation: pool.Isolation, Resources: pool.Resources,
				})
			}
			h := PoolHealth(pool, []core.Host{host}, workers, now)
			if h.Healthy != tc.wantHealth {
				t.Fatalf("healthy=%v reasons=%v, want %v", h.Healthy, h.Reasons, tc.wantHealth)
			}
			if tc.wantReason != "" && !strings.Contains(strings.Join(h.Reasons, ";"), tc.wantReason) {
				t.Fatalf("reasons=%v, want %q", h.Reasons, tc.wantReason)
			}
			if h.CapacityLimit != tc.wantLimit {
				t.Fatalf("capacityLimit=%d, want %d", h.CapacityLimit, tc.wantLimit)
			}
			if got := EligibleCapacityCeiling(pool, []core.Host{host}, workers, now); got != tc.wantLimit {
				t.Fatalf("EligibleCapacityCeiling=%d, want %d", got, tc.wantLimit)
			}
		})
	}
}
