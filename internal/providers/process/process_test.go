package process

import (
	"context"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestNativeAndroidEmulatorRechecksKVMBeforeLaunch(t *testing.T) {
	p, err := New(Config{RunnerDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	p.kvmReady = func() bool { return false }
	p.availableResources = func() core.Resources {
		return core.Resources{CPUMillis: 12000, MemoryBytes: 32 << 30, DiskBytes: 100 << 30}
	}
	spec := provider.WorkerSpec{
		WorkerID: "w", PoolID: "p", RunnerName: "runner", JITConfig: "not-real-jit",
		Labels:    []string{core.AndroidEmulatorScaleSet},
		Isolation: core.IsolationHostPersistent,
		Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
	}
	if err := p.Validate(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "KVM") {
		t.Fatalf("missing KVM should prevent launch: %v", err)
	}
	ordinary := spec
	ordinary.Labels = []string{"runnerhub"}
	if err := p.Validate(context.Background(), ordinary); err != nil {
		t.Fatalf("ordinary native job should not require KVM: %v", err)
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		p.kvmReady = func() bool { return true }
		if err := p.Validate(context.Background(), spec); err != nil {
			t.Fatalf("verified Linux amd64 KVM job should be admitted: %v", err)
		}
		p.availableResources = func() core.Resources {
			return core.Resources{CPUMillis: 4000, MemoryBytes: 4 << 30, DiskBytes: 100 << 30}
		}
		if err := p.Validate(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "capacity") {
			t.Fatalf("reduced host RAM must prevent job: %v", err)
		}
		p.availableResources = func() core.Resources {
			return core.Resources{CPUMillis: 12000, MemoryBytes: 32 << 30, DiskBytes: 100 << 30}
		}
		spec.Resources.CPUMillis = 2000
		if err := p.Validate(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "reservation") {
			t.Fatalf("undersized reservation must prevent job: %v", err)
		}
	}
}

func TestCapabilityAdvertisementDoesNotTrustUserTags(t *testing.T) {
	p, err := New(Config{RunnerDir: t.TempDir(), StateDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	p.kvmReady = func() bool { return false }
	p.availableResources = func() core.Resources { return core.Resources{} }
	caps, err := p.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Features["kvm"] || caps.Labels[core.AndroidEmulatorCapabilityTag] == "true" {
		t.Fatal("unavailable KVM must not be advertised as a system capability")
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		p.kvmReady = func() bool { return true }
		caps, err = p.Capabilities(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if !caps.Features["kvm"] || caps.Labels[core.AndroidEmulatorCapabilityTag] != "true" {
			t.Fatal("verified Linux/amd64 KVM must be advertised")
		}
	}
}

func TestDedicatedNativeAgentRejectsOrdinaryJobs(t *testing.T) {
	p, err := New(Config{RunnerDir: t.TempDir(), StateDir: t.TempDir(), AndroidEmulatorOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	p.kvmReady = func() bool { return true }
	p.availableResources = func() core.Resources {
		return core.Resources{CPUMillis: 12000, MemoryBytes: 32 << 30, DiskBytes: 100 << 30}
	}
	spec := provider.WorkerSpec{
		WorkerID: "non-emulator", PoolID: "pool", RunnerName: "runner",
		JITConfig: "fake-but-present", Isolation: core.IsolationHostPersistent,
		Labels:    []string{"runnerhub"},
		Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 20 << 30},
	}
	if err := p.Validate(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "non-emulator") {
		t.Fatalf("dedicated native agent accepted non-emulator job: %v", err)
	}
	spec.Labels = []string{core.AndroidEmulatorScaleSet}
	if runtime.GOOS == "linux" && runtime.GOARCH == "amd64" {
		if err := p.Validate(context.Background(), spec); err != nil {
			t.Fatalf("trusted emulator job rejected: %v", err)
		}
	}
}

func TestDedicatedNativeCapabilityTagCannotBeForged(t *testing.T) {
	p, err := New(Config{RunnerDir: t.TempDir(), StateDir: t.TempDir(), AndroidEmulatorOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	p.kvmReady = func() bool { return false }
	cap, err := p.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if cap.Labels[core.AndroidEmulatorDedicatedTag] != "true" {
		t.Fatal("dedicated native host did not advertise system constraint")
	}
	if cap.Labels[core.AndroidEmulatorCapabilityTag] == "true" {
		t.Fatal("dedicated mode must not claim missing KVM")
	}
}

func TestBuildRunnerEnvExcludesAgentAndParentSecrets(t *testing.T) {
	t.Setenv("PATH", "/usr/local/bin:/usr/bin")
	t.Setenv("HOME", "/home/runner")
	t.Setenv("LANG", "C.UTF-8")
	t.Setenv("LC_ALL", "C.UTF-8")
	t.Setenv("TMPDIR", "/tmp/runner-work")
	t.Setenv("JAVA_HOME", "/usr/lib/jvm/java-17")

	// Secrets and unexpected parent environment variables that must never reach workers.
	forbidden := map[string]string{
		"RUNNERHUB_ENROLLMENT_TOKEN":            "secret-enroll-token",
		"RUNNERHUB_ENROLLMENT_TOKEN_FILE":       "/var/lib/runnerhub/enrollment-token",
		"RUNNERHUB_AGENT_SECRET":                "secret-agent-hmac",
		"RUNNERHUB_ADMIN_KEY":                   "secret-admin-key",
		"RUNNERHUB_API_KEYS":                    "secret-api-keys",
		"RUNNERHUB_CREDENTIAL_FILE":             "/var/lib/runnerhub/agent-credentials.json",
		"RUNNERHUB_CONTROL_PLANE_URL":           "https://runnerhub.internal",
		"RUNNERHUB_PROXMOX_TOKEN_SECRET":        "secret-proxmox-token",
		"RUNNERHUB_GITHUB_APP_PRIVATE_KEY_FILE": "/run/app.pem",
		"AWS_SECRET_ACCESS_KEY":                 "secret-aws-key",
		"GITHUB_TOKEN":                          "ghp_secret_parent_token",
		"UNEXPECTED_PARENT_SECRET":              "top-secret-value",
	}
	for k, v := range forbidden {
		t.Setenv(k, v)
	}
	// Stale/forged parent values for the two explicit job variables must be ignored.
	t.Setenv("RUNNERHUB_WORKER_ID", "stale-parent-worker")
	t.Setenv("ACTIONS_RUNNER_INPUT_JITCONFIG", "stale-parent-jit")

	spec := provider.WorkerSpec{
		WorkerID:  "worker-isolated-1",
		JITConfig: "jit-config-payload",
	}
	envList := buildRunnerEnv(spec, os.LookupEnv)
	got := make(map[string]string, len(envList))
	for _, entry := range envList {
		k, v, ok := strings.Cut(entry, "=")
		if !ok {
			t.Fatalf("malformed env entry %q", entry)
		}
		if _, dup := got[k]; dup {
			t.Fatalf("duplicate env key %q", k)
		}
		got[k] = v
	}

	wantAllowed := map[string]string{
		"PATH":                           "/usr/local/bin:/usr/bin",
		"HOME":                           "/home/runner",
		"LANG":                           "C.UTF-8",
		"LC_ALL":                         "C.UTF-8",
		"TMPDIR":                         "/tmp/runner-work",
		"JAVA_HOME":                      "/usr/lib/jvm/java-17",
		"ACTIONS_RUNNER_INPUT_JITCONFIG": "jit-config-payload",
		"RUNNERHUB_WORKER_ID":            "worker-isolated-1",
	}
	for k, want := range wantAllowed {
		if got[k] != want {
			t.Fatalf("env %s=%q, want %q", k, got[k], want)
		}
	}

	for k, v := range got {
		if _, isForbidden := forbidden[k]; isForbidden {
			t.Fatalf("forbidden parent env var %s leaked into runner env", k)
		}
		if strings.HasPrefix(k, "RUNNERHUB_") && k != "RUNNERHUB_WORKER_ID" {
			t.Fatalf("unexpected RUNNERHUB_* variable %s leaked into runner env", k)
		}
		for fk, fv := range forbidden {
			if strings.Contains(v, fv) {
				t.Fatalf("forbidden secret value from %s leaked in %s", fk, k)
			}
		}
	}
}
