package dbbackup

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"slices"
	"time"

	"github.com/eutelic/runnerhub/migrations"
)

// Startup waits for the pre-upgrade snapshot, so this must end before the
// container health check gives up on the control plane.
var upgradeTimeout = 90 * time.Second

// lastRun is what the control plane keeps beside the database, not in it:
// a restore brings back old content, and releases without this package change
// the database but not its build marker.
type lastRun struct {
	// Database is the fingerprint of the files as the control plane left them.
	Database string `json:"database"`
	// Snapshot is the name of the latest snapshot of an unfinished upgrade.
	Snapshot string `json:"snapshot,omitempty"`
}

func lastRunPath(db string) string { return db + ".last-run" }

// fingerprint tells whether the database was written to or replaced, from the
// size and modification time of its files. Tools that preserve times give a
// replacement its own, so only setting the old time on purpose hides one. The
// content is not read: closing a file drops the locks SQLite has on it in this
// process. A killed process may leave its writes only in the WAL, and an empty
// WAL means the same as none.
func fingerprint(db string) (string, error) {
	var out string
	for _, path := range []string{db, db + "-wal"} {
		info, err := os.Stat(path)
		if path != db && (errors.Is(err, os.ErrNotExist) || (err == nil && info.Size() == 0)) {
			continue
		}
		if err != nil {
			return "", err
		}
		out += fmt.Sprintf("%d bytes, modified %d;", info.Size(), info.ModTime().UnixNano())
	}
	return out, nil
}

