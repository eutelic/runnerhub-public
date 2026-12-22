package machinebootstrap

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestDockerScriptsParseAsShell(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	req := Request{RegistryPassword: "reg'istry"}
	for name, script := range map[string]string{
		"prepare":     prepareDockerScript(req),
		"start":       startScript(req, "tok'en", "attempt"),
		"finalize":    finalizeScript(req, "attempt"),
		"diagnostics": diagnosticsScript(req),
		"cleanup":     cleanupScript(req, "attempt"),
	} {
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s: %s: %v", name, out, err)
		}
	}
}

// Execute the actual SSH stdin with isolated Docker, sudo and temporary files.
func fakeRemote(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	mktemp, err := exec.LookPath("mktemp")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("MKTEMP", mktemp)
	t.Setenv("REMOTE", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	for name, body := range map[string]string{
		"ssh": `
if [ -f "$REMOTE/path" ] && [ ! -f "$REMOTE/revoked" ]; then
  touch "$REMOTE/late-revocation"
fi
sed "s|/tmp/runnerhub-enrollment[.]|$REMOTE/runnerhub-enrollment.|g" | sh -s`,
		"mktemp": `
if [ "$1" = -d ]; then exec "$MKTEMP" -d "$REMOTE/${2##*/}"; fi
exec "$MKTEMP" "$REMOTE/${1##*/}"`,
		"sudo": `
case "$1" in
-n) shift; [ -f "$REMOTE/auth" ] || exit 1 ;;
-S) shift 4
    IFS= read -r password
    [ "$password" = sudo-secret ] || exit 1
    if [ "$MODE" = cache ]; then touch "$REMOTE/auth"; fi ;;
*) exit 2 ;;
esac
export ELEVATED=yes
exec "$@"`,
		"docker": `
if [ "$MODE" != direct ] && [ "${ELEVATED:-}" != yes ]; then exit 1; fi
if [ "$1" = --config ]; then shift 2; fi
case "$1" in
info|version) exit 0 ;;
login)
  [ "$5" = --password-stdin ] || exit 1
  [ "$(cat)" = registry-secret ] || exit 1
  touch "$REMOTE/login"
  [ "$FAIL" != login ] ;;
pull) [ "$FAIL" != pull ] ;;
run)
  case "$*" in
  *RUNNERHUB_ENROLLMENT_TOKEN_FILE*)
    for arg in "$@"; do
      case "$arg" in
      type=bind,src=*) path=${arg#*src=}; path=${path%%,*} ;;
      io.runnerhub.enrollment=*) label=$arg ;;
      esac
    done
    case "$path" in "$REMOTE"/runnerhub-enrollment."${label#*=}".??????????) ;; *) exit 6 ;; esac
    [ -f "$path" ] && [ ! -L "$path" ] && [ "$(stat -c %a "$path" 2>/dev/null || stat -f %Lp "$path")" = 600 ] || exit 3
    [ "$(cat "$path")" = "enroll'secret" ] || exit 4
    echo "$path" > "$REMOTE/path"
    echo "$label" > "$REMOTE/container"
    if [ "$FAIL" = signal ]; then kill -TERM "$PPID"; fi
    if [ "$FAIL" = killed ]; then kill -KILL "$PPID"; fi
    [ "$FAIL" != start ] ;;
  *) touch "$REMOTE/final"; [ "$FAIL" != finalize ] ;;
  esac ;;
ps)
  if [ -f "$REMOTE/container" ]; then
    case "$*" in *"label=$(cat "$REMOTE/container") "*) echo temporary-id ;; esac
  fi ;;
rm)
  if [ "$3" = temporary-id ]; then rm "$REMOTE/container"; fi ;;
logs) echo "diagnostic enroll'secret" ;;
*) exit 5 ;;
esac`,
	} {
		script := "#!/bin/sh\nset -eu\nprintf '%s\\n' \"$@\" >> \"$REMOTE/argv\"\n" + body + "\n"
		if err := os.WriteFile(filepath.Join(dir, name), []byte(script), 0700); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDockerEnrollmentLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	for _, tc := range []struct{ mode, fail string }{
		{"direct", ""}, {"cache", ""}, {"no-cache", ""},
		{"no-cache", "login"}, {"direct", "pull"}, {"direct", "start"},
		{"direct", "signal"}, {"direct", "killed"}, {"direct", "wait"}, {"direct", "cancel"}, {"direct", "finalize"},
	} {
		t.Run(tc.mode+"/"+tc.fail, func(t *testing.T) {
			dir := fakeRemote(t)
			t.Setenv("MODE", tc.mode)
			t.Setenv("FAIL", tc.fail)
			req := Request{Address: "compute", User: "user", HostName: "compute", ControlPlaneURL: "https://example.org",
				AgentImage: "ghcr.io/example/agent", SudoPassword: "sudo-secret", RegistryUsername: "user", RegistryPassword: "registry-secret"}
			req.RevokeEnrollment = func() {
				if err := os.WriteFile(filepath.Join(dir, "revoked"), nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			exists := func(name string) bool {
				_, err := os.Stat(filepath.Join(dir, name))
				return err == nil
			}
			_, err := (SSH{SSHBinary: filepath.Join(dir, "ssh")}).Bootstrap(ctx, req, "enroll'secret", func(context.Context, string) (core.Host, error) {
				if !exists("container") {
					t.Fatal("no enrolling container")
				}
				// A VM-backed mount may first open its source after docker run -d returns.
				path, err := os.ReadFile(filepath.Join(dir, "path"))
				if err != nil {
					t.Fatal(err)
				}
				if token, err := os.ReadFile(strings.TrimSpace(string(path))); err != nil || strings.TrimSpace(string(token)) != "enroll'secret" {
					t.Fatal("enrollment token unavailable after start")
				}
				if tc.fail == "cancel" {
					cancel()
					return core.Host{}, ctx.Err()
				}
				if tc.fail == "wait" {
					return core.Host{}, errors.New("wait failed")
				}
				return core.Host{ID: "enrolled"}, nil
			})
			if (err != nil) != (tc.fail != "") {
				t.Fatalf("unexpected bootstrap result: %v", err)
			}
			if !exists("revoked") || exists("late-revocation") {
				t.Fatal("grant not revoked before diagnostics or cleanup")
			}
			if !exists("login") || exists("container") || exists("final") != (tc.fail == "" || tc.fail == "finalize") {
				t.Fatalf("unexpected remote state after bootstrap: %v", err)
			}
			if exists("path") != (tc.fail != "pull" && tc.fail != "login") {
				t.Fatalf("unexpected token staging: %v", err)
			}
			if tc.fail == "wait" && (!strings.Contains(err.Error(), "diagnostic [redacted]") || strings.Contains(err.Error(), "secret")) {
				t.Fatalf("unsafe diagnostics: %v", err)
			}
			if paths, _ := filepath.Glob(filepath.Join(dir, "runnerhub-*")); len(paths) != 0 {
				t.Fatalf("left remote artifacts: %v", paths)
			}
			args, err := os.ReadFile(filepath.Join(dir, "argv"))
			if err != nil || strings.Contains(string(args), "secret") {
				t.Fatal("missing argv trace or exposed secret")
			}
		})
	}
}

func TestNativeEnrollmentCleanup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	for _, fail := range []string{"install", "enable", "status", ""} {
		t.Run(fail, func(t *testing.T) {
			dir := fakeRemote(t)
			t.Setenv("FAIL", fail)
			path := filepath.Join(dir, "service-token")
			// Exercise the generated staging, trap and service-start code without
			// invoking the prerequisites or modifying the host's systemd units.
			script := startAndroidNativeScript(Request{}, "enroll'secret", path)
			_, setup, ok := strings.Cut(script, "\ntmp=")
			traps, _, found := strings.Cut(setup, "installed_runner_version=")
			_, start, staged := strings.Cut(script, "sudo_cmd systemctl daemon-reload\n")
			if !ok || !found || !staged {
				t.Fatal("native staging code missing")
			}
			const sudo = `
sudo_cmd() {
  case "$1" in
    install)
      [ "$(cat "$8")" = "enroll'secret" ] || exit 3
      cp "$8" "$9"
      touch "$REMOTE/installed"
      [ "$FAIL" != install ] ;;
    systemctl)
      case "$2" in
        enable) [ "$FAIL" != enable ] ;;
        is-active) [ "$FAIL" != status ] ;;
      esac ;;
    rm) rm -f "$3" ;;
    *) exit 4 ;;
  esac
}
`
			run := func(script string, wantErr bool) {
				t.Helper()
				cmd := exec.Command("sh", "-s")
				cmd.Stdin = strings.NewReader("set -eu\n" + script + "\n")
				out, err := cmd.CombinedOutput()
				if (err != nil) != wantErr || strings.Contains(string(out), "secret") {
					t.Fatalf("unexpected script result: %v", err)
				}
			}
			run(sudo+"NATIVE_USER=test\nSERVICE=test\nNATIVE_TOKEN="+shellQuote(path)+"\ntmp="+traps+start, fail == "install" || fail == "enable")
			if _, err := os.Stat(filepath.Join(dir, "installed")); err != nil {
				t.Fatal("token never installed")
			}
			if paths, _ := filepath.Glob(filepath.Join(dir, "runnerhub-*")); len(paths) != 0 {
				t.Fatalf("left staging files: %v", paths)
			}
			if fail == "" || fail == "status" {
				if _, err := os.Stat(path); err != nil {
					t.Fatal("token removed before service could read it")
				}
				finalize := strings.TrimPrefix(finalizeAndroidNativeScript(Request{}, path), commonScript(Request{}))
				run(sudo+finalize, fail == "status")
			}
			if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("service token survived %q: %v", fail, err)
			}
		})
	}
}

func TestCancelledDockerPullNeverSendsEnrollmentScript(t *testing.T) {
	req := Request{AgentImage: "ghcr.io/example/agent"}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	run := func(ctx context.Context, script string) (string, error) {
		if ctx.Err() != nil || strings.Contains(script, "test-grant") || !strings.HasSuffix(script, "pull_agent_image\n") {
			t.Fatal("expected only the preparation command, without enrollment credentials")
		}
		cancel()
		return "", ctx.Err()
	}
	if err := req.startAgent(ctx, run, startScript(req, "test-grant", "attempt")); !errors.Is(err, context.Canceled) {
		t.Fatalf("unexpected result: %v", err)
	}
}

func TestDockerRetryUsesIndependentTokenFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	dir := fakeRemote(t)
	t.Setenv("MODE", "direct")
	t.Setenv("FAIL", "")
	req := Request{Address: "compute", User: "user", HostName: "compute", ControlPlaneURL: "https://example.org", AgentImage: "ghcr.io/example/agent"}
	ssh := SSH{SSHBinary: filepath.Join(dir, "ssh")}
	var firstAttempt string
	for i := range 2 {
		_, err := ssh.Bootstrap(context.Background(), req, "enroll'secret", func(context.Context, string) (core.Host, error) {
			data, err := os.ReadFile(filepath.Join(dir, "container"))
			if err != nil {
				t.Fatal(err)
			}
			attempt := strings.TrimPrefix(strings.TrimSpace(string(data)), "io.runnerhub.enrollment=")
			if i == 0 {
				firstAttempt = attempt
				return core.Host{}, errors.New("retry")
			}
			if attempt == firstAttempt {
				t.Fatal("reused attempt label and token prefix")
			}
			// A delayed cleanup from the failed attempt must leave this
			// attempt's container and bind source intact.
			cmd := exec.Command(filepath.Join(dir, "ssh"))
			cmd.Stdin = strings.NewReader(cleanupScript(req, firstAttempt))
			if err := cmd.Run(); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(filepath.Join(dir, "container")); err != nil {
				t.Fatal("cleanup removed the retry's container")
			}
			paths, err := filepath.Glob(filepath.Join(dir, "runnerhub-enrollment."+attempt+".*"))
			if err != nil || len(paths) != 1 {
				t.Fatal("cleanup removed the retry's token file")
			}
			return core.Host{ID: "enrolled"}, nil
		})
		if (err != nil) != (i == 0) {
			t.Fatalf("attempt %d: unexpected result: %v", i, err)
		}
	}
}

func TestDockerRetrySweepsOnlyExpiredEnrollmentFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX shell test")
	}
	dir := fakeRemote(t)
	t.Setenv("MODE", "direct")
	t.Setenv("FAIL", "")
	prefix := filepath.Join(dir, "runnerhub-enrollment."+strings.Repeat("A", 26)+".")
	old := time.Now().Add(-12 * time.Minute)
	for _, name := range []string{"expired123", "current123", "another", "nonprivate"} {
		if err := os.WriteFile(prefix+name, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if name != "current123" {
			if err := os.Chtimes(prefix+name, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Chmod(prefix+"nonprivate", 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(prefix+"another", prefix+"linkedfile"); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(dir, "ssh"))
	cmd.Stdin = strings.NewReader(prepareDockerScript(Request{AgentImage: "example/agent"}))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("prepare: %s: %v", out, err)
	}
	if _, err := os.Stat(prefix + "expired123"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file survived: %v", err)
	}
	for _, name := range []string{"current123", "another", "nonprivate", "linkedfile"} {
		if _, err := os.Stat(prefix + name); err != nil {
			t.Errorf("%s should survive: %v", name, err)
		}
	}
}
