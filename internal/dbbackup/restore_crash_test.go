//go:build !localtest && unix

package dbbackup

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// rowsDatabase creates a rollback-journal database, whose sidecars are gone,
// with n pools of about a page each. It returns their IDs.
func rowsDatabase(t *testing.T, path, prefix string, n int) (ids []string) {
	t.Helper()
	openTestStore(t, path).Close()
	rawExec(t, path, fmt.Sprintf(`PRAGMA journal_mode=DELETE;
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<%d)
 INSERT INTO pools SELECT printf('%s%%03d',i), printf('{"id":"%s%%03d","name":"%%s"}',i,hex(zeroblob(1500))), '' FROM n`, n, prefix, prefix))
	for i := range n {
		ids = append(ids, fmt.Sprintf("%s%03d", prefix, i+1))
	}
	return ids
}

// A release that knows nothing about restores opens the database after a crash
// at every step. It must find the complete old database, the complete new one,
// or a file it cannot open, never a mixture. Running the restore again must
// then finish it without losing anything, including what that release wrote.
func TestOlderReleaseOpensInterruptedRestore(t *testing.T) {
	for name, build := range map[string]func(t *testing.T, live string) []string{
		"same size": func(t *testing.T, live string) []string { return rowsDatabase(t, live, "a", 300) },
		"growing":   func(t *testing.T, live string) []string { return rowsDatabase(t, live, "a", 5) },
		"shrinking": func(t *testing.T, live string) []string { return rowsDatabase(t, live, "a", 900) },
		"missing":   func(*testing.T, string) []string { return nil },
		"leftover WAL": func(t *testing.T, live string) []string {
			ids := rowsDatabase(t, live, "a", 300)
			killed(t, "sql-and-die", live, `PRAGMA journal_mode=WAL; UPDATE pools SET updated_at='x' WHERE id='a001';
 INSERT INTO pools VALUES('wal-only','{"id":"wal-only"}','')`)
			return append(ids, "wal-only")
		},
		"leftover WAL with the first page": func(t *testing.T, live string) []string {
			ids := rowsDatabase(t, live, "a", 300)
			killed(t, "sql-and-die", live, `PRAGMA journal_mode=WAL; CREATE TABLE later(x);
 INSERT INTO pools VALUES('wal-only','{"id":"wal-only"}','')`)
			return append(ids, "wal-only")
		},
		"hot journal": func(t *testing.T, live string) []string {
			ids := rowsDatabase(t, live, "a", 300)
			killed(t, "hot-journal", live)
			return ids
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			source := filepath.Join(dir, "source.db")
			restored := rowsDatabase(t, source, "b", 300)
			snap := snapshotOf(t, source)
			var steps []string
			probe := filepath.Join(dir, "probe.db")
			build(t, probe)
			if _, err := restore(context.Background(), probe, snap, func(s string) { steps = append(steps, s) }); err != nil {
				t.Fatal(err)
			}
			outcomes := map[string][]string{}
			for i, step := range steps {
				live := filepath.Join(dir, fmt.Sprintf("live%d.db", i))
				old := build(t, live)
				killed(t, "restore-and-die", live, snap, step)
				outcome := openAsOlderRelease(t, step, live, old, restored)
				outcomes[outcome] = append(outcomes[outcome], step)
				checkRestoreFinishes(t, step, live, snap, old, restored, outcome != "unopenable")
			}
			t.Logf("%v", outcomes)
		})
	}
}

// openAsOlderRelease also writes to the database if it can.
func openAsOlderRelease(t *testing.T, step, live string, old, restored []string) string {
	t.Helper()
	st, err := store.OpenSQLite(live)
	if err != nil {
		if !strings.Contains(err.Error(), "not a database") {
			t.Errorf("%s: open: %v", step, err)
		}
		return "unopenable"
	}
	defer st.Close()
	pools, err := st.ListPools(context.Background())
	if err != nil {
		t.Errorf("%s: read: %v", step, err)
		return "unreadable"
	}
	var ids []string
	for _, p := range pools {
		ids = append(ids, p.ID)
	}
	slices.Sort(ids)
	outcome := "old"
	if slices.Equal(ids, restored) {
		outcome = "new"
	} else if !slices.Equal(ids, old) {
		t.Errorf("%s: an older release sees a mixture of %d pools", step, len(ids))
		outcome = "mixture"
	}
	if err := st.UpsertPool(context.Background(), core.RunnerPool{ID: "legacy"}); err != nil {
		t.Errorf("%s: write: %v", step, err)
	}
	return outcome
}

func checkRestoreFinishes(t *testing.T, step, live, snap string, old, restored []string, wrote bool) {
	t.Helper()
	if _, err := Restore(context.Background(), live, snap); err != nil {
		t.Errorf("%s: running it again: %v", step, err)
		return
	}
	var kept [][]string
	replaced, _ := filepath.Glob(live + ".replaced-*")
	for _, dir := range replaced {
		undone := filepath.Join(dir, "check", filepath.Base(live))
		if err := os.Mkdir(filepath.Dir(undone), 0o700); err != nil {
			t.Fatal(err)
		}
		// Through the documented way back, on a separate file.
		if _, err := Restore(context.Background(), undone, dir); err != nil {
			t.Errorf("%s: the kept database cannot be restored: %v", step, err)
			continue
		}
		kept = append(kept, poolIDs(t, undone))
	}
	now := poolIDs(t, live)
	if got := slices.DeleteFunc(slices.Clone(now), func(id string) bool { return id == "legacy" }); !slices.Equal(got, restored) {
		t.Errorf("%s: finished with %d pools, want %d", step, len(got), len(restored))
	}
	hasOld, hasWrite := old == nil, !wrote
	for _, ids := range append(kept, now) {
		hasWrite = hasWrite || slices.Contains(ids, "legacy")
		hasOld = hasOld || slices.Equal(slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "legacy" }), old)
	}
	if !hasOld {
		t.Errorf("%s: the previous database was not kept", step)
	}
	if !hasWrite {
		t.Errorf("%s: lost what the older release wrote", step)
	}
	if left, _ := filepath.Glob(live + ".restore-*"); len(left) != 0 {
		t.Errorf("%s: left %v", step, left)
	}
}

