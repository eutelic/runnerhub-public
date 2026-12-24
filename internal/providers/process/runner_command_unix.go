//go:build !windows

package process

import (
	"os/exec"
	"path/filepath"
)

// nativeRunnerCommand is deliberately not bound to a context: the runner must
// outlive the agent command that created it. Stop interrupts the script.
func nativeRunnerCommand(runnerDir string) *exec.Cmd {
	return exec.Command(filepath.Join(runnerDir, "run.sh"))
}
