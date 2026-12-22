package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/dbbackup"
	"github.com/eutelic/runnerhub/internal/store"
)

// installation is a data directory, and what must be true of its snapshots.
type installation struct {
	t       *testing.T
	dir     string
	history []string
	rows    []string // Every committed write.
	first   string   // The snapshot from before the unfinished upgrade.
	version int      // Goes up whenever a start succeeds.
}

func (in *installation) db() string     { return filepath.Join(in.dir, "runnerhub.db") }
func (in *installation) record() string { return in.db() + ".last-run" }

func (in *installation) fatalf(format string, args ...any) {
	in.t.Helper()
	in.t.Fatalf("%s: %s", strings.Join(in.history, ", "), fmt.Sprintf(format, args...))
}

func (in *installation) must(err error) {
	in.t.Helper()
	if err != nil {
		in.fatalf("%v", err)
	}
}

func (in *installation) snapshots() (names []string) {
	in.t.Helper()
	list, err := dbbackup.List(filepath.Join(in.dir, "backups"))
	in.must(err)
	for _, s := range list {
		names = append(names, s.Name)
	}
	return names
}

func (in *installation) write(st *store.SQLite) {
	in.t.Helper()
	row := fmt.Sprintf("row%02d", len(in.rows))
	in.must(st.UpsertPool(context.Background(), core.RunnerPool{ID: row}))
	in.rows = append(in.rows, row)
}

// olderRelease uses the database without knowing about snapshots.
func (in *installation) olderRelease() {
	in.t.Helper()
	in.history = append(in.history, "older release")
	st, err := store.OpenSQLite(in.db())
	in.must(err)
	in.write(st)
	in.must(st.Close())
}

// partlyMigrate commits something the way an unfinished migration does.
func (in *installation) partlyMigrate() {
	in.t.Helper()
	db, err := sql.Open("sqlite", in.db())
	in.must(err)
	_, err = db.Exec(fmt.Sprintf("CREATE TABLE partly_migrated%d(x)", len(in.history)))
	in.must(errors.Join(err, db.Close()))
}

// image copies the files as a kill would leave them, with their times.
func (in *installation) image() string {
	in.t.Helper()
	dir := in.t.TempDir()
	in.must(filepath.WalkDir(in.dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(in.dir, path)
		to := filepath.Join(dir, rel)
		if d.IsDir() {
			return os.MkdirAll(to, 0o700)
		}
		if strings.HasSuffix(path, "-shm") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		return errors.Join(os.WriteFile(to, raw, 0o600), os.Chtimes(to, info.ModTime(), info.ModTime()))
	}))
	return dir
}

// checkSnapshots runs when migrations are about to start.
func (in *installation) checkSnapshots(before []string, failed bool) {
	in.t.Helper()
	now := in.snapshots()
	if in.first == "" {
		for _, name := range now {
			if !slices.Contains(before, name) {
				in.first = name
			}
		}
	}
	if in.first != "" && !slices.Contains(now, in.first) {
		in.fatalf("the snapshot from before the upgrade is gone")
	}
	if len(now) > 5 {
		in.fatalf("%d snapshots", len(now))
	}
	if failed {
		return
	}
	for _, name := range now {
		if slices.Equal(in.rowsIn(name), slices.Sorted(slices.Values(in.rows))) {
			return
		}
	}
	in.fatalf("no snapshot has all of %v", in.rows)
}

func (in *installation) rowsIn(name string) (rows []string) {
	in.t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(in.dir, "backups", name)+"?mode=ro&immutable=1")
	in.must(err)
	defer db.Close()
	found, err := db.Query("SELECT id FROM pools ORDER BY id")
	in.must(err)
	defer found.Close()
	for found.Next() {
		var id string
		in.must(found.Scan(&id))
		rows = append(rows, id)
	}
	in.must(found.Err())
	return rows
}

// failure is one way a start or stop can go wrong. The kill* fields name the
// step after which the process is killed, the others what returns an error.
type failure struct {
	name        string
	killAt      string
	beforeSaved bool // With killAt "snapshot": before it was recorded.
	beforeTaken bool // And before it was taken, but with the database marked.
	partly      bool // Migrations commit something first.
	errAt       string
	noSnapshot  bool
	recorded    bool // RecordBuild commits, although it returns an error.
}

