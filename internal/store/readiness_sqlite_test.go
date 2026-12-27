//go:build !localtest

package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProbeReadWriteKeepsOneRow(t *testing.T) {
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for range 5 {
		if err := st.ProbeReadWrite(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	var rows int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM readiness_probe`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows=%d err=%v", rows, err)
	}
}

func TestNewDatabaseIsPrivate(t *testing.T) {
	for _, tc := range []struct {
		options string
		link    bool
	}{{}, {options: "?_pragma=journal_mode(wal)"}, {link: true}} {
		path := filepath.Join(t.TempDir(), "runnerhub.db")
		opened := path
		if tc.link {
			opened = filepath.Join(t.TempDir(), "link.db")
			if err := os.Symlink(path, opened); err != nil {
				t.Skipf("no symlinks: %v", err)
			}
		}
		st, err := OpenSQLite(opened + tc.options)
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		files, err := filepath.Glob(path + "*")
		if err != nil || len(files) == 0 {
			t.Fatalf("files=%v err=%v", files, err)
		}
		for _, file := range files {
			if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode=%v err=%v", file, info.Mode(), err)
			}
		}
	}
}

func TestProbeReadWriteDetectsBrokenDatabase(t *testing.T) {
	for name, breakDB := range map[string]func(*testing.T, *SQLite){
		"closed": func(t *testing.T, st *SQLite) { _ = st.Close() },
		"read only": func(t *testing.T, st *SQLite) {
			if _, err := st.db.Exec(`PRAGMA query_only=ON`); err != nil {
				t.Fatal(err)
			}
		},
		"missing table": func(t *testing.T, st *SQLite) {
			if _, err := st.db.Exec(`DROP TABLE pools`); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			breakDB(t, st)
			if err := st.ProbeReadWrite(t.Context()); err == nil {
				t.Fatal("probe passed on a broken database")
			}
		})
	}
}

// The store has one connection. A probe must give up when it is held.
func TestProbeReadWriteHonorsTimeoutWhileConnectionIsHeld(t *testing.T) {
	st, err := OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	conn, err := st.db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := st.ProbeReadWrite(ctx); err == nil {
		t.Fatal("probe passed without a connection")
	}
}
