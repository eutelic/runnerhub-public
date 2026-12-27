package scheduler

import (
	"math"
	"slices"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestHostAccountingMatchesAdmissionAcrossSharedAgentsAndCleanup(t *testing.T) {
	capacity := core.Resources{CPUMillis: 8000, MemoryBytes: 8 << 30, DiskBytes: 100 << 30}
	hosts := []core.Host{
		{ID: "docker", Provider: "docker", State: core.HostOnline, PlacementDomainID: "machine", Capacity: capacity, Tags: map[string]string{"isolation.container-dind": "true"}},
		{ID: "native", Provider: "process", State: core.HostOnline, PlacementDomainID: "machine", Capacity: capacity},
		{ID: "old", Provider: "docker", State: core.HostArchived, MergedIntoHostID: "docker"},
		{ID: "disabled", State: core.HostOnline, SchedulingDisabled: true, PlacementDomainID: "machine", Capacity: core.Resources{}},
	}
	workers := []core.Worker{
		{ID: "active", HostID: "docker", PoolID: "p", ProviderID: "docker", Isolation: core.IsolationContainerDinD, State: core.WorkerBusy, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}},
		{ID: "cleanup", HostID: "old", ProviderID: "docker", Isolation: core.IsolationContainerDinD, State: core.WorkerCompleted, ProviderHandle: "exists", Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, AggregateResources: true},
		{ID: "gone", HostID: "native", State: core.WorkerDeleted, Resources: core.Resources{CPUMillis: 100000}},
	}
	accounting := SummarizeHosts(hosts, workers)
	for _, host := range hosts {
		row := accounting[host.ID]
		if row.Capacity.CPUMillis != 8000 || row.Reserved.CPUMillis != 3000 || row.Reserved.MemoryBytes != 3<<30 || row.ActiveWorkers != 1 || row.BusyWorkers != 1 {
			t.Fatalf("host %s accounting=%+v", host.ID, row)
		}
		// The disabled agent's reading is not used.
		if row.DomainSource != "configured" || !slices.Equal(row.CapacityHostIDs, []string{"docker", "native"}) {
			t.Fatalf("host %s domain source=%q capacity from %v", host.ID, row.DomainSource, row.CapacityHostIDs)
		}
	}
	pool := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 10}
	summary := SummarizeCapacity(pool, hosts, workers)
	if summary.Reserved != accounting["docker"].Reserved || summary.Capacity != accounting["docker"].Capacity || summary.AdditionalWorkers != 2 {
		t.Fatalf("dashboard and admission disagree: %+v / %+v", accounting["docker"], summary)
	}
}

func TestHostAccountingReportsOwnDomainAndMissingCapacity(t *testing.T) {
	row := SummarizeHosts([]core.Host{{ID: "off", State: core.HostOffline, Capacity: core.Resources{CPUMillis: 8000}}}, nil)["off"]
	if row.Domain != "host:off" || row.DomainSource != "host" || row.CapacityHostIDs == nil || len(row.CapacityHostIDs) != 0 || row.Capacity != (core.Resources{}) {
		t.Fatalf("accounting=%+v", row)
	}
}

func TestHostAccountingRejectsNegativeDinDResourcesBeforeDoubling(t *testing.T) {
	hosts := []core.Host{{
		ID: "docker", Provider: "docker", State: core.HostOnline,
		Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 8 << 30},
		Tags:     map[string]string{"isolation.container-trusted": "true"},
	}}
	for _, tc := range []struct {
		name          string
		request, want core.Resources
	}{
		{"cpu", core.Resources{CPUMillis: math.MinInt64, MemoryBytes: 1 << 30}, core.Resources{CPUMillis: math.MaxInt64, MemoryBytes: 2 << 30}},
		{"memory", core.Resources{CPUMillis: 1000, MemoryBytes: math.MinInt64}, core.Resources{CPUMillis: 2000, MemoryBytes: math.MaxInt64}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workers := []core.Worker{{
				HostID: "docker", ProviderID: "docker", Isolation: core.IsolationContainerDinD,
				State: core.WorkerBusy, Resources: tc.request,
			}}
			if got := SummarizeHosts(hosts, workers)["docker"].Reserved; got != tc.want {
				t.Errorf("reserved = %+v, want %+v", got, tc.want)
			}
			if got := SummarizeCapacity(testPool(), hosts, workers); got.AdditionalWorkers != 0 {
				t.Errorf("malformed reservation advertised %d additional workers", got.AdditionalWorkers)
			}
		})
	}
}

