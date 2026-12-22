//go:build !localtest

package store

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/migrations"
)

func TestPoolTrustMigration(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "legacy.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = db.Exec(`CREATE TABLE pools(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
		INSERT INTO pools VALUES ('old',CAST('{"id":"old","name":"legacy","unknown":17}' AS BLOB),'original')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	check := func(id string, want core.TrustClass) {
		t.Helper()
		p, err := s.GetPool(ctx, id)
		if err != nil || p.TrustClass != want {
			t.Fatalf("pool %s got %q, want %q, err=%v", id, p.TrustClass, want, err)
		}
	}
	check("old", core.TrustTrusted)
	if err := s.UpsertPool(ctx, core.RunnerPool{ID: "default"}); err != nil {
		t.Fatal(err)
	}
	check("default", core.TrustTrusted)
	if err := s.UpsertPool(ctx, core.RunnerPool{ID: "isolated", TrustClass: core.TrustUntrusted}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(migrations.PoolTrustUp); err != nil {
		t.Fatal(err)
	}
	check("isolated", core.TrustUntrusted)
	if _, err := s.db.Exec(migrations.PoolTrustDown); err == nil {
		t.Fatal("unsafe downgrade succeeded")
	}
	check("old", core.TrustTrusted)
	check("isolated", core.TrustUntrusted)
	if _, err := s.db.Exec("DELETE FROM pools WHERE id='isolated'"); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := s.db.Exec(migrations.PoolTrustDown); err != nil {
			t.Fatal(err)
		}
	}
	check("old", "")
	var preserved bool
	if err := s.db.QueryRow(`SELECT json_extract(data,'$.unknown')=17 AND updated_at='original' AND json_type(data,'$.trustClass') IS NULL FROM pools WHERE id='old'`).Scan(&preserved); err != nil || !preserved {
		t.Fatalf("downgrade changed existing data: %v", err)
	}
}
