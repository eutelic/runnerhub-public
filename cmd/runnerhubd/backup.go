package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/eutelic/runnerhub/internal/dbbackup"
	"github.com/eutelic/runnerhub/internal/store"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

// newBackups reads the snapshot settings and exits when they are invalid.
func newBackups(dbPath string) *dbbackup.Manager {
	m, err := dbbackup.New(dbbackup.Settings{
		Enabled:  boolEnv("RUNNERHUB_BACKUP_ENABLED", true),
		DBPath:   dbPath,
		Dir:      strings.TrimSpace(env("RUNNERHUB_BACKUP_DIR", "")),
		Interval: durationEnv("RUNNERHUB_BACKUP_INTERVAL", dbbackup.DefaultInterval),
		Keep:     int(min(int64Env("RUNNERHUB_BACKUP_KEEP", dbbackup.DefaultKeep), 1<<30)),
	})
	must(err)
	return m
}

// openStore opens the database behind a restore lock, with a snapshot first
// when this build differs from the one that last opened it. The returned
// function closes the store and then releases the lock.
func openStore(ctx context.Context, dbPath string, backups *dbbackup.Manager) (*store.SQLite, func(), error) {
	return openStoreAt(ctx, dbPath, dbbackup.Revision(version), backups, func(string) {})
}

// openStoreAt calls at after every step, for tests.
func openStoreAt(ctx context.Context, dbPath, revision string, backups *dbbackup.Manager, at func(step string)) (*store.SQLite, func(), error) {
	release, err := dbbackup.HoldDatabase(dbPath)
	if err != nil {
		return nil, nil, err
	}
	backups.BeforeUpgrade(ctx, revision)
	at("snapshot")
	st, err := store.OpenSQLite(dbPath)
	if err != nil {
		backups.Stopped()
		release()
		return nil, nil, explainOpenError(dbPath, err)
	}
	closeStore := func() {
		if st.Close() == nil {
			at("closed")
			backups.Stopped()
		}
		release()
	}
	at("opened")
	if err := migrateLegacyRunnerPools(ctx, st); err != nil {
		closeStore()
		return nil, nil, err
	}
	at("migrated")
	// This makes the upgrade complete. Running without it would mix new data
	// with what later starts take for a failed upgrade. Migrations have just
	// written to the same file, so if this fails, nothing else would work.
	if err := st.RecordBuild(ctx, revision); err != nil {
		closeStore()
		return nil, nil, fmt.Errorf("record the control-plane build in the database: %w", err)
	}
	at("recorded")
	backups.UpgradeFinished()
	at("finished")
	return st, closeStore, nil
}

// explainOpenError names the database and, where one is known, the way out.
// SQLite's own message for a damaged file or a full disk has neither.
func explainOpenError(dbPath string, err error) error {
	hint := ""
	var failure *sqlite.Error
	if errors.As(err, &failure) {
		switch failure.Code() & 0xff { // The rest is a more specific code.
		case sqlite3.SQLITE_NOTADB:
			hint = `; the file may be damaged, or RUNNERHUB_DB may name the wrong file. To restore a snapshot, see "Restore a snapshot" in docs/SELF_HOSTING.md`
		case sqlite3.SQLITE_CORRUPT:
			hint = `; the file is damaged: restore a snapshot as described under "Restore a snapshot" in docs/SELF_HOSTING.md`
		case sqlite3.SQLITE_FULL, sqlite3.SQLITE_IOERR, sqlite3.SQLITE_CANTOPEN, sqlite3.SQLITE_READONLY:
			hint = "; check the free space and permissions of its directory"
		}
	}
	return fmt.Errorf("open the database %s: %w%s", dbPath, err, hint)
}

// restoreCommand implements "runnerhubd restore [SNAPSHOT]". Without an
// argument it lists the snapshots.
func restoreCommand(ctx context.Context, args []string, getenv func(string) string, out io.Writer) error {
	dbPath := getenv("RUNNERHUB_DB")
	if dbPath == "" {
		dbPath = "runnerhub.db"
	}
	dir, err := dbbackup.DirFor(dbPath, strings.TrimSpace(getenv("RUNNERHUB_BACKUP_DIR")))
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0:
		if pending, err := dbbackup.Pending(dbPath); err != nil {
			return err
		} else if pending {
			fmt.Fprintln(out, "A restore was interrupted. Run the restore again before starting RunnerHub.")
		}
		return listSnapshots(ctx, dir, out)
	case len(args) > 1 || strings.HasPrefix(args[0], "-"):
		return errors.New("usage: restore [SNAPSHOT]; without one, lists the snapshots available")
	}
	source := args[0]
	if !strings.ContainsRune(source, filepath.Separator) {
		source = filepath.Join(dir, source)
	}
	result, err := dbbackup.Restore(ctx, dbPath, source)
	if err != nil {
		return err
	}
	if result.Resumed {
		fmt.Fprintf(out, "Finished the restore that was interrupted. %s was NOT restored; run this again if you still want it.\n", source)
	} else {
		fmt.Fprintf(out, "Restored %s from %s.\n", dbPath, source)
	}
	if result.Replaced != "" {
		fmt.Fprintf(out, "The previous database was kept in %s. Delete it once you no longer need it.\n", result.Replaced)
	}
	fmt.Fprintln(out, "Start RunnerHub again. Agents that checked in after the snapshot must enroll again.")
	return nil
}

func listSnapshots(ctx context.Context, dir string, out io.Writer) error {
	snapshots, err := dbbackup.List(dir)
	if err != nil {
		return err
	}
	if len(snapshots) == 0 {
		fmt.Fprintf(out, "No snapshots in %s.\n", dir)
		return nil
	}
	w := tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "SNAPSHOT\tTAKEN\tMIB\tDATABASE LAST OPENED BY")
	for _, s := range snapshots {
		build, err := dbbackup.BuildOf(ctx, filepath.Join(dir, s.Name))
		if err != nil {
			build = "unreadable: " + err.Error()
		} else if build == "" {
			build = "a release without snapshots"
		}
		fmt.Fprintf(w, "%s\t%s\t%.1f\t%s\n", s.Name, s.Taken.Format(time.RFC3339), float64(s.Size)/(1<<20), build)
	}
	return w.Flush()
}
