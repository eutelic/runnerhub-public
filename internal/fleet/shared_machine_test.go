package fleet

import (
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func fp(source, seed string) core.MachineFingerprint {
	return core.MachineFingerprint{Source: source, Hash: strings.Repeat(seed, 64)[:64]}
}

func sharedHost(id string, state core.HostState, domain string, fps ...core.MachineFingerprint) core.Host {
	return core.Host{ID: id, Name: id, State: state, PlacementDomainID: domain, MachineFingerprints: fps}
}

func TestSharedMachineDetection(t *testing.T) {
	mid := core.MachineFingerprintMachineID
	dmi := core.MachineFingerprintDMIProductUUID
	for _, tc := range []struct {
		name       string
		hosts      []core.Host
		groups     int
		mismatches int
	}{
		{"shared fingerprint, separate domains", []core.Host{
			sharedHost("docker", core.HostOnline, "", fp(mid, "a")),
			sharedHost("android", core.HostOnline, "", fp(mid, "a")),
		}, 1, 1},
		{"distinct machines", []core.Host{
			sharedHost("one", core.HostOnline, "", fp(mid, "a")),
			sharedHost("two", core.HostOnline, "", fp(mid, "b")),
		}, 0, 0},
		{"archived and offline identities are ignored", []core.Host{
			sharedHost("live", core.HostOnline, "", fp(mid, "a")),
			sharedHost("old", core.HostArchived, "", fp(mid, "a")),
			sharedHost("down", core.HostOffline, "", fp(mid, "a")),
		}, 0, 0},
		{"already in the same domain", []core.Host{
			sharedHost("docker", core.HostOnline, "box", fp(mid, "a")),
			sharedHost("android", core.HostDraining, "box", fp(mid, "a")),
		}, 1, 0},
		{"contradicting DMI vetoes a cloned machine-id", []core.Host{
			sharedHost("vm1", core.HostOnline, "", fp(mid, "a"), fp(dmi, "1")),
			sharedHost("vm2", core.HostOnline, "", fp(mid, "a"), fp(dmi, "2")),
		}, 0, 0},
		{"bridge host cannot merge contradicting machines", []core.Host{
			sharedHost("a-bridge", core.HostOnline, "", fp(mid, "a")),
			sharedHost("b", core.HostOnline, "", fp(mid, "a"), fp(dmi, "1")),
			sharedHost("c", core.HostOnline, "", fp(mid, "a"), fp(dmi, "2")),
		}, 0, 0},
		{"transitive link across different sources", []core.Host{
			sharedHost("a", core.HostOnline, "", fp(mid, "a")),
			sharedHost("b", core.HostOnline, "", fp(mid, "a"), fp(dmi, "1")),
			sharedHost("c", core.HostOnline, "", fp(dmi, "1")),
		}, 1, 1},
		{"no evidence", []core.Host{
			sharedHost("a", core.HostOnline, ""),
			sharedHost("b", core.HostOnline, ""),
		}, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := SharedMachineGroups(tc.hosts); len(got) != tc.groups {
				t.Fatalf("groups=%+v want %d", got, tc.groups)
			}
			if got := DetectSharedMachineMismatches(tc.hosts); len(got) != tc.mismatches {
				t.Fatalf("mismatches=%+v want %d", got, tc.mismatches)
			}
		})
	}
}

func TestSeparateMachines(t *testing.T) {
	mid, dmi := core.MachineFingerprintMachineID, core.MachineFingerprintDMIProductUUID
	for _, tc := range []struct {
		name string
		a, b []core.MachineFingerprint
		want bool
	}{
		{"different", []core.MachineFingerprint{fp(mid, "a")}, []core.MachineFingerprint{fp(mid, "b")}, true},
		{"same", []core.MachineFingerprint{fp(mid, "a")}, []core.MachineFingerprint{fp(mid, "a")}, false},
		{"cloned machine-id", []core.MachineFingerprint{fp(mid, "a"), fp(dmi, "1")}, []core.MachineFingerprint{fp(mid, "a"), fp(dmi, "2")}, true},
		{"no common source", []core.MachineFingerprint{fp(mid, "a")}, []core.MachineFingerprint{fp(dmi, "1")}, false},
		{"one reports nothing", []core.MachineFingerprint{fp(mid, "a")}, nil, false},
	} {
		a, b := sharedHost("a", core.HostOnline, "", tc.a...), sharedHost("b", core.HostOnline, "", tc.b...)
		if SeparateMachines(a, b) != tc.want || SeparateMachines(b, a) != tc.want {
			t.Errorf("%s: want %v", tc.name, tc.want)
		}
	}
}

func TestSharedMachineGroupDetails(t *testing.T) {
	mid := core.MachineFingerprintMachineID
	hosts := []core.Host{
		sharedHost("host-b", core.HostOnline, "", fp(mid, "c")),
		sharedHost("host-a", core.HostOnline, "", fp(mid, "c")),
	}
	g := DetectSharedMachineMismatches(hosts)[0]
	if strings.Join(g.HostIDs, ",") != "host-a,host-b" || strings.Join(g.PlacementDomainKeys, ",") != "host:host-a,host:host-b" {
		t.Fatalf("unexpected group %+v", g)
	}
	if !strings.HasPrefix(g.SuggestedPlacementDomainID, "machine-") || len(g.SuggestedPlacementDomainID) != len("machine-")+12 ||
		strings.Contains(g.SuggestedPlacementDomainID, "cccc") || strings.Join(g.Sources, ",") != mid {
		t.Fatalf("unexpected suggestion/sources %+v", g)
	}
	if again := DetectSharedMachineMismatches([]core.Host{hosts[1], hosts[0]})[0]; again.ID != g.ID {
		t.Fatal("group ID must not depend on input order")
	}
	hosts[0].PlacementDomainID = "compute-machine-01"
	if g := DetectSharedMachineMismatches(hosts)[0]; g.SuggestedPlacementDomainID != "compute-machine-01" {
		t.Fatalf("existing explicit domain should be preferred: %+v", g)
	}
}