// restoreElsewhere restores in another process, because closing the database
// in this one would drop this process's SQLite locks.
func restoreElsewhere(path, snap string) error {
	if out, err := helperCommand("restore-and-die", path, snap, "never").CombinedOutput(); err != nil {
		return fmt.Errorf("%w: %s", err, out)
	}
	return nil
}

// An idle rollback-journal connection holds no lock, so it lives through a
// restore. It must notice the new content, not write its old pages over it.
func TestIdleConnectionNoticesRestore(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.db")
	st := openTestStore(t, source)
	addPool(t, st, "one")
	first := snapshotOf(t, source)
	addPool(t, st, "two")
	second := snapshotOf(t, source)
	st.Close()
	// The same tables at different places in the file.
	moved := filepath.Join(dir, "moved.db")
	rawExec(t, moved, `CREATE TABLE extra(x); CREATE TABLE more(x UNIQUE); CREATE TABLE workers(id); CREATE TABLE hosts(id);
 CREATE TABLE pools(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL, added TEXT);
 INSERT INTO pools VALUES('moved','{"id":"moved"}','','')`)

	path := filepath.Join(dir, "runnerhub.db")
	if err := restoreElsewhere(path, first); err != nil {
		t.Fatal(err)
	}
	idle, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Close()
	idle.SetMaxOpenConns(1)
	query, err := idle.Prepare("SELECT group_concat(id) FROM (SELECT id FROM pools ORDER BY id)")
	if err != nil {
		t.Fatal(err)
	}
	defer query.Close()
	seen := func(q *sql.Stmt) (ids string) {
		t.Helper()
		if err := q.QueryRow().Scan(&ids); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := seen(query); got != "one" {
		t.Fatal(got)
	}
	for i, next := range []struct{ snap, want string }{
		{second, "one,two"}, {second, "one,two"}, {first, "one"}, {second, "one,two"}, {moved, "moved"}, {moved, "moved"}, {first, "one"},
	} {
		if err := restoreElsewhere(path, next.snap); err != nil {
			t.Fatal(err)
		}
		if got := seen(query); got != next.want {
			t.Errorf("restore %d: the idle connection sees %s, want %s", i, got, next.want)
		}
		if _, err := idle.Exec("INSERT INTO pools(id,data,updated_at) VALUES('late','{}','')"); err != nil {
			t.Errorf("restore %d: %v", i, err)
		}
		fresh, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		var ids, check string
		if err := fresh.QueryRow("SELECT group_concat(id) FROM (SELECT id FROM pools WHERE id<>'late' ORDER BY id)").Scan(&ids); err != nil {
			t.Fatal(err)
		}
		if err := fresh.QueryRow("PRAGMA integrity_check").Scan(&check); err != nil {
			t.Fatal(err)
		}
		fresh.Close()
		if ids != next.want || check != "ok" {
			t.Errorf("restore %d: after its write the database has %s, want %s; integrity %s", i, ids, next.want, check)
		}
	}

	// In WAL mode an idle connection keeps a lock, so the restore refuses.
	if _, err := idle.Exec("PRAGMA journal_mode=WAL; INSERT INTO pools VALUES('wal','{}','')"); err != nil {
		t.Fatal(err)
	}
	if err := restoreElsewhere(path, second); err == nil || !strings.Contains(err.Error(), "another process has the database open") {
		t.Errorf("restore under an idle WAL connection: %v", err)
	}
	if got := seen(query); got != "late,one,wal" {
		t.Errorf("the refused restore changed the database to %s", got)
	}
}

// A leftover WAL with the first page keeps the old database usable for a
// moment. A release that commits to that WAL and is then killed must not lose it.
func TestOlderReleaseKilledDuringInterruptedRestore(t *testing.T) {
	dir := t.TempDir()
	source, live := filepath.Join(dir, "source.db"), filepath.Join(dir, "live.db")
	restored := rowsDatabase(t, source, "b", 3)
	snap := snapshotOf(t, source)
	old := rowsDatabase(t, live, "a", 3)
	killed(t, "sql-and-die", live, "PRAGMA journal_mode=WAL; CREATE TABLE later(x)")
	killed(t, "restore-and-die", live, snap, "unopenable")
	killed(t, "commit-and-die", live)
	if raw, err := os.ReadFile(live); err != nil || !strings.HasPrefix(string(raw), unopenable) {
		t.Fatalf("the change is not only in the WAL: %v", err)
	}
	res, err := Restore(context.Background(), live, snap)
	if err != nil || res.Resumed {
		t.Fatalf("%+v %v", res, err)
	}
	expectPools(t, live, restored...)
	if kept, _ := filepath.Glob(live + ".replaced-*"); len(kept) != 2 {
		t.Errorf("kept %v, want the states before and after", kept)
	}
	if _, err := Restore(context.Background(), live, res.Replaced); err != nil {
		t.Fatal(err)
	}
	expectPools(t, live, append(old, "wal-only")...)
}
