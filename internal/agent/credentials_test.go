package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/provider"
)

func TestStoredCredentialAllowsRestartWithoutEnrollmentSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cred.json")
	if err := writeCredential(path, storedCredential{HostID: "host-1", Token: "host-token"}); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(ClientConfig{ControlPlaneURL: "https://runnerhub.example.com", CredentialFile: path, Name: "lab", Provider: "docker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.hostID != "host-1" || c.token != "host-token" {
		t.Fatalf("loaded credentials=%q %q", c.hostID, c.token)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0077 != 0 {
		t.Fatalf("credential file is too permissive: %o", info.Mode().Perm())
	}
}
func TestEnrollmentRequiredWithoutStoredCredential(t *testing.T) {
	_, err := NewClient(ClientConfig{ControlPlaneURL: "https://runnerhub.example.com", CredentialFile: filepath.Join(t.TempDir(), "missing.json"), Name: "lab", Provider: "docker"}, nil)
	if err == nil || !strings.Contains(err.Error(), "enrollment token") {
		t.Fatalf("expected enrollment requirement, got %v", err)
	}
}
func TestStoredCredentialNeverContainsEnrollmentSecret(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cred.json")
	c, err := NewClient(ClientConfig{ControlPlaneURL: "https://runnerhub.example.com", EnrollmentToken: "global-enrollment-secret", CredentialFile: path, Name: "lab", Provider: "docker"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.hostID = "host-1"
	c.token = "host-token"
	if err := c.saveCredential(); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "global-enrollment-secret") {
		t.Fatal("bootstrap enrollment secret was persisted")
	}
}

type fakeEnrollProvider struct{}

func (fakeEnrollProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Provider: "process", OS: runtime.GOOS, Architecture: runtime.GOARCH}, nil
}
func (fakeEnrollProvider) Validate(context.Context, provider.WorkerSpec) error { return nil }
func (fakeEnrollProvider) Create(context.Context, provider.WorkerSpec) (provider.WorkerHandle, error) {
	return provider.WorkerHandle{}, nil
}
func (fakeEnrollProvider) Inspect(context.Context, provider.WorkerHandle) (provider.WorkerState, error) {
	return provider.WorkerState{}, nil
}
func (fakeEnrollProvider) Stop(context.Context, provider.WorkerHandle) error   { return nil }
func (fakeEnrollProvider) Delete(context.Context, provider.WorkerHandle) error { return nil }

func TestEnrollDropsEnrollmentTokenFromMemoryAndEnv(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/agent/enroll" {
			http.NotFound(w, r)
			return
		}
		if got := r.Header.Get("Authorization"); got != "Bearer bootstrap-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		_ = json.NewEncoder(w).Encode(EnrollResponse{
			HostID:              "host-1",
			AgentToken:          "per-host-rotating-token",
			PollIntervalSeconds: 2,
		})
	}))
	defer srv.Close()

	t.Setenv("RUNNERHUB_ENROLLMENT_TOKEN", "bootstrap-secret")
	t.Setenv("RUNNERHUB_ENROLLMENT_TOKEN_FILE", "/tmp/bootstrap-secret")

	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.MkdirAll(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(stateDir, 0755); err != nil {
		t.Fatal(err)
	}
	credPath := filepath.Join(stateDir, "agent-credentials.json")
	c, err := NewClient(ClientConfig{
		ControlPlaneURL:   srv.URL,
		EnrollmentToken:   "bootstrap-secret",
		CredentialFile:    credPath,
		Name:              "lab",
		Provider:          "process",
		HTTPClient:        srv.Client(),
		AllowInsecureHTTP: true,
	}, map[string]provider.Provider{"process": fakeEnrollProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.enroll(context.Background(), fakeEnrollProvider{}); err != nil {
		t.Fatal(err)
	}
	if c.cfg.EnrollmentToken != "" {
		t.Fatalf("client retained enrollment token in memory after enroll")
	}
	if v, ok := os.LookupEnv("RUNNERHUB_ENROLLMENT_TOKEN"); ok {
		t.Fatalf("RUNNERHUB_ENROLLMENT_TOKEN remained in env after enroll: %q", v)
	}
	if v, ok := os.LookupEnv("RUNNERHUB_ENROLLMENT_TOKEN_FILE"); ok {
		t.Fatalf("RUNNERHUB_ENROLLMENT_TOKEN_FILE remained in env after enroll: %q", v)
	}
	if runtime.GOOS != "windows" {
		dirInfo, err := os.Stat(stateDir)
		if err != nil {
			t.Fatal(err)
		}
		if perm := dirInfo.Mode().Perm(); perm != 0700 {
			t.Fatalf("credential state dir mode=%04o, want 0700", perm)
		}
		credInfo, err := os.Stat(credPath)
		if err != nil {
			t.Fatal(err)
		}
		if perm := credInfo.Mode().Perm(); perm != 0600 {
			t.Fatalf("credential file mode=%04o, want 0600", perm)
		}
	}
}

func TestLoadCredentialTightensPermissionsAndRejectsSymlink(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cred.json")
	if err := os.WriteFile(path, []byte(`{"hostId":"host-1","token":"host-token"}`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	cred, err := loadCredential(path)
	if err != nil {
		t.Fatal(err)
	}
	if cred.HostID != "host-1" || cred.Token != "host-token" {
		t.Fatalf("loaded credential=%+v", cred)
	}
	if runtime.GOOS != "windows" {
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if perm := info.Mode().Perm(); perm != 0600 {
			t.Fatalf("loadCredential did not tighten mode: got %04o, want 0600", perm)
		}
	}
	link := filepath.Join(dir, "cred-link.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := loadCredential(link); err == nil {
		t.Fatal("symlink credential file was accepted")
	}
}
