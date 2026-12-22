package cache

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPutOpen(t *testing.T) {
	s := Store{Root: t.TempDir()}
	key, n, err := s.Put(bytes.NewBufferString("hello"))
	if err != nil || n != 5 {
		t.Fatalf("put key=%s n=%d err=%v", key, n, err)
	}
	f, err := s.Open(key)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
func TestPutRejectsOversizedObjectInsteadOfTruncating(t *testing.T) {
	s := Store{Root: t.TempDir(), MaxBytes: 4}
	_, n, err := s.Put(bytes.NewBufferString("hello"))
	if !errors.Is(err, ErrTooLarge) || n != 5 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestOpenRejectsSymlinkAndNonRegularFiles(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret.txt")
	if err := os.WriteFile(outside, []byte("secret"), 0600); err != nil {
		t.Fatal(err)
	}
	s := Store{Root: root}
	realKey, _, err := s.Put(bytes.NewBufferString("ok"))
	if err != nil {
		t.Fatal(err)
	}

	escapeKey := strings.Repeat("a", 64)
	if err := os.Symlink(outside, filepath.Join(root, escapeKey)); err != nil {
		t.Fatal(err)
	}
	if f, err := s.Open(escapeKey); err == nil {
		_ = f.Close()
		t.Fatal("Open followed symlink outside cache root")
	}

	internalLinkKey := strings.Repeat("b", 64)
	if err := os.Symlink(filepath.Join(root, realKey), filepath.Join(root, internalLinkKey)); err != nil {
		t.Fatal(err)
	}
	if f, err := s.Open(internalLinkKey); err == nil {
		_ = f.Close()
		t.Fatal("Open followed symlink inside cache root")
	}

	dirKey := strings.Repeat("c", 64)
	if err := os.Mkdir(filepath.Join(root, dirKey), 0700); err != nil {
		t.Fatal(err)
	}
	if f, err := s.Open(dirKey); err == nil {
		_ = f.Close()
		t.Fatal("Open opened directory instead of regular file")
	}
}

func TestPutReplacesTruncatedDedupEntry(t *testing.T) {
	s := Store{Root: t.TempDir()}
	key, n, err := s.Put(strings.NewReader("hello world"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.path(key), []byte("hel"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(strings.NewReader("hello world")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(s.path(key))
	if err != nil || fi.Size() != n {
		t.Fatalf("truncated entry not repaired: %v %v", fi, err)
	}
}

func TestPutReplacesSymlinkDedupEntry(t *testing.T) {
	s := Store{Root: t.TempDir()}
	key, _, err := s.Put(strings.NewReader("payload"))
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(target, []byte("payload"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(s.path(key))
	if err := os.Symlink(target, s.path(key)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(strings.NewReader("payload")); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Lstat(s.path(key))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("symlink dedup entry not replaced: %v %v", fi, err)
	}
}

func TestPutReplacesEmptyDirectoryEntryAndRejectsNonEmpty(t *testing.T) {
	s := Store{Root: t.TempDir()}
	key, _, err := s.Put(strings.NewReader("dirdata"))
	if err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(s.path(key))
	if err := os.Mkdir(s.path(key), 0700); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Put(strings.NewReader("dirdata")); err != nil {
		t.Fatalf("empty directory entry not replaced: %v", err)
	}
	if fi, err := os.Lstat(s.path(key)); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("entry not regular: %v %v", fi, err)
	}
	_ = os.Remove(s.path(key))
	_ = os.Mkdir(s.path(key), 0700)
	_ = os.WriteFile(filepath.Join(s.path(key), "x"), []byte("x"), 0600)
	if _, _, err := s.Put(strings.NewReader("dirdata")); err == nil {
		t.Fatal("non-empty directory entry silently accepted")
	}
}

func TestConcurrentPutSameKey(t *testing.T) {
	s := Store{Root: t.TempDir()}
	var wg sync.WaitGroup
	keys := make([]string, 8)
	for i := range keys {
		wg.Add(1)
		go func() {
			defer wg.Done()
			k, _, err := s.Put(strings.NewReader("same payload"))
			if err != nil {
				t.Error(err)
			}
			keys[i] = k
		}()
	}
	wg.Wait()
	for _, k := range keys {
		if k != keys[0] || k == "" {
			t.Fatalf("keys differ: %v", keys)
		}
	}
	f, err := s.Open(keys[0])
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
