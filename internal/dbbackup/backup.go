// Package dbbackup takes consistent snapshots of the control-plane database
// and restores them. A snapshot holds only the SQLite database: credentials
// kept in other files (owner record, browser sessions, GitHub App key) are
// deliberately never copied.
package dbbackup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	_ "modernc.org/sqlite" // Registers the separate connections used here.
)

const (
	DefaultInterval = 24 * time.Hour
	DefaultKeep     = 7
	// KeepUpgrade bounds pre-upgrade snapshots separately, so frequent deploys
	// cannot push out the scheduled history.
	KeepUpgrade = 3
	// keepRetry bounds the snapshots of an upgrade that is tried again on a
	// database that has changed. They never push out the first one.
	keepRetry = 2

	minInterval = time.Hour
	maxInterval = 30 * 24 * time.Hour
	maxKeep     = 365

	startDelay       = time.Minute
	retryDelay       = time.Hour
	scheduledTimeout = 30 * time.Minute

	// spaceReserve is always left free on the volumes a snapshot uses.
	spaceReserve = 64 << 20
	// maxWALGrowth bounds how far the live WAL may grow while a snapshot's
	// read transaction keeps SQLite from recycling it.
	maxWALGrowth = 256 << 20

	stampLayout = "20060102T150405.000Z"

	kindScheduled = "scheduled"
	kindUpgrade   = "upgrade"
	kindRetry     = "retry"

	// What failed, besides kindScheduled, in logs, Status and the audit log.
	preUpgrade = "pre-upgrade"
	retention  = "retention"
)

// These match exactly the names this package creates. Nothing else is ever
// removed, and only regular files are.
var (
	snapshotName = regexp.MustCompile(`^runnerhub-(\d{8}T\d{6}\.\d{3}Z)-(scheduled|upgrade|retry)\.db$`)
	partialName  = regexp.MustCompile(`^\.runnerhub-(\d{8}T\d{6}\.\d{3}Z)\.partial$`)
)

// parseName returns the submatches of a name that pattern matches, and the
// time in it, which must exist.
func parseName(pattern *regexp.Regexp, name string) (match []string, taken time.Time, ok bool) {
	if match = pattern.FindStringSubmatch(name); match == nil {
		return nil, taken, false
	}
	taken, err := time.Parse(stampLayout, match[1])
	return match, taken, err == nil
}

// Settings configures snapshots of the database that DBPath (the
// RUNNERHUB_DB value) names.
type Settings struct {
	Enabled  bool
	DBPath   string
	Dir      string // Empty means "backups" beside the database.
	Interval time.Duration
	Keep     int
}

// DirFor returns the snapshot directory for a RUNNERHUB_DB value and an
// optional RUNNERHUB_BACKUP_DIR.
func DirFor(dbPath, dir string) (string, error) {
	if dir != "" {
		if !filepath.IsAbs(dir) {
			return "", errors.New("RUNNERHUB_BACKUP_DIR must be an absolute path")
		}
		return filepath.Clean(dir), nil
	}
	file, err := databaseFile(dbPath)
	if err != nil || file == "" {
		return "", err
	}
	return filepath.Join(filepath.Dir(file), "backups"), nil
}

// Status is the state an operator alert needs. LastSuccess includes snapshots
// from before a restart once Run has started. LastError is cleared by the next
// snapshot that has no problem.
type Status struct {
	Enabled     bool
	LastSuccess time.Time
	LastError   string
	LastErrorAt time.Time
}

// Auditor is the part of the store that records failures.
type Auditor interface {
	AppendAudit(context.Context, core.AuditEvent) error
}

// Manager takes snapshots and applies retention.
type Manager struct {
	settings Settings
	now      func() time.Time

	// Replaced by tests to imitate slow, full and separate filesystems.
	free     func(dir string) (uint64, bool, error)
	rename   func(from, to string) error
	remove   func(path string) error
	readDir  func(dir string) ([]os.DirEntry, error)
	size     func(path string) int64
	throttle func()
	walLimit int64

	mu     sync.Mutex
	status Status
	// unaudited lists what failed before the store was open.
	unaudited []string

	// upgradeSnapshot has all the data that migrations are about to change. It
	// is empty from the moment anything else may. Only startup and shutdown use it.
	upgradeSnapshot string
}

