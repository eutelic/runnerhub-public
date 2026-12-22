//go:build !localtest

package dbbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
)

func backupsOf(path string) string { return filepath.Join(filepath.Dir(path), "backups") }

// start mimics startup: snapshot if this is an upgrade, migrate, record.
func start(t *testing.T, path, revision string) *Manager {
	t.Helper()
	m := newTestManager(t, path, 7)
	m.BeforeUpgrade(context.Background(), revision)
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.RecordBuild(context.Background(), revision); err != nil {
		t.Fatal(err)
	}
	m.UpgradeFinished()
	st.Close()
	m.Stopped()
	return m
}

func TestPreUpgradeSnapshotTrigger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	count := func(want int, step string) {
		t.Helper()
		if got := names(t, backupsOf(path)); len(got) != want {
			t.Fatalf("%s: snapshots = %v, want %d", step, got, want)
		}
	}
	start(t, path, "a")
	count(0, "new installation")
	start(t, path, "a")
	count(0, "ordinary restart")
	start(t, path, "b")
	count(1, "upgrade")
	start(t, path, "b")
	count(1, "restart after upgrade")
	start(t, path, "a")
	count(2, "rollback")
	start(t, path, "b")
	count(3, "same upgrade again after a rollback")
	for _, rev := range []string{"c", "d", "e"} {
		start(t, path, rev)
	}
	count(KeepUpgrade, "retention")
}

// The first release with this feature finds a database without the marker, and
// its migrations must not have run on the snapshot.
func TestPreUpgradeSnapshotPrecedesMigrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	addPool(t, st, "p1")
	st.Close()
	rawExec(t, path, "DROP INDEX idx_workers_unconfirmed_create")
	start(t, path, "a")
	got := names(t, backupsOf(path))
	if len(got) != 1 {
		t.Fatalf("snapshots = %v", got)
	}
	snap := filepath.Join(backupsOf(path), got[0])
	has := func(p string) (n int) {
		db, err := openLive(p)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if err := db.QueryRow("SELECT COUNT(*) FROM sqlite_master WHERE name='idx_workers_unconfirmed_create'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if has(path) != 1 || has(snap) != 0 {
		t.Fatalf("migrated: live=%d snapshot=%d", has(path), has(snap))
	}
}

// A migration that keeps failing restarts the control plane in a loop. Every
// restart must keep the snapshot from before the first attempt.
func TestFailedUpgradeKeepsFirstSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	var first string
	for i := range 5 {
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "b") // Never recorded.
		got := names(t, backupsOf(path))
		if len(got) != 1 {
			t.Fatalf("attempt %d: snapshots = %v", i, got)
		}
		if first == "" {
			first = got[0]
		}
		if got[0] != first {
			t.Fatalf("attempt %d replaced %s with %s", i, first, got[0])
		}
	}
}

func TestFailedPreUpgradeSnapshotDoesNotStopStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	// A file where the directory belongs fails like a full or read-only disk.
	if err := os.WriteFile(backupsOf(path), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := start(t, path, "b") // Fails the test if the store cannot open.
	if s := m.Status(); !strings.Contains(s.LastError, "pre-upgrade") {
		t.Fatalf("status = %+v", s)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	audit := &recorder{}
	m.Run(ctx, audit) // Audits the earlier failure, then stops.
	if len(audit.events) != 1 || audit.events[0].ResourceID != "pre-upgrade" {
		t.Fatalf("audit = %+v", audit.events)
	}
}

func TestDisabledTakesNoSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	m, err := New(Settings{DBPath: path, Interval: DefaultInterval, Keep: DefaultKeep})
	if err != nil {
		t.Fatal(err)
	}
	m.BeforeUpgrade(context.Background(), "b")
	m.Run(context.Background(), nil) // Returns at once.
	if _, err := os.Stat(backupsOf(path)); !os.IsNotExist(err) {
		t.Fatalf("snapshot directory: %v", err)
	}
}

func TestRevision(t *testing.T) {
	if got := Revision("v1.2.3"); got != "v1.2.3" {
		t.Fatal(got)
	}
	if got := Revision("dev"); !strings.HasPrefix(got, "dev-") || got != Revision("dev") {
		t.Fatal(got)
	}
}

