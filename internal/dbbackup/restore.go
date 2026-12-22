package dbbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"
)

// A restore works in a directory beside the database:
//
//  1. <db>.restore-tmp gets a verified copy of the snapshot, then, with the
//     database locked, an exact copy of the current files. The database is
//     unchanged so far, so a crash here cancels the restore.
//  2. Renaming it to <db>.restore-pending makes the control plane refuse to
//     start until the restore is run again.
//  3. Releases without this package do not look for that directory, so the
//     database's first bytes are replaced with unopenable. SQLite then calls it
//     "not a database" until everything else is written, and the real first
//     bytes come last. From here the restore can only be finished, by finish,
//     which can be repeated at any point.
//  4. Renaming the directory to <db>.replaced-<time> ends it. It now holds
//     exactly the previous database, with any WAL or journal it had.
const (
	newDatabase = "restored.new"

	sqliteMagic = "SQLite format 3\x00"
	unopenable  = "RunnerHub restor" // As long as sqliteMagic.
)

var (
	errLocked = errors.New("locked by another process")
	sidecars  = []string{"-wal", "-journal", "-shm"}
)

func dbLockPath(db string) string  { return db + ".lock" }
func stagingPath(db string) string { return db + ".restore-tmp" }
func pendingPath(db string) string { return db + ".restore-pending" }

// replacedPath returns an unused name. One restore can need two.
func replacedPath(db string) string {
	for {
		path := db + ".replaced-" + time.Now().UTC().Format(stampLayout)
		if _, err := os.Lstat(path); err != nil {
			return path
		}
		time.Sleep(time.Millisecond)
	}
}

// HoldDatabase marks the database as in use until release, so Restore refuses
// to run. It fails while a restore is running or unfinished, or when the lock
// is unavailable. The lock is shared: it only excludes restores.
func HoldDatabase(dbPath string) (release func(), err error) {
	db, err := databaseFile(dbPath)
	if err != nil {
		return nil, err
	}
	if db == "" {
		return func() {}, nil
	}
	release, err = lockFile(dbLockPath(db), false)
	if errors.Is(err, errLocked) {
		return nil, errors.New("a database restore is running; start RunnerHub again when it finishes")
	}
	if err != nil {
		return nil, fmt.Errorf("lock the database against restores: %w", err)
	}
	if _, err := os.Lstat(pendingPath(db)); !errors.Is(err, os.ErrNotExist) {
		release()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("a database restore was interrupted (%s exists); run the restore command again to finish it", pendingPath(db))
	}
	return release, nil
}

// Result describes a finished restore.
type Result struct {
	// Replaced is the directory with the previous database, "" if there was none.
	Replaced string
	// Resumed means that an interrupted restore was finished instead of the
	// one asked for.
	Resumed bool
}

