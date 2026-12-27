package firecracker

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCountLocalWorkers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "state")
	p := &Provider{cfg: Config{StateDir: dir}}
	for _, want := range []int{0, 1, 2} {
		if n, err := p.CountLocalWorkers(t.Context()); err != nil || n != want {
			t.Fatalf("%d workers, %v, want %d", n, err, want)
		}
		if err := os.MkdirAll(filepath.Join(dir, string(rune('a'+want))), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p.cfg.StateDir = string([]byte{0})
	if _, err := p.CountLocalWorkers(t.Context()); err == nil {
		t.Fatal("an unreadable state directory counts as empty")
	}
}
