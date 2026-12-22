package agent

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/eutelic/runnerhub/internal/core"
)

const (
	testMachineID = "0123456789abcdef0123456789abcdef"
	testDMIUUID   = "4c4c4544-0042-3510-8051-b4c04f4d4e32"
)

func fingerprintBySource(r MachineFingerprintSourceReport) map[string]string {
	out := map[string]string{}
	for _, f := range r.Fingerprints {
		out[f.Source] = f.Hash
	}
	return out
}

func TestCollectMachineFingerprintsHostAgent(t *testing.T) {
	fsys := fstest.MapFS{
		"etc/machine-id":                {Data: []byte(testMachineID + "\n")},
		"sys/class/dmi/id/product_uuid": {Data: []byte(strings.ToUpper(testDMIUUID) + "\n")},
	}
	r := CollectMachineFingerprints(fsys, MachineFingerprintOptions{})
	got := fingerprintBySource(r)
	if r.Containerized || len(got) != 2 {
		t.Fatalf("want both sources on a host agent: %+v", r)
	}
	for _, f := range r.Fingerprints {
		if !f.Valid() {
			t.Fatalf("invalid fingerprint %+v", f)
		}
		if strings.Contains(f.Hash, testMachineID) || strings.Contains(f.Hash, strings.ReplaceAll(testDMIUUID, "-", "")) {
			t.Fatalf("raw identifier leaked: %+v", f)
		}
	}
	if got[core.MachineFingerprintMachineID] == got[core.MachineFingerprintDMIProductUUID] {
		t.Fatal("sources must be namespaced separately")
	}
	// Deterministic and case/whitespace-normalized.
	again := CollectMachineFingerprints(fstest.MapFS{
		"etc/machine-id":                {Data: []byte(testMachineID)},
		"sys/class/dmi/id/product_uuid": {Data: []byte(testDMIUUID)},
	}, MachineFingerprintOptions{})
	if fingerprintBySource(again)[core.MachineFingerprintDMIProductUUID] != got[core.MachineFingerprintDMIProductUUID] ||
		fingerprintBySource(again)[core.MachineFingerprintMachineID] != got[core.MachineFingerprintMachineID] {
		t.Fatal("fingerprints must be stable")
	}
}

func TestCollectMachineFingerprintsContainerIgnoresImageMachineID(t *testing.T) {
	fsys := fstest.MapFS{
		".dockerenv":     {},
		"etc/machine-id": {Data: []byte(testMachineID)},
	}
	r := CollectMachineFingerprints(fsys, MachineFingerprintOptions{})
	if !r.Containerized || len(r.Fingerprints) != 0 {
		t.Fatalf("container machine-id must not be trusted without an explicit mount: %+v", r)
	}

	host := CollectMachineFingerprints(fstest.MapFS{"etc/machine-id": {Data: []byte(testMachineID)}}, MachineFingerprintOptions{})
	fsys["run/runnerhub-host/machine-id"] = &fstest.MapFile{Data: []byte(testMachineID + "\n")}
	mounted := CollectMachineFingerprints(fsys, MachineFingerprintOptions{MachineIDFile: "/run/runnerhub-host/machine-id"})
	if len(mounted.Fingerprints) != 1 || mounted.Fingerprints[0] != host.Fingerprints[0] {
		t.Fatalf("explicitly mounted host machine-id must match the host agent: %+v vs %+v", mounted, host)
	}
}

func TestCollectMachineFingerprintsContainerTrustsDMI(t *testing.T) {
	fsys := fstest.MapFS{
		"run/.containerenv":             {},
		"sys/class/dmi/id/product_uuid": {Data: []byte(testDMIUUID)},
	}
	r := CollectMachineFingerprints(fsys, MachineFingerprintOptions{})
	if len(r.Fingerprints) != 1 || r.Fingerprints[0].Source != core.MachineFingerprintDMIProductUUID {
		t.Fatalf("DMI is host-global sysfs and should be reported: %+v", r)
	}
}

func TestCollectMachineFingerprintsRejectsPlaceholdersAndDisabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		fsys fstest.MapFS
	}{
		{"zero machine-id", fstest.MapFS{"etc/machine-id": {Data: []byte(strings.Repeat("0", 32))}}},
		{"uninitialized machine-id", fstest.MapFS{"etc/machine-id": {Data: []byte("uninitialized\n")}}},
		{"placeholder dmi", fstest.MapFS{"sys/class/dmi/id/product_uuid": {Data: []byte("03000200-0400-0500-0006-000700080009")}}},
		{"all-f dmi", fstest.MapFS{"sys/class/dmi/id/product_uuid": {Data: []byte("FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF")}}},
		{"malformed dmi", fstest.MapFS{"sys/class/dmi/id/product_uuid": {Data: []byte("not-a-uuid")}}},
		{"nothing readable", fstest.MapFS{}},
	} {
		if r := CollectMachineFingerprints(tc.fsys, MachineFingerprintOptions{}); len(r.Fingerprints) != 0 {
			t.Fatalf("%s: got %+v", tc.name, r.Fingerprints)
		}
	}
	full := fstest.MapFS{"etc/machine-id": {Data: []byte(testMachineID)}}
	if r := CollectMachineFingerprints(full, MachineFingerprintOptions{Disabled: true}); len(r.Fingerprints) != 0 {
		t.Fatalf("disabled must report nothing: %+v", r)
	}
}