// Pending reports whether an interrupted restore must be finished first.
func Pending(dbPath string) (bool, error) {
	db, err := databaseFile(dbPath)
	if err != nil || db == "" {
		return false, err
	}
	_, err = os.Lstat(pendingPath(db))
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// Restore replaces the database with source, which is a snapshot file or a
// directory an earlier restore reported in Replaced. The control plane must be
// stopped.
func Restore(ctx context.Context, dbPath, source string) (Result, error) {
	db, err := databaseFile(dbPath)
	if err != nil {
		return Result{}, err
	}
	if db == "" {
		return Result{}, errors.New("RUNNERHUB_DB does not name a file")
	}
	return restore(ctx, db, source, func(string) {})
}

// restore calls at after every step that changes something on disk, for tests.
func restore(ctx context.Context, db, source string, at func(step string)) (Result, error) {
	dir := filepath.Dir(db)
	if err := checkRestoreUser(dir); err != nil {
		return Result{}, err
	}
	unlock, err := lockFile(dbLockPath(db), true)
	if errors.Is(err, errLocked) {
		return Result{}, errors.New("the control plane is using the database; stop it first")
	}
	if err != nil {
		return Result{}, fmt.Errorf("lock database: %w", err)
	}
	defer unlock()

	if resume, err := Pending(db); err != nil {
		return Result{}, err
	} else if resume {
		if replaced, begun, err := resumePending(db, at); err != nil || begun {
			return Result{Replaced: replaced, Resumed: begun}, err
		}
	}

	staging := stagingPath(db)
	if err := clearStaging(staging, filepath.Base(db)); err != nil {
		return Result{}, err
	}
	if err := os.Mkdir(staging, 0o700); err != nil {
		return Result{}, err
	}
	// A no-op once the restore is committed.
	defer func() { _ = clearStaging(staging, filepath.Base(db)) }()
	if err := stageSource(ctx, db, source, filepath.Join(staging, newDatabase)); err != nil {
		return Result{}, fmt.Errorf("refusing to restore %s: %w", source, err)
	}
	at("source staged")

	// From here no other process can use the database, including releases that
	// know nothing about restores. This process must read it only through
	// live: closing any other descriptor for it would drop the lock.
	live, err := lockLive(db)
	if err != nil {
		return Result{}, err
	}
	defer live.Close()
	at("locked")
	if err := saveCurrent(ctx, db, live, staging); err != nil {
		return Result{}, fmt.Errorf("keep the current database: %w", err)
	}
	if err := errors.Join(syncPath(staging), syncPath(dir)); err != nil {
		return Result{}, err
	}
	if err := supersede(live, filepath.Join(staging, newDatabase)); err != nil {
		return Result{}, err
	}
	at("current saved")
	if err := os.Rename(staging, pendingPath(db)); err != nil {
		return Result{}, err
	}
	replaced, err := finish(db, live, at)
	return Result{Replaced: replaced}, err
}

func lockLive(db string) (*os.File, error) {
	live, err := lockDatabase(db)
	if errors.Is(err, errLocked) {
		return nil, errors.New("another process has the database open; stop the control plane first")
	}
	if err != nil {
		return nil, fmt.Errorf("lock database: %w", err)
	}
	return live, nil
}

// stageSource puts a verified, standalone copy of source at dst.
func stageSource(ctx context.Context, db, source, dst string) error {
	// SQLite keeps a WAL or journal beside the real file, not beside a link.
	source, err := filepath.EvalSymlinks(source)
	if err != nil {
		return err
	}
	info, err := os.Stat(source)
	if err != nil {
		return err
	}
	if info.IsDir() {
		// A replaced database, which may need the WAL or journal it had. Let
		// SQLite apply that to the copy, so the original stays as it was.
		file, err := filepath.EvalSymlinks(filepath.Join(source, filepath.Base(db)))
		if err != nil {
			return err
		}
		if err := copyFile(ctx, file, dst); err != nil {
			return err
		}
		for _, suffix := range []string{"-wal", "-journal"} {
			if err := copyFile(ctx, file+suffix, dst+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
		if err := foldSidecars(ctx, dst); err != nil {
			return err
		}
	} else {
		if !info.Mode().IsRegular() {
			return errors.New("not a file")
		}
		if current, err := os.Stat(db); err == nil && os.SameFile(current, info) {
			return errors.New("that is the current database, not a snapshot")
		}
		// Snapshots never have these. One that does was opened and changed.
		if err := rejectSidecars(source); err != nil {
			return err
		}
		if err := copyFile(ctx, source, dst); err != nil {
			return err
		}
	}
	if err := verify(ctx, dst); err != nil {
		return err
	}
	return forgetIdentity(ctx, dst)
}

// forgetIdentity separates the database at path from the one it is a copy of.
// Its next upgrade is a new one, also if that database had one unfinished.
func forgetIdentity(ctx context.Context, path string) error {
	b, err := buildIn(ctx, path)
	if err != nil || b.recordedAt == "" {
		return err
	}
	db, err := openURI(path, "mode=rw")
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, "UPDATE control_plane_build SET recorded_at=''")
	if err = errors.Join(err, db.Close()); err != nil {
		return err
	}
	if err := rejectSidecars(path); err != nil {
		return err
	}
	return syncPath(path)
}

func rejectSidecars(path string) error {
	for _, suffix := range sidecars {
		if _, err := os.Lstat(path + suffix); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s exists, so this is not an unmodified snapshot", path+suffix)
		}
	}
	return nil
}

// foldSidecars makes the database at path a single file.
func foldSidecars(ctx context.Context, path string) error {
	conn, err := openURI(path, "mode=rw")
	if err != nil {
		return err
	}
	var tables int
	var mode string
	// Reading rolls back a hot journal; the pragma alone may not.
	if err = conn.QueryRowContext(ctx, "SELECT COUNT(*) FROM sqlite_master").Scan(&tables); err == nil {
		err = conn.QueryRowContext(ctx, "PRAGMA journal_mode=DELETE").Scan(&mode)
	}
	if err = errors.Join(err, conn.Close()); err != nil {
		return err
	}
	if mode != "delete" {
		return fmt.Errorf("could not apply its write-ahead log (journal mode %s)", mode)
	}
	if err := rejectSidecars(path); err != nil {
		return err
	}
	return syncPath(path)
}

func copyFile(ctx context.Context, src, dst string) error {
	f, err := os.Open(src) // #nosec G304 -- chosen by the operator.
	if err != nil {
		return err
	}
	defer f.Close()
	return writeNew(ctx, dst, f, func() {})
}

// saveCurrent copies the locked database's files byte for byte, so that even a
// damaged one is kept as it was. -shm is only a cache that SQLite rebuilds.
func saveCurrent(ctx context.Context, db string, live *os.File, staging string) error {
	info, err := live.Stat()
	if err != nil {
		return err
	}
	kept := filepath.Join(staging, filepath.Base(db))
	if info.Size() > 0 || fileSize(db+"-wal") > 0 || fileSize(db+"-journal") > 0 {
		if err := writeNew(ctx, kept, io.NewSectionReader(live, 0, info.Size()), func() {}); err != nil {
			return err
		}
	}
	for _, suffix := range []string{"-wal", "-journal"} {
		if err := copyFile(ctx, db+suffix, kept+suffix); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// supersede changes the header of the new database at path so that connections
// which are still open on live drop what they have cached. An idle one holds no
// lock in rollback-journal mode, and would otherwise write old pages back.
func supersede(live *os.File, path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0) // #nosec G304 -- created by this restore.
	if err != nil {
		return err
	}
	defer f.Close()
	// Offsets are from https://www.sqlite.org/fileformat.html#the_database_header.
	const pageSize, changeCounter, pageCount, schemaCookie, versionValidFor, size = 16, 24, 28, 40, 92, 100
	header, old := make([]byte, size), make([]byte, size)
	if _, err := f.ReadAt(header, 0); err != nil {
		return err
	}
	if _, err := live.ReadAt(old, 0); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	be := binary.BigEndian
	for _, at := range []int{changeCounter, schemaCookie} {
		be.PutUint32(header[at:], max(be.Uint32(header[at:]), be.Uint32(old[at:]))+1)
	}
	// SQLite trusts the page count only while these two counters are equal.
	copy(header[versionValidFor:], header[changeCounter:changeCounter+4])
	page := int64(be.Uint16(header[pageSize:]))
	if page == 1 {
		page = 65536
	}
	be.PutUint32(header[pageCount:], uint32(info.Size()/page)) // #nosec G115 -- SQLite's own limit is below 2^32 pages.
	_, err = f.WriteAt(header, 0)
	return errors.Join(err, f.Sync())
}

// resumePending finishes an interrupted restore if it had begun to overwrite
// the database. If not, the database is still whole, and an older release may
// have used it since the copy in the pending directory was made. That restore
// is then cancelled, so that a new one starts from the current content.
func resumePending(db string, at func(string)) (replaced string, begun bool, err error) {
	live, err := lockLive(db)
	if err != nil {
		return "", false, err
	}
	defer live.Close()
	dir, pending := filepath.Dir(db), pendingPath(db)
	if _, err := os.Lstat(filepath.Join(pending, newDatabase)); errors.Is(err, os.ErrNotExist) {
		replaced, err = finish(db, live, at)
		return replaced, true, err
	} else if err != nil {
		return "", false, err
	}
	marked, err := isUnopenable(live)
	if err != nil {
		return "", false, err
	}
	if !marked {
		staging := stagingPath(db)
		if err := clearStaging(staging, filepath.Base(db)); err != nil {
			return "", false, err
		}
		return "", false, errors.Join(os.Rename(pending, staging), syncPath(dir))
	}
	// A WAL that has the first page still makes the old database whole. If it
	// was used that way, the WAL has changed. Keep both states.
	changed, err := walChanged(db, pending)
	if err != nil {
		return "", false, err
	}
	if changed {
		return "", false, errors.Join(os.Rename(pending, replacedPath(db)), syncPath(dir))
	}
	replaced, err = finish(db, live, at)
	return replaced, true, err
}

func isUnopenable(live *os.File) (bool, error) {
	first := make([]byte, len(unopenable))
	_, err := live.ReadAt(first, 0)
	if errors.Is(err, io.EOF) {
		err = nil
	}
	return string(first) == unopenable, err
}

// walChanged reports whether db has a WAL other than the one kept in pending.
func walChanged(db, pending string) (bool, error) {
	if fileSize(db+"-wal") == 0 {
		return false, nil
	}
	var sums [2][]byte
	for i, path := range []string{db + "-wal", filepath.Join(pending, filepath.Base(db)+"-wal")} {
		f, err := os.Open(path) // #nosec G304 -- configured data path.
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return false, err
		}
		h := sha256.New()
		_, err = io.Copy(h, f)
		if err = errors.Join(err, f.Close()); err != nil {
			return false, err
		}
		sums[i] = h.Sum(nil)
	}
	return !bytes.Equal(sums[0], sums[1]), nil
}

// finish completes a committed restore. Every step can be repeated after an
// interruption, and each is flushed before the next relies on it.
func finish(db string, live *os.File, at func(string)) (replaced string, err error) {
	dir, pending := filepath.Dir(db), pendingPath(db)
	if err := syncPath(dir); err != nil {
		return "", err
	}
	at("committed")
	next := filepath.Join(pending, newDatabase)
	if _, err := os.Lstat(next); err == nil {
		if err := writeStart(live, unopenable); err != nil {
			return "", err
		}
		at("unopenable")
		// It describes the previous database.
		if err := removeIfExists(lastRunPath(db)); err != nil {
			return "", err
		}
		// The old WAL must be gone for good before the new content appears,
		// or SQLite would replay it there.
		for _, suffix := range sidecars {
			if err := removeIfExists(db + suffix); err != nil {
				return "", err
			}
			at("removed " + suffix)
		}
		if err := syncPath(dir); err != nil {
			return "", err
		}
		if err := overwrite(live, next, at); err != nil {
			return "", err
		}
		at("overwritten")
		if err := errors.Join(os.Remove(next), syncPath(pending)); err != nil {
			return "", err
		}
		at("copy removed")
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	// Without the copy, only the first bytes can be missing.
	if marked, err := isUnopenable(live); err != nil {
		return "", err
	} else if marked {
		if err := writeStart(live, sqliteMagic); err != nil {
			return "", err
		}
		at("openable")
	}

	entries, err := os.ReadDir(pending)
	if err != nil {
		return "", err
	}
	if len(entries) == 0 { // There was no previous database.
		return "", errors.Join(os.Remove(pending), syncPath(dir))
	}
	replaced = replacedPath(db)
	if err := os.Rename(pending, replaced); err != nil {
		return "", err
	}
	at("finished")
	return replaced, syncPath(dir)
}

// writeStart replaces the first bytes of live, which are within one disk
// sector, so a power cut cannot leave half of them.
func writeStart(live *os.File, start string) error {
	_, err := live.WriteAt([]byte(start), 0)
	return errors.Join(err, live.Sync())
}

// overwrite replaces everything in live after its first bytes with the content
// of the file at path. The database
// stays the same file, because a process already waiting for the lock on a
// replaced one would go on to use it together with the new database's WAL.
func overwrite(live *os.File, path string, at func(string)) error {
	src, err := os.Open(path) // #nosec G304 -- created by this restore.
	if err != nil {
		return err
	}
	defer src.Close()
	info, err := src.Stat()
	if err != nil {
		return err
	}
	for _, f := range []*os.File{src, live} {
		if _, err := f.Seek(int64(len(unopenable)), io.SeekStart); err != nil {
			return err
		}
	}
	if _, err := io.CopyN(live, src, info.Size()/2); err != nil {
		return err
	}
	at("half overwritten")
	if _, err := io.Copy(live, src); err != nil {
		return err
	}
	if err := live.Truncate(info.Size()); err != nil {
		return err
	}
	return errors.Join(live.Chmod(0o600), live.Sync())
}

// clearStaging removes an unfinished staging directory, but only files that a
// restore puts there.
func clearStaging(staging, base string) error {
	info, err := os.Lstat(staging)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%s is in the way; move it elsewhere", staging)
	}
	for _, name := range []string{newDatabase, base} {
		for _, suffix := range append([]string{""}, sidecars...) {
			if err := removeIfExists(filepath.Join(staging, name+suffix)); err != nil {
				return err
			}
		}
	}
	return os.Remove(staging)
}