// New validates settings. It does not touch the snapshot directory, which may
// be on a mount that hangs.
func New(s Settings) (*Manager, error) {
	file, err := databaseFile(s.DBPath)
	if err != nil {
		return nil, err
	}
	if file == "" { // Nothing on disk to back up.
		return &Manager{}, nil
	}
	if s.Dir, err = DirFor(s.DBPath, s.Dir); err != nil {
		return nil, err
	}
	s.DBPath = file
	if rel, err := filepath.Rel(s.Dir, filepath.Dir(file)); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, errors.New("RUNNERHUB_BACKUP_DIR must be a dedicated directory, not one that contains the database")
	}
	if s.Interval < minInterval || s.Interval > maxInterval {
		return nil, fmt.Errorf("RUNNERHUB_BACKUP_INTERVAL must be between %s and %s", minInterval, maxInterval)
	}
	if s.Keep < 1 || s.Keep > maxKeep {
		return nil, fmt.Errorf("RUNNERHUB_BACKUP_KEEP must be between 1 and %d", maxKeep)
	}
	return &Manager{
		settings: s, now: time.Now, status: Status{Enabled: s.Enabled},
		free: freeSpace, rename: os.Rename, remove: os.Remove, readDir: os.ReadDir, size: fileSize, throttle: func() {}, walLimit: maxWALGrowth,
	}, nil
}

// Status reports the last success and failure.
func (m *Manager) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

// Run takes scheduled snapshots until ctx ends. A failure is retried hourly.
func (m *Manager) Run(ctx context.Context, audit Auditor) {
	if !m.settings.Enabled {
		return
	}
	wait := m.firstWait(ctx, audit)
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		if err := m.scheduled(ctx, audit); err != nil {
			wait = min(retryDelay, m.settings.Interval)
		} else {
			wait = m.settings.Interval
		}
	}
}

// firstWait spaces scheduled snapshots across restarts by the newest one on
// disk. An upgrade that went ahead without its snapshot cannot take it any
// more, so it gets a scheduled one right away instead.
func (m *Manager) firstWait(ctx context.Context, audit Auditor) time.Duration {
	m.mu.Lock()
	failed := m.unaudited
	m.unaudited = nil
	m.mu.Unlock()
	for _, what := range failed {
		m.audit(ctx, audit, what)
	}
	if slices.Contains(failed, preUpgrade) {
		return startDelay
	}
	var snapshots []Snapshot
	listing, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := bounded(listing, func() (err error) {
		snapshots, err = List(m.settings.Dir)
		return err
	})
	if err != nil {
		return startDelay // The attempt itself reports what is wrong.
	}
	// A name dated in the future, left by a wrong clock, must not postpone backups.
	var last, lastScheduled time.Time
	for _, s := range slices.Backward(snapshots) {
		if s.Taken.After(m.now()) {
			continue
		}
		last = s.Taken
		if s.Kind == kindScheduled {
			lastScheduled = s.Taken
		}
	}
	m.mu.Lock()
	if last.After(m.status.LastSuccess) {
		m.status.LastSuccess = last
	}
	m.mu.Unlock()
	return max(startDelay, lastScheduled.Add(m.settings.Interval).Sub(m.now()))
}

func (m *Manager) scheduled(ctx context.Context, audit Auditor) error {
	attempt, cancel := context.WithTimeout(ctx, scheduledTimeout)
	defer cancel()
	path, err := m.snapshot(attempt, kindScheduled)
	if path == "" && ctx.Err() != nil {
		return ctx.Err() // Shutdown, not a failed backup.
	}
	if path != "" {
		log.Printf("database snapshot saved to %s", path)
	}
	if err != nil {
		what := kindScheduled
		if path != "" {
			what = retention
		}
		m.fail(what, err)
		m.audit(ctx, audit, what)
	}
	return err
}

func (m *Manager) fail(what string, err error) {
	log.Printf("ERROR: database snapshot: %s failed: %v", what, err)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.LastError = fmt.Sprintf("%s: %v", what, err)
	m.status.LastErrorAt = m.now().UTC()
}

func (m *Manager) audit(ctx context.Context, audit Auditor, what string) {
	err := audit.AppendAudit(ctx, core.AuditEvent{
		Actor: "system", Action: "database_snapshot", ResourceType: "database", ResourceID: what,
		Result: "error", SafeDetail: "database snapshot: " + what + " failed; see the control-plane log",
	})
	if err != nil {
		log.Printf("ERROR: could not record the failed database snapshot in the audit log: %v", err)
	}
}

// bounded returns when f does or when ctx ends, whichever is first. A call
// into a hung mount cannot be interrupted, so f may outlive it.
func bounded(ctx context.Context, f func() error) error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

