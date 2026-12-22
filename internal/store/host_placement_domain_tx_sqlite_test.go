//go:build !localtest

package store

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestUpdatePlacementDomainsTxIsAllOrNothing(t *testing.T) {
	s, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	for _, h := range []core.Host{
		{ID: "a", State: core.HostOnline},
		{ID: "b", State: core.HostOnline},
		{ID: "old", State: core.HostOffline, LastSeenAt: time.Now().UTC().Add(-time.Hour)},
	} {
		if err := s.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.ArchiveHost(ctx, "old", "", time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertWorker(ctx, core.Worker{ID: "w", HostID: "a", State: core.WorkerBusy}); err != nil {
		t.Fatal(err)
	}
	if err := s.UpsertWorker(ctx, core.Worker{ID: "gone", HostID: "a", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}

	// The plan sees committed hosts (fingerprints included) and only
	// non-deleted workers.
	refused := errors.New("refused")
	err = s.UpdatePlacementDomainsTx(ctx, func(hosts []core.Host, workers []core.Worker) (map[string]string, error) {
		if len(hosts) != 3 || len(workers) != 1 || workers[0].ID != "w" {
			t.Fatalf("snapshot hosts=%d workers=%+v", len(hosts), workers)
		}
		return map[string]string{"a": "box"}, refused
	})
	if !errors.Is(err, refused) {
		t.Fatalf("plan error must pass through, got %v", err)
	}
	// An archived target rolls back every move.
	err = s.UpdatePlacementDomainsTx(ctx, func([]core.Host, []core.Worker) (map[string]string, error) {
		return map[string]string{"a": "box", "b": "box", "old": "box"}, nil
	})
	if !errors.Is(err, ErrHostArchived) {
		t.Fatalf("archived move err=%v", err)
	}
	for _, id := range []string{"a", "b"} {
		if h, _ := s.GetHost(ctx, id); h.PlacementDomainID != "" {
			t.Fatalf("%s changed despite rollback: %q", id, h.PlacementDomainID)
		}
	}
	err = s.UpdatePlacementDomainsTx(ctx, func([]core.Host, []core.Worker) (map[string]string, error) {
		return map[string]string{"a": "box", "b": "box"}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		if h, _ := s.GetHost(ctx, id); h.PlacementDomainID != "box" {
			t.Fatalf("%s domain=%q", id, h.PlacementDomainID)
		}
	}
}
