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
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func openTestStore(t *testing.T, path string) *store.SQLite {
	t.Helper()
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func newTestManager(t *testing.T, dbPath string, keep int) *Manager {
	t.Helper()
	m, err := New(Settings{Enabled: true, DBPath: dbPath, Interval: DefaultInterval, Keep: keep})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func addPool(t *testing.T, st *store.SQLite, id string) {
	t.Helper()
	if err := st.UpsertPool(context.Background(), core.RunnerPool{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
}

func poolIDs(t *testing.T, path string) []string {
	t.Helper()
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	pools, err := st.ListPools(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, p := range pools {
		ids = append(ids, p.ID)
	}
	slices.Sort(ids)
	return ids
}

func names(t *testing.T, dir string) []string {
	t.Helper()
	snapshots, err := List(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range snapshots {
		out = append(out, s.Name)
	}
	return out
}

func TestSettingsValidation(t *testing.T) {
	db := filepath.Join(t.TempDir(), "data", "runnerhub.db")
	valid := Settings{Enabled: true, DBPath: db, Interval: DefaultInterval, Keep: DefaultKeep}
	for name, change := range map[string]func(*Settings){
		"relative directory":   func(s *Settings) { s.Dir = "backups" },
		"database directory":   func(s *Settings) { s.Dir = filepath.Dir(db) },
		"parent of database":   func(s *Settings) { s.Dir = filepath.Dir(filepath.Dir(db)) },
		"unclean path":         func(s *Settings) { s.Dir = filepath.Dir(db) + "/." },
		"filesystem root":      func(s *Settings) { s.Dir = "/" },
		"interval too short":   func(s *Settings) { s.Interval = time.Minute },
		"interval too long":    func(s *Settings) { s.Interval = 365 * 24 * time.Hour },
		"no snapshots kept":    func(s *Settings) { s.Keep = 0 },
		"too many snapshots":   func(s *Settings) { s.Keep = maxKeep + 1 },
		"invalid but disabled": func(s *Settings) { s.Enabled, s.Keep = false, -1 },
	} {
		s := valid
		change(&s)
		if _, err := New(s); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if m, err := New(valid); err != nil || filepath.Base(m.settings.Dir) != "backups" {
		t.Fatalf("default directory: %v", err)
	}
	if m, err := New(Settings{Enabled: true, DBPath: ":memory:"}); err != nil || m.Status().Enabled {
		t.Fatalf("in-memory database: %v", err)
	}
}

// Writers use the store's only connection throughout. The snapshot must be one
// point in time, and must not hold up those writes the way heartbeats would be.
func TestSnapshotUnderConcurrentWrites(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	path := filepath.Join(dir, "runnerhub.db")
	st := openTestStore(t, path)
	filler := strings.Repeat("x", 40960)
	for i := range 500 { // About 20 MiB, so the copy takes a while.
		w := core.Worker{ID: fmt.Sprintf("w%05d", i), State: core.WorkerDeleted, FailureReason: filler}
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	// Each write commits the same sequence to a pool and then a host, so a
	// consistent copy has pool == host or pool == host+1, and nothing else.
	var seq atomic.Int64
	var slowest time.Duration
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		for i := int64(1); ; i++ {
			select {
			case <-stop:
				done <- nil
				return
			default:
			}
			start := time.Now()
			err := st.UpsertPool(ctx, core.RunnerPool{ID: "p", Name: fmt.Sprint(i)})
			if err == nil {
				err = st.UpsertHost(ctx, core.Host{ID: "h", Name: fmt.Sprint(i), State: core.HostOnline})
			}
			if err != nil {
				done <- err
				return
			}
			slowest = max(slowest, time.Since(start))
			seq.Store(i)
		}
	}()
	for seq.Load() < 10 {
		time.Sleep(time.Millisecond)
	}
	m := newTestManager(t, path, 7)
	before, start := seq.Load(), time.Now()
	snap, err := m.snapshot(ctx, kindScheduled)
	took, after := time.Since(start), seq.Load()
	close(stop)
	if writeErr := <-done; writeErr != nil {
		t.Fatalf("concurrent write failed: %v", writeErr)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("snapshot took %s; %d writes meanwhile, slowest %s", took, after-before, slowest)
	if after-before < 5 {
		t.Fatalf("only %d writes completed during the snapshot", after-before)
	}
	if slowest > 10*time.Second { // Generous, because CI disks can stall.
		t.Fatalf("a write waited %s", slowest)
	}

	copied := openTestStore(t, snap)
	pool, err := copied.GetPool(ctx, "p")
	if err != nil {
		t.Fatal(err)
	}
	host, err := copied.GetHost(ctx, "h")
	if err != nil {
		t.Fatal(err)
	}
	var p, h int64
	fmt.Sscan(pool.Name, &p)
	fmt.Sscan(host.Name, &h)
	if (p != h && p != h+1) || p < before || p > after+1 {
		t.Fatalf("snapshot is not one point in time: pool %d, host %d, range %d..%d", p, h, before, after)
	}
	if workers, err := copied.ListWorkers(ctx); err != nil || len(workers) != 500 {
		t.Fatalf("workers=%d err=%v", len(workers), err)
	}
	if s := m.Status(); s.LastSuccess.IsZero() || s.LastError != "" {
		t.Fatalf("status = %+v", s)
	}
}

func TestSnapshotIsPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner hub#1%41.db") // Must survive the URI.
	openTestStore(t, path)
	m := newTestManager(t, path, 7)
	snap, err := m.snapshot(context.Background(), kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	for p, want := range map[string]os.FileMode{snap: 0o600, m.settings.Dir: 0o700} {
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != want {
			t.Errorf("%s: mode %v, err %v", p, info.Mode().Perm(), err)
		}
	}
}

// A directory configured by mistake belongs to something else.
func TestExistingDirectoryIsNeverChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path)
	m := newTestManager(t, path, 7)
	dir := m.settings.Dir
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil { // Test the unsafe mode even with a restrictive umask.
		t.Fatal(err)
	}
	if _, err := m.snapshot(context.Background(), kindScheduled); err == nil || !strings.Contains(err.Error(), "0700") {
		t.Fatalf("err = %v", err)
	}
	if info, err := os.Stat(dir); err != nil || info.Mode().Perm() != 0o755 {
		t.Fatalf("mode changed: %v %v", info.Mode(), err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	stale, foreign := ".runnerhub-20200101T000000.000Z.partial", []string{".runnerhub-snapshot.tmp", ".runnerhub-20200102T000000.000Z.partial"}
	impossible := ".runnerhub-20261399T999999.999Z.partial" // Not a date, so not ours.
	for _, d := range []string{dir, filepath.Dir(path)} {
		for _, f := range []string{stale, impossible} {
			if err := os.WriteFile(filepath.Join(d, f), []byte("x"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range foreign {
			if err := os.Mkdir(filepath.Join(d, f), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	m.rename = separateFilesystem
	if _, err := m.snapshot(context.Background(), kindScheduled); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{dir, filepath.Dir(path)} {
		if _, err := os.Lstat(filepath.Join(d, stale)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("an interrupted copy was not reclaimed in %s", d)
		}
		for _, f := range append(foreign, impossible) {
			if _, err := os.Lstat(filepath.Join(d, f)); err != nil {
				t.Errorf("removed %s/%s", d, f)
			}
		}
	}
}

func separateFilesystem(from, to string) error {
	return &os.LinkError{Op: "rename", Old: from, New: to, Err: syscall.EXDEV}
}

// The snapshot directory only gets data as fast as 600 commits complete. If
// the live database were still being read meanwhile, its WAL would hold them
// all, about 24 MiB.
func TestSlowDirectoryDoesNotGrowTheWAL(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	m := newTestManager(t, path, 7)
	m.rename = separateFilesystem
	filler := strings.Repeat("x", 40960)
	commits, walMax := 0, int64(0)
	var once sync.Once
	m.throttle = func() {
		once.Do(func() {
			for ; commits < 600; commits++ {
				if err := st.UpsertWorker(ctx, core.Worker{ID: fmt.Sprint(commits % 50), FailureReason: filler}); err != nil {
					t.Error(err)
					return
				}
				walMax = max(walMax, fileSize(path+"-wal"))
			}
		})
	}
	snap, err := m.snapshot(ctx, kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d commits, WAL at most %d KiB", commits, walMax>>10)
	if commits != 600 || walMax > 8<<20 {
		t.Fatalf("WAL grew to %d MiB over %d commits", walMax>>20, commits)
	}
	if err := verify(ctx, snap); err != nil {
		t.Fatal(err)
	}
}

// However fast the copy is, the limits are checked before it is published.
func TestCopyStopsBeforeFillingTheLiveVolume(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path).Close()
	for want, prepare := range map[string]func(*Manager){
		"WAL grew": func(m *Manager) { m.walLimit = -1 << 30 },
		"not enough free space": func(m *Manager) {
			var calls atomic.Int32
			m.free = func(string) (uint64, bool, error) {
				if calls.Add(1) == 1 {
					return 1 << 40, true, nil
				}
				return 1 << 20, true, nil
			}
		},
	} {
		for range 20 {
			m := newTestManager(t, path, 7)
			prepare(m)
			if _, err := m.snapshot(ctx, kindScheduled); err == nil || !strings.Contains(err.Error(), want) {
				t.Fatalf("want %q, got %v", want, err)
			}
		}
	}
	if left := names(t, backupsOf(path)); len(left) != 0 {
		t.Errorf("published %v", left)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".runnerhub-*.partial")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
}

// Space can also run out only during the copy, which then has to be stopped.
func TestWatchStopsRunningCopy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path)
	m := newTestManager(t, path, 7)
	var calls atomic.Int32
	m.free = func(string) (uint64, bool, error) {
		if calls.Add(1) < 3 {
			return 1 << 40, true, nil
		}
		return 1 << 20, true, nil
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	go watch(ctx, cancel, m.liveLimits())
	select {
	case <-ctx.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("not stopped")
	}
	if err := context.Cause(ctx); !strings.Contains(err.Error(), "not enough free space") {
		t.Fatal(err)
	}
}

func TestSnapshotToAnotherFilesystem(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	for i := range 100 { // About 4 MiB, so the copy takes several steps.
		if err := st.UpsertWorker(ctx, core.Worker{ID: fmt.Sprint(i), FailureReason: strings.Repeat("x", 40960)}); err != nil {
			t.Fatal(err)
		}
	}
	addPool(t, st, "p1")
	dir := secondFilesystem(t)
	m := newTestManager(t, path, 7)
	m.settings.Dir = dir
	// Containers get a /dev/shm of 64 MiB, which is less than the reserve. The
	// copy itself needs only about 4 MiB.
	m.free = func(string) (uint64, bool, error) { return 1 << 40, true, nil }
	crossed, steps := false, 0
	m.rename = func(from, to string) error {
		err := os.Rename(from, to)
		crossed = errors.Is(err, syscall.EXDEV)
		return err
	}
	m.throttle = func() {
		steps++
		if got := names(t, dir); len(got) != 0 {
			t.Errorf("listed before it was complete: %v", got)
		}
	}
	snap, err := m.snapshot(ctx, kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	if !crossed {
		t.Fatal("the snapshot was not copied across filesystems")
	}
	if steps < 3 {
		t.Fatalf("copied in %d steps", steps)
	}
	if err := verify(ctx, snap); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != filepath.Base(snap) {
		t.Fatalf("directory has %v, %v", entries, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".runnerhub-*.partial")); len(left) != 0 {
		t.Errorf("left %v", left)
	}
	expectOnly(t, snap, "p1")
	// A copy that is cut short must leave nothing behind.
	stopped, cancel := context.WithCancel(ctx)
	defer cancel()
	m.throttle = cancel
	if _, err := m.snapshot(stopped, kindScheduled); err == nil {
		t.Fatal("a stopped copy was published")
	}
	release := waitForSnapshot(t, path)
	defer release()
	if entries, _ := os.ReadDir(dir); len(entries) != 1 {
		t.Fatalf("directory has %v", entries)
	}
}

// secondFilesystem returns a private directory that a file in t.TempDir()
// cannot be renamed into. It skips the test only if there is none.
func secondFilesystem(t *testing.T) string {
	t.Helper()
	const shm = "/dev/shm"
	if _, err := os.Stat(shm); errors.Is(err, os.ErrNotExist) {
		t.Skipf("needs a second filesystem, but %s does not exist", shm)
	}
	dir, err := os.MkdirTemp(shm, "runnerhub-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	probe := filepath.Join(t.TempDir(), "probe")
	if err := os.WriteFile(probe, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(dir, "probe")
	if err := os.Rename(probe, moved); err == nil {
		_ = os.Remove(moved)
		t.Skipf("needs a second filesystem, but %s is on the same one as the temporary directory", shm)
	} else if !errors.Is(err, syscall.EXDEV) {
		t.Fatal(err)
	}
	return dir
}

func expectOnly(t *testing.T, path, want string) {
	t.Helper()
	if got := poolIDs(t, path); !slices.Equal(got, []string{want}) {
		t.Fatalf("pools = %v", got)
	}
}

// waitForSnapshot waits until no snapshot, not even an abandoned one, is
// being written.
func waitForSnapshot(t *testing.T, path string) (release func()) {
	t.Helper()
	for range 3000 {
		if release, err := lockFile(path+".snapshot-lock", true); err == nil {
			return release
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the snapshot never ended")
	return nil
}

func TestRetentionFailureIsReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path)
	m := newTestManager(t, path, 1)
	if _, err := m.snapshot(context.Background(), kindScheduled); err != nil {
		t.Fatal(err)
	}
	m.remove = func(string) error { return errors.New("read-only file system") }
	audit := &recorder{}
	if err := m.scheduled(context.Background(), audit); err == nil {
		t.Fatal("no error")
	}
	if len(audit.events) != 1 || audit.events[0].ResourceID != "retention" {
		t.Fatalf("audit = %+v", audit.events)
	}
	if got := names(t, m.settings.Dir); len(got) != 2 {
		t.Fatalf("snapshots = %v", got)
	}
	if s := m.Status(); s.LastSuccess.IsZero() || !strings.Contains(s.LastError, "read-only") {
		t.Fatalf("status = %+v", s)
	}
}

func TestRetentionOnlyRemovesSnapshots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path)
	m := newTestManager(t, path, 2)
	dir := m.settings.Dir
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	keep := []string{
		"runnerhub.db", "owner.json", "notes.txt",
		"runnerhub-20200101T000000.000Z-scheduled.db.bak",
		"my-runnerhub-20200101T000000.000Z-scheduled.db",
		"runnerhub-20200101T000000.000Z-manual.db",
		"runnerhub-20200101-scheduled.db",
		"runnerhub-20209999T000000.000Z-scheduled.db", // Not a date.
		"runnerhub-20200101T000000Z-scheduled.db",
		"runnerhub-20200101T000000.000Z-scheduled.db-wal",
	}
	expire := []string{
		"runnerhub-20200101T000000.000Z-scheduled.db", "runnerhub-20200102T000000.000Z-scheduled.db", "runnerhub-20200103T000000.000Z-scheduled.db",
	}
	upgrades := []string{
		"runnerhub-20200101T000000.000Z-upgrade.db", "runnerhub-20200102T000000.000Z-upgrade.db",
	}
	for _, n := range slices.Concat(keep, expire, upgrades) {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Matching names that are not regular files.
	if err := os.Mkdir(filepath.Join(dir, "runnerhub-20190101T000000.000Z-scheduled.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(dir, "runnerhub-20190102T000000.000Z-scheduled.db")); err != nil {
		t.Fatal(err)
	}
	keep = append(keep, "runnerhub-20190101T000000.000Z-scheduled.db", "runnerhub-20190102T000000.000Z-scheduled.db")

	snap, err := m.snapshot(context.Background(), kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	keep = append(append(keep, upgrades...), filepath.Base(snap), expire[2])
	for _, n := range keep {
		if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
			t.Errorf("retention removed %s", n)
		}
	}
	for _, n := range expire[:2] {
		if _, err := os.Lstat(filepath.Join(dir, n)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("retention kept %s", n)
		}
	}
}

// A snapshot dated in the future by a wrong clock must neither evict the new
// one nor stop the schedule.
func TestFutureSnapshot(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path)
	m := newTestManager(t, path, 1)
	if err := os.Mkdir(m.settings.Dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(m.settings.Dir, "runnerhub-29990101T000000.000Z-scheduled.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if wait := m.firstWait(context.Background(), nil); wait != startDelay {
		t.Fatalf("a future snapshot postponed the schedule by %s", wait)
	}
	snap, err := m.snapshot(context.Background(), kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	if got := names(t, m.settings.Dir); len(got) != 1 || got[0] != filepath.Base(snap) {
		t.Fatalf("snapshots = %v", got)
	}
	if due := m.firstWait(context.Background(), nil); due < 23*time.Hour || due > 24*time.Hour {
		t.Fatalf("next snapshot due in %s", due)
	}
}

type recorder struct{ events []core.AuditEvent }

func (r *recorder) AppendAudit(_ context.Context, e core.AuditEvent) error {
	r.events = append(r.events, e)
	return nil
}

func TestFailedSnapshotKeepsOldOnesAndIsReported(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	openTestStore(t, path)
	m := newTestManager(t, path, 1)
	first, err := m.snapshot(context.Background(), kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	m.free = func(string) (uint64, bool, error) { return 1 << 20, true, nil }
	audit := &recorder{}
	if err := m.scheduled(context.Background(), audit); err == nil || !strings.Contains(err.Error(), "not enough free space") {
		t.Fatalf("err = %v", err)
	}
	if got := names(t, m.settings.Dir); len(got) != 1 || got[0] != filepath.Base(first) {
		t.Fatalf("snapshots = %v", got)
	}
	s := m.Status()
	if s.LastError == "" || s.LastErrorAt.IsZero() || s.LastSuccess.IsZero() {
		t.Fatalf("status = %+v", s)
	}
	if len(audit.events) != 1 || audit.events[0].Result != "error" || audit.events[0].Action != "database_snapshot" {
		t.Fatalf("audit = %+v", audit.events)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	if _ = m.scheduled(canceled, audit); len(audit.events) != 1 {
		t.Fatal("shutdown was reported as a failed backup")
	}
}

// A damaged database must not be published as a good snapshot.
func TestSnapshotOfCorruptDatabaseFails(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	st := openTestStore(t, path)
	addPool(t, st, "p1")
	st.Close()
	corrupt(t, path)
	m := newTestManager(t, path, 7)
	if _, err := m.snapshot(context.Background(), kindScheduled); err == nil {
		t.Fatal("snapshot of a corrupt database succeeded")
	}
	if got := names(t, m.settings.Dir); len(got) != 0 {
		t.Fatalf("published %v", got)
	}
}

// corrupt overwrites every page after the first.
func corrupt(t *testing.T, path string) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := 4096; i < len(raw); i++ {
		raw[i] = 0xA5
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func rawExec(t *testing.T, path, query string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

func snapshotOf(t *testing.T, path string) string {
	t.Helper()
	snap, err := newTestManager(t, path, 7).snapshot(context.Background(), kindScheduled)
	if err != nil {
		t.Fatal(err)
	}
	return snap
}