// lockWithin is a bounded lockFile. A lock that comes too late is released.
func lockWithin(ctx context.Context, path string) (unlock func(), err error) {
	type result struct {
		unlock func()
		err    error
	}
	taken := make(chan result)
	go func() {
		unlock, err := lockFile(path, true)
		select {
		case taken <- result{unlock, err}:
		case <-ctx.Done():
			if err == nil {
				unlock()
			}
		}
	}()
	select {
	case r := <-taken:
		return r.unlock, r.err
	case <-ctx.Done():
		return nil, context.Cause(ctx)
	}
}

// snapshot copies the database and publishes the copy. It returns by the time
// ctx ends, and never leaves anything reading the database. With a path and an
// error, the snapshot is good but retention failed.
//
// The copy is first written beside the database: reading it holds back WAL
// recycling, so that must not depend on the speed of the snapshot directory.
func (m *Manager) snapshot(ctx context.Context, kind string) (string, error) {
	unlock, err := lockWithin(ctx, m.settings.DBPath+".snapshot-lock")
	if errors.Is(err, errLocked) {
		return "", errors.New("an earlier snapshot is still being written")
	}
	if err != nil {
		return "", fmt.Errorf("lock snapshots: %w", err)
	}
	staged, err := m.stage(ctx)
	if err != nil {
		unlock()
		return "", err
	}
	var path string
	var pruneErr error
	err = bounded(ctx, func() error {
		defer unlock()
		defer os.Remove(staged) // Gone already if it was renamed.
		published, prune, err := m.publish(ctx, staged, kind)
		if err == nil {
			path, pruneErr = published, prune
		}
		return err
	})
	if err != nil {
		return "", fmt.Errorf("write to %s: %w", m.settings.Dir, err)
	}
	m.mu.Lock()
	m.status.LastSuccess = m.now().UTC()
	m.status.LastError, m.status.LastErrorAt = "", time.Time{}
	m.mu.Unlock()
	return path, pruneErr
}

func (m *Manager) partial(dir string) string {
	return filepath.Join(dir, ".runnerhub-"+m.now().UTC().Format(stampLayout)+".partial")
}

// stage copies the live database to a temporary file beside it.
func (m *Manager) stage(ctx context.Context) (string, error) {
	db := m.settings.DBPath
	dir := filepath.Dir(db)
	var size int64
	var check func(context.Context) error
	err := bounded(ctx, func() error {
		size, check = fileSize(db)+fileSize(db+"-wal"), m.liveLimits()
		return m.removePartials(ctx, dir)
	})
	if err != nil {
		return "", err
	}
	if err := m.checkSpace(ctx, dir, size); err != nil {
		return "", err
	}
	watched, stop := context.WithCancelCause(ctx)
	go watch(watched, stop, check)
	tmp := m.partial(dir)
	err = vacuumInto(watched, db, tmp)
	if cause := context.Cause(watched); cause != nil {
		err = cause
	}
	stop(nil)
	if err == nil {
		err = check(ctx) // The copy may have been too fast for watch.
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", fmt.Errorf("copy database: %w", err)
	}
	return tmp, nil
}

// liveLimits returns a check that fails once a copy, starting now, endangers
// the live volume.
func (m *Manager) liveLimits() func(context.Context) error {
	wal := m.settings.DBPath + "-wal"
	limit := m.size(wal) + m.walLimit
	return func(ctx context.Context) error {
		return bounded(ctx, func() error {
			if m.size(wal) > limit {
				return fmt.Errorf("stopped because the database's WAL grew by more than %d MiB", m.walLimit>>20)
			}
			return m.checkSpace(ctx, filepath.Dir(wal), 0)
		})
	}
}

// watch cancels ctx when check fails.
func watch(ctx context.Context, cancel context.CancelCauseFunc, check func(context.Context) error) {
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := check(ctx); err != nil {
			cancel(err)
			return
		}
	}
}

