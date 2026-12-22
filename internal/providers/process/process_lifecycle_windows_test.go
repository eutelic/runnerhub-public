//go:build windows

package process

import (
	"os/exec"
	"testing"
)

// A recovered runner that exits before teardown must not fail Stop.
func TestStopNativeProcessIgnoresExitedProcess(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if err := stopNativeProcess(t.Context(), cmd.Process); err != nil {
		t.Fatalf("exited process: %v", err)
	}
}
