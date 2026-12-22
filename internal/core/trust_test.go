package core

import (
	"encoding/json"
	"testing"
)

// Pools persisted before trust classes existed have no trustClass key. The
// Go decoder must treat them as trusted without relying on a SQL backfill.
func TestMissingTrustClassDecodesAsTrusted(t *testing.T) {
	var p RunnerPool
	if err := json.Unmarshal([]byte(`{"id":"old","name":"legacy"}`), &p); err != nil {
		t.Fatal(err)
	}
	if p.TrustClass != "" || p.EffectiveTrust() != TrustTrusted {
		t.Fatalf("legacy pool trust = %q / %q", p.TrustClass, p.EffectiveTrust())
	}
	if err := ValidatePoolTrust(p); err != nil {
		t.Fatalf("legacy pool rejected: %v", err)
	}
	if err := json.Unmarshal([]byte(`{"trustClass":null}`), &p); err == nil {
		t.Fatal("explicit null trust class must be invalid")
	}
}

func TestReservedControlPlaneTag(t *testing.T) {
	for _, k := range []string{UntrustedDedicatedTag, " Workload.Anything", AndroidEmulatorDedicatedTag} {
		if !ReservedControlPlaneTag(k) {
			t.Errorf("%q should be reserved", k)
		}
	}
	if ReservedControlPlaneTag("gpu") {
		t.Error("gpu is not reserved")
	}
}