func removeIfExists(path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// Revision identifies the running build. Images carry a release or commit;
// local builds all say "dev", so those are told apart by their contents.
func Revision(version string) string {
	if version != "" && version != "dev" {
		return version
	}
	path, err := os.Executable()
	if err != nil {
		return "dev"
	}
	f, err := os.Open(path) // #nosec G304 -- this executable.
	if err != nil {
		return "dev"
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "dev"
	}
	return "dev-" + hex.EncodeToString(h.Sum(nil))[:12]
}

// BeforeUpgrade takes a snapshot when the database was last used by a
// different build, before that build's migrations run. Call it before opening
// the store, and UpgradeFinished once the revision is recorded in it.
//
// It returns nothing on purpose: a full disk or hung mount must not keep the
// control plane down. A failure is logged, kept in Status and audited by Run.
//
// Nothing reads the database any more when it returns. That is why some work on
// the database's own volume has no time limit beyond what SQLite itself
// observes: SQLite's reads and its copy, removing that copy after an error
// (before the lock on snapshots is released), and writing the last-run record.
// Any of these, left running, could disturb the migrations or a later start.
// If that volume hangs, RunnerHub cannot open its database either.
func (m *Manager) BeforeUpgrade(ctx context.Context, revision string) {
	if !m.settings.Enabled {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, upgradeTimeout)
	defer cancel()
	if err := m.beforeUpgrade(ctx, revision); err != nil {
		m.failUnaudited(preUpgrade, err)
		log.Printf("WARNING: continuing the upgrade to %s WITHOUT a pre-upgrade database snapshot", revision)
	}
}

// failUnaudited is fail for when the store, and so the audit log, is not open.
func (m *Manager) failUnaudited(what string, err error) {
	m.fail(what, err)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.unaudited = append(m.unaudited, what)
}

func (m *Manager) beforeUpgrade(ctx context.Context, revision string) error {
	db := m.settings.DBPath
	var last lastRun
	var recorded, exists bool
	var current string
	err := bounded(ctx, func() error {
		info, err := os.Stat(db)
		if errors.Is(err, os.ErrNotExist) || (err == nil && info.Size() == 0) {
			return nil
		}
		if err == nil {
			exists = true
			last, recorded = readLastRun(db)
			current, err = fingerprint(db)
		}
		return err
	})
	if err != nil || !exists {
		return err
	}
	live, err := openLive(db)
	if err != nil {
		return err
	}
	build, err := readBuild(ctx, live)
	if err = errors.Join(err, live.Close()); err != nil {
		return fmt.Errorf("read database: %w", err)
	}
	unchanged := last.Database == current
	// After a crash there is no record, and nothing shows a change.
	if !build.initialized || (build.revision == revision && (unchanged || !recorded)) {
		return nil
	}
	// A failing migration restarts the control plane in a loop. Those restarts
	// must keep the first snapshot: later ones would hold a half-migrated
	// database.
	if unchanged && last.Snapshot != "" {
		path := filepath.Join(m.settings.Dir, last.Snapshot)
		err := bounded(ctx, func() error { return verify(ctx, path) })
		if err == nil {
			log.Printf("retrying the upgrade to %s; its database snapshot is %s", revision, path)
			m.upgradeSnapshot = last.Snapshot
			return nil
		}
		log.Printf("WARNING: cannot reuse the database snapshot %s: %v", path, err)
	}
	if build.recordedAt == "" {
		if build, err = identify(ctx, db, build); err != nil {
			// Nothing can migrate such a database either.
			log.Printf("WARNING: could not mark the database before its upgrade: %v", err)
		}
		if current, err = fingerprint(db); err != nil {
			return err
		}
	}
	kind, err := m.upgradeKind(ctx, build)
	if err != nil {
		return err
	}
	path, err := m.snapshot(ctx, kind)
	if path == "" {
		return err
	}
	if err != nil {
		m.failUnaudited(retention, err)
	}
	log.Printf("pre-upgrade database snapshot saved to %s", path)
	m.upgradeSnapshot = filepath.Base(path)
	// Not bounded: written late, it could replace a newer record. It is as
	// quick as the database's own volume, which startup needs anyway.
	if err := writeLastRun(db, lastRun{Database: current, Snapshot: m.upgradeSnapshot}); err != nil {
		log.Printf("WARNING: could not record the upgrade attempt; a restart will take another snapshot: %v", err)
	}
	return nil
}

// identify sets b.recordedAt, in the database at path too. Older releases
// ignore the table it is in.
func identify(ctx context.Context, path string, b build) (build, error) {
	db, err := openURI(path, "mode=rw&_pragma=busy_timeout(5000)")
	if err != nil {
		return b, err
	}
	at := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err = db.ExecContext(ctx, migrations.ControlPlaneBuildUp); err == nil {
		_, err = db.ExecContext(ctx, `INSERT INTO control_plane_build(id,revision,recorded_at) VALUES(1,?,?)
 ON CONFLICT(id) DO UPDATE SET recorded_at=excluded.recorded_at`, b.revision, at)
	}
	if err = errors.Join(err, db.Close()); err == nil {
		b.recordedAt = at
	}
	return b, err
}

// upgradeKind returns kindUpgrade for the first snapshot of this upgrade, and
// kindRetry if a good one already exists.
func (m *Manager) upgradeKind(ctx context.Context, live build) (string, error) {
	kind := kindUpgrade
	if live.recordedAt == "" {
		return kind, nil
	}
	err := bounded(ctx, func() error {
		snapshots, err := List(m.settings.Dir)
		for _, s := range snapshots {
			path := filepath.Join(m.settings.Dir, s.Name)
			if s.Kind != kindUpgrade {
				continue
			}
			if b, err := buildIn(ctx, path); err == nil && b == live && verify(ctx, path) == nil {
				kind = kindRetry
				break
			}
		}
		return errors.Join(err, ctx.Err())
	})
	if err != nil {
		return "", err // Not kind, which an abandoned call may still change.
	}
	return kind, nil
}

func readLastRun(db string) (last lastRun, ok bool) {
	raw, err := os.ReadFile(lastRunPath(db))
	return last, err == nil && json.Unmarshal(raw, &last) == nil
}

func writeLastRun(db string, last lastRun) error {
	raw, err := json.Marshal(last)
	if err != nil {
		return err
	}
	path := lastRunPath(db)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, raw, 0o600); err != nil {
		return err
	}
	if err := syncPath(tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncPath(filepath.Dir(path))
}

// UpgradeFinished ends the current upgrade. Call it before anything else writes
// to the database: no snapshot matches it after that.
func (m *Manager) UpgradeFinished() {
	if m.settings.DBPath == "" {
		return
	}
	m.upgradeSnapshot = ""
	if err := removeIfExists(lastRunPath(m.settings.DBPath)); err != nil {
		log.Printf("WARNING: could not clear the finished upgrade: %v", err)
	}
}

// Stopped records the database as this control plane leaves it. Call it once
// the store is closed, also when opening it failed.
func (m *Manager) Stopped() {
	if !m.settings.Enabled {
		return
	}
	m.mu.Lock()
	missing := slices.Contains(m.unaudited, preUpgrade)
	m.mu.Unlock()
	if missing {
		// The start failed as well, or it would have been audited. The older
		// record still shows that this database needs a snapshot.
		return
	}
	left, err := fingerprint(m.settings.DBPath)
	if err == nil {
		err = writeLastRun(m.settings.DBPath, lastRun{Database: left, Snapshot: m.upgradeSnapshot})
	}
	if err != nil {
		log.Printf("WARNING: could not record how the database was left: %v", err)
	}
}
