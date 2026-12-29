package ownerclaim

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestClaimRoundTripAndExpiry(t *testing.T) {
	now := time.Now()
	token, rec, err := New(now)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "auth", FileName)
	if err := Write(path, rec); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("claim file mode: %v %v", info, err)
	}
	got, ok, err := Read(path)
	if err != nil || !ok {
		t.Fatalf("read: ok=%v err=%v", ok, err)
	}
	if !got.Matches(token, now.Add(time.Minute)) {
		t.Fatal("valid token rejected")
	}
	for name, tok := range map[string]string{"empty": "", "wrong": "nope", "digest": rec.Hash} {
		if got.Matches(tok, now) {
			t.Fatalf("%s token accepted", name)
		}
	}
	if got.Matches(token, now.Add(Window+time.Second)) {
		t.Fatal("expired claim accepted")
	}
}

func TestReadFailsClosedOnMalformedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if _, ok, err := Read(path); ok || err != nil {
		t.Fatalf("missing file: ok=%v err=%v", ok, err)
	}
	for _, body := range []string{"", "short\n1\n", strings.Repeat("a", 64) + "\nnotanumber\n"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := Read(path); ok || err == nil {
			t.Fatalf("malformed %q: ok=%v err=%v", body, ok, err)
		}
	}
}

func TestBindingRoundTripAndFailsClosed(t *testing.T) {
	dir := t.TempDir()
	if _, ok, err := ReadBinding(dir); ok || err != nil {
		t.Fatalf("missing binding: ok=%v err=%v", ok, err)
	}
	for _, want := range []Binding{{Claim: true}, {Owner: "Octouser"}} {
		if err := WriteBinding(dir, want); err != nil {
			t.Fatal(err)
		}
		if info, err := os.Stat(filepath.Join(dir, BindingFileName)); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("binding mode: %v %v", info, err)
		}
		got, ok, err := ReadBinding(dir)
		if err != nil || !ok || got != want {
			t.Fatalf("binding %+v read back as %+v ok=%v err=%v", want, got, ok, err)
		}
	}
	if err := WriteBinding(dir, Binding{}); err == nil {
		t.Fatal("empty binding written")
	}
	for _, body := range []string{"", "open\n", "owner\n", "claim extra\n", "owner a b\n"} {
		if err := os.WriteFile(filepath.Join(dir, BindingFileName), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, ok, err := ReadBinding(dir); ok || err == nil {
			t.Fatalf("malformed binding %q accepted: ok=%v err=%v", body, ok, err)
		}
	}
	if err := RemoveBinding(dir); err != nil {
		t.Fatal(err)
	}
	if err := RemoveBinding(dir); err != nil {
		t.Fatalf("removing a missing binding: %v", err)
	}
}

func TestRemoveClaimIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	_, rec, _ := New(time.Now())
	if err := Write(path, rec); err != nil {
		t.Fatal(err)
	}
	if err := Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := Read(path); ok {
		t.Fatal("claim still present")
	}
}

func TestCreateOwnerIsExclusiveAndComplete(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "github-owner")
	if err := CreateOwner(path, ""); err == nil {
		t.Fatal("accepted empty owner")
	}
	if err := CreateOwner(path, "operator"); err != nil {
		t.Fatal(err)
	}
	if err := CreateOwner(path, "other"); !os.IsExist(err) {
		t.Fatalf("second owner creation = %v", err)
	}
	if raw, err := os.ReadFile(path); err != nil || string(raw) != "operator\n" {
		t.Fatalf("owner = %q, err=%v", raw, err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("owner mode: %v %v", info, err)
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 1 {
		t.Fatalf("unexpected temporary files: %v %v", files, err)
	}
}

func TestPublicationFailureLeavesNoPartialOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "github-owner")
	err := writeAtomic(path, []byte("operator\n"), func(tmp, dst string) error {
		if _, err := os.Stat(dst); !os.IsNotExist(err) {
			t.Fatalf("owner visible before publication: %v", err)
		}
		if raw, err := os.ReadFile(tmp); err != nil || string(raw) != "operator\n" {
			t.Fatalf("incomplete temporary record: %q, %v", raw, err)
		}
		return os.ErrPermission
	})
	if err != os.ErrPermission {
		t.Fatalf("publish returned %v", err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("partial owner left behind: %v", err)
	}
}

