package fleet

import (
	"reflect"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestClonedVMGroupsNeverShareASuggestedDomain(t *testing.T) {
	mid := core.MachineFingerprintMachineID
	dmi := core.MachineFingerprintDMIProductUUID
	// Two VMs cloned from one image share machine-id X but have distinct DMI
	// UUIDs; each VM runs two agents.
	hosts := []core.Host{
		sharedHost("vm1-docker", core.HostOnline, "", fp(mid, "a"), fp(dmi, "1")),
		sharedHost("vm1-kvm", core.HostOnline, "", fp(mid, "a"), fp(dmi, "1")),
		sharedHost("vm2-docker", core.HostOnline, "", fp(mid, "a"), fp(dmi, "2")),
		sharedHost("vm2-kvm", core.HostOnline, "", fp(mid, "a"), fp(dmi, "2")),
	}
	groups := DetectSharedMachineMismatches(hosts)
	if len(groups) != 2 {
		t.Fatalf("want one group per VM, got %+v", groups)
	}
	if groups[0].SuggestedPlacementDomainID == "" || groups[0].SuggestedPlacementDomainID == groups[1].SuggestedPlacementDomainID {
		t.Fatalf("separate machines must get distinct suggestions: %+v", groups)
	}
}

func TestGeneratedDomainAvoidsIDsUsedByOtherHosts(t *testing.T) {
	mid := core.MachineFingerprintMachineID
	hosts := []core.Host{
		sharedHost("a", core.HostOnline, "", fp(mid, "a")),
		sharedHost("b", core.HostOnline, "", fp(mid, "a")),
		sharedHost("unrelated", core.HostOnline, ""),
	}
	first := DetectSharedMachineMismatches(hosts)[0]
	hosts[2].PlacementDomainID = first.SuggestedPlacementDomainID
	g := DetectSharedMachineMismatches(hosts)[0]
	if g.SuggestedPlacementDomainID == first.SuggestedPlacementDomainID || DomainUsedOutsideGroup(hosts, g, g.SuggestedPlacementDomainID) {
		t.Fatalf("generated ID collides with an unrelated host: %+v", g)
	}
	if !DomainUsedOutsideGroup(hosts, g, first.SuggestedPlacementDomainID) {
		t.Fatal("collision detector must see the unrelated host")
	}
}

func TestExplicitDomainReusedOnlyWhenUniqueToGroup(t *testing.T) {
	mid := core.MachineFingerprintMachineID
	hosts := []core.Host{
		sharedHost("a", core.HostOnline, "box", fp(mid, "a")),
		sharedHost("b", core.HostOnline, "", fp(mid, "a")),
		sharedHost("outsider", core.HostOnline, "box"),
	}
	g := DetectSharedMachineMismatches(hosts)[0]
	if g.SuggestedPlacementDomainID == "box" {
		t.Fatalf("a domain used outside the group must not be suggested: %+v", g)
	}
	hosts[2].State = core.HostArchived
	if g := DetectSharedMachineMismatches(hosts)[0]; g.SuggestedPlacementDomainID != "box" {
		t.Fatalf("archived users do not block reuse: %+v", g)
	}
}

func TestSharedMachineSuggestionMeasurements(t *testing.T) {
	mid := fp(core.MachineFingerprintMachineID, "a")
	hosts := []core.Host{
		sharedHost("a", core.HostOnline, "box", mid),
		sharedHost("b", core.HostOnline, "", mid),
		sharedHost("c", core.HostDraining, "", mid),
	}
	for i := range hosts {
		hosts[i].Capacity = core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30}
	}
	get := func() SharedMachineGroup {
		t.Helper()
		groups := DetectSharedMachineMismatches(hosts)
		if len(groups) != 1 || groups[0].SuggestedPlacementDomainID != "box" {
			t.Fatalf("unexpected suggestion: %+v", groups)
		}
		return groups[0]
	}
	base := get()
	if len(base.SuggestionWarnings) != 0 {
		t.Fatalf("matching reports: %+v", base)
	}
	hosts[0].Capacity.MemoryBytes = 4 << 30
	if g := get(); len(g.SuggestionWarnings) != 1 || !strings.Contains(g.SuggestionWarnings[0], "different memory") {
		t.Fatalf("memory disagreement alone: %+v", g)
	}
	hosts[0].Capacity = core.Resources{MemoryBytes: -1}
	hosts[2].Capacity.CPUMillis = 2000
	g := get()
	if g.ID != base.ID || len(g.SuggestionWarnings) != 3 {
		t.Fatalf("expected missing CPU and memory plus conflicting CPU: %+v", g)
	}
	for i, phrase := range []string{"Verify CPU", "different CPU", "Verify memory"} {
		if !strings.Contains(g.SuggestionWarnings[i], phrase) {
			t.Fatalf("unexpected warnings: %v", g.SuggestionWarnings)
		}
	}
	hosts[0], hosts[2] = hosts[2], hosts[0]
	if again := get(); !reflect.DeepEqual(g, again) {
		t.Fatalf("input order changed diagnostics: %+v", again)
	}
	for i := range hosts {
		hosts[i].Capacity = core.Resources{}
	}
	if g := get(); len(g.SuggestionWarnings) != 2 {
		t.Fatalf("all measurements absent: %+v", g)
	}
}

func TestSharedMachineSuggestionCountsDistinctReporters(t *testing.T) {
	mid := fp(core.MachineFingerprintMachineID, "a")
	dmi := fp(core.MachineFingerprintDMIProductUUID, "1")
	hosts := []core.Host{
		sharedHost("a", core.HostOnline, "", mid, dmi, dmi),
		sharedHost("b", core.HostOnline, "", mid),
	}
	groups := DetectSharedMachineMismatches(hosts)
	if len(groups) != 1 || !reflect.DeepEqual(groups[0].Sources, []string{mid.Source}) {
		t.Fatalf("one agent cannot corroborate its own DMI measurement: %+v", groups)
	}
}