var failures = []failure{
	{name: "none"},
	{name: "kill before snapshot", killAt: "snapshot", beforeSaved: true, beforeTaken: true},
	{name: "kill after snapshot", killAt: "snapshot", beforeSaved: true},
	{name: "kill after record", killAt: "snapshot"},
	{name: "kill in migrations", killAt: "partly", partly: true},
	{name: "kill after open", killAt: "opened"},
	{name: "kill after migrations", killAt: "migrated"},
	{name: "kill after finish", killAt: "finished"},
	{name: "kill after build", killAt: "recorded"},
	{name: "kill in use", killAt: "used"},
	{name: "kill before stop record", killAt: "closed"},
	{name: "snapshot error", noSnapshot: true},
	{name: "snapshot and open error", noSnapshot: true, partly: true, errAt: "open"},
	{name: "record error", errAt: "record"},
	{name: "record error, kill in migrations", errAt: "record", killAt: "partly", partly: true},
	{name: "open error", errAt: "open"},
	{name: "open error after a commit", errAt: "open", partly: true},
	{name: "migration error", errAt: "opened", partly: true},
	{name: "build error", errAt: "migrated"},
	{name: "build error after commit", errAt: "migrated", recorded: true},
	{name: "finish error, kill in use", errAt: "finish", killAt: "used"},
	{name: "stop record error", errAt: "stop"},
}

