package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"log"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubappsetup"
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
	retired := legacy
	retired.ID, retired.Name = "retired", "retired"
	retired.Image = "ghcr.io/actions/actions-runner:2.337.0@sha256:e5496277be5d09bc968b3d64911b74e219ac4a3f2edce956a3ecf9271bea1ef4"
	if err := st.UpsertPool(ctx, retired); err != nil {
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
	got, err = st.GetPool(ctx, retired.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Image != images.DefaultRunnerImage {
		t.Fatalf("retired default=%q, want %q", got.Image, images.DefaultRunnerImage)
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

func TestEnterpriseServer(t *testing.T) {
	for api, want := range map[string]bool{
		"https://api.github.com": false, "https://API.github.com/": false, "https://api.octo.ghe.com": false,
		"https://github.example.com/api/v3": true, "https://api.github.com.example.com": true, "": true,
	} {
		if got := enterpriseServer(api); got != want {
			t.Errorf("%q: got %t", api, got)
		}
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

func TestLoadAPIKeysRefusesReusedCredentials(t *testing.T) {
	const viewer = "0123456789abcdef0123456789abcdef"
	deployerDir := t.TempDir()
	env := func(overrides map[string]string) func(string) string {
		values := map[string]string{"RUNNERHUB_API_KEYS": "admin:admin:a", "RUNNERHUB_VIEWER_KEY": viewer}
		maps.Copy(values, overrides)
		return func(name string) string { return values[name] }
	}
	keys, err := loadAPIKeys(env(nil), "", deployerDir)
	if err != nil || keys[viewer].Role != auth.RoleViewer || keys["admin"].Role != auth.RoleAdmin {
		t.Fatalf("keys=%d err=%v", len(keys), err)
	}
	for _, name := range []string{"RUNNERHUB_ENROLLMENT_TOKEN", "RUNNERHUB_AGENT_SECRET", "RUNNERHUB_ADMIN_KEY", "RUNNERHUB_SCALESET_KEY", "RUNNERHUB_GITHUB_CLIENT_SECRET", "RUNNERHUB_ALERT_WEBHOOK_TOKEN", "RUNNERHUB_ALERT_WEBHOOK_SIGNING_SECRET"} {
		_, err := loadAPIKeys(env(map[string]string{name: viewer}), "", deployerDir)
		if err == nil || !strings.Contains(err.Error(), name) || strings.Contains(err.Error(), viewer) {
			t.Errorf("%s: err=%v", name, err)
		}
		// Without a viewer key, any combination keeps starting.
		if _, err := loadAPIKeys(env(map[string]string{name: viewer, "RUNNERHUB_VIEWER_KEY": ""}), viewer, deployerDir); err != nil {
			t.Errorf("%s without a viewer key: %v", name, err)
		}
	}
	// A saved key that cannot be read stops startup only when it has to be compared.
	unreadable := t.TempDir()
	if err := os.MkdirAll(filepath.Join(unreadable, "secrets", "truenas-api-key"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := loadAPIKeys(env(nil), "", unreadable); err == nil {
		t.Error("an unreadable saved key was ignored")
	}
	if _, err := loadAPIKeys(env(map[string]string{"RUNNERHUB_VIEWER_KEY": " "}), "", unreadable); err != nil {
		t.Errorf("without a viewer key: %v", err)
	}
}

// Without API keys, loopback callers are admins: a typo must not cause that.
func TestStartupChecksRefuseASpecWithoutUsableKeys(t *testing.T) {
	for spec, ok := range map[string]bool{"": true, "  ": false, "\t\n": false, "0123456789abcdef:admin": true, "bad,0123456789abcdef:admin": true,
		"secret-key": false, "secret-key:admni:me": false, ":admin:local-admin": false, ",": false} {
		// The two checks main makes before it opens the database, in its order.
		err := auth.CheckSecretLengths(func(name string) string { return map[string]string{"RUNNERHUB_API_KEYS": spec}[name] })
		if err == nil {
			err = checkAPIKeys(spec)
		}
		if (err == nil) != ok {
			t.Errorf("%q: err = %v", spec, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret-key") {
			t.Errorf("%q: the error shows the key", spec)
		}
	}
}

func TestKeylessModeIsLogged(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	keys := map[string]auth.Principal{"k": {Name: "k", Role: auth.RoleViewer}}
	for name, tc := range map[string]struct {
		keys    map[string]auth.Principal
		session auth.SessionAuthenticator
		want    bool
	}{
		"keyless":        {want: true},
		"API key":        {keys: keys},
		"GitHub sign-in": {session: func(*http.Request) (auth.Principal, bool) { return auth.Principal{}, false }},
	} {
		out.Reset()
		buildAuthManager(registry, tc.session, tc.keys, "")
		if got := strings.Contains(out.String(), "WARNING: no API key"); got != tc.want {
			t.Errorf("%s: warned = %v, output %q", name, got, out.String())
		}
	}
}

// An install that signs people in through a proxy can have a GitHub App without
// a client secret. It must still be able to say where its dashboard is.
func TestProxySignInUsesPublicURL(t *testing.T) {
	const publicURL = "http://runnerhub.example"
	t.Setenv("RUNNERHUB_TRUST_OIDC_HEADERS", "true")
	t.Setenv("RUNNERHUB_OIDC_PROXY_UNIX_SOCKET", "/unused.sock")
	if m := newGitHubBrowserAuth("client", "", "app", publicURL, "", "", "", false, nil); m != nil {
		t.Fatal("GitHub sign-in is on without a client secret")
	}
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, _, _ := buildAuthManager(registry, nil, nil, publicURL)
	h := m.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	for origin, want := range map[string]int{publicURL: 200, "http://evil.example": 403} {
		r := httptest.NewRequest("POST", "http://127.0.0.1:8080/api/v1/maintenance/pause", nil)
		r.Header.Set("X-RunnerHub-User", "alice")
		r.Header.Set("X-RunnerHub-Role", "admin")
		r.Header.Set("Origin", origin)
		rec := httptest.NewRecorder()
		if h.ServeHTTP(rec, r.WithContext(auth.WithTrustedOIDCProxy(r.Context()))); rec.Code != want {
			t.Errorf("from %s = %d %s, want %d", origin, rec.Code, rec.Body, want)
		}
	}
}

// Browsers leave a default port out of the Origin they send, so every use of the
// address has to. An ordinary address must reach GitHub exactly as written.
func TestPublicURLWorksWithAnyPort(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	for raw, want := range map[string]struct{ base, origin string }{
		"https://rh.example":       {"https://rh.example", "https://rh.example"},
		"https://rh.example/":      {"https://rh.example", "https://rh.example"},
		" https://RH.example ":     {"https://RH.example", "https://rh.example"},
		"https://rh.example/base/": {"https://rh.example/base", "https://rh.example"},
		"https://rh.example:":      {"https://rh.example", "https://rh.example"},
		"https://rh.example:443":   {"https://rh.example", "https://rh.example"},
		"https://rh.example:443/x": {"https://rh.example/x", "https://rh.example"},
		"http://rh.example:80":     {"http://rh.example", "http://rh.example"},
		"https://rh.example:80":    {"https://rh.example:80", "https://rh.example:80"},
		"https://rh.example:8443":  {"https://rh.example:8443", "https://rh.example:8443"},
		"http://[2001:db8::1]:80":  {"http://[2001:db8::1]", "http://[2001:db8::1]"},
		"http://[2001:db8::1]:":    {"http://[2001:db8::1]", "http://[2001:db8::1]"},
		"http://[2001:DB8:0::0:1]": {"http://[2001:DB8:0::0:1]", "http://[2001:db8::1]"},
		"http://[2001:db8::443]":   {"http://[2001:db8::443]", "http://[2001:db8::443]"},
	} {
		t.Setenv("RUNNERHUB_GITHUB_AUTH_STATE_DIR", t.TempDir())
		publicURL := publicURLFrom(func(string) string { return raw })
		browser := newGitHubBrowserAuth("client", "secret", "app", publicURL, "", "", "", false, nil)
		browser.SetAdminAuthorizer(func(string) bool { return true })
		login := httptest.NewRecorder()
		browser.BeginLogin(login, httptest.NewRequest("GET", "/auth/github/login", nil))
		to, err := url.Parse(login.Header().Get("Location"))
		if err != nil {
			t.Fatal(err)
		}
		if got := to.Query().Get("redirect_uri"); got != want.base+"/auth/github/callback" {
			t.Errorf("%q: callback %q", raw, got)
		}
		authm, _, _ := buildAuthManager(registry, nil, map[string]auth.Principal{"k": {Role: auth.RoleAdmin}}, publicURL)
		api := authm.Middleware(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		for origin, own := range map[string]bool{want.origin: true, want.origin + "1": false, "https://evil.example": false} {
			r := httptest.NewRequest("POST", "http://127.0.0.1:8080/api/v1/maintenance/pause", nil)
			r.Header.Set("Origin", origin)
			r.Header.Set("Authorization", "Bearer k")
			claim := httptest.NewRecorder()
			if browser.IssueClaim(claim, r); (claim.Code == http.StatusOK) != own {
				t.Errorf("%q: claim form from %s = %d", raw, origin, claim.Code)
			}
			// Without a key, so that the cross-site check applies.
			r.Header.Del("Authorization")
			change := httptest.NewRecorder()
			if api.ServeHTTP(change, r); (change.Code != http.StatusForbidden) != own {
				t.Errorf("%q: change from %s = %d", raw, origin, change.Code)
			}
		}
	}
	for _, raw := range []string{"", "https://", "https://:443", "rh.example:443", "http://[::1"} {
		if got := publicURLFrom(func(string) string { return raw }); got != raw {
			t.Errorf("%q became %q", raw, got)
		}
	}
}

// Without proxy sign-in a missing client secret is still a mistake.
func TestStartupRefusesPartialGitHubSignIn(t *testing.T) {
	t.Parallel()
	out, err := runStartup(t, t.TempDir(), "RUNNERHUB_GITHUB_APP_CLIENT_ID=client")
	if err == nil || !strings.Contains(out, "GitHub browser auth requires") {
		t.Fatalf("err=%v output=%s", err, out)
	}
}

// TestStartupProcess is the server process for runStartup.
func TestStartupProcess(t *testing.T) {
	if os.Getenv("RUNNERHUB_TEST_STARTUP") == "" {
		t.Skip("helper process")
	}
	os.Args = os.Args[:1]
	main()
}

// runStartup starts the server process with a valid configuration plus the given
// settings, and returns its output once it exits. A server that keeps running
// fails the test.
func runStartup(t *testing.T, dir string, settings ...string) (string, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStartupProcess$")
	cmd.Env = append([]string{"RUNNERHUB_TEST_STARTUP=1", "RUNNERHUB_DB=" + filepath.Join(dir, "runnerhub.db"),
		"RUNNERHUB_ENROLLMENT_TOKEN=enrollment-0123456789", "RUNNERHUB_AGENT_SECRET=agent-secret-0123456789-0123456789",
		"RUNNERHUB_API_KEYS=admin-key-0123456789:admin:a", "RUNNERHUB_GITHUB_CLIENT_SECRET=",
		"RUNNERHUB_GITHUB_APP_DIR=" + filepath.Join(dir, "app"), "RUNNERHUB_PUBLIC_URL=http://127.0.0.1",
		"RUNNERHUB_GITHUB_API_URL=http://127.0.0.1:1", "RUNNERHUB_DEPLOYER_BOOTSTRAP_ROOT=" + filepath.Join(dir, "deployer"),
		"RUNNERHUB_HTTP_ADDR=127.0.0.1:0", "RUNNERHUB_ALLOW_INSECURE_HTTP=true"}, settings...)
	out, err := cmd.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("the server kept running, output=%s", out)
	}
	return string(out), err
}

// The database is not touched, so an upgrade refused this way can be undone.
func TestStartupRefusesShortSecrets(t *testing.T) {
	t.Parallel()
	for setting, value := range map[string]string{
		"RUNNERHUB_ENROLLMENT_TOKEN": "abc",
		"RUNNERHUB_AGENT_SECRET":     "abc",
		"RUNNERHUB_ADMIN_KEY":        "abc",
		"RUNNERHUB_SCALESET_KEY":     "abc",
		"RUNNERHUB_VIEWER_KEY":       "abc",
		"RUNNERHUB_API_KEYS":         "abc:admin:a",
	} {
		t.Run(setting, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			out, err := runStartup(t, dir, setting+"="+value)
			if err == nil || !strings.Contains(out, setting) || !strings.Contains(out, "openssl rand -hex 32") || strings.Contains(out, "abc") {
				t.Fatalf("err=%v output=%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "runnerhub.db")); !os.IsNotExist(err) {
				t.Fatalf("the database was opened: %v", err)
			}
		})
	}
}

// A typo in the only API key setting must not start the server, or touch the
// database on the way to refusing.
func TestStartupRefusesAPIKeysWithoutAUsableKey(t *testing.T) {
	t.Parallel()
	for name, spec := range map[string]string{"no role": "secret-key-0123456789", "misspelled role": "secret-key-0123456789:admni",
		"empty key": ":admin:local-admin", "comma": ",", "only spaces": "  "} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			out, err := runStartup(t, dir, "RUNNERHUB_API_KEYS="+spec)
			if err == nil || !strings.Contains(out, "RUNNERHUB_API_KEYS") || strings.Contains(out, "secret-key") {
				t.Fatalf("err=%v output=%s", err, out)
			}
			if _, err := os.Stat(filepath.Join(dir, "runnerhub.db")); !os.IsNotExist(err) {
				t.Fatalf("the database was opened: %v", err)
			}
		})
	}
}

// An empty allowlist would let pools use any image.
func TestStartupRefusesImageAllowlistWithoutImages(t *testing.T) {
	t.Parallel()
	out, err := runStartup(t, t.TempDir(), "RUNNERHUB_ALLOWED_IMAGES= , ")
	if err == nil || !strings.Contains(out, "RUNNERHUB_ALLOWED_IMAGES names no image") {
		t.Fatalf("err=%v output=%s", err, out)
	}
}

// A mistyped age must not delete history, so it stops the start before the
// database is opened.
func TestStartupRefusesShortHistoryRetention(t *testing.T) {
	t.Parallel()
	for value, want := range map[string]string{
		"149": "RUNNERHUB_HISTORY_RETENTION_DAYS: history must be kept for at least 150 days",
		"-1":  "RUNNERHUB_HISTORY_RETENTION_DAYS must be a non-negative integer",
		"30d": "RUNNERHUB_HISTORY_RETENTION_DAYS must be a non-negative integer",
	} {
		dir := t.TempDir()
		out, err := runStartup(t, dir, "RUNNERHUB_HISTORY_RETENTION_DAYS="+value)
		if err == nil || !strings.Contains(out, want) {
			t.Errorf("%s: err=%v output=%s", value, err, out)
		}
		if _, err := os.Stat(filepath.Join(dir, "runnerhub.db")); !os.IsNotExist(err) {
			t.Errorf("%s: the database was opened: %v", value, err)
		}
	}
}

func TestHistoryRetentionSetting(t *testing.T) {
	for value, want := range map[string]time.Duration{"": 0, "0": -1, "150": 150 * 24 * time.Hour, " 365 ": 365 * 24 * time.Hour} {
		t.Setenv("RUNNERHUB_HISTORY_RETENTION_DAYS", value)
		if got := historyRetentionEnv("RUNNERHUB_HISTORY_RETENTION_DAYS"); got != want {
			t.Errorf("%q: %v, want %v", value, got, want)
		}
	}
}

func TestAllowedImages(t *testing.T) {
	for value, want := range map[string][]string{
		"":                 {images.DefaultRunnerImage},
		" one:1 ,, two:2 ": {"one:1", "two:2"},
		"one:1,ghcr.io/actions/actions-runner:2.337.0@sha256:e5496277be5d09bc968b3d64911b74e219ac4a3f2edce956a3ecf9271bea1ef4": {images.DefaultRunnerImage, "one:1"},
		",":   nil,
		" \t": nil,
	} {
		t.Setenv("RUNNERHUB_ALLOWED_IMAGES", value)
		got, err := allowedImages()
		if (err != nil) != (want == nil) || !slices.Equal(slices.Sorted(maps.Keys(got)), want) {
			t.Errorf("%q: images=%v err=%v, want %v", value, got, err, want)
		}
	}
}

// Credentials saved by the dashboard are not in the environment, so the whole
// startup has to be exercised.
func TestStartupRefusesViewerKeyMatchingSavedSecret(t *testing.T) {
	const viewer = "0123456789abcdef0123456789abcdef"
	private, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	app := githubappsetup.Credentials{AppID: 1, Slug: "runnerhub-test", ClientID: "client", ClientSecret: " " + viewer + "\n",
		PrivateKey: pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(private)})}
	for name, tc := range map[string]struct {
		save func(dir string) error
		want string
	}{
		"GitHub App": {func(dir string) error { return githubappsetup.Save(filepath.Join(dir, "app"), app) },
			"must differ from the client secret of the GitHub App saved in RUNNERHUB_GITHUB_APP_DIR"},
		"TrueNAS API key": {func(dir string) error { return saveDeployerSecret(dir, "truenas-api-key", viewer) },
			"must differ from the TrueNAS API key saved for the deployer"},
		"maintenance key": {func(dir string) error { return saveDeployerSecret(dir, "runnerhub-maintenance-key", viewer) },
			"must differ from the maintenance key saved for the deployer"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := tc.save(dir); err != nil {
				t.Fatal(err)
			}
			out, err := runStartup(t, dir, "RUNNERHUB_VIEWER_KEY="+viewer)
			if err == nil || !strings.Contains(out, "RUNNERHUB_VIEWER_KEY "+tc.want) || strings.Contains(out, viewer) {
				t.Fatalf("err=%v output=%s", err, strings.ReplaceAll(out, viewer, "<viewer key>"))
			}
		})
	}
}

func saveDeployerSecret(dir, name, value string) error {
	secrets := filepath.Join(dir, "deployer", "secrets")
	if err := os.MkdirAll(secrets, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(secrets, name), []byte(value+"\n"), 0o600)
}

func TestDeployerCanBeTurnedOff(t *testing.T) {
	for value, want := range map[string]bool{"": true, "true": true, "false": false} {
		t.Setenv("RUNNERHUB_DEPLOYER_ENABLED", value)
		if got := newDeployerBootstrap(t.TempDir()) != nil; got != want {
			t.Errorf("RUNNERHUB_DEPLOYER_ENABLED=%q: enabled %v, want %v", value, got, want)
		}
	}
}
