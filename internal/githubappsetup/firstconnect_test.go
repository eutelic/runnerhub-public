package githubappsetup

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestFinishedSetupAllowsOneFirstConnect(t *testing.T) {
	m, dir := newTestManager(t, newFakeGitHub(t), nil)
	first := FirstConnect{Dir: dir}
	if first.Pending() || first.Take() {
		t.Fatal("allowed before setup")
	}
	rec, state, cookie := begin(t, m, "admin-key", "")
	if !strings.Contains(rec.Body.String(), "manifest") || first.Pending() {
		t.Fatal("allowed before the App was saved")
	}
	back := returnFromGitHub(m, state, "good-code", cookie)
	if first.Pending() {
		t.Fatal("allowed before the owner confirmed")
	}
	if rec := postConfirm(m, confirmForm(back), cookie); rec.Code != 200 || !strings.Contains(rec.Body.String(), "It connects them for you") {
		t.Fatalf("setup did not finish or did not say what comes next: %d %s", rec.Code, rec.Body)
	}
	if info, err := os.Stat(filepath.Join(dir, firstConnectFile)); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("permission file: %v %v", info, err)
	}

	var taken atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if first.Take() {
				taken.Add(1)
			}
		})
	}
	wg.Wait()
	if taken.Load() != 1 || first.Pending() {
		t.Fatalf("taken %d times", taken.Load())
	}
}

func TestFirstConnectNeedsATimelyRegularFile(t *testing.T) {
	dir := t.TempDir()
	now := time.Unix(1_800_000_000, 0)
	path := filepath.Join(dir, firstConnectFile)
	first := FirstConnect{Dir: dir, Now: func() time.Time { return now }}
	at := func(d time.Duration) string { return strconv.FormatInt(now.Add(d).Unix(), 10) + "\n" }
	for content, want := range map[string]bool{
		at(time.Minute): true, at(FirstConnectTTL): true,
		at(0): false, at(-time.Minute): false, at(24 * time.Hour): false, // expired, or a clock that moved
		"": false, "soon\n": false,
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if first.Pending() != want || first.Take() != want {
			t.Errorf("%q: want %v", content, want)
		}
	}
	_ = os.Remove(path)
	target := filepath.Join(t.TempDir(), "elsewhere")
	if err := os.WriteFile(target, []byte(at(time.Minute)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
	if first.Pending() || (FirstConnect{}).Pending() {
		t.Fatal("accepted a symlink or no directory")
	}
}

func TestSetupSaysRepositoriesConnectBeforeAskingForThem(t *testing.T) {
	m, _ := newTestManager(t, newFakeGitHub(t), nil)
	rec, _, _ := begin(t, m, "wrong", "")
	if !strings.Contains(rec.Body.String(), "compete for the same jobs") {
		t.Fatalf("form does not warn: %s", rec.Body)
	}
	advice, button, _ := strings.Cut(rec.Body.String(), "Only select repositories")
	if strings.Contains(advice, "Create GitHub App</button>") || !strings.Contains(button, "Create GitHub App</button>") {
		t.Fatal("the advice about repositories must come before the button that leaves the page")
	}
}
