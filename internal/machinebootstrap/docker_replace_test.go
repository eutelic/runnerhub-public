//go:build linux

package machinebootstrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

// dockerMachine is an SSH target whose fake Docker keeps containers as
// directories holding their name, enrollment label and running state.
type dockerMachine struct {
	*testing.T
	dir string
}

func newDockerMachine(t *testing.T, agentRunning string) *dockerMachine {
	t.Helper()
	m := &dockerMachine{t, t.TempDir()}
	for name, body := range map[string]string{
		"ssh":  `sed "s|/tmp/runnerhub-enrollment[.]|$REMOTE/runnerhub-enrollment.|g" | sh -s`,
		"sudo": `exit 1`,
		"docker": `
cd "$REMOTE/containers"
echo "$*" >> "$REMOTE/log"
one_running() { if [ "$(cat ./*/running 2>/dev/null | grep -c true)" -gt 1 ]; then touch "$REMOTE/both-running"; fi; }
fail() { [ -f "$REMOTE/fail" ] && [ "$(cat "$REMOTE/fail")" = "$1" ]; }
die() { if fail "killed at $1"; then rm "$REMOTE/fail"; kill -KILL "$PPID"; exit 1; fi; }
case "$1" in
info|version) exit 0 ;;
pull) if fail pull; then exit 1; fi ;;
ps)
  for id in *; do
    [ -d "$id" ] || continue
    case "$*" in *"name=^/$(cat "$id/name")\$"*) ;; *) continue ;; esac
    case "$*" in *label=*) case "$*" in *"label=io.runnerhub.enrollment=$(cat "$id/label") "*) ;; *) continue ;; esac ;; esac
    echo "$id"
  done ;;
inspect)
  for id; do :; done
  case "$3" in *Labels*) echo "$(cat "$id/running") $(cat "$id/label")" ;; *) cat "$id/running" ;; esac ;;
rename) echo "$3" > "$2/name"; die rename ;;
stop) echo false > "$4/running"; die stop ;;
start) if fail restore; then exit 1; fi; echo true > "$2/running"; one_running ;;
rm) rm -r "$3" ;;
logs) ;;
run)
  phase=final label=
  for arg; do case "$arg" in
    io.runnerhub.enrollment=*) phase=run label=${arg#*=} ;;
    type=bind,src=*) token=${arg#*src=}; [ -f "${token%%,*}" ] || exit 125 ;;
  esac; done
  if grep -qx runnerhub-agent ./*/name 2>/dev/null; then echo "name in use" >&2; exit 125; fi
  id="new-$phase-$$"; mkdir "$id"; echo runnerhub-agent > "$id/name"; echo "$label" > "$id/label"; echo false > "$id/running"
  if fail "$phase"; then exit 125; fi
  echo true > "$id/running"; one_running; die "$phase" ;;
*) exit 5 ;;
esac`,
	} {
		if err := os.WriteFile(filepath.Join(m.dir, name), []byte("#!/bin/sh\nset -eu\n"+body+"\n"), 0700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(m.dir, "containers"), 0700); err != nil {
		t.Fatal(err)
	}
	if agentRunning != "" {
		m.container("old", "runnerhub-agent", "", agentRunning)
	}
	t.Setenv("REMOTE", m.dir)
	t.Setenv("HOME", m.dir)
	t.Setenv("PATH", m.dir+":"+os.Getenv("PATH"))
	return m
}

func (m *dockerMachine) container(id, name, label, running string) {
	m.Helper()
	dir := filepath.Join(m.dir, "containers", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		m.Fatal(err)
	}
	for file, value := range map[string]string{"name": name, "label": label, "running": running} {
		if err := os.WriteFile(filepath.Join(dir, file), []byte(value+"\n"), 0600); err != nil {
			m.Fatal(err)
		}
	}
}

func (m *dockerMachine) fail(at string) {
	m.Helper()
	if err := os.WriteFile(filepath.Join(m.dir, "fail"), []byte(at), 0600); err != nil {
		m.Fatal(err)
	}
}

func (m *dockerMachine) request() Request {
	return Request{Address: "compute", User: "user", HostName: "compute", ControlPlaneURL: "https://example.org", AgentImage: "ghcr.io/example/agent"}
}

func (m *dockerMachine) setup(confirm error) error {
	m.Helper()
	_, err := SSH{SSHBinary: filepath.Join(m.dir, "ssh")}.Bootstrap(context.Background(), m.request(), "token", func(context.Context, string) (core.Host, error) {
		return core.Host{ID: "host-1"}, confirm
	})
	return err
}

// remote runs one script as if the control plane went away afterwards.
func (m *dockerMachine) remote(script string) error {
	cmd := exec.Command(filepath.Join(m.dir, "ssh"))
	cmd.Stdin = strings.NewReader(script)
	return cmd.Run()
}

// want compares the containers, given as "id-prefix name running".
func (m *dockerMachine) want(containers ...string) {
	m.Helper()
	dirs, _ := filepath.Glob(filepath.Join(m.dir, "containers", "*"))
	var got []string
	for _, dir := range dirs {
		name, _ := os.ReadFile(filepath.Join(dir, "name"))
		running, _ := os.ReadFile(filepath.Join(dir, "running"))
		id := filepath.Base(dir)
		if cut := strings.LastIndex(id, "-"); cut > 0 {
			id = id[:cut]
		}
		got = append(got, id+" "+strings.TrimSpace(string(name))+" "+strings.TrimSpace(string(running)))
	}
	if strings.Join(got, "\n") != strings.Join(containers, "\n") {
		log, _ := os.ReadFile(filepath.Join(m.dir, "log"))
		m.Fatalf("containers %q, want %q\n%s", got, containers, log)
	}
	if _, err := os.Stat(filepath.Join(m.dir, "both-running")); err == nil {
		m.Fatal("two agents ran at the same time")
	}
}

const (
	oldRunning = "old runnerhub-agent true"
	newRunning = "new-final runnerhub-agent true"
)

func TestDockerSetupReplacesTheAgentOnlyWhenConfirmed(t *testing.T) {
	unconfirmed := errors.New("never confirmed")
	for _, tc := range []struct {
		fail    string
		confirm error
		want    string
	}{
		{"", nil, newRunning},
		{"pull", nil, oldRunning},
		{"run", nil, oldRunning},
		{"killed at rename", nil, oldRunning},
		{"killed at stop", nil, oldRunning},
		{"killed at run", nil, oldRunning},
		{"", unconfirmed, oldRunning},
		{"final", nil, oldRunning},
		// The confirmed agent runs already, so the rollback keeps it.
		{"killed at final", nil, newRunning},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			m := newDockerMachine(t, "true")
			m.fail(tc.fail)
			err := m.setup(tc.confirm)
			if (err != nil) != (tc.fail != "" || tc.confirm != nil) || errors.Is(err, ErrAgentNotRestored) || errors.Is(err, ErrRestoreUnconfirmed) {
				t.Fatalf("setup: %v", err)
			}
			m.want(tc.want)
			log, _ := os.ReadFile(filepath.Join(m.dir, "log"))
			if tc.fail == "pull" && strings.Contains(string(log), "\nstop ") {
				t.Fatal("agent stopped before its replacement was pulled")
			}
		})
	}
}

