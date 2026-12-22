package main

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/dbbackup"
)

// Upgrade, then restore the snapshot taken before it, through the same code
// the server and the command use.
func TestUpgradeThenRestore(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "runnerhub.db")
	getenv := func(k string) string {
		if k == "RUNNERHUB_DB" {
			return dbPath
		}
		return ""
	}
	restore := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := restoreCommand(ctx, args, getenv, &out)
		return out.String(), err
	}
	original := version
	t.Cleanup(func() { version = original })
	// A snapshot that would restore, were the control plane not running.
	other := filepath.Join(t.TempDir(), "runnerhub.db")
	_, closeStore, err := openStore(ctx, other, newBackups(other))
	if err != nil {
		t.Fatal(err)
	}
	valid := filepath.Join(filepath.Dir(other), "copy.db")
	closeStore()
	if err := os.Rename(other, valid); err != nil {
		t.Fatal(err)
	}
	run := func(v, addPool string) (pools int) {
		t.Helper()
		version = v
		st, closeStore, err := openStore(ctx, dbPath, newBackups(dbPath))
		if err != nil {
			t.Fatal(err)
		}
		defer closeStore()
		if addPool != "" {
			if err := st.UpsertPool(ctx, core.RunnerPool{ID: addPool, Name: addPool}); err != nil {
				t.Fatal(err)
			}
		}
		list, err := st.ListPools(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := restore(valid); err == nil || !strings.Contains(err.Error(), "stop it first") {
			t.Fatalf("restore beside the control plane: %v", err)
		}
		return len(list)
	}

	if out, err := restore(); err != nil || !strings.Contains(out, "No snapshots") {
		t.Fatalf("empty list: %q %v", out, err)
	}
	run("v1", "old")
	run("v1", "")
	run("v2", "new")
	snapshots, err := dbbackup.List(filepath.Join(filepath.Dir(dbPath), "backups"))
	if err != nil || len(snapshots) != 1 || snapshots[0].Kind != "upgrade" {
		t.Fatalf("snapshots = %+v, %v", snapshots, err)
	}
	if out, err := restore(); err != nil || !strings.Contains(out, snapshots[0].Name) || !strings.Contains(out, "v1") {
		t.Fatalf("list: %q %v", out, err)
	}
	if _, err := restore("--help"); err == nil {
		t.Fatal("an option was taken as a snapshot")
	}
	out, err := restore(snapshots[0].Name)
	if err != nil || !strings.Contains(out, "kept in "+dbPath+".replaced-") {
		t.Fatalf("restore: %q %v", out, err)
	}
	if got := run("v1", ""); got != 1 {
		t.Fatalf("%d pools after the restore, want 1", got)
	}
}

// A URI was always passed to SQLite as is, so it must keep working.
func TestOpenStoreURI(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	dsn := "file:" + path
	_, closeStore, err := openStore(context.Background(), dsn, newBackups(dsn))
	if err != nil {
		t.Fatal(err)
	}
	closeStore()
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
}

func TestOpenStoreInMemoryLeavesNoFiles(t *testing.T) {
	t.Chdir(t.TempDir())
	_, closeStore, err := openStore(context.Background(), ":memory:", newBackups(":memory:"))
	if err != nil {
		t.Fatal(err)
	}
	closeStore()
	if entries, _ := os.ReadDir("."); len(entries) != 0 {
		t.Fatalf("created %v", entries)
	}
}

// Migrations that fail have changed the database themselves. That must not
// cost another snapshot on every restart.
func TestFailingMigrationKeepsOneSnapshot(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "runnerhub.db")
	exec := func(query string) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(query); err != nil {
			t.Fatal(err)
		}
	}
	original := version
	t.Cleanup(func() { version = original })
	version = "v1"
	_, closeStore, err := openStore(ctx, dbPath, newBackups(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	closeStore()
	// The first drop is migrated again, then the index blocks a later table.
	exec("DROP INDEX idx_workers_unconfirmed_create; DROP TABLE stuck_job_actions; CREATE INDEX stuck_job_actions ON pools(id)")
	version = "v2"
	for i := range 4 {
		if _, _, err := openStore(ctx, dbPath, newBackups(dbPath)); err == nil {
			t.Fatal("the migration did not fail")
		}
		snapshots, err := dbbackup.List(filepath.Join(filepath.Dir(dbPath), "backups"))
		if err != nil || len(snapshots) != 1 {
			t.Fatalf("start %d: snapshots = %+v, %v", i, snapshots, err)
		}
	}
}