func TestCreateOwnerFallsBackWhenHardLinksUnsupported(t *testing.T) {
	old := linkFile
	t.Cleanup(func() { linkFile = old })
	linkFile = func(string, string) error {
		return &os.LinkError{Op: "link", Err: syscall.EPERM}
	}
	path := filepath.Join(t.TempDir(), "github-owner")
	if err := CreateOwner(path, "operator"); err != nil {
		t.Fatalf("fallback create: %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "operator\n" {
		t.Fatalf("owner file = %q", raw)
	}
	if err := CreateOwner(path, "other"); !os.IsExist(err) {
		t.Fatalf("fallback replaced an existing owner: %v", err)
	}
	if raw, _ := os.ReadFile(path); string(raw) != "operator\n" {
		t.Fatalf("owner changed to %q", raw)
	}
}

func TestCreateOwnerDoesNotFallBackOnOtherLinkErrors(t *testing.T) {
	old := linkFile
	t.Cleanup(func() { linkFile = old })
	linkFile = func(string, string) error {
		return &os.LinkError{Op: "link", Err: syscall.EIO}
	}
	path := filepath.Join(t.TempDir(), "github-owner")
	if err := CreateOwner(path, "operator"); err == nil {
		t.Fatal("unexpected success")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("owner file created despite non-fallback error: %v", err)
	}
}

func TestCreateOwnerNoFallbackOnEACCES(t *testing.T) {
	old := linkFile
	t.Cleanup(func() { linkFile = old })
	linkFile = func(string, string) error {
		return &os.LinkError{Op: "link", Err: syscall.EACCES}
	}
	path := filepath.Join(t.TempDir(), "github-owner")
	if err := CreateOwner(path, "operator"); err == nil {
		t.Fatal("unexpected success")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("owner created despite EACCES: %v", err)
	}
}

func TestFallbackRemovesPartialFileOnSyncFailure(t *testing.T) {
	oldLink, oldSync := linkFile, syncFile
	t.Cleanup(func() { linkFile, syncFile = oldLink, oldSync })
	linkFile = func(string, string) error {
		return &os.LinkError{Op: "link", Err: syscall.EPERM}
	}
	syncFile = func(*os.File) error { return syscall.EIO }
	dir := t.TempDir()
	path := filepath.Join(dir, "github-owner")
	if err := CreateOwner(path, "operator"); err == nil {
		t.Fatal("unexpected success")
	}
	if files, _ := os.ReadDir(dir); len(files) != 0 {
		t.Fatalf("partial files left behind: %v", files)
	}
}

func TestRemoveIfEmptyNeverDeletesContentOrSymlinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "github-owner")
	if err := os.WriteFile(path, []byte("operator\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIfEmpty(path); !errors.Is(err, ErrNotEmpty) {
		t.Fatalf("non-empty: %v", err)
	}
	if _, err := os.Stat(path); err != nil {
		t.Fatal("non-empty owner removed")
	}
	if err := os.WriteFile(path, []byte(" \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := RemoveIfEmpty(path); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("empty owner not removed")
	}
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Skip("symlinks unavailable")
	}
	if err := RemoveIfEmpty(path); err == nil {
		t.Fatal("symlink removed")
	}
	if _, err := ReadRegular(path); err == nil {
		t.Fatal("ReadRegular followed a symlink")
	}
	if _, err := os.Lstat(path); err != nil {
		t.Fatal("symlink was deleted")
	}
}

func TestLockExcludesOtherHoldersAndTimesOut(t *testing.T) {
	dir := t.TempDir()
	unlock, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		u, err := Lock(dir)
		if err == nil {
			u()
		}
		got <- err
	}()
	select {
	case err := <-got:
		t.Fatalf("second lock acquired while held: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	unlock()
	if err := <-got; err != nil {
		t.Fatalf("second lock after release: %v", err)
	}
}

func TestLockContextStopsWaitingWhenTheContextEnds(t *testing.T) {
	dir := t.TempDir()
	unlock, err := Lock(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	u, err := LockContext(ctx, dir)
	if err == nil {
		u()
		t.Skip("this platform does not exclude a second holder")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want the context's error", err)
	}
	if waited := time.Since(start); waited > lockWait/2 {
		t.Fatalf("waited %s after the context ended", waited)
	}
}

func TestConfiguredOwner(t *testing.T) {
	for raw, want := range map[string]string{"": "", " @Alice ": "Alice", "alice_corp": "alice_corp"} {
		if got, err := ConfiguredOwner(raw); got != want || err != nil {
			t.Errorf("ConfiguredOwner(%q) = %q, %v", raw, got, err)
		}
	}
	for _, raw := range []string{"me@example.com", "two words", "https://github.com/alice"} {
		if _, err := ConfiguredOwner(raw); err == nil || !strings.Contains(err.Error(), raw) || !strings.Contains(err.Error(), "such as octocat") {
			t.Errorf("ConfiguredOwner(%q) = %v", raw, err)
		}
	}
}
