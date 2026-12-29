package machinebootstrap

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/publicerr"
)

func TestBootstrapScriptSupportsPasswordedSudo(t *testing.T) {
	req := Request{
		SudoPassword:    "example-sudo-password",
		HostName:        "compute",
		ControlPlaneURL: "http://runnerhub.example:8788",
		AgentImage:      "ghcr.io/eutelic/runnerhub-agent:latest",
		InstallDocker:   true,
	}
	script := startScript(req, "token", "attempt")
	for _, want := range []string{
		`SUDO_PASSWORD='example-sudo-password'`,
		`sudo -S -p '' -- "$@"`,
		"sudo_cmd apt-get update",
		"sudo_cmd apt-get install -y docker.io",
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("bootstrap script missing %q:\n%s", want, script)
		}
	}
}

func TestBootstrapRegistryCredentialsUseTemporaryDockerConfig(t *testing.T) {
	req := Request{
		RegistryUsername: "user",
		RegistryPassword: "example-registry-token",
		HostName:         "compute",
		ControlPlaneURL:  "http://runnerhub.example:8788",
		AgentImage:       "ghcr.io/eutelic/runnerhub-agent:latest",
	}
	script := prepareDockerScript(req)
	for _, want := range []string{
		`REGISTRY='ghcr.io'`,
		`REGISTRY_USER='user'`,
		`REGISTRY_PASSWORD='example-registry-token'`,
		"--password-stdin",
		"mktemp -d /tmp/runnerhub-docker-config.",
		`docker_cmd --config "$cfg" pull "$IMAGE"`,
		`rm -rf "$cfg"`,
	} {
		if !strings.Contains(script, want) {
			t.Fatalf("bootstrap script missing %q:\n%s", want, script)
		}
	}
}

func TestTailscaleControlPlaneAddsMagicDNSResolverToAgent(t *testing.T) {
	req := Request{
		HostName:        "compute",
		ControlPlaneURL: "http://truenas-scale.example.ts.net:8788",
		AgentImage:      "ghcr.io/eutelic/runnerhub-agent:latest",
	}
	for name, script := range map[string]string{
		"start":    startScript(req, "token", "attempt"),
		"finalize": finalizeScript(req, "attempt"),
	} {
		if !strings.Contains(script, `AGENT_DNS='100.100.100.100'`) {
			t.Fatalf("%s script does not select Tailscale MagicDNS resolver:\n%s", name, script)
		}
		if !strings.Contains(script, `--dns=$AGENT_DNS`) {
			t.Fatalf("%s script does not pass resolver to agent container:\n%s", name, script)
		}
	}
}

func TestBootstrapCanAdvertisePublisherSupport(t *testing.T) {
	req := Request{
		HostName:               "compute",
		ControlPlaneURL:        "http://runnerhub.example:8788",
		AgentImage:             "ghcr.io/eutelic/runnerhub-agent:latest",
		AllowPrivilegedWorkers: true,
	}
	for name, script := range map[string]string{
		"start":    startScript(req, "token", "attempt"),
		"finalize": finalizeScript(req, "attempt"),
	} {
		if !strings.Contains(script, `PRIVILEGED=true`) {
			t.Fatalf("%s script does not enable privileged worker support:\n%s", name, script)
		}
		if !strings.Contains(script, `RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true`) {
			t.Fatalf("%s script does not pass privileged worker support to agent:\n%s", name, script)
		}
		for _, want := range []string{`RUNNERHUB_CGROUP_ROOT=/sys/fs/cgroup-host`, `--cgroupns=host`, `--cap-add SYS_ADMIN`, `/sys/fs/cgroup:/sys/fs/cgroup-host:rw`} {
			if !strings.Contains(script, want) {
				t.Fatalf("%s script does not configure aggregate cgroup access %q:\n%s", name, want, script)
			}
		}
	}
}

func TestNonTailscaleControlPlaneDoesNotForceDNS(t *testing.T) {
	if got := agentDNSForControlURL("https://runnerhub.example"); got != "" {
		t.Fatalf("agentDNSForControlURL returned %q for ordinary DNS", got)
	}
}

func TestRegistryHost(t *testing.T) {
	tests := map[string]string{
		"ghcr.io/eutelic/runnerhub-agent:latest":  "ghcr.io",
		"registry.example:5000/team/agent:latest": "registry.example:5000",
		"runnerhub-agent:latest":                  "docker.io",
	}
	for image, want := range tests {
		if got := registryHost(image); got != want {
			t.Fatalf("registryHost(%q)=%q, want %q", image, got, want)
		}
	}
}