// A failed attempt must only be reused by restarts of the same attempt.
func TestLaterUpgradeTakesItsOwnSnapshot(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	count := func(want int, step string) {
		t.Helper()
		if got := names(t, backupsOf(path)); len(got) != want {
			t.Fatalf("%s: snapshots = %v, want %d", step, got, want)
		}
	}
	start(t, path, "a")
	newTestManager(t, path, 7).BeforeUpgrade(ctx, "b") // Migration fails.
	start(t, path, "a")                                // Rolled back without a restore.
	newTestManager(t, path, 7).BeforeUpgrade(ctx, "b")
	count(2, "after a rollback")

	// A restore brings the old build marker back.
	if _, err := Restore(ctx, path, filepath.Join(backupsOf(path), names(t, backupsOf(path))[0])); err != nil {
		t.Fatal(err)
	}
	newTestManager(t, path, 7).BeforeUpgrade(ctx, "b")
	count(3, "after a restore")
}

// Startup must go on when the snapshot directory hangs, with nothing left
// reading the database, and must recover when the directory does.
func TestHungDirectoryDoesNotBlockStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	m := newTestManager(t, path, 7)
	ctx, expire := context.WithCancelCause(context.Background())
	hang := make(chan struct{})
	m.rename = func(from, to string) error {
		expire(context.DeadlineExceeded)
		<-hang
		return os.Rename(from, to)
	}
	m.BeforeUpgrade(ctx, "b") // Hangs the test if it waits for the directory.
	if s := m.Status(); !strings.Contains(s.LastError, "deadline") {
		t.Fatalf("status = %+v", s)
	}
	// Only possible while no other connection reads the database.
	var busy, frames, moved int
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow("PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &frames, &moved); err != nil || busy != 0 {
		t.Fatalf("busy=%d err=%v", busy, err)
	}
	if _, err := m.snapshot(context.Background(), kindScheduled); err == nil || !strings.Contains(err.Error(), "still being written") {
		t.Fatalf("err = %v", err)
	}
	close(hang)
	waitForSnapshot(t, path)()
	if _, err = m.snapshot(context.Background(), kindScheduled); err != nil {
		t.Fatalf("after the directory recovered: %v", err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".runnerhub-*.partial")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// The upgraded database gets a snapshot soon, whatever the schedule says.
func TestScheduleAfterFailedPreUpgradeSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	snapshotOf(t, path)
	m := newTestManager(t, path, 7)
	if wait := m.firstWait(context.Background(), nil); wait < 23*time.Hour {
		t.Fatalf("ordinary restart waits %s", wait)
	}
	m.free = func(string) (uint64, bool, error) { return 0, true, nil }
	m.BeforeUpgrade(context.Background(), "b")
	if wait := m.firstWait(context.Background(), &recorder{}); wait != startDelay {
		t.Fatalf("waits %s", wait)
	}
}

// A release without the build marker used the database in between, so the same
// build is upgrading different data than last time.
func TestSnapshotAfterOlderReleaseUsedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	start(t, path, "b")
	start(t, path, "b")
	if got := names(t, backupsOf(path)); len(got) != 1 {
		t.Fatalf("snapshots = %v", got)
	}
	st := openTestStore(t, path)
	addPool(t, st, "legacy")
	st.Close()
	for range 3 { // Starts that fail must keep the first one.
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "b")
		got := names(t, backupsOf(path))
		if len(got) != 2 {
			t.Fatalf("snapshots = %v", got)
		}
	}
	start(t, path, "b")
	start(t, path, "b")
	got := names(t, backupsOf(path))
	if len(got) != 2 {
		t.Fatalf("snapshots = %v", got)
	}
	expectOnly(t, filepath.Join(backupsOf(path), got[0]), "legacy")
}

// Startup has moved on, so an abandoned snapshot may still appear, complete,
// but must not remove any or touch the database.
func TestLateSnapshotRemovesNothing(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	m := newTestManager(t, path, 7)
	for _, kind := range []string{kindUpgrade, kindRetry, kindRetry} { // As many as are kept.
		if _, err := m.snapshot(ctx, kind); err != nil {
			t.Fatal(err)
		}
	}
	before := names(t, m.settings.Dir)
	hang := make(chan struct{})
	limited, expire := context.WithCancelCause(ctx)
	m.rename = func(from, to string) error {
		expire(context.DeadlineExceeded)
		<-hang
		return os.Rename(from, to)
	}
	m.BeforeUpgrade(limited, "b")
	rawExec(t, path, "INSERT INTO pools VALUES('migrated','{}','')")
	live, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	close(hang)
	waitForSnapshot(t, path)()
	after := names(t, m.settings.Dir)
	if len(after) != len(before)+1 {
		t.Fatalf("before %v, after %v", before, after)
	}
	if ids := poolIDs(t, filepath.Join(m.settings.Dir, after[0])); len(ids) != 0 {
		t.Fatalf("the late snapshot has %v", ids)
	}
	if now, err := os.ReadFile(path); err != nil || string(now) != string(live) {
		t.Fatalf("the database changed: %v", err)
	}
	m.rename = os.Rename
	if _, err := m.snapshot(ctx, kindRetry); err != nil {
		t.Fatal(err)
	}
	if got := names(t, m.settings.Dir); len(got) != len(before) {
		t.Fatalf("the next snapshot left %v", got)
	}
}

