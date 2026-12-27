package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// The scheduler prefers the emptiest host. If GitHub refuses the runner there,
// only that host is skipped.
func TestHeldHostRunnerIsSkipped(t *testing.T) {
	now := time.Now()
	size := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	host := func(id string, slots int64) core.Host {
		return core.Host{ID: id, Name: id, State: core.HostOnline, LastSeenAt: now, Capacity: core.Resources{CPUMillis: 1000 * slots, MemoryBytes: slots << 30},
			Tags: map[string]string{"isolation.host-persistent": "true", "isolation.container-trusted": "true"}}
	}
	hosts := []core.Host{host("good", 2), host("old", 8)}
	hosts[1].HeldRunners = map[core.IsolationMode]string{core.IsolationHostPersistent: "GitHub refuses runner version 2.337.0"}
	native := core.RunnerPool{ID: "n", Isolation: core.IsolationHostPersistent, Resources: size, MaxConcurrency: 10}
	got, err := newPlacementSnapshot(hosts, nil).rank(native)
	if err != nil || len(got) != 1 || got[0].Host.ID != "good" {
		t.Fatalf("placement=%+v err=%v", got, err)
	}
	if capacity := SummarizeCapacity(native, hosts, nil); capacity.AdditionalWorkers != 2 || capacity.CompatibleHosts != 1 {
		t.Fatalf("capacity=%+v", capacity)
	}
	if _, err := newPlacementSnapshot(hosts[1:], nil).rank(native); err == nil || !strings.Contains(err.Error(), "old: GitHub refuses runner version") {
		t.Fatalf("err=%v, want the reason", err)
	}
	if !NewAdmissionDiagnostics(nil, hosts[1:], nil, nil, false, now).hasPausedCompatibleHost(native) {
		t.Fatal("a held host is reported as incompatible")
	}
	// A container pool brings its own runner.
	container := native
	container.Isolation, container.Image = core.IsolationContainerTrusted, "runner:1"
	if got, err := newPlacementSnapshot(hosts, nil).rank(container); err != nil || got[0].Host.ID != "old" {
		t.Fatalf("placement=%+v err=%v", got, err)
	}
}
