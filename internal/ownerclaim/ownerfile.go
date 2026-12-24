package ownerclaim

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// LockFileName is the advisory lock that serialises owner and claim changes
// across processes sharing a state directory.
const LockFileName = ".github-owner.lock"

// ErrNotEmpty means an owner file expected to be empty has content or was
// replaced, so it must not be removed.
var ErrNotEmpty = errors.New("owner file is not empty")

const lockWait = 5 * time.Second

// Lock takes the exclusive cross-process owner/claim lock for dir, waiting a
// few seconds for another process. The kernel drops it if the holder dies.
// It must not be taken again by the same goroutine while held.
func Lock(dir string) (unlock func(), err error) {
	return LockContext(context.Background(), dir)
}

// LockContext is Lock, but stops waiting when ctx ends and returns its error.
func LockContext(ctx context.Context, dir string) (unlock func(), err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	f, err := openLockFile(filepath.Join(dir, LockFileName))
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, errors.New("owner lock must be a regular file")
	}
	deadline := time.Now().Add(lockWait)
	for {
		held, err := tryFlock(f)
		if err != nil {
			f.Close()
			return nil, err
		}
		if !held {
			return func() { funlock(f); f.Close() }, nil
		}
		if time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("another process is changing RunnerHub ownership; try again")
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
}

// ReadRegular reads a regular file without following a symlink at path.
func ReadRegular(path string) ([]byte, error) {
	f, err := openRegular(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return io.ReadAll(io.LimitReader(f, 1<<16))
}

func openRegular(path string) (*os.File, error) {
	if info, err := os.Lstat(path); err != nil {
		return nil, err
	} else if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file", filepath.Base(path))
	}
	f, err := openNoFollow(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("%s must be a regular file", filepath.Base(path))
	}
	return f, nil
}

// RemoveIfEmpty deletes path only if it is still the same regular file that
// holds nothing but whitespace; otherwise it returns ErrNotEmpty and leaves
// it. Call it under Lock.
func RemoveIfEmpty(path string) error {
	f, err := openRegular(path)
	if err != nil {
		return err
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, 1<<16))
	if err != nil {
		return err
	}
	if strings.TrimSpace(string(raw)) != "" {
		return ErrNotEmpty
	}
	opened, err := f.Stat()
	if err != nil {
		return err
	}
	cur, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !os.SameFile(opened, cur) {
		return ErrNotEmpty
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