func TestCapacityReportsBackendEligibilityReasons(t *testing.T) {
	hosts := []core.Host{{ID: "docker", Name: "compute", State: core.HostOnline, Provider: "docker", Capacity: core.Resources{CPUMillis: 4000}, Tags: map[string]string{"isolation.container-trusted": "true"}}}
	pool := core.RunnerPool{Isolation: core.IsolationContainerDinD, Resources: core.Resources{CPUMillis: 1000}, MaxConcurrency: 2}
	summary := SummarizeCapacity(pool, hosts, nil)
	if summary.Bottleneck != "no_compatible_host" || summary.Reason != "no compatible online hosts: compute: isolation unsupported" {
		t.Fatalf("eligibility=%+v", summary)
	}
	pool.HostSelector = map[string]string{"gpu": "true"}
	summary = SummarizeCapacity(pool, hosts, nil)
	if summary.Reason != "no compatible online hosts: compute: selector mismatch" {
		t.Fatalf("selector eligibility=%+v", summary)
	}
}

func TestAutoSizeCPUCeilingFitsConfiguredConcurrency(t *testing.T) {
	tags := func() map[string]string {
		return map[string]string{"isolation.container-trusted": "true", "isolation.container-dind": "true"}
	}
	trusted := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	dind := core.RunnerPool{ID: "d", Isolation: core.IsolationContainerDinD, MaxConcurrency: 2, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	small := core.Host{ID: "small", Provider: "docker", State: core.HostOnline, Capacity: core.Resources{CPUMillis: 6000, MemoryBytes: 32 << 30}, Tags: tags()}
	big := core.Host{ID: "big", Provider: "docker", State: core.HostOnline, Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 64 << 30}, Tags: tags()}
	offline := core.Host{ID: "offline", Provider: "docker", State: core.HostOffline, Capacity: core.Resources{CPUMillis: 128000, MemoryBytes: 64 << 30}}
	hosts := []core.Host{small, big, offline}
	if got, known := AutoSizeCPUCeiling(hosts, trusted); !known || got != 8000 {
		t.Fatalf("trusted ceiling=%d known=%v, want 8000", got, known)
	}
	// Legacy DinD hosts reserve two envelopes per worker.
	if got, _ := AutoSizeCPUCeiling(hosts, dind); got != 8000 {
		t.Fatalf("legacy DinD ceiling=%d, want 8000", got)
	}
	aggregate := big
	aggregate.Tags = tags()
	aggregate.Tags["feature.aggregateResourceGroups"] = "true"
	if got, _ := AutoSizeCPUCeiling([]core.Host{small, aggregate}, dind); got != 16000 {
		t.Fatalf("aggregate DinD ceiling=%d, want 16000", got)
	}
	selected := trusted
	selected.HostSelector = map[string]string{"fast": "true"}
	if _, known := AutoSizeCPUCeiling(hosts, selected); known {
		t.Fatal("selector-mismatched hosts produced a known ceiling")
	}
}

func TestAutoSizeCPUCeilingUsesPlacementDomainMinimum(t *testing.T) {
	pool := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	agentA := core.Host{ID: "a", Provider: "docker", State: core.HostOnline, PlacementDomainID: "m", Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 64 << 30}}
	agentB := core.Host{ID: "b", Provider: "docker", State: core.HostOnline, PlacementDomainID: "m", Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 64 << 30}}
	if got, known := AutoSizeCPUCeiling([]core.Host{agentA, agentB}, pool); !known || got != 1000 {
		t.Fatalf("domain ceiling=%d known=%v, want admission's 4000/4=1000", got, known)
	}
}

func TestAutoSizeCPUCeilingHonoursMemoryLimitedSlots(t *testing.T) {
	pool := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 8 << 30}}
	// 32 CPU but RAM for only two 8 GiB workers: CPU may fill two slots.
	big := core.Host{ID: "big", Provider: "docker", State: core.HostOnline, Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 16 << 30}}
	if got, _ := AutoSizeCPUCeiling([]core.Host{big}, pool); got != 16000 {
		t.Fatalf("memory-limited ceiling=%d, want 16000", got)
	}
	tiny := core.Host{ID: "tiny", Provider: "docker", State: core.HostOnline, Capacity: core.Resources{CPUMillis: 32000, MemoryBytes: 4 << 30}}
	if _, known := AutoSizeCPUCeiling([]core.Host{tiny}, pool); known {
		t.Fatal("host that cannot hold one worker's RAM produced a ceiling")
	}
}
