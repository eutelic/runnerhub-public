//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestManagerExitsGracefullyOnDockerStop(t *testing.T) {
	const child = "RUNNERHUB_TEST_SIGTERM_CHILD"
	if os.Getenv(child) == "1" {
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requested := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		requested <- struct{}{}
		select {
		case <-r.Context().Done():
		case <-ctx.Done():
		}
	}))
	defer server.Close()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestManagerExitsGracefullyOnDockerStop$")
	cmd.Env = append(os.Environ(), child+"=1",
		"RUNNERHUB_DYNAMIC_CONFIG=true",
		"RUNNERHUB_CONTROL_URL="+server.URL,
		"RUNNERHUB_CONTROL_TOKEN=test-control-token",
		"RUNNERHUB_GITHUB_TOKEN=test-github-token",
		"RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=",
		"RUNNERHUB_READY_FILE="+filepath.Join(t.TempDir(), "ready"),
	)
	var output bytes.Buffer
	cmd.Stdout, cmd.Stderr = &output, &output
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-requested:
	case <-ctx.Done():
		_ = cmd.Wait()
		t.Fatalf("manager did not reach its first reconcile: %s", output.String())
	}
	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("stop manager: %v", err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("manager did not exit through its shutdown path: %v\n%s", err, output.String())
	}
}

func TestManagerExitsCleanlyWhenStoppedBeforeAGitHubAppExists(t *testing.T) {
	const child = "RUNNERHUB_TEST_SIGTERM_CHILD_NO_APP"
	if os.Getenv(child) == "1" {
		main()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, executable, "-test.run=^TestManagerExitsCleanlyWhenStoppedBeforeAGitHubAppExists$")
	cmd.Env = append(os.Environ(), child+"=1",
		"RUNNERHUB_DYNAMIC_CONFIG=true",
		"RUNNERHUB_CONTROL_URL=http://127.0.0.1:1",
		"RUNNERHUB_GITHUB_TOKEN=",
		"RUNNERHUB_GITHUB_APP_CLIENT_ID=",
		"RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE=",
		"RUNNERHUB_GITHUB_APP_DIR="+t.TempDir(),
	)
	output, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stdout = cmd.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	lines := bufio.NewScanner(output)
	for lines.Scan() {
		logged.WriteString(lines.Text() + "\n")
		if !strings.Contains(lines.Text(), "waiting for a GitHub App") {
			continue
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatalf("stop manager: %v", err)
		}
		break
	}
	for lines.Scan() {
		logged.WriteString(lines.Text() + "\n")
	}
	if err := cmd.Wait(); err != nil || strings.Contains(logged.String(), "ERROR") {
		t.Fatalf("stopping was not a clean exit: %v\n%s", err, logged.String())
	}
}
