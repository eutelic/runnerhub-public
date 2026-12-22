//go:build !localtest && unix

package dbbackup

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// Locks and crashes need a second process, so this binary also runs as one.
func TestMain(m *testing.M) {
	if mode := os.Getenv("DBBACKUP_HELPER"); mode != "" {
		if err := helper(mode, os.Args[1], os.Args[2:]); err != nil {
			fmt.Println("error:", err)
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func helper(mode, db string, args []string) error {
	ctx := context.Background()
	die := func() { _ = syscall.Kill(os.Getpid(), syscall.SIGKILL); select {} }
	switch mode {
	case "hold": // What a release without the lock file does.
		st, err := store.OpenSQLite(db)
		if err != nil {
			return err
		}
		if err := st.UpsertPool(ctx, core.RunnerPool{ID: "late"}); err != nil {
			return err
		}
		fmt.Println("open")
		_, _ = io.Copy(io.Discard, os.Stdin)
		return st.Close()
	case "wait": // Already has the file open when the restore locks it.
		conn, err := sql.Open("sqlite", db+"?_pragma=busy_timeout(20000)")
		if err != nil {
			return err
		}
		fmt.Println("waiting")
		_, err = conn.Exec(`PRAGMA journal_mode=WAL; CREATE TABLE IF NOT EXISTS pools(id TEXT PRIMARY KEY, data BLOB NOT NULL, updated_at TEXT NOT NULL);
 INSERT INTO pools VALUES('late','{"id":"late"}','')`)
		return err
	case "commit-and-die": // Leaves a commit only in the WAL.
		st, err := store.OpenSQLite(db)
		if err != nil {
			return err
		}
		if err := st.UpsertPool(ctx, core.RunnerPool{ID: "wal-only"}); err != nil {
			return err
		}
		die()
	case "hot-journal": // Dies with an uncommitted change in the file.
		conn, err := sql.Open("sqlite", db)
		if err != nil {
			return err
		}
		conn.SetMaxOpenConns(1)
		_, err = conn.Exec(`PRAGMA journal_mode=DELETE; PRAGMA cache_size=1; PRAGMA cache_spill=1; BEGIN;
 WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<500)
 INSERT INTO pools SELECT 'uncommitted'||i,zeroblob(9000),'' FROM n`)
		if err != nil {
			return err
		}
		die()
	case "sql-and-die":
		conn, err := sql.Open("sqlite", db)
		if err != nil {
			return err
		}
		conn.SetMaxOpenConns(1)
		if _, err := conn.Exec(args[0]); err != nil {
			return err
		}
		die()
	case "restore-and-die":
		_, err := restore(ctx, db, args[0], func(step string) {
			if step == args[1] {
				die()
			}
		})
		return err
	}
	return errors.New("unknown helper")
}

func helperCommand(mode string, args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env = append(os.Environ(), "DBBACKUP_HELPER="+mode)
	return cmd
}

// killed runs a helper that must die by SIGKILL.
func killed(t *testing.T, mode string, args ...string) {
	t.Helper()
	out, err := helperCommand(mode, args...).CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("%s %v: %v: %s", mode, args, err, out)
	}
}

// crashedDatabase returns a database with a commit that is only in its WAL,
// and a snapshot from before that commit.
func crashedDatabase(t *testing.T) (path, snap string) {
	t.Helper()
	path = filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	addPool(t, st, "before")
	snap = snapshotOf(t, path)
	st.Close()
	killed(t, "commit-and-die", path)
	if fileSize(path+"-wal") == 0 {
		t.Fatal("the commit is not in a WAL")
	}
	return path, snap
}

func expectPools(t *testing.T, path string, want ...string) {
	t.Helper()
	if got := poolIDs(t, path); !slices.Equal(got, want) {
		t.Fatalf("pools = %v, want %v", got, want)
	}
}

func TestRestoreRoundTripAndUndo(t *testing.T) {
	path, snap := crashedDatabase(t)
	res, err := Restore(context.Background(), path, snap)
	if err != nil || res.Resumed {
		t.Fatalf("%+v %v", res, err)
	}
	for _, suffix := range sidecars {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s was left beside the restored database", suffix)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("restored file: %v %v", info, err)
	}
	expectPools(t, path, "before")
	kept, err := os.ReadFile(filepath.Join(res.Replaced, "runnerhub.db-wal"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(context.Background(), path, res.Replaced); err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "before", "wal-only")
	if again, err := os.ReadFile(filepath.Join(res.Replaced, "runnerhub.db-wal")); err != nil || string(again) != string(kept) {
		t.Errorf("undoing changed the kept database: %v", err)
	}
}

func TestUndoAppliesHotJournal(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	addPool(t, st, "before")
	snap := snapshotOf(t, path)
	addPool(t, st, "after")
	st.Close()
	killed(t, "hot-journal", path)
	if fileSize(path+"-journal") == 0 {
		t.Fatal("no hot journal")
	}
	res, err := Restore(context.Background(), path, snap)
	if err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "before")
	if _, err := Restore(context.Background(), path, res.Replaced); err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "after", "before")
}

func TestRestoreWithoutExistingDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	addPool(t, openTestStore(t, path), "p1")
	fresh := filepath.Join(t.TempDir(), "runnerhub.db")
	res, err := Restore(context.Background(), fresh, snapshotOf(t, path))
	if err != nil || res.Replaced != "" {
		t.Fatalf("%+v %v", res, err)
	}
	expectPools(t, fresh, "p1")
	if _, err := os.Lstat(pendingPath(fresh)); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("still pending")
	}
}

