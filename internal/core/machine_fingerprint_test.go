package core

import (
	"strings"
	"testing"
)

func TestSanitizeMachineFingerprintsOneHashPerSource(t *testing.T) {
	a := MachineFingerprint{Source: MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)}
	b := MachineFingerprint{Source: MachineFingerprintMachineID, Hash: strings.Repeat("b", 64)}
	d := MachineFingerprint{Source: MachineFingerprintDMIProductUUID, Hash: strings.Repeat("d", 64)}
	upper := MachineFingerprint{Source: " " + MachineFingerprintDMIProductUUID, Hash: strings.ToUpper(d.Hash)}

	got := SanitizeMachineFingerprints([]MachineFingerprint{a, d, a, upper})
	if len(got) != 2 || got[0] != a || got[1] != d {
		t.Fatalf("duplicates should collapse to one per source: %+v", got)
	}
	got = SanitizeMachineFingerprints([]MachineFingerprint{a, d, b})
	if len(got) != 1 || got[0] != d {
		t.Fatalf("a source with two hashes must be dropped: %+v", got)
	}
	got = SanitizeMachineFingerprints([]MachineFingerprint{{Source: "hostname", Hash: a.Hash}, {Source: MachineFingerprintMachineID, Hash: "short"}})
	if len(got) != 0 {
		t.Fatalf("unknown sources and malformed hashes must be dropped: %+v", got)
	}
}