func TestFailedDockerSetupLeavesAStoppedAgentStopped(t *testing.T) {
	m := newDockerMachine(t, "false")
	if err := m.setup(errors.New("never confirmed")); err == nil {
		t.Fatal("setup succeeded")
	}
	m.want("old runnerhub-agent false")
}

func TestFirstDockerSetupLeavesNothingBehind(t *testing.T) {
	m := newDockerMachine(t, "")
	if err := m.setup(errors.New("never confirmed")); err == nil {
		t.Fatal("setup succeeded")
	}
	m.want()
}

func TestDockerSetupSaysWhenTheAgentIsNotRestored(t *testing.T) {
	m := newDockerMachine(t, "true")
	m.fail("restore")
	if err := m.setup(errors.New("never confirmed")); !errors.Is(err, ErrAgentNotRestored) {
		t.Fatalf("setup: %v", err)
	}
	m.want("old runnerhub-agent-previous false")
	m.fail("")
	if err := m.setup(errors.New("never confirmed")); err == nil || errors.Is(err, ErrAgentNotRestored) {
		t.Fatalf("next setup: %v", err)
	}
	m.want(oldRunning)
}

// No rollback runs here: the control plane or the network is gone.
func TestNextDockerSetupRecoversAnInterruptedOne(t *testing.T) {
	for _, killed := range []string{"rename", "stop", "run", "final"} {
		for _, confirm := range []error{nil, errors.New("never confirmed")} {
			t.Run(killed, func(t *testing.T) {
				m := newDockerMachine(t, "true")
				m.fail("killed at " + killed)
				if err := m.remote(startScript(m.request(), "token", "FIRST")); (err != nil) != (killed != "final") {
					t.Fatalf("start: %v", err)
				}
				if killed == "final" {
					if err := m.remote(finalizeScript(m.request(), "FIRST")); err == nil {
						t.Fatal("finalize was not killed")
					}
				}
				if err := m.setup(confirm); (err != nil) != (confirm != nil) {
					t.Fatalf("next setup: %v", err)
				}
				switch {
				case confirm == nil, killed == "final":
					// Either the second setup's agent or the first one's, which
					// had been confirmed before the kill.
					m.want(newRunning)
				default:
					m.want(oldRunning)
				}
			})
		}
	}
}