func TestSSHCommandUsesStrictHostKeyCheckingWhenFingerprintPinned(t *testing.T) {
	req := Request{
		Address:            "compute.example:2222",
		User:               "compute",
		HostKeyFingerprint: "SHA256:abc123",
	}
	args, _, err := sshCommand(req, "ssh", "sshpass", "/tmp/known_hosts", "")
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "StrictHostKeyChecking=yes") {
		t.Fatalf("pinned fingerprint did not force strict host-key checking: %s", joined)
	}
	if !strings.Contains(joined, "UserKnownHostsFile=/tmp/known_hosts") {
		t.Fatalf("pinned host-key file missing: %s", joined)
	}
	if !strings.Contains(joined, "-F /dev/null") || !strings.Contains(joined, "GlobalKnownHostsFile=/dev/null") {
		t.Fatalf("SSH configuration or global host keys can override the pin: %s", joined)
	}
}

func TestSSHCommandUsesTOFUOnlyWithoutFingerprint(t *testing.T) {
	req := Request{Address: "compute.example", User: "compute"}
	args, _, err := sshCommand(req, "ssh", "sshpass", "/tmp/known_hosts", "")
	if err != nil {
		t.Fatal(err)
	}
	if joined := strings.Join(args, " "); !strings.Contains(joined, "StrictHostKeyChecking=accept-new") {
		t.Fatalf("unpinned bootstrap did not use accept-new fallback: %s", joined)
	}
}

func TestSSHCommandExecutesWithIsolatedTrustConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name        string
		fingerprint string
		checking    string
	}{
		{name: "pinned", fingerprint: "SHA256:example", checking: "StrictHostKeyChecking=yes"},
		{name: "first use", checking: "StrictHostKeyChecking=accept-new"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			fake := filepath.Join(dir, "fake-ssh")
			// Emit one argument per line so spaces or argument ordering cannot
			// hide missing isolation options.
			if err := os.WriteFile(fake, []byte("#!/bin/sh\nprintf '%s\n' \"$@\"\n"), 0700); err != nil {
				t.Fatal(err)
			}
			knownHosts := filepath.Join(dir, "known_hosts")
			args, _, err := sshCommand(Request{
				Address: "compute.example:2222", User: "compute", HostKeyFingerprint: tc.fingerprint,
			}, fake, "sshpass", knownHosts, "")
			if err != nil {
				t.Fatal(err)
			}
			out, err := exec.Command(args[0], args[1:]...).Output()
			if err != nil {
				t.Fatal(err)
			}
			arguments := "\n" + string(out)
			for _, want := range []string{
				"\n-F\n/dev/null\n",
				"\n-o\nGlobalKnownHostsFile=/dev/null\n",
				"\n-o\nUserKnownHostsFile=" + knownHosts + "\n",
				"\n-o\n" + tc.checking + "\n",
			} {
				if !strings.Contains(arguments, want) {
					t.Fatalf("missing %q in SSH arguments:\n%s", want, arguments)
				}
			}
		})
	}
}

// ssh-keyscan reads an address that begins with a dash as an option, and has one
// that opens a file.
func TestHostKeyScanSaysWhatAnAddressMustLookLike(t *testing.T) {
	const general = "Enter only a host name or IP address, with an optional port, such as nas.local or 192.0.2.10:22. The user name goes in its own field."
	for address, want := range map[string]string{
		"-f/etc/hostname:22": general, "-v:22": general, "-v": general, "[-v]:22": general,
		"root@nas": general, "root@nas:22": general, "ssh://nas": general, "ssh://nas:22": general, "nas/24": general, "my nas": general, "nas:ssh": general, "nas:": general, "": general,
		"nas:0":         "The port must be a number from 1 to 65535, such as nas.local:22.",
		"nas:70000":     "The port must be a number from 1 to 65535, such as nas.local:22.",
		"münchen.local": "RunnerHub cannot use a host name with letters such as ü. Enter the machine's IP address instead.",
	} {
		_, err := (SSH{}).ScanHostKey(t.Context(), address)
		if !errors.Is(err, ErrInvalidAddress) || err.Error() != want || publicerr.Describe(err) != want {
			t.Errorf("ScanHostKey(%q) = %v, want %s", address, err, want)
		}
	}
	for address, want := range map[string]string{
		"nas": "nas 22", "nas.example:2222": "nas.example 2222", " 192.0.2.1:22 ": "192.0.2.1 22", "2001:db8::1": "2001:db8::1 22",
		"[2001:db8::1]:2222": "2001:db8::1 2222", "[2001:db8::1]": "2001:db8::1 22", "[fe80::1%eth0]:22": "fe80::1%eth0 22",
	} {
		if host, port, err := splitAddress(address); err != nil || host+" "+port != want {
			t.Errorf("splitAddress(%q) = %q %q %v, want %q", address, host, port, err, want)
		}
	}
}
