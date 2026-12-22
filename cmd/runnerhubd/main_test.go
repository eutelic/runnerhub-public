package main

import (
	"context"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestNewPairedAuthenticatorUsesServerDeviceIDNotDisplayName(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	tokA := "AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	tokB := "BBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB"
	if _, err := registry.Request(tokA, "RunnerHub MCP · laptop", "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Request(tokB, "RunnerHub MCP · laptop", "10.0.0.2"); err != nil {
		t.Fatal(err)
	}
	for _, e := range registry.List() {
		if err := registry.Decide(e.RequestID, "approve-operator"); err != nil {
			t.Fatal(err)
		}
	}
	authenticator := newPairedAuthenticator(registry)
	pA, okA := authenticator(tokA)
	pB, okB := authenticator(tokB)
	if !okA || !okB {
		t.Fatalf("expected both paired devices to authenticate: %v %v", okA, okB)
	}
	if pA.Name == "mcp:RunnerHub MCP · laptop" || pB.Name == "mcp:RunnerHub MCP · laptop" {
		t.Fatalf("principal name used client-chosen display name: %q / %q", pA.Name, pB.Name)
	}
	if pA.ID == "" || pB.ID == "" || pA.Name != "mcp:"+pA.ID || pB.Name != "mcp:"+pB.ID || pA.Name == pB.Name {
		t.Fatalf("two devices with same display name shared principal identity %q", pA.Name)
	}
	if pA.DisplayName != "RunnerHub MCP · laptop" || pB.DisplayName != "RunnerHub MCP · laptop" {
		t.Fatalf("display names not preserved: %q / %q", pA.DisplayName, pB.DisplayName)
	}
}

func TestMigrateLegacyRunnerPools(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	legacy := core.RunnerPool{ID: "legacy", Name: "legacy", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1, Image: images.LegacyDefaultRunnerImage}
	custom := legacy
	custom.ID = "custom"
	custom.Name = "custom"
	custom.Image = "ghcr.io/acme/custom:latest"
	if err := st.UpsertPool(ctx, legacy); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPool(ctx, custom); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, core.Worker{
		ID: "legacy-worker", PoolID: legacy.ID, ProviderID: "docker",
		State: core.WorkerBusy, Resources: legacy.Resources,
	}); err != nil {
		t.Fatal(err)
	}

	if err := migrateLegacyRunnerPools(ctx, st); err != nil {
		t.Fatal(err)
	}

	got, err := st.GetPool(ctx, legacy.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Image != images.DefaultRunnerImage {
		t.Fatalf("legacy image=%q, want %q", got.Image, images.DefaultRunnerImage)
	}
	got, err = st.GetPool(ctx, custom.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Image != custom.Image {
		t.Fatalf("custom image unexpectedly changed to %q", got.Image)
	}
	worker, err := st.GetWorker(ctx, "legacy-worker")
	if err != nil {
		t.Fatal(err)
	}
	if worker.Isolation != core.IsolationContainerTrusted {
		t.Fatalf("legacy worker isolation=%q, want %q", worker.Isolation, core.IsolationContainerTrusted)
	}
}

func TestStartOIDCProxyUnixListener(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	sockPath := filepath.Join(t.TempDir(), "oidc.sock")
	authm := auth.New(auth.Config{TrustOIDCHeaders: true})
	handler := authm.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := auth.PrincipalFrom(r.Context())
		if p.Name != "alice" || p.Role != auth.RoleAdmin {
			http.Error(w, "unexpected principal", http.StatusForbidden)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))

	if err := startOIDCProxyUnixListener(ctx, sockPath, handler); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(sockPath)
	if err != nil {
		t.Fatal(err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Fatalf("socket perm=%o, want 0600", perm)
	}

	client := &http.Client{
		Transport: &http.Transport{
			DialContext: func(dialCtx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(dialCtx, "unix", sockPath)
			},
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://unix/api/v1/pools", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-RunnerHub-User", "alice")
	req.Header.Set("X-RunnerHub-Role", "admin")
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("status=%d, want 204", resp.StatusCode)
	}
}
