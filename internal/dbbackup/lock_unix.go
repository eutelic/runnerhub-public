//go:build unix

package dbbackup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
)

// lockFile takes a non-blocking flock on path. The kernel drops it when the
// process exits, so a crash never leaves a stale lock.
func lockFile(path string, exclusive bool) (func(), error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600) // #nosec G304 -- configured data path.
	if err != nil {
		return nil, err
	}
	how := syscall.LOCK_SH
	if exclusive {
		how = syscall.LOCK_EX
	}
	if err := syscall.Flock(int(f.Fd()), how|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, errLocked
		}
		return nil, err
	}
	// The closure keeps f reachable; a collected file would drop the lock.
	return func() { f.Close() }, nil
}

// lockDatabase opens the database file, creating it if missing, with the lock
// that SQLite calls EXCLUSIVE: PENDING, RESERVED and the SHARED range in its
// os.h. An open WAL connection holds SHARED all the time, so this fails while
// any process has the database open, and no other can open it until the
// returned file is closed.
//
// These are POSIX locks: closing any descriptor this process has for the file
// drops them.
func lockDatabase(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600) // #nosec G304 -- configured data path.
	if err != nil {
		return nil, err
	}
	err = func() error {
		info, err := f.Stat()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("%s is not a regular file", path)
		}
		lock := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart, Start: 0x40000000, Len: 512}
		err = syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lock)
		if errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EACCES) {
			return errLocked
		}
		if err != nil {
			return err
		}
		// A restore writes to this file, so it must be the database's alone.
		if info, err = f.Stat(); err != nil {
			return err
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 {
			return fmt.Errorf("%s was replaced or has other hard links", path)
		}
		return nil
	}()
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// private reports whether only this process's user can use the file.
func private(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid() && info.Mode().Perm() == 0o700
}

// checkRestoreUser stops root from leaving a database that the service user
// can no longer open.
func checkRestoreUser(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	if st, ok := info.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 && st.Uid != 0 {
		return fmt.Errorf("run this as the user that owns %s (uid %d), not root", dir, st.Uid)
	}
	return nil
}