func TestRetentionFailureBeforeUpgradeIsAudited(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	m := newTestManager(t, path, 7)
	if _, err := m.snapshot(ctx, kindScheduled); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{kindUpgrade, kindRetry, kindRetry} { // As many as are kept.
		if _, err := m.snapshot(ctx, kind); err != nil {
			t.Fatal(err)
		}
	}
	m.remove = func(string) error { return errors.New("read-only file system") }
	m.BeforeUpgrade(ctx, "b")
	if s := m.Status(); s.LastSuccess.IsZero() || !strings.Contains(s.LastError, "retention: read-only") {
		t.Fatalf("status = %+v", s)
	}
	audit := &recorder{}
	if wait := m.firstWait(ctx, audit); wait < 23*time.Hour {
		t.Errorf("the snapshot was good, but the next is due in %s", wait)
	}
	if len(audit.events) != 1 || audit.events[0].ResourceID != "retention" {
		t.Fatalf("audit = %+v", audit.events)
	}
}

func TestSlowFreeSpaceCallKeepsTimeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	for name, fast := range map[string]int32{"before the copy": 0, "during the copy": 1} {
		m := newTestManager(t, path, 7)
		ctx, expire := context.WithCancelCause(context.Background())
		hang := make(chan struct{})
		var calls atomic.Int32
		m.free = func(string) (uint64, bool, error) {
			if calls.Add(1) > fast {
				expire(context.DeadlineExceeded)
				<-hang
			}
			return 1 << 40, true, nil
		}
		done := make(chan struct{})
		go func() { defer close(done); m.BeforeUpgrade(ctx, "b") }()
		select {
		case <-done:
		case <-time.After(30 * time.Second):
			t.Errorf("%s: startup is still waiting", name)
		}
		close(hang)
		<-done
		if s := m.Status(); !strings.Contains(s.LastError, "deadline") {
			t.Errorf("%s: status = %+v", name, s)
		}
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".runnerhub-*.partial")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

func TestUpgradeSnapshotHasTimeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	old := upgradeTimeout
	upgradeTimeout = 200 * time.Millisecond
	t.Cleanup(func() { upgradeTimeout = old })
	m := newTestManager(t, path, 7)
	hang := make(chan struct{})
	defer close(hang)
	m.free = func(string) (uint64, bool, error) { <-hang; return 0, false, nil }
	m.BeforeUpgrade(context.Background(), "b") // Hangs the test without a limit.
	if s := m.Status(); !strings.Contains(s.LastError, "pre-upgrade") {
		t.Fatalf("status = %+v", s)
	}
}

// An installation from before snapshots fails its first upgrade, goes back to
// the old release and upgrades again. The database changed in between, so it
// needs a new snapshot, but the one from before the first attempt must stay.
func TestRetriedUpgradeAfterDatabaseChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	add := func(id string) {
		st := openTestStore(t, path)
		addPool(t, st, id)
		st.Close()
	}
	attempt := func() []string {
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "new")
		return names(t, backupsOf(path))
	}
	add("pool0")
	first := attempt()[0]
	if got := attempt(); len(got) != 1 {
		t.Fatalf("an unchanged database got another snapshot: %v", got)
	}
	for i := range KeepUpgrade + 2 {
		add(fmt.Sprintf("pool%d", i+1))
		got := attempt()
		if ids := poolIDs(t, filepath.Join(backupsOf(path), got[0])); len(ids) != i+2 {
			t.Fatalf("retry %d: the newest snapshot has %v", i, ids)
		}
		if len(got) > 1+keepRetry || !slices.Contains(got, first) {
			t.Fatalf("retry %d: kept %v, want %s among them", i, got, first)
		}
	}
	expectOnly(t, filepath.Join(backupsOf(path), first), "pool0")
	// Once the upgrade is done, the first snapshot expires like any other.
	start(t, path, "new")
	for _, rev := range []string{"a", "b", "c"} {
		start(t, path, rev)
	}
	if got := names(t, backupsOf(path)); len(got) > KeepUpgrade+keepRetry || slices.Contains(got, first) {
		t.Fatalf("after the upgrade: %v", got)
	}
}