// publish verifies staged and moves it into the snapshot directory. If ctx ends
// during the move, a complete snapshot may still appear, but nothing is removed.
func (m *Manager) publish(ctx context.Context, staged, kind string) (path string, pruneErr, err error) {
	dir := m.settings.Dir
	if err := prepareDir(dir); err != nil {
		return "", nil, err
	}
	if err := verify(ctx, staged); err != nil {
		return "", nil, fmt.Errorf("verify new snapshot: %w", err)
	}
	if err := syncPath(staged); err != nil {
		return "", nil, err
	}
	final := filepath.Join(dir, "runnerhub-"+m.now().UTC().Format(stampLayout)+"-"+kind+".db")
	if _, err := os.Lstat(final); !errors.Is(err, os.ErrNotExist) {
		return "", nil, fmt.Errorf("%s already exists", final)
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	err = m.rename(staged, final)
	if errors.Is(err, syscall.EXDEV) {
		err = m.copyAcross(ctx, staged, final)
	}
	if err != nil {
		return "", nil, err
	}
	if err := syncPath(dir); err != nil {
		return "", nil, err
	}
	if ctx.Err() != nil {
		log.Printf("database snapshot %s was saved after its time limit", final)
	}
	return final, m.prune(ctx, filepath.Base(final), kind), nil
}

// copyAcross publishes staged to a directory on another filesystem.
func (m *Manager) copyAcross(ctx context.Context, staged, final string) error {
	dir := filepath.Dir(final)
	if err := m.removePartials(ctx, dir); err != nil {
		return err
	}
	if err := m.checkSpace(ctx, dir, fileSize(staged)); err != nil {
		return err
	}
	src, err := os.Open(staged) // #nosec G304 -- created by stage.
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := m.partial(dir)
	if err := writeNew(ctx, tmp, src, m.throttle); err != nil {
		return err
	}
	if err = verify(ctx, tmp); err == nil {
		if err = ctx.Err(); err == nil {
			err = os.Rename(tmp, final)
		}
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// prune removes the oldest snapshots of kind beyond its limit, never the one
// just taken. The clock may have been changed, so "oldest" is only a guess. It
// is good enough within a kind: the snapshot that must survive until an
// upgrade succeeds is the only one of kindUpgrade taken before that.
func (m *Manager) prune(ctx context.Context, current, kind string) error {
	snapshots, err := List(m.settings.Dir)
	if err != nil {
		return err
	}
	left := map[string]int{kindScheduled: m.settings.Keep, kindUpgrade: KeepUpgrade, kindRetry: keepRetry}[kind] - 1
	var errs []error
	for _, s := range snapshots { // Newest first.
		if s.Kind != kind || s.Name == current {
			continue
		}
		if left > 0 {
			left--
			continue
		}
		if err := ctx.Err(); err != nil {
			return errors.Join(append(errs, err)...)
		}
		errs = append(errs, m.remove(filepath.Join(m.settings.Dir, s.Name)))
	}
	return errors.Join(errs...)
}

// Snapshot is a published snapshot file.
type Snapshot struct {
	Name  string
	Taken time.Time
	Kind  string // "scheduled", "upgrade", or "retry" for later ones of the same upgrade.
	Size  int64
}

// List returns the snapshots in dir, newest first. A missing directory is empty.
func List(dir string) ([]Snapshot, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for _, e := range entries {
		match, taken, ok := parseName(snapshotName, e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Snapshot{Name: e.Name(), Taken: taken, Kind: match[2], Size: info.Size()})
	}
	slices.SortFunc(out, func(a, b Snapshot) int { return strings.Compare(b.Name, a.Name) })
	return out, nil
}

func (m *Manager) checkSpace(ctx context.Context, dir string, size int64) error {
	var free uint64
	var known bool
	err := bounded(ctx, func() (err error) {
		free, known, err = m.free(dir)
		return err
	})
	if err != nil {
		return fmt.Errorf("check free space: %w", err)
	}
	need := uint64(size) + spaceReserve // #nosec G115 -- file sizes are not negative.
	if known && free < need {
		return fmt.Errorf("not enough free space in %s: %d MiB free, %d MiB needed", dir, free>>20, need>>20)
	}
	return nil
}

func fileSize(path string) int64 {
	info, err := os.Stat(path)
	if err != nil {
		return 0
	}
	return info.Size()
}

// prepareDir creates the snapshot directory. One that exists is only checked:
// it may have been configured by mistake and belong to something else.
func prepareDir(dir string) error {
	err := os.Mkdir(dir, 0o700)
	if err == nil || !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || !private(info) {
		return errors.New("the snapshot directory must be a real directory with mode 0700, owned by RunnerHub's user")
	}
	return nil
}

// removePartials reclaims copies that a crash left behind. It removes nothing
// once ctx has ended, because its caller may have moved on.
func (m *Manager) removePartials(ctx context.Context, dir string) error {
	entries, err := m.readDir(dir)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, _, ok := parseName(partialName, e.Name()); ok && e.Type().IsRegular() {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil {
				return err
			}
		}
	}
	return nil
}

func openURI(path, options string) (*sql.DB, error) {
	u := url.URL{Scheme: "file", Path: filepath.ToSlash(path), RawQuery: options}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return db, nil
}

// openLive reads a database that may be in use. In WAL mode that never blocks
// the control plane's writer.
func openLive(path string) (*sql.DB, error) {
	return openURI(path, "mode=ro&_pragma=busy_timeout(5000)")
}

// openStandalone reads a file that is a whole database by itself. SQLite
// ignores, and never creates, companion files.
func openStandalone(path string) (*sql.DB, error) { return openURI(path, "mode=ro&immutable=1") }

// vacuumInto writes one consistent copy of the live database src, including
// committed WAL content, to the new private file dst.
func vacuumInto(ctx context.Context, src, dst string) error {
	// SQLite accepts an existing empty file, so create it private from the start.
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- configured data path.
	if err != nil {
		return err
	}
	if err = f.Close(); err == nil {
		var db *sql.DB
		if db, err = openLive(src); err == nil {
			_, err = db.ExecContext(ctx, "VACUUM INTO ?", dst)
			err = errors.Join(err, db.Close())
		}
	}
	if err != nil {
		_ = os.Remove(dst)
	}
	return err
}

// writeNew copies src to the new private file dst and flushes it.
func writeNew(ctx context.Context, dst string, src io.Reader, throttle func()) (err error) {
	f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600) // #nosec G304 -- configured data path.
	if err != nil {
		return err
	}
	defer func() {
		err = errors.Join(err, f.Close())
		if err != nil {
			_ = os.Remove(dst)
		}
	}()
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		throttle()
		if _, err := io.CopyN(f, src, 1<<20); errors.Is(err, io.EOF) {
			return f.Sync()
		} else if err != nil {
			return err
		}
	}
}