// Restoring over a damaged database is the point of a backup.
func TestRestoreOverDamagedDatabase(t *testing.T) {
	path, snap := crashedDatabase(t)
	corrupt(t, path)
	damaged, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	res, err := Restore(context.Background(), path, snap)
	if err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "before")
	if kept, err := os.ReadFile(filepath.Join(res.Replaced, "runnerhub.db")); err != nil || string(kept) != string(damaged) {
		t.Errorf("the damaged database was not kept as it was: %v", err)
	}
}

func TestRestoreRefusesBadSources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	dir := filepath.Dir(path)
	st := openTestStore(t, path)
	addPool(t, st, "p1")
	good := snapshotOf(t, path)
	st.Close()
	raw, err := os.ReadFile(good)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, content []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	corrupted := write("corrupted.db", raw)
	corrupt(t, corrupted)
	other := filepath.Join(dir, "other.db")
	rawExec(t, other, "CREATE TABLE t(x)")
	// A snapshot somebody opened: its WAL would add rows on restore.
	opened := write("opened.db", raw)
	conn, err := sql.Open("sqlite", opened)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1)
	if _, err := conn.Exec("PRAGMA journal_mode=WAL; INSERT INTO pools VALUES('smuggled','{}','')"); err != nil {
		t.Fatal(err)
	}
	journaled := write("journaled.db", raw)
	write("journaled.db-journal", nil)
	for name, source := range map[string]string{
		"corrupted":           corrupted,
		"truncated":           write("truncated.db", raw[:len(raw)/2]),
		"not sqlite":          write("text.db", []byte(strings.Repeat("not a database ", 1000))),
		"empty":               write("empty.db", nil),
		"another app":         other,
		"with a WAL":          opened,
		"with a journal":      journaled,
		"missing":             filepath.Join(dir, "missing.db"),
		"unrelated directory": filepath.Dir(good),
		"the database":        path,
	} {
		if _, err := Restore(context.Background(), path, source); err == nil {
			t.Errorf("%s: restore succeeded", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
	if left, _ := filepath.Glob(path + ".re*"); len(left) != 0 {
		t.Errorf("a refused restore left %v", left)
	}
	expectPools(t, path, "p1")
}

func TestRestoreAndControlPlaneExcludeEachOther(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path).Close()
	st := openTestStore(t, path)
	snap := snapshotOf(t, path)
	st.Close()
	for _, dsn := range []string{path, "file:" + path, "file:" + path + "?_pragma=busy_timeout(1)", path + "?_pragma=busy_timeout(1)"} {
		first, err := HoldDatabase(dsn)
		if err != nil {
			t.Fatalf("%s: %v", dsn, err)
		}
		second, err := HoldDatabase(path) // Only restores are excluded.
		if err != nil {
			t.Fatal(err)
		}
		second()
		if _, err := Restore(context.Background(), path, snap); err == nil || !strings.Contains(err.Error(), "stop it first") {
			t.Fatalf("%s: err = %v", dsn, err)
		}
		first()
		exclusive, err := lockFile(dbLockPath(path), true)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := HoldDatabase(dsn); err == nil {
			t.Fatalf("%s: started during a restore", dsn)
		}
		exclusive()
		if err := os.Mkdir(pendingPath(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := HoldDatabase(dsn); err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Fatalf("%s: started on an unfinished restore: %v", dsn, err)
		}
		if err := os.Remove(pendingPath(path)); err != nil {
			t.Fatal(err)
		}
	}
	for _, dsn := range []string{":memory:", "file::memory:?cache=shared", "file:x?mode=memory"} {
		if release, err := HoldDatabase(dsn); err != nil {
			t.Errorf("%s: %v", dsn, err)
		} else {
			release()
		}
	}
	// No lock, no start.
	blocked := filepath.Join(t.TempDir(), "runnerhub.db")
	if err := os.Mkdir(dbLockPath(blocked), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := HoldDatabase(blocked); err == nil {
		t.Error("started without a lock")
	}
}

// Another process opens the database at the worst moments. A release without
// the lock file must be kept out by SQLite's own locks from "locked" on, and
// must stop the restore if it got in before.
func TestProcessOpeningMidRestore(t *testing.T) {
	for _, step := range []string{"source staged", "locked", "current saved", "committed", "unopenable", "removed -wal", "half overwritten", "overwritten", "openable"} {
		t.Run(step, func(t *testing.T) {
			path, snap := crashedDatabase(t)
			var said string
			cmd := helperCommand("hold", path)
			stdin, _ := cmd.StdinPipe()
			stdout, _ := cmd.StdoutPipe()
			_, err := restore(context.Background(), path, snap, func(s string) {
				if s == step {
					if err := cmd.Start(); err != nil {
						t.Fatal(err)
					}
					said, _ = bufio.NewReader(stdout).ReadString('\n')
				}
			})
			stdin.Close()
			_ = cmd.Wait()
			if step == "source staged" {
				if said != "open\n" || err == nil || !strings.Contains(err.Error(), "another process") {
					t.Fatalf("process said %q, restore: %v", said, err)
				}
				expectPools(t, path, "before", "late", "wal-only")
				return
			}
			if err != nil || !strings.Contains(said, "locked") {
				t.Fatalf("process said %q, restore: %v", said, err)
			}
			expectPools(t, path, "before")
		})
	}
}

// A control plane may have the file open while it waits for the lock. It must
// end up using the restored database, not mix the two.
func TestProcessWaitingThroughRestore(t *testing.T) {
	path, snap := crashedDatabase(t)
	cmd := helperCommand("wait", path)
	stdout, _ := cmd.StdoutPipe()
	reader := bufio.NewReader(stdout)
	res, err := restore(context.Background(), path, snap, func(s string) {
		if s == "locked" {
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			_, _ = reader.ReadString('\n')
			time.Sleep(300 * time.Millisecond) // Into its busy wait.
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	rest, _ := io.ReadAll(reader)
	if err := cmd.Wait(); err != nil {
		t.Fatalf("waiting process: %v %s", err, rest)
	}
	expectPools(t, path, "before", "late")
	if _, err := Restore(context.Background(), path, res.Replaced); err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "before", "wal-only")
}

// Kill the restore after every step, then run it again. Whatever the moment,
// the previous database is either untouched or complete in the reported place.
func TestRestoreInterruptedAtEveryStep(t *testing.T) {
	cancelled := []string{"source staged", "locked", "current saved"}
	unchanged := []string{"committed"} // Pending, but starts over.
	begun := []string{"unopenable", "removed -wal", "removed -journal", "removed -shm", "half overwritten", "overwritten", "copy removed", "openable"}
	for _, step := range slices.Concat(cancelled, unchanged, begun, []string{"finished"}) {
		t.Run(step, func(t *testing.T) {
			ctx := context.Background()
			path, snap := crashedDatabase(t)
			killed(t, "restore-and-die", path, snap, step)
			release, err := HoldDatabase(path)
			if pending := slices.Contains(slices.Concat(unchanged, begun), step); pending != (err != nil) {
				t.Fatalf("control plane start: %v", err)
			}
			if err == nil {
				release()
			}
			var replaced string
			if step == "finished" {
				found, _ := filepath.Glob(path + ".replaced-*")
				if len(found) != 1 {
					t.Fatalf("replaced = %v", found)
				}
				replaced = found[0]
			} else {
				res, err := Restore(ctx, path, snap)
				if err != nil {
					t.Fatal(err)
				}
				if res.Resumed != slices.Contains(begun, step) {
					t.Fatalf("resumed = %v", res.Resumed)
				}
				replaced = res.Replaced
			}
			expectPools(t, path, "before")
			if left, _ := filepath.Glob(path + ".re*"); len(left) != 1 || left[0] != replaced {
				t.Fatalf("left %v, reported %s", left, replaced)
			}
			if _, err := Restore(ctx, path, replaced); err != nil {
				t.Fatal(err)
			}
			expectPools(t, path, "before", "wal-only")
		})
	}
}

// Restoring writes to the file itself, so it would change the other name too.
func TestRestoreRefusesHardLinkedDatabase(t *testing.T) {
	path, snap := crashedDatabase(t)
	link := path + ".backup"
	if err := os.Link(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(context.Background(), path, snap); err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("err = %v", err)
	}
}

// A directory in the staging place that is not ours is not deleted.
func TestForeignStagingDirectory(t *testing.T) {
	path, snap := crashedDatabase(t)
	foreign := filepath.Join(stagingPath(path), "notes.txt")
	if err := os.Mkdir(stagingPath(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(foreign, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Restore(context.Background(), path, snap); err == nil {
		t.Fatal("no error")
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Fatal(err)
	}
}

// Links must not hide the files beside the snapshot they point to. Here those
// hold a committed row.
func TestRestoreThroughLinks(t *testing.T) {
	path, snap := crashedDatabase(t)
	killed(t, "commit-and-die", snap)
	if fileSize(snap+"-wal") == 0 {
		t.Fatal("the row is not in a WAL")
	}
	dir := t.TempDir()
	link := func(target, name string) string {
		p := filepath.Join(dir, name)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	latest := link(snap, "latest.db")
	for name, source := range map[string]string{
		"real name":        snap,
		"link":             latest,
		"link to a link":   link(latest, "newest.db"),
		"linked directory": filepath.Join(link(filepath.Dir(snap), "backups"), filepath.Base(snap)),
		"the database":     link(path, "current.db"),
	} {
		if _, err := Restore(context.Background(), path, source); err == nil {
			t.Errorf("%s: restored", name)
		}
	}
	// A kept database is used with its WAL, also when that is behind a link.
	kept := filepath.Join(dir, "kept")
	if err := os.Mkdir(kept, 0o700); err != nil {
		t.Fatal(err)
	}
	link(snap, filepath.Join("kept", filepath.Base(path)))
	if _, err := Restore(context.Background(), path, link(kept, "undo")); err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "before", "wal-only")
	clean := snapshotOf(t, path)
	rawExec(t, path, "DELETE FROM pools")
	if _, err := Restore(context.Background(), path, link(clean, "clean.db")); err != nil {
		t.Fatal(err)
	}
	expectPools(t, path, "before", "wal-only")
}

// The driver runs _pragma options when it connects, which fails on a database
// that is only partly restored.
func TestRestoreResumesWithDatabaseOptions(t *testing.T) {
	for _, format := range []string{"file:%s?_pragma=journal_mode(WAL)", "file:%s?mode=rwc&%%5fpragma=journal_mode(WAL)&cache=private", "%s?_pragma=journal_mode(WAL)"} {
		path, snap := crashedDatabase(t)
		dsn := fmt.Sprintf(format, path)
		killed(t, "restore-and-die", path, snap, "half overwritten")
		if pending, err := Pending(dsn); err != nil || !pending {
			t.Errorf("%s: pending = %v, %v", dsn, pending, err)
		}
		if _, err := HoldDatabase(dsn); err == nil || !strings.Contains(err.Error(), "interrupted") {
			t.Errorf("%s: start: %v", dsn, err)
		}
		if res, err := Restore(context.Background(), dsn, snap); err != nil || !res.Resumed {
			t.Errorf("%s: %+v %v", dsn, res, err)
			continue
		}
		expectPools(t, path, "before")
	}
}

// A killed control plane leaves its last writes only in the WAL.
func TestRetriedUpgradeNoticesWAL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path).Close()
	newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "new")
	before, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	killed(t, "commit-and-die", path)
	if err := os.Chtimes(path, before.ModTime(), before.ModTime()); err != nil {
		t.Fatal(err)
	}
	for range 2 { // Only the first one finds a change.
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "new")
	}
	got := names(t, backupsOf(path))
	if len(got) != 2 {
		t.Fatalf("snapshots = %v", got)
	}
	expectPools(t, filepath.Join(backupsOf(path), got[0]), "wal-only")
}
