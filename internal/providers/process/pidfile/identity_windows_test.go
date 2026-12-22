package pidfile

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/windows"
)

func TestProcessGoneTreatsAccessDeniedAsUnowned(t *testing.T) {
	for _, err := range []error{windows.ERROR_ACCESS_DENIED, windows.ERROR_INVALID_PARAMETER} {
		if !processGone(err) {
			t.Fatalf("%v should mean the recorded process is not ours", err)
		}
	}
}

func TestSnapshotOfExitedProcessIsProcessDone(t *testing.T) {
	cmd := exec.Command("cmd.exe", "/c", "exit 0")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := snapshot(cmd.Process); !errors.Is(err, os.ErrProcessDone) {
		t.Fatalf("snapshot: %v", err)
	}
}