func syncPath(path string) error {
	f, err := os.Open(path) // #nosec G304 -- configured data path.
	if err != nil {
		return err
	}
	defer f.Close()
	// Some filesystems cannot sync a directory.
	if err := f.Sync(); err != nil && !errors.Is(err, errors.ErrUnsupported) && !errors.Is(err, os.ErrInvalid) {
		return fmt.Errorf("flush %s: %w", path, err)
	}
	return nil
}

// verify fails unless path is, by itself, an intact RunnerHub database.
func verify(ctx context.Context, path string) error {
	db, err := openStandalone(path)
	if err != nil {
		return err
	}
	defer db.Close()
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check(1)").Scan(&result); err != nil {
		return fmt.Errorf("integrity check: %w", err)
	}
	if result != "ok" {
		return fmt.Errorf("integrity check: %s", result)
	}
	b, err := readBuild(ctx, db)
	if err == nil && !b.initialized {
		err = errors.New("not a RunnerHub database")
	}
	return err
}

// build identifies the control plane that last opened a database.
type build struct {
	revision string
	// recordedAt changes when a start succeeds. Until then it also identifies
	// the database: snapshots with the same one belong to the same unfinished
	// upgrade. It is empty if the database came from an older release or a
	// restore. That is never a match; the next upgrade sets a new one.
	recordedAt  string
	initialized bool // The base tables exist.
}

func readBuild(ctx context.Context, db *sql.DB) (b build, err error) {
	var base, marked int
	if err := db.QueryRowContext(ctx, `SELECT
 COUNT(CASE WHEN name IN ('hosts','pools','workers') THEN 1 END),
 COUNT(CASE WHEN name='control_plane_build' THEN 1 END)
 FROM sqlite_master WHERE type='table'`).Scan(&base, &marked); err != nil {
		return b, err
	}
	b.initialized = base == 3
	if marked == 1 {
		err := db.QueryRowContext(ctx, "SELECT revision,recorded_at FROM control_plane_build WHERE id=1").Scan(&b.revision, &b.recordedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return b, err
		}
	}
	return b, nil
}

// BuildOf returns the revision of the control plane that last opened the
// database in a snapshot, or "" when it predates the marker.
func BuildOf(ctx context.Context, path string) (string, error) {
	b, err := buildIn(ctx, path)
	return b.revision, err
}

func buildIn(ctx context.Context, path string) (build, error) {
	db, err := openStandalone(path)
	if err != nil {
		return build{}, err
	}
	defer db.Close()
	return readBuild(ctx, db)
}