func TestDamagedSnapshotIsNotReused(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	for name, damage := range map[string]func(string) error{
		"empty":   func(p string) error { return os.Truncate(p, 0) },
		"cut":     func(p string) error { return os.Truncate(p, 8192) },
		"missing": os.Remove,
	} {
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "b")
		damaged := filepath.Join(backupsOf(path), names(t, backupsOf(path))[0])
		if err := damage(damaged); err != nil {
			t.Fatal(err)
		}
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "b")
		latest := filepath.Join(backupsOf(path), names(t, backupsOf(path))[0])
		if latest == damaged {
			t.Errorf("%s: reused", name)
		} else if err := verify(context.Background(), latest); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Startup may give up on a slow directory. Whoever still reads it must then
// not remove anything.
func TestSlowDirectoryReadKeepsTimeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	stale := filepath.Join(filepath.Dir(path), ".runnerhub-20200101T000000.000Z.partial")
	if err := os.WriteFile(stale, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTestManager(t, path, 7)
	ctx, expire := context.WithCancelCause(context.Background())
	hang, read := make(chan struct{}), make(chan struct{})
	m.readDir = func(dir string) ([]os.DirEntry, error) {
		defer close(read)
		expire(context.DeadlineExceeded)
		<-hang
		return os.ReadDir(dir)
	}
	done := make(chan struct{})
	go func() { defer close(done); m.BeforeUpgrade(ctx, "b") }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("startup is still waiting")
	}
	close(hang)
	<-done
	<-read
	waitForSnapshot(t, path)()
	if _, err := os.Stat(stale); err != nil {
		t.Errorf("removed after the time limit: %v", err)
	}
	if s := m.Status(); !strings.Contains(s.LastError, "deadline") {
		t.Errorf("status = %+v", s)
	}
	m.readDir = os.ReadDir
	if _, err := m.snapshot(context.Background(), kindScheduled); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("not removed by the next snapshot: %v", err)
	}
}

// The upgrade went ahead without a new snapshot and then failed. The older
// snapshot must not pass for one of the database as it is now.
func TestFailedSnapshotDoesNotReviveStaleOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path).Close()
	newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "new")
	first := names(t, backupsOf(path))[0]
	st := openTestStore(t, path)
	addPool(t, st, "legacy")
	st.Close()
	m := newTestManager(t, path, 7)
	m.free = func(string) (uint64, bool, error) { return 0, true, nil }
	m.BeforeUpgrade(context.Background(), "new")
	m.Stopped()
	newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "new")
	got := names(t, backupsOf(path))
	if len(got) != 2 || got[1] != first {
		t.Fatalf("snapshots = %v", got)
	}
	expectOnly(t, filepath.Join(backupsOf(path), got[0]), "legacy")
}

