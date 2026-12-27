//go:build !localtest

package store

import (
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestUpsertPoolsSavesAllOrNothing(t *testing.T) {
	db, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := core.RunnerPool{ID: "old", MaxConcurrency: 1}
	if err := db.UpsertPool(t.Context(), old); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.Exec(`CREATE TRIGGER refuse BEFORE INSERT ON pools WHEN NEW.id='bad' BEGIN SELECT RAISE(ABORT,'refused'); END`); err != nil {
		t.Fatal(err)
	}
	old.ScaleSetDisabled = true
	if err := db.UpsertPools(t.Context(), []core.RunnerPool{old, {ID: "bad"}}); err == nil {
		t.Fatal("the refused pool was saved")
	}
	if got, err := db.GetPool(t.Context(), "old"); err != nil || got.ScaleSetDisabled {
		t.Fatalf("half of the batch was kept: %+v %v", got, err)
	}
	if err := db.UpsertPools(t.Context(), []core.RunnerPool{old, {ID: "new"}}); err != nil {
		t.Fatal(err)
	}
	if pools, err := db.ListPools(t.Context()); err != nil || len(pools) != 2 {
		t.Fatalf("pools %+v %v", pools, err)
	}
}
