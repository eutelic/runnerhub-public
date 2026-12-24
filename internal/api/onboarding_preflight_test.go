package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/store"
)

type preflightFakeCatalog struct {
	repo githubrunner.Repository
	err  error
}

func (c preflightFakeCatalog) ListRepositories(context.Context, core.GitHubScope) ([]githubrunner.Repository, error) {
	return nil, nil
}
func (c preflightFakeCatalog) GetRepository(context.Context, string, string) (githubrunner.Repository, error) {
	return c.repo, c.err
}
func (c preflightFakeCatalog) ListRunnerGroups(context.Context, string) ([]githubrunner.RunnerGroup, error) {
	return nil, nil
}
func (c preflightFakeCatalog) GetRunnerGroup(context.Context, string, int64) (githubrunner.RunnerGroup, error) {
	return githubrunner.RunnerGroup{}, nil
}
func (c preflightFakeCatalog) ListRunnerGroupRepositories(context.Context, string, int64) ([]githubrunner.Repository, error) {
	return nil, nil
}

type preflightFakeBackend struct {
	githubrunner.Backend
	err error
}

func (b preflightFakeBackend) CheckInstallationActionsRead(context.Context, core.GitHubScope, int64) error {
	return b.err
}

func newPreflightGitHubManager(t *testing.T, handler http.HandlerFunc) *githubauth.Manager {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	sessions, err := json.Marshal(map[string]any{
		"version": 1,
		"sessions": map[string]any{
			"sess-1": map[string]any{
				"login":     "octo",
				"token":     "gho_superSecretSessionToken123456",
				"csrf":      "csrf-1",
				"expiresAt": time.Now().Add(time.Hour),
			},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "github-sessions.json"), sessions, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, githubauth.OwnerFileName), []byte("octo\n"), 0600); err != nil {
		t.Fatal(err)
	}
	mgr, err := githubauth.New(githubauth.Config{
		ClientID:     "client",
		ClientSecret: "secret",
		AppSlug:      "runnerhub",
		PublicURL:    "http://runnerhub.test",
		APIURL:       srv.URL,
		StateDir:     dir,
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return mgr
}

func TestOnboardingPreflightAuthAndInputValidation(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	authMgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("viewer-key:viewer:viewer,operator-key:operator:op,admin-key:admin:admin,scaler-key:scaler:scale"),
		PairedAuthenticator: func(tok string) (auth.Principal, bool) {
			if tok == "mcp-op" {
				return auth.Principal{ID: "id-mcp", Name: "mcp", Role: auth.RoleOperator, MCP: true}, true
			}
			return auth.Principal{}, false
		},
	})
	svc := &Service{Store: st, Auth: authMgr}

	t.Run("auth", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			token  string
			direct bool
			want   int
		}{
			{name: "unauthenticated", token: "", want: http.StatusUnauthorized},
			{name: "viewer rejected", token: "viewer-key", want: http.StatusForbidden},
			{name: "scaler rejected", token: "scaler-key", want: http.StatusForbidden},
			{name: "mcp operator rejected", token: "mcp-op", want: http.StatusForbidden},
			{name: "direct handler without principal rejected", direct: true, want: http.StatusForbidden},
			{name: "operator allowed", token: "operator-key", want: http.StatusOK},
			{name: "admin allowed", token: "admin-key", want: http.StatusOK},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", strings.NewReader(`{"repository":"acme/app"}`))
				req.Header.Set("Content-Type", "application/json")
				if tc.token != "" {
					req.Header.Set("Authorization", "Bearer "+tc.token)
				}
				rr := httptest.NewRecorder()
				if tc.direct {
					svc.onboardingPreflight(rr, req)
				} else {
					svc.Handler().ServeHTTP(rr, req)
				}
				if rr.Code != tc.want {
					t.Fatalf("status=%d want=%d body=%s", rr.Code, tc.want, rr.Body.String())
				}
			})
		}
	})

	t.Run("invalid input", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{name: "unknown field rejected", body: `{"repository":"acme/app","unexpected":true}`},
			{name: "trailing json rejected", body: `{"repository":"acme/app"}{"extra":1}`},
			{name: "missing repo", body: `{}`},
			{name: "invalid repo path traversal", body: `{"repository":"acme/.."}`},
			{name: "invalid repo missing slash", body: `{"repository":"acme"}`},
			{name: "negative installation id", body: `{"repository":"acme/app","installationId":-1}`},
			{name: "negative concurrency", body: `{"repository":"acme/app","maxConcurrency":-2}`},
			{name: "excessive concurrency", body: `{"repository":"acme/app","maxConcurrency":501}`},
			{name: "negative resources", body: `{"repository":"acme/app","resources":{"cpuMillis":-1}}`},
			{name: "unsupported isolation", body: `{"repository":"acme/app","isolation":"hypervisor-unknown"}`},
			{name: "reserved isolation tag", body: `{"repository":"acme/app","tags":["isolation.container-dind"]}`},
			{name: "invalid os", body: `{"repository":"acme/app","os":"linux/bad"}`},
			{name: "invalid arch", body: `{"repository":"acme/app","arch":"amd64;rm"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				req := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", strings.NewReader(tc.body))
				req.Header.Set("Authorization", "Bearer admin-key")
				req.Header.Set("Content-Type", "application/json")
				rr := httptest.NewRecorder()
				svc.Handler().ServeHTTP(rr, req)
				if rr.Code != http.StatusBadRequest {
					t.Fatalf("status=%d want=400 body=%s", rr.Code, rr.Body.String())
				}
			})
		}
	})
}

func TestOnboardingPreflightGitHubChecksAndSanitization(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertHost(ctx, core.Host{
		ID: "h1", Name: "docker-1", Provider: "docker", State: core.HostOnline,
		OS: "linux", Architecture: "amd64",
		Tags:     map[string]string{"isolation.container-trusted": "true"},
		Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
	}); err != nil {
		t.Fatal(err)
	}

	t.Run("session checks permissions visibility and installation", func(t *testing.T) {
		mgr := newPreflightGitHubManager(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/user/installations":
				_, _ = w.Write([]byte(`{"installations":[{"id":7,"account":{"login":"acme","type":"Organization"},"permissions":{"actions":"write"}},{"id":8,"account":{"login":"deniedorg","type":"Organization"},"permissions":{"actions":"none"}}]}`))
			case "/user/installations/7/repositories":
				_, _ = w.Write([]byte(`{"repositories":[{"id":1,"full_name":"acme/private-app","private":true,"default_branch":"main"},{"id":2,"full_name":"acme/public-app","private":false,"default_branch":"main"}]}`))
			case "/user/installations/8/repositories":
				_, _ = w.Write([]byte(`{"repositories":[{"id":3,"full_name":"deniedorg/locked","private":true,"default_branch":"main"}]}`))
			default:
				http.NotFound(w, r)
			}
		})
		svc := &Service{Store: st, GitHubAuth: mgr, Catalog: apiFakeCatalog{}}

		for _, tc := range []struct {
			name       string
			repo       string
			wantReady  bool
			wantStatus string
			wantFix    string
		}{
			{name: "private repo with actions write", repo: "acme/private-app", wantReady: true, wantStatus: "ready"},
			{name: "public repo blocked", repo: "acme/public-app", wantReady: false, wantStatus: "blocked", wantFix: "public-repository-unsupported"},
			{name: "actions none blocked", repo: "deniedorg/locked", wantReady: false, wantStatus: "blocked", wantFix: "github-actions-permission"},
			{name: "repo not granted on installed account", repo: "acme/other", wantReady: false, wantStatus: "blocked", wantFix: "github-repo-not-granted"},
			{name: "account without app installation", repo: "missingorg/repo", wantReady: false, wantStatus: "blocked", wantFix: "github-app-not-installed"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				body, _ := json.Marshal(onboardingPreflightRequest{Repository: tc.repo})
				req := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", bytes.NewReader(body))
				req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "sess-1"})
				req.Header.Set("X-RunnerHub-CSRF", "csrf-1")
				rr := httptest.NewRecorder()
				svc.onboardingPreflight(rr, req)
				if rr.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
				}
				var got onboardingPreflightResponse
				if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
					t.Fatal(err)
				}
				if got.Ready != tc.wantReady || got.Status != tc.wantStatus {
					t.Fatalf("got ready=%v status=%s (fixes=%+v)", got.Ready, got.Status, got.Fixes)
				}
				if tc.wantFix != "" && !slices.ContainsFunc(got.Fixes, func(f onboardingFix) bool { return f.Code == tc.wantFix }) {
					t.Fatalf("expected fix %q in %+v", tc.wantFix, got.Fixes)
				}
				if strings.Contains(rr.Body.String(), "gho_superSecretSessionToken123456") {
					t.Fatal("response leaked session token")
				}
			})
		}
	})

	t.Run("sanitizes secret tokens in upstream errors", func(t *testing.T) {
		secretToken := "github_pat_11ABCDE1234567890_secretValueXYZ"
		svc := &Service{
			Store: st,
			Catalog: preflightFakeCatalog{
				err: errors.New("Authorization: Bearer " + secretToken + " rejected"),
			},
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", strings.NewReader(`{"repository":"acme/app"}`))
		rr := httptest.NewRecorder()
		svc.onboardingPreflight(rr, req)
		if rr.Code != http.StatusOK {
			t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
		}
		raw := rr.Body.String()
		if strings.Contains(raw, secretToken) {
			t.Fatalf("sanitized error leaked secret token: %s", raw)
		}
		if !strings.Contains(raw, "[redacted]") {
			t.Fatalf("expected redaction marker in response: %s", raw)
		}
	})

	t.Run("backend installation actions read check works without session", func(t *testing.T) {
		svcOK := &Service{
			Store:   st,
			Catalog: preflightFakeCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: true, DefaultBranch: "main"}},
			GitHub:  preflightFakeBackend{},
		}
		req := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", strings.NewReader(`{"repository":"acme/app","installationId":15}`))
		rr := httptest.NewRecorder()
		svcOK.onboardingPreflight(rr, req)
		var got onboardingPreflightResponse
		if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		if !got.Ready || got.GitHub.Status != "ready" || got.GitHub.ActionsPermission != "read" {
			t.Fatalf("unexpected backend preflight result: %+v", got)
		}

		svcDenied := &Service{
			Store:   st,
			Catalog: preflightFakeCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: true}},
			GitHub: preflightFakeBackend{err: &githubrunner.QueueFailure{
				Code:    "github-actions-permission",
				Message: "Approve Actions: read with token=secret_should_not_leak",
			}},
		}
		req2 := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", strings.NewReader(`{"repository":"acme/app","installationId":15}`))
		rr2 := httptest.NewRecorder()
		svcDenied.onboardingPreflight(rr2, req2)
		if strings.Contains(rr2.Body.String(), "secret_should_not_leak") {
			t.Fatalf("leaked secret in failure detail: %s", rr2.Body.String())
		}
		var denied onboardingPreflightResponse
		if err := json.Unmarshal(rr2.Body.Bytes(), &denied); err != nil {
			t.Fatal(err)
		}
		if denied.Ready || denied.GitHub.Status != "blocked" {
			t.Fatalf("expected blocked github status, got %+v", denied)
		}
	})
}

func TestOnboardingPreflightHostCapabilitiesLabelRoutingAndReadOnly(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hosts := []core.Host{
		{
			ID: "h-docker", Name: "docker-std", Provider: "docker", State: core.HostOnline,
			OS: "linux", Architecture: "amd64",
			Tags:     map[string]string{"isolation.container-trusted": "true", "fast": "true"},
			Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
		},
		{
			ID: "h-arm", Name: "docker-arm", Provider: "docker", State: core.HostOnline,
			OS: "linux", Architecture: "arm64",
			Tags:     map[string]string{"isolation.container-trusted": "true"},
			Capacity: core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 50 << 30},
		},
		{
			ID: "h-process", Name: "native-linux", Provider: "process", State: core.HostOnline,
			OS: "linux", Architecture: "amd64",
			Tags:     map[string]string{"isolation.host-persistent": "true"},
			Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
		},
		{
			ID: "h-offline", Name: "offline-dind", Provider: "docker", State: core.HostOffline,
			OS: "linux", Architecture: "amd64",
			Tags:     map[string]string{"isolation.container-trusted": "true", "isolation.container-dind": "true"},
			Capacity: core.Resources{CPUMillis: 8000, MemoryBytes: 32 << 30, DiskBytes: 200 << 30},
		},
	}
	for _, h := range hosts {
		if err := st.UpsertHost(ctx, h); err != nil {
			t.Fatal(err)
		}
	}

	// Existing pools: one broken publisher pool missing installation ID, and one org pool serving runnerhub-org.
	existingPools := []core.RunnerPool{
		{
			ID: "pool-pub-missing", Name: "acme-app-publisher",
			Scope:          core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
			Labels:         []string{"runnerhub-publisher"},
			ScaleSetName:   "runnerhub-publisher",
			Isolation:      core.IsolationContainerDinD,
			Resources:      core.Resources{CPUMillis: 2500, MemoryBytes: 8 << 30, DiskBytes: 40 << 30},
			MaxConcurrency: 2, RunnerGroupID: 1, GitHubInstallationID: 0,
		},
		{
			ID: "pool-org-shared", Name: "org-acme-runnerhub-org",
			Scope:          core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"},
			Labels:         []string{"runnerhub-org"},
			ScaleSetName:   "runnerhub-org",
			Isolation:      core.IsolationContainerTrusted,
			Resources:      core.Resources{CPUMillis: 2500, MemoryBytes: 4 << 30, DiskBytes: 20 << 30},
			MaxConcurrency: 2, RunnerGroupID: 5, GitHubInstallationID: 7,
			AllowedRepositories: []string{"acme/app"},
		},
	}
	for _, p := range existingPools {
		if err := st.UpsertPool(ctx, p); err != nil {
			t.Fatal(err)
		}
	}

	svc := &Service{
		Store:   st,
		Catalog: preflightFakeCatalog{repo: githubrunner.Repository{FullName: "acme/app", Private: true}},
		GitHub:  preflightFakeBackend{},
		Policy:  policy.Engine{AllowPrivileged: false},
	}
	svc.setScaleSetStatus("pool-org-shared", "ready", "healthy")

	cases := []struct {
		name           string
		req            onboardingPreflightRequest
		wantReady      bool
		wantStatus     string
		wantEligible   int
		wantMismatches []string
		wantFixCodes   []string
	}{
		{
			name:         "standard amd64 matches docker-std and detects missing install id on existing publisher",
			req:          onboardingPreflightRequest{Repository: "acme/app", InstallationID: 7, Profile: "standard", Arch: "amd64"},
			wantReady:    true,
			wantStatus:   "ready",
			wantEligible: 1,
			wantFixCodes: []string{"pool-installation-missing"},
		},
		{
			name:           "publisher blocked by policy and missing online dind host",
			req:            onboardingPreflightRequest{Repository: "acme/app", InstallationID: 7, Profile: "publisher"},
			wantReady:      false,
			wantStatus:     "blocked",
			wantEligible:   0,
			wantMismatches: []string{"dind"},
			wantFixCodes:   []string{"policy-blocked", "dind-host-required"},
		},
		{
			name:           "windows never silently routes to linux",
			req:            onboardingPreflightRequest{Repository: "acme/app", InstallationID: 7, Profile: "windows"},
			wantReady:      false,
			wantStatus:     "blocked",
			wantEligible:   0,
			wantMismatches: []string{"os"},
			wantFixCodes:   []string{"os-arch-mismatch"},
		},
		{
			name:           "android emulator reports missing kvm capability",
			req:            onboardingPreflightRequest{Repository: "acme/app", InstallationID: 7, Profile: "android-emulator"},
			wantReady:      false,
			wantStatus:     "blocked",
			wantEligible:   0,
			wantMismatches: []string{"kvm"},
			wantFixCodes:   []string{"kvm-host-required"},
		},
		{
			name:         "conflicting runs-on label with org pool is blocked",
			req:          onboardingPreflightRequest{Repository: "acme/app", InstallationID: 7, Profile: "custom", ScaleSetName: "runnerhub-org"},
			wantReady:    false,
			wantStatus:   "blocked",
			wantEligible: 2,
			wantFixCodes: []string{"label-routing-conflict"},
		},
		{
			name:           "excessive resource request flags resource exhaustion",
			req:            onboardingPreflightRequest{Repository: "acme/app", InstallationID: 7, Profile: "standard", Resources: core.Resources{CPUMillis: 32000}},
			wantReady:      false,
			wantStatus:     "blocked",
			wantEligible:   0,
			wantMismatches: []string{"resources"},
			wantFixCodes:   []string{"insufficient-host-capacity"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body, _ := json.Marshal(tc.req)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/onboarding/preflight", bytes.NewReader(body))
			rr := httptest.NewRecorder()
			svc.onboardingPreflight(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
			var got onboardingPreflightResponse
			if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Ready != tc.wantReady || got.Status != tc.wantStatus || got.EligibleHostCount != tc.wantEligible {
				t.Fatalf("got ready=%v status=%s eligible=%d (want %v/%s/%d); fixes=%+v",
					got.Ready, got.Status, got.EligibleHostCount, tc.wantReady, tc.wantStatus, tc.wantEligible, got.Fixes)
			}
			for _, wantCat := range tc.wantMismatches {
				found := slices.ContainsFunc(got.HostChecks, func(hc onboardingHostCapabilityCheck) bool {
					return slices.Contains(hc.Mismatches, wantCat)
				})
				if !found {
					t.Fatalf("expected host mismatch %q in %+v", wantCat, got.HostChecks)
				}
			}
			for _, wantFix := range tc.wantFixCodes {
				if !slices.ContainsFunc(got.Fixes, func(f onboardingFix) bool { return f.Code == wantFix }) {
					t.Fatalf("expected fix %q in %+v", wantFix, got.Fixes)
				}
			}
			if len(got.LabelRoutes) < 2 {
				t.Fatalf("expected label routes for existing pools, got %+v", got.LabelRoutes)
			}
			if len(got.Profiles) != 6 {
				t.Fatalf("expected 6 profile previews, got %d", len(got.Profiles))
			}
		})
	}

	// Verify read-only: pools, hosts, and audit log must be unchanged.
	poolsAfter, err := st.ListPools(ctx)
	if err != nil || len(poolsAfter) != len(existingPools) {
		t.Fatalf("preflight mutated pools: len=%d err=%v", len(poolsAfter), err)
	}
	hostsAfter, err := st.ListHosts(ctx)
	if err != nil || len(hostsAfter) != len(hosts) {
		t.Fatalf("preflight mutated hosts: len=%d err=%v", len(hostsAfter), err)
	}
	audit, err := st.ListAudit(ctx, 20)
	if err != nil || len(audit) != 0 {
		t.Fatalf("preflight wrote audit events: %+v err=%v", audit, err)
	}
}

func TestOnboardingAllowsScheduledHost(t *testing.T) {
	host := core.Host{ID: "h", State: core.HostOnline, Provider: "docker",
		Tags:        map[string]string{"isolation.container-trusted": "true"},
		Capacity:    core.Resources{CPUMillis: 8000, MemoryBytes: 16 << 30, DiskBytes: 100 << 30},
		Unavailable: &core.HostUnavailability{Kind: core.UnavailableSchedule, Reason: "closed until Monday"}}
	pool := core.RunnerPool{Isolation: core.IsolationContainerTrusted, Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	checks, eligible := evaluateOnboardingHosts([]core.Host{host}, nil, pool, "", "")
	if eligible != 1 || len(checks) != 1 || !checks[0].Eligible || checks[0].Unavailable == nil || checks[0].Unavailable.Reason != host.Unavailable.Reason {
		t.Fatalf("expected eligible host with schedule note: %+v", checks)
	}
	pool.GitHubInstallationID = 1
	route := buildPoolRoute(pool, []core.Host{host}, nil, scaleSetStatusResponse{}, time.Now())
	if route.Status != "blocked" || !strings.Contains(route.Detail, "schedule") {
		t.Fatalf("expected route to explain the temporary closure: %+v", route)
	}
}
