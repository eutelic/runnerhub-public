//go:build windows

package process

import (
	"os/exec"
	"path/filepath"
	"syscall"
)

// nativeRunnerCommand is deliberately not bound to a context: the runner must
// outlive the agent command that created it. Stop ends its process tree.
func nativeRunnerCommand(runnerDir string) *exec.Cmd {
	runnerScript := filepath.Join(runnerDir, "run.cmd")
	cmd := exec.Command("cmd.exe")
	// Windows CreateProcess cannot execute a batch file directly. /d disables
	// command-processor AutoRun hooks, while /s /c preserves a quoted script
	// path when the service state directory contains spaces.
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CmdLine: `cmd.exe /d /s /c ""` + runnerScript + `""`,
	}
	return cmd
}