func (in *installation) start(f failure) {
	in.t.Helper()
	in.history = append(in.history, f.name)
	before, first := in.snapshots(), in.first
	revision := fmt.Sprintf("v%d", in.version+1)
	oldRecord, _ := os.ReadFile(in.record())
	backupDir := filepath.Join(in.dir, "backups")
	block := in.record() + ".tmp"
	if f.noSnapshot { // Refused, as any directory that others can read is.
		in.must(os.MkdirAll(backupDir, 0o700))
		in.must(os.Chmod(backupDir, 0o755)) // #nosec G302 -- the point of this case.
	}
	if f.errAt == "record" {
		in.must(os.MkdirAll(filepath.Join(block, "x"), 0o700))
	}
	dsn := in.db()
	if f.errAt == "open" {
		dsn += "?_pragma=no such thing("
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var killed string
	var newRecord []byte
	succeeded := false
	at := func(step string) {
		switch step {
		case "snapshot":
			if f.noSnapshot {
				in.must(os.Chmod(backupDir, 0o700)) // #nosec G302 -- a directory.
			}
			in.must(os.RemoveAll(block))
			in.checkSnapshots(before, f.noSnapshot)
			newRecord, _ = os.ReadFile(in.record())
			if f.partly {
				in.partlyMigrate()
			}
			if f.killAt == "partly" {
				killed = in.image()
			}
		case "recorded":
			succeeded = true
		case "closed":
			if f.errAt == "stop" {
				in.must(os.MkdirAll(filepath.Join(block, "x"), 0o700))
			}
		}
		if step == f.errAt && f.recorded {
			st, err := store.OpenSQLite(in.db())
			in.must(err)
			in.must(errors.Join(st.RecordBuild(ctx, revision), st.Close()))
		}
		if step == f.errAt {
			cancel() // The next step returns an error.
		}
		if step == f.killAt {
			killed = in.image()
			if f.beforeTaken {
				in.first = first
				for _, name := range in.snapshots() {
					if !slices.Contains(before, name) {
						in.must(os.Remove(filepath.Join(killed, "backups", name)))
					}
				}
			}
			if f.beforeSaved {
				record := filepath.Join(killed, filepath.Base(in.record()))
				in.must(os.RemoveAll(record))
				if oldRecord != nil {
					in.must(os.WriteFile(record, oldRecord, 0o600))
				}
			}
		}
	}
	st, closeStore, err := openStoreAt(ctx, dsn, revision, newBackups(dsn), at)
	if err == nil {
		if killed == "" || f.killAt == "used" {
			if f.errAt == "finish" && newRecord != nil {
				in.must(os.WriteFile(in.record(), newRecord, 0o600))
			}
			in.write(st)
			succeeded = true
			at("used")
		}
		closeStore()
	}
	if (err != nil) != (f.errAt == "open" || f.errAt == "opened" || f.errAt == "migrated") {
		in.t.Errorf("%s: start: %v", strings.Join(in.history, ", "), err)
	}
	in.must(os.RemoveAll(block))
	if killed != "" {
		in.dir = killed
		succeeded = f.killAt == "recorded" || f.killAt == "finished" || f.killAt == "used" || f.killAt == "closed"
	}
	if succeeded {
		in.version++
		in.first = ""
	}
}

// Whatever fails at whichever step, and whatever fails after that:
//
//  1. When migrations start, a snapshot has every write committed so far,
//     whether it is a new one or reused.
//  2. The snapshot from before an upgrade stays until a start succeeds.
func TestSnapshotsSurviveEveryFailure(t *testing.T) {
	for i, a := range failures {
		t.Run(a.name, func(t *testing.T) {
			t.Parallel()
			for j, b := range failures {
				in := &installation{t: t, dir: t.TempDir()}
				in.olderRelease()
				if i > j { // One order of each pair follows a start that recorded its build.
					in.start(failures[0])
				}
				in.start(a)
				in.start(b)
				in.olderRelease()
				in.start(b)
				in.start(a)
				in.start(b)
			}
		})
	}
}

// another creates a database with other data, with or without a build marker.
func (in *installation) another(marked bool) string {
	in.t.Helper()
	path := filepath.Join(in.t.TempDir(), "another.db")
	st, err := store.OpenSQLite(path)
	in.must(err)
	in.must(st.UpsertPool(context.Background(), core.RunnerPool{ID: "another"}))
	if marked {
		in.must(st.RecordBuild(context.Background(), "another"))
	}
	in.must(st.Close())
	return path
}

// replaced notes that the database is a different one now, with its own data
// and its own upgrade.
func (in *installation) replaced(how string, rows []string) {
	in.history = append(in.history, how)
	in.rows, in.first = rows, ""
}

func (in *installation) restore(how, source string, rows []string) {
	in.t.Helper()
	_, err := dbbackup.Restore(context.Background(), in.db(), source)
	in.must(err)
	in.replaced(how, rows)
}

// After the database was replaced by another one, its upgrade must not be
// taken for a further attempt at the upgrade of the previous one.
func TestSnapshotsSurviveReplacedDatabase(t *testing.T) {
	replacements := map[string]func(in *installation, source string){
		"restore without marker": func(in *installation, source string) {
			in.restore("restore without marker", source, []string{"another"})
		},
		"restore with marker": func(in *installation, source string) {
			in.restore("restore with marker", source, []string{"another"})
		},
		"restore upgrade snapshot": func(in *installation, _ string) {
			for _, name := range in.snapshots() {
				if strings.HasSuffix(name, "-upgrade.db") {
					in.restore("restore "+name, filepath.Join(in.dir, "backups", name), in.rowsIn(name))
					return
				}
			}
		},
		"copy by hand": func(in *installation, source string) {
			raw, err := os.ReadFile(source)
			in.must(err)
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				in.must(os.RemoveAll(in.db() + suffix))
			}
			in.must(os.WriteFile(in.db(), raw, 0o600))
			in.replaced("copy by hand", []string{"another"})
		},
	}
	for how, replace := range replacements {
		for _, f := range failures {
			t.Run(how+"/"+f.name, func(t *testing.T) {
				t.Parallel()
				for _, before := range []failure{failures[0], {name: "kill in migrations", killAt: "partly", partly: true}} {
					in := &installation{t: t, dir: t.TempDir()}
					source := in.another(how == "restore with marker")
					in.olderRelease()
					in.start(before)
					for i := range 3 { // The same one again and again.
						replace(in, source)
						if i > 0 {
							in.olderRelease()
						}
						in.start(f)
						in.start(f)
						taken := in.snapshots()
						in.start(f)
						in.start(f)
						if reuses := f.errAt == "open" || f.errAt == "opened" || strings.HasPrefix(f.name, "build error"); reuses && !f.noSnapshot && !slices.Equal(taken, in.snapshots()) {
							in.fatalf("an unchanged database got more snapshots")
						}
					}
				}
			})
		}
	}
}
