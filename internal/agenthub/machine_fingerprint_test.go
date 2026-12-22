package agenthub

import (
	"context"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestHeartbeatPersistsSanitizedMachineFingerprints(t *testing.T) {
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	h, _ := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	req := agent.EnrollRequest{Name: "lab", Provider: "process", Capabilities: provider.Capabilities{Provider: "process"}}
	res, err := h.Enroll(context.Background(), "0123456789abcdef", req)
	if err != nil {
		t.Fatal(err)
	}
	good := core.MachineFingerprint{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)}
	beat := agent.Heartbeat{HostID: res.HostID, Capabilities: req.Capabilities, MachineFingerprints: []core.MachineFingerprint{
		good, good,
		{Source: "hostname", Hash: strings.Repeat("b", 64)},
		{Source: core.MachineFingerprintDMIProductUUID, Hash: "raw-id"},
	}}
	if err := h.Heartbeat(context.Background(), beat); err != nil {
		t.Fatal(err)
	}
	stored, _ := st.GetHost(context.Background(), res.HostID)
	if len(stored.MachineFingerprints) != 1 || stored.MachineFingerprints[0] != good {
		t.Fatalf("heartbeat fingerprints=%+v", stored.MachineFingerprints)
	}
	// Operator-assigned domains survive heartbeats; evidence is refreshed.
	if _, err := st.SetHostPlacementDomain(context.Background(), res.HostID, "box"); err != nil {
		t.Fatal(err)
	}
	if err := h.Heartbeat(context.Background(), agent.Heartbeat{HostID: res.HostID, Capabilities: req.Capabilities}); err != nil {
		t.Fatal(err)
	}
	stored, _ = st.GetHost(context.Background(), res.HostID)
	if stored.PlacementDomainID != "box" || len(stored.MachineFingerprints) != 0 {
		t.Fatalf("after heartbeat: domain=%q fingerprints=%+v", stored.PlacementDomainID, stored.MachineFingerprints)
	}
}
