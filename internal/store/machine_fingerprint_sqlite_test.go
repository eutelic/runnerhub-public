//go:build !localtest

package store

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestSQLiteHostMachineFingerprintRoundTrip(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	fps := []core.MachineFingerprint{
		{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)},
		{Source: core.MachineFingerprintDMIProductUUID, Hash: strings.Repeat("b", 64)},
	}
	if err := s.UpsertHost(ctx, core.Host{ID: "h1", Name: "compute", State: core.HostOnline, MachineFingerprints: fps}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetHost(ctx, "h1")
	if err != nil || len(got.MachineFingerprints) != 2 || got.MachineFingerprints[0] != fps[0] || got.MachineFingerprints[1] != fps[1] {
		t.Fatalf("got=%+v err=%v", got.MachineFingerprints, err)
	}
	// core.Host never serializes fingerprints, so API responses cannot leak them.
	if b, _ := json.Marshal(got); strings.Contains(string(b), "machineFingerprints") || strings.Contains(string(b), fps[0].Hash) {
		t.Fatalf("core.Host JSON exposes fingerprints: %s", b)
	}
	// A heartbeat that no longer reports evidence clears it.
	got.MachineFingerprints = nil
	if err := s.UpsertHost(ctx, got); err != nil {
		t.Fatal(err)
	}
	hosts, err := s.ListHosts(ctx)
	if err != nil || len(hosts) != 1 || len(hosts[0].MachineFingerprints) != 0 {
		t.Fatalf("hosts=%+v err=%v", hosts, err)
	}
}

func TestSQLiteHeartbeatUpsertCannotRevertPlacementDomain(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	if err := s.UpsertHost(ctx, core.Host{ID: "h1", State: core.HostOnline, PlacementDomainID: "from-enroll"}); err != nil {
		t.Fatal(err)
	}
	stale, _ := s.GetHost(ctx, "h1")                                             // heartbeat reads ...
	if _, err := s.SetHostPlacementDomain(ctx, "h1", "machine-01"); err != nil { // ... admin assigns ...
		t.Fatal(err)
	}
	stale.AgentVersion = "v2"
	if err := s.UpsertHost(ctx, stale); err != nil { // ... heartbeat writes its stale copy.
		t.Fatal(err)
	}
	got, _ := s.GetHost(ctx, "h1")
	if got.PlacementDomainID != "machine-01" || got.AgentVersion != "v2" {
		t.Fatalf("got domain=%q version=%q", got.PlacementDomainID, got.AgentVersion)
	}
	if got, err := s.SetHostPlacementDomain(ctx, "h1", ""); err != nil || got.PlacementDomainID != "" {
		t.Fatalf("clear domain: %+v %v", got, err)
	}
	if _, err := s.SetHostPlacementDomain(ctx, "missing", "x"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing host err=%v", err)
	}
	seen := time.Now().UTC().Add(-time.Hour)
	if err := s.UpsertHost(ctx, core.Host{ID: "old", State: core.HostOffline, LastSeenAt: seen}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ArchiveHost(ctx, "old", "", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetHostPlacementDomain(ctx, "old", "x"); !errors.Is(err, ErrHostArchived) {
		t.Fatalf("archived host err=%v", err)
	}
}

func TestSQLiteUpdateHostPreservesMachineFingerprints(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	fps := []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("c", 64)}}
	if err := s.UpsertHost(ctx, core.Host{ID: "h1", Name: "compute", State: core.HostOnline, MachineFingerprints: fps}); err != nil {
		t.Fatal(err)
	}
	// An operator drain changes State only; stored evidence must survive.
	if _, err := s.UpdateHost(ctx, "h1", func(h *core.Host) error {
		h.State = core.HostDraining
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetHost(ctx, "h1")
	if err != nil || got.State != core.HostDraining || len(got.MachineFingerprints) != 1 || got.MachineFingerprints[0] != fps[0] {
		t.Fatalf("got state=%s fingerprints=%+v err=%v", got.State, got.MachineFingerprints, err)
	}
}