func TestLateDockerRollbackSparesTheNextSetup(t *testing.T) {
	m := newDockerMachine(t, "true")
	for _, attempt := range []string{"FIRST", "SECOND"} {
		if err := m.remote(startScript(m.request(), "token", attempt)); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.remote(cleanupScript(m.request(), "FIRST")); err != nil {
		t.Fatal(err)
	}
	m.want("new-run runnerhub-agent true", "old runnerhub-agent-previous false")
	if err := m.remote(cleanupScript(m.request(), "SECOND")); err != nil {
		t.Fatal(err)
	}
	m.want(oldRunning)
}

// A start shell that is still running after its rollback finds no token file.
func TestLateDockerStartRestoresTheAgent(t *testing.T) {
	m := newDockerMachine(t, "true")
	script := strings.Replace(startScript(m.request(), "token", "FIRST"), "set_agent_aside\n#", "rm -f \"$TOKEN_PATH\"\nset_agent_aside\n#", 1)
	if err := m.remote(script); err == nil {
		t.Fatal("agent started without its token file")
	}
	m.want(oldRunning)
}

func TestDockerSetupsDoNotOverlap(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock not installed")
	}
	m := newDockerMachine(t, "true")
	home, err := os.Open(m.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer home.Close()
	if err := syscall.Flock(int(home.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	script := strings.Replace(startScript(m.request(), "token", "FIRST"), "-w 40", "-w 0", 1)
	err = m.remote(script)
	if exitCode(err) != setupRunningExit || !errors.Is(m.request().explainStart(err), ErrSetupRunning) {
		t.Fatalf("start: %v", err)
	}
	m.want(oldRunning)
	if files, _ := filepath.Glob(filepath.Join(m.dir, "runnerhub-enrollment.*")); len(files) != 0 {
		t.Fatalf("refused start left its token: %v", files)
	}
}

// The start shell waits for the lock while its own rollback runs. Its token is
// revoked by then, so it must not replace the agent.
func TestDockerStartAfterItsRollbackLeavesTheAgent(t *testing.T) {
	m := newDockerMachine(t, "true")
	rollback := "remove_enrollment_files\nrestore_previous_agent\nlock_agent\nif [ ! -f"
	script := strings.Replace(startScript(m.request(), "token", "FIRST"), "lock_agent\nif [ ! -f", rollback, 1)
	if !strings.Contains(script, rollback) {
		t.Fatal("start script has no check after the lock")
	}
	if err := m.remote(script); err == nil {
		t.Fatal("agent replaced after the rollback")
	}
	m.want(oldRunning)
	log, _ := os.ReadFile(filepath.Join(m.dir, "log"))
	if strings.Contains(string(log), "\nstop ") || strings.Contains(string(log), "\nrename ") {
		t.Fatalf("agent touched after the rollback:\n%s", log)
	}
}
