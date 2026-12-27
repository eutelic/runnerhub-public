package provider

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestReadRunnerOutput(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runner.log")
	write := func(size int) {
		if err := os.WriteFile(path, []byte(strings.Repeat("x", size)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if got := ReadRunnerOutput(path); got != "" {
		t.Fatalf("missing file: %q", got)
	}
	write(MaxRunnerOutput)
	if got := ReadRunnerOutput(path); len(got) != MaxRunnerOutput {
		t.Fatalf("read %d bytes, want all", len(got))
	}
	write(MaxRunnerOutput + 1)
	if got := ReadRunnerOutput(path); got != "" {
		t.Fatalf("read %d bytes of output that is too long", len(got))
	}
	write(10)
	link := path + ".link"
	if err := os.Symlink(path, link); err != nil {
		t.Skip(err)
	}
	if got := ReadRunnerOutput(link); got != "" {
		t.Fatalf("a link was followed: %d bytes", len(got))
	}
}
