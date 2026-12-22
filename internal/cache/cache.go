package cache

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

var ErrTooLarge = errors.New("cache object exceeds maximum size")

type Store struct {
	Root     string
	MaxBytes int64
}

func (s Store) Put(r io.Reader) (string, int64, error) {
	if s.Root == "" {
		return "", 0, errors.New("cache root required")
	}
	max := s.MaxBytes
	if max <= 0 {
		max = 8 << 30
	}
	if err := os.MkdirAll(s.Root, 0700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(s.Root, "upload-")
	if err != nil {
		return "", 0, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(r, max+1))
	if err != nil {
		_ = tmp.Close()
		return "", n, err
	}
	if n > max {
		_ = tmp.Close()
		return "", n, ErrTooLarge
	}
	// Flush file contents before the rename publishes the name, so a crash
	// cannot leave a published key pointing at empty/partial data.
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return "", n, err
	}
	if err := tmp.Close(); err != nil {
		return "", n, err
	}
	key := hex.EncodeToString(h.Sum(nil))
	dst := s.path(key)
	// Dedup only when the existing entry is a regular file of the expected
	// size; anything else (truncated, symlink) is replaced. Directory
	// durability is synced on dedup hits too, since a concurrent Put of the
	// same key may have renamed but not yet synced.
	fi, err := os.Lstat(dst)
	if err == nil && fi.Mode().IsRegular() && fi.Size() == n {
		if err := syncDir(s.Root); err != nil {
			return "", n, err
		}
		return key, n, nil
	}
	if err == nil && fi.IsDir() {
		// Rename cannot replace a directory; remove it only if empty.
		if err := os.Remove(dst); err != nil {
			return "", n, fmt.Errorf("cache entry %s is a non-empty directory: %w", key, err)
		}
	}
	if err := os.Rename(tmp.Name(), dst); err != nil {
		return "", n, err
	}
	if err := syncDir(s.Root); err != nil {
		return "", n, err
	}
	return key, n, nil
}

func (s Store) Open(key string) (*os.File, error) {
	if s.Root == "" {
		return nil, errors.New("cache root required")
	}
	if !valid(key) {
		return nil, errors.New("invalid cache key")
	}
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	f, err := root.Open(strings.ToLower(key))
	if err != nil {
		return nil, err
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		_ = f.Close()
		return nil, errors.New("cache entry is not a regular file")
	}
	return f, nil
}
func (s Store) Remove(key string) error {
	if s.Root == "" {
		return errors.New("cache root required")
	}
	if !valid(key) {
		return errors.New("invalid cache key")
	}
	root, err := os.OpenRoot(s.Root)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer root.Close()
	err = root.Remove(strings.ToLower(key))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
func (s Store) path(key string) string {
	return filepath.Join(filepath.Clean(s.Root), strings.ToLower(key))
}
func valid(k string) bool {
	if len(k) != 64 {
		return false
	}
	for _, r := range k {
		if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
			return false
		}
	}
	return true
}