// Attempts are killed while they migrate, and nothing could be recorded beside
// the database. The snapshot from before the first one must still be kept.
func TestFirstSnapshotIsKeptWithoutRecord(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	start(t, path, "b")
	st := openTestStore(t, path)
	addPool(t, st, "legacy") // An older release was used in between.
	st.Close()
	start(t, path, "b")
	start(t, path, "b")
	earlier := names(t, backupsOf(path))
	if len(earlier) != 2 {
		t.Fatalf("snapshots = %v", earlier)
	}
	if err := os.MkdirAll(filepath.Join(path+".last-run.tmp", "in the way"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := removeIfExists(path + ".last-run"); err != nil {
		t.Fatal(err)
	}
	var first string
	for i := range KeepUpgrade + 2 {
		newTestManager(t, path, 7).BeforeUpgrade(context.Background(), "c")
		got := names(t, backupsOf(path))
		if first == "" {
			first = got[0]
		}
		if len(got) > KeepUpgrade+keepRetry || !slices.Contains(got, first) {
			t.Fatalf("attempt %d: kept %v, want %s among them", i, got, first)
		}
		rawExec(t, path, fmt.Sprintf("CREATE TABLE migrated%d(x)", i))
	}
}

// The time limit may end just after the snapshot was saved. Nothing may then
// write the record later, over one from Stopped or after UpgradeFinished.
func TestRecordIsNeverWrittenLate(t *testing.T) {
	for range 5 {
		path := filepath.Join(t.TempDir(), "runnerhub.db")
		openTestStore(t, path).Close()
		m := newTestManager(t, path, 7)
		ctx, expire := context.WithCancel(context.Background())
		m.now = func() time.Time { // First called with a published snapshot when that is done.
			if len(names(t, backupsOf(path))) != 0 {
				expire()
			}
			return time.Now()
		}
		m.BeforeUpgrade(ctx, "new")
		if ctx.Err() == nil || m.Status().LastError != "" {
			t.Fatalf("status = %+v", m.Status())
		}
		if _, err := os.Stat(path + ".last-run"); err != nil {
			t.Fatalf("not written when BeforeUpgrade returned: %v", err)
		}
		expire()
	}
}

// Nothing may depend on the clock: here it was ahead during two earlier
// upgrades, and is set back again before this one is killed repeatedly.
func TestFirstSnapshotSurvivesClockChange(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	at := func(year int) *Manager {
		m := newTestManager(t, path, 7)
		m.now = func() time.Time { return time.Now().AddDate(year, 0, 0) }
		return m
	}
	openTestStore(t, path).Close()
	for i := range 4 {
		m := at(10 + i)
		rev := fmt.Sprint("ahead", i)
		m.BeforeUpgrade(context.Background(), rev)
		rawExec(t, path, fmt.Sprintf(`CREATE TABLE IF NOT EXISTS control_plane_build(id INTEGER PRIMARY KEY CHECK(id=1), revision TEXT NOT NULL, recorded_at TEXT NOT NULL);
 INSERT OR REPLACE INTO control_plane_build VALUES(1,'%s','%s')`, rev, m.now().UTC().Format(time.RFC3339Nano)))
		m.UpgradeFinished()
	}
	before := names(t, backupsOf(path))
	var first string
	for i, year := range []int{0, 0, -1, 20, -2, 0, 0} {
		at(year).BeforeUpgrade(context.Background(), "new")
		got := names(t, backupsOf(path))
		if first == "" {
			for _, name := range got {
				if !slices.Contains(before, name) {
					first = name
				}
			}
		}
		if first == "" || !slices.Contains(got, first) || len(got) > KeepUpgrade+keepRetry {
			t.Fatalf("attempt %d: kept %v, want %q among them", i, got, first)
		}
		rawExec(t, path, fmt.Sprintf("CREATE TABLE migrated%d(x)", i))
	}
}

func TestSlowWALCheckKeepsTimeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	start(t, path, "a")
	m := newTestManager(t, path, 7)
	ctx, expire := context.WithCancelCause(context.Background())
	hang := make(chan struct{})
	var calls atomic.Int32
	m.size = func(p string) int64 {
		if calls.Add(1) > 1 { // The first one sets the limit.
			expire(context.DeadlineExceeded)
			<-hang
		}
		return fileSize(p)
	}
	done := make(chan struct{})
	go func() { defer close(done); m.BeforeUpgrade(ctx, "b") }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Error("startup is still waiting")
	}
	close(hang)
	<-done
	if s := m.Status(); !strings.Contains(s.LastError, "deadline") {
		t.Errorf("status = %+v", s)
	}
}

// Marking the database for its upgrade must not claim that a release with
// snapshots ran it, and a restore must keep that much of the marker.
func TestIdentityKeepsRevision(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path).Close()
	m := newTestManager(t, path, 7)
	m.BeforeUpgrade(ctx, "a")
	unmarked := filepath.Join(backupsOf(path), names(t, backupsOf(path))[0])
	b, err := buildIn(ctx, unmarked)
	if err != nil || b.revision != "" || b.recordedAt == "" {
		t.Fatalf("%+v, %v", b, err)
	}
	start(t, path, "a")
	marked := snapshotOf(t, path)
	for source, want := range map[string]string{unmarked: "", marked: "a"} {
		if _, err := Restore(ctx, path, source); err != nil {
			t.Fatal(err)
		}
		if b, err := buildIn(ctx, path); err != nil || b.revision != want || b.recordedAt != "" {
			t.Errorf("restored %s: %+v, %v", source, b, err)
		}
	}
	// If the database cannot be marked, no snapshot counts as one of it.
	db, err := openURI(unmarked, "mode=rw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("DROP TABLE control_plane_build"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	if kind, err := m.upgradeKind(ctx, build{initialized: true}); err != nil || kind != kindUpgrade {
		t.Errorf("kind %s, %v", kind, err)
	}
}
