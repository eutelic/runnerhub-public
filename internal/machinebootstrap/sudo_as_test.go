//go:build !windows

package machinebootstrap

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// sudo_as must put the user option before "--" on both the passwordless and
// the password path. After "--", sudo would take -u as the command to run.
func TestSudoAsPassesUserBeforeCommandSeparator(t *testing.T) {
	for name, passwordless := range map[string]string{"passwordless": "0", "password": "1"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			log := filepath.Join(dir, "sudo.log")
			// A stand-in sudo that records its arguments, one call per line.
			stub := "#!/bin/sh\nif [ \"$1\" = -n ] && [ \"$2\" = true ]; then exit " + passwordless + "; fi\nprintf '%s|' \"$@\" >> " + shellQuote(log) + "\nprintf '\\n' >> " + shellQuote(log) + "\n"
			if err := os.WriteFile(filepath.Join(dir, "sudo"), []byte(stub), 0700); err != nil {
				t.Fatal(err)
			}
			script := commonScript(Request{HostName: "h", SudoPassword: "pw"}) + "\nsudo_as runner-user test -x /some/run.sh\n"
			cmd := exec.Command("sh", "-c", script)
			cmd.Env = []string{"PATH=" + dir + ":" + os.Getenv("PATH")}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("script failed: %v\n%s", err, out)
			}
			got, err := os.ReadFile(log)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(got), "-u|runner-user|--|test|-x|/some/run.sh|") {
				t.Fatalf("sudo arguments = %q", got)
			}
		})
	}
}

func TestNativeScriptsNeverPassSudoOptionsThroughSudoCmd(t *testing.T) {
	script := startAndroidNativeScript(Request{HostName: "builder-android", ControlPlaneURL: "https://runnerhub.example", AgentImage: "ghcr.io/eutelic/runnerhub-agent:latest"}, "token", "/tmp/token")
	if strings.Contains(script, "sudo_cmd -") || strings.Contains(script, "sudo_try -") {
		t.Fatal("sudo_cmd and sudo_try put arguments after \"--\"; use sudo_as for sudo options")
	}
}
