//go:build linux

package machinebootstrap

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

// androidMachine runs the complete setup script with every system path moved
// below a temporary directory and stubs for what needs root or a network.
type androidMachine struct {
	t      *testing.T
	root   string
	script string
}

const androidRunnerPath = "/usr/local/share/runnerhub-android/actions-runner"

func newAndroidMachine(t *testing.T, files ...string) *androidMachine {
	t.Helper()
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("python3 not installed")
	}
	realTar, err := exec.LookPath("tar")
	if err != nil {
		t.Skip("tar not installed")
	}
	m := &androidMachine{t: t, root: t.TempDir()}
	for _, dir := range []string{"bin", "tmp", "etc/systemd/system", "run", "usr/local/share", "usr/local/lib", "var/lib"} {
		if err := os.MkdirAll(filepath.Join(m.root, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	m.write("meminfo", "MemAvailable: 16777216 kB\n", 0644)
	for name, body := range map[string]string{
		"sudo": `[ "$1" = -n ] && shift
if [ "$1" = -u ]; then shift 3; fi
exec "$@"`,
		// Ownership needs root; everything else is the real command.
		"install": `for arg in "$@"; do
  shift
  case "$arg" in -o|-g) skip=1 ;; *) if [ "${skip:-}" = 1 ]; then skip=; else set -- "$@" "$arg"; fi ;; esac
done
exec /usr/bin/install "$@"`,
		"python3": `case "$*" in */dev/kvm*) exit 0 ;; esac
exec ` + python + ` "$@"`,
		"curl": `while [ "$1" != -o ]; do shift; done
cp "$ROOT/archive" "$2"
if [ "${FAIL:-}" = started ]; then touch "$ROOT/active"; fi`,
		"tar": realTar + ` "$@"
case "$FAIL:$*" in
error:*--no-same-owner*) echo "tar: unexpected end of file" >&2; exit 2 ;;
killed:*--no-same-owner*) kill -KILL "$PPID" ;;
damaged:*--no-same-owner*) touch "$ROOT/damage" ;;
esac`,
		"systemctl": `case "$1" in
is-active) [ -f "$ROOT/active" ] ;;
enable) touch "$ROOT/active" ;;
esac`,
		"sync":    `if [ -f "$ROOT/damage" ]; then rm "$2/bin/Runner.Worker"; fi`,
		"docker":  `case "$1" in create) echo stage ;; cp) echo agent > "$3" ;; esac`,
		"uname":   `case "$1" in -s) echo Linux ;; -m) echo x86_64 ;; esac`,
		"getconf": `echo 8`,
		"df":      `echo "/dev/disk 99999999 0 99999999 0% /"`,
		"id":      `echo 1000`,
		"chown":   ``, "getent": ``, "usermod": ``, "useradd": ``, "unzip": ``,
	} {
		m.write("bin/"+name, "#!/bin/sh\n"+body+"\n", 0755)
	}

	if len(files) == 0 {
		files = []string{"run.sh", "bin/Runner.Listener", "bin/Runner.Worker", "bin/installdependencies.sh", "externals/node24/bin/node"}
	}
	var archive bytes.Buffer
	gz := gzip.NewWriter(&archive)
	tw := tar.NewWriter(gz)
	for _, name := range files {
		body := "#!/bin/sh\n# new\n"
		if err := tw.WriteHeader(&tar.Header{Name: "./" + name, Mode: 0755, Size: int64(len(body))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := errors.Join(tw.Close(), gz.Close()); err != nil {
		t.Fatal(err)
	}
	m.write("archive", archive.String(), 0644)

	script := startAndroidNativeScript(Request{HostName: "builder-android", ControlPlaneURL: "https://runnerhub.example", AgentImage: "ghcr.io/eutelic/runnerhub-agent:latest"}, "token", "/run/token")
	_, pinned, _ := strings.Cut(script, "RUNNER_SHA=")
	pinned, _, _ = strings.Cut(pinned, "\n")
	script = strings.NewReplacer(
		pinned, fmt.Sprintf("%x", sha256.Sum256(archive.Bytes())),
		"/usr/local/", m.root+"/usr/local/", "/var/lib/", m.root+"/var/lib/", "/etc/", m.root+"/etc/",
		"'/run/token'", shellQuote(m.root+"/run/token"), "/tmp/", m.root+"/tmp/", "/proc/meminfo", m.root+"/meminfo",
	).Replace(script)
	m.script = script
	return m
}

func (m *androidMachine) write(path, body string, mode os.FileMode) {
	m.t.Helper()
	path = filepath.Join(m.root, path)
	if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
		m.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		m.t.Fatal(err)
	}
}

// oldRunner installs a 2.338.2 tree with a file that 2.339.1 no longer has.
func (m *androidMachine) oldRunner() {
	for _, name := range []string{"run.sh", "bin/Runner.Listener", "bin/Runner.Worker", "externals/node20/bin/node"} {
		m.write(androidRunnerPath+"/"+name, "#!/bin/sh\n# old\n", 0755)
	}
	m.write(androidRunnerPath+"/.runnerhub-runner-version", "2.338.2\n", 0644)
}

func (m *androidMachine) run(fail string) (string, int) {
	m.t.Helper()
	cmd := exec.Command("sh", "-s")
	cmd.Stdin = strings.NewReader("{\n" + m.script + "\n} </dev/null\n")
	cmd.Env = append(os.Environ(), "PATH="+m.root+"/bin:"+os.Getenv("PATH"), "ROOT="+m.root, "FAIL="+fail)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		m.t.Fatal(err)
	}
	return string(out), cmd.ProcessState.ExitCode()
}

// check compares the installed runner's version, its scripts' generation and
// the number of staging directories left beside it.
func (m *androidMachine) check(version, generation string, leftovers int) {
	m.t.Helper()
	runner := filepath.Join(m.root, androidRunnerPath)
	marker, _ := os.ReadFile(filepath.Join(runner, ".runnerhub-runner-version"))
	body, _ := os.ReadFile(filepath.Join(runner, "run.sh"))
	if strings.TrimSpace(string(marker)) != version || !strings.Contains(string(body), "# "+generation) {
		m.t.Fatalf("runner version %q, run.sh %q; want %s (%s)", marker, body, version, generation)
	}
	_, node20 := os.Stat(filepath.Join(runner, "externals/node20"))
	_, node24 := os.Stat(filepath.Join(runner, "externals/node24"))
	if (node20 == nil) != (generation == "old") || (node24 == nil) != (generation == "new") {
		m.t.Fatalf("externals of two versions are mixed: node20=%v node24=%v", node20, node24)
	}
	stages, _ := filepath.Glob(filepath.Join(filepath.Dir(runner), ".actions-runner-setup.??????????"))
	if len(stages) != leftovers {
		m.t.Fatalf("staging directories left: %q, want %d", stages, leftovers)
	}
}

func TestAndroidSetupReplacesTheWholeRunner(t *testing.T) {
	for name, prepare := range map[string]func(*androidMachine){
		"first install": func(*androidMachine) {},
		"repeat":        (*androidMachine).oldRunner,
		"without exchange": func(m *androidMachine) {
			m.oldRunner()
			// An unknown system call answers like an old filesystem.
			m.script = strings.Replace(m.script, "c_long(316)", "c_long(99999)", 1)
		},
	} {
		t.Run(name, func(t *testing.T) {
			m := newAndroidMachine(t)
			prepare(m)
			if out, code := m.run(""); code != 0 {
				t.Fatalf("exit %d: %s", code, out)
			}
			m.check("2.339.1", "new", 0)
			info, err := os.Stat(filepath.Join(m.root, androidRunnerPath))
			if err != nil || info.Mode().Perm() != 0755 {
				t.Fatalf("runner directory mode: %v, %v", info.Mode(), err)
			}
		})
	}
}

func TestInterruptedAndroidSetupKeepsTheOldRunner(t *testing.T) {
	for fail, leftovers := range map[string]int{"error": 0, "killed": 1, "started": 0} {
		t.Run(fail, func(t *testing.T) {
			m := newAndroidMachine(t)
			m.oldRunner()
			// Not created by setup, so never removed.
			foreign := []string{"backup/keep", ".actions-runner-setup.mine/keep"}
			for _, name := range foreign {
				m.write("usr/local/share/runnerhub-android/"+name, "", 0644)
			}
			if out, code := m.run(fail); code == 0 {
				t.Fatalf("interrupted setup succeeded: %s", out)
			}
			m.check("2.338.2", "old", leftovers)

			_ = os.Remove(filepath.Join(m.root, "active"))
			if out, code := m.run(""); code != 0 {
				t.Fatalf("retry: exit %d: %s", code, out)
			}
			m.check("2.339.1", "new", 0)
			for _, name := range foreign {
				if _, err := os.Stat(filepath.Join(m.root, "usr/local/share/runnerhub-android", name)); err != nil {
					t.Error(err)
				}
			}
		})
	}
}

func TestIncompleteAndroidRunnerIsNotSwappedIn(t *testing.T) {
	m := newAndroidMachine(t, "run.sh", "bin/installdependencies.sh", "bin/Runner.Listener")
	m.oldRunner()
	if out, code := m.run(""); code != 61 || !strings.Contains(out, "bin/Runner.Worker is missing") {
		t.Fatalf("exit %d: %s", code, out)
	}
	m.check("2.338.2", "old", 0)
}

func TestDamagedAndroidRunnerIsNotSwappedIn(t *testing.T) {
	m := newAndroidMachine(t)
	m.oldRunner()
	if out, code := m.run("damaged"); code != 61 {
		t.Fatalf("exit %d: %s", code, out)
	}
	m.check("2.338.2", "old", 0)
}

func TestAndroidSetupsDoNotOverlap(t *testing.T) {
	if _, err := exec.LookPath("flock"); err != nil {
		t.Skip("flock not installed")
	}
	m := newAndroidMachine(t)
	m.oldRunner()
	m.write("usr/local/share/runnerhub-android/.setup.lock", "", 0600)
	// The other setup's staging directory must survive.
	m.write("usr/local/share/runnerhub-android/.actions-runner-setup.0123456789/runner/run.sh", "", 0755)
	lock, err := os.Open(filepath.Join(m.root, "usr/local/share/runnerhub-android/.setup.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	if out, code := m.run(""); code != setupRunningExit || !strings.Contains(out, "still running") {
		t.Fatalf("exit %d: %s", code, out)
	}
	m.check("2.338.2", "old", 1)
	_ = lock.Close()
	if out, code := m.run(""); code != 0 {
		t.Fatalf("exit %d: %s", code, out)
	}
	m.check("2.339.1", "new", 0)
}

func TestAndroidSetupRefusesARunningAgent(t *testing.T) {
	m := newAndroidMachine(t)
	m.oldRunner()
	m.write("active", "", 0644)
	out, code := m.run("")
	if code != androidAgentRunningExit {
		t.Fatalf("exit %d: %s", code, out)
	}
	for _, want := range []string{"Drain the host first", "wait for its jobs", "systemctl stop runnerhub-android-agent", "offline"} {
		if !strings.Contains(out, want) {
			t.Errorf("refusal %q lacks %q", out, want)
		}
	}
	m.check("2.338.2", "old", 0)
}

func TestBootstrapReportsARunningAndroidAgent(t *testing.T) {
	for _, tc := range []struct {
		android bool
		status  int
		want    bool
	}{{true, androidAgentRunningExit, true}, {true, 61, false}, {false, androidAgentRunningExit, false}} {
		ssh := filepath.Join(t.TempDir(), "ssh")
		if err := os.WriteFile(ssh, fmt.Appendf(nil, "#!/bin/sh\ncat >/dev/null\nexit %d\n", tc.status), 0700); err != nil {
			t.Fatal(err)
		}
		req := Request{Address: "host.example", User: "builder", HostName: "builder-android", ControlPlaneURL: "https://runnerhub.example", AgentImage: "ghcr.io/eutelic/runnerhub-agent:latest", AndroidEmulator: tc.android}
		_, err := SSH{SSHBinary: ssh}.Bootstrap(context.Background(), req, "token", func(context.Context, string) (core.Host, error) {
			t.Error("waited for an agent that was not started")
			return core.Host{}, nil
		})
		if err == nil || errors.Is(err, ErrAndroidAgentRunning) != tc.want {
			t.Errorf("%+v: %v", tc, err)
		}
	}
}
