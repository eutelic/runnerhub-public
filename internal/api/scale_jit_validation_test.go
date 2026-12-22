package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

type scaleJITFakeCatalog struct{ apiFakeCatalog }

func (c scaleJITFakeCatalog) ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (githubrunner.Catalog, error) {
	return c, nil
}
func (c scaleJITFakeCatalog) ListRepositories(ctx context.Context, scope core.GitHubScope) ([]githubrunner.Repository, error) {
	return c.ListRunnerGroupRepositories(ctx, scope.Owner, 9)
}
func (scaleJITFakeCatalog) GetRunnerGroup(context.Context, string, int64) (githubrunner.RunnerGroup, error) {
	return githubrunner.RunnerGroup{ID: 9, Name: "org-group", Visibility: "selected"}, nil
}

func (scaleJITFakeCatalog) ListRunnerGroupRepositories(context.Context, string, int64) ([]githubrunner.Repository, error) {
	return []githubrunner.Repository{{ID: 1, FullName: "Acme/App", Private: true}}, nil
}

func encodeTestScaleJITConfig(t *testing.T, agentID int64, agentName string, poolID int64, githubURL string) string {
	t.Helper()
	return encodeTestScaleJITConfigWithEphemeral(t, agentID, agentName, poolID, githubURL, true)
}

func encodeTestScaleJITConfigWithEphemeral(t *testing.T, agentID int64, agentName string, poolID int64, githubURL string, ephemeral any) string {
	t.Helper()
	payload := map[string]any{
		"agentId":   agentID,
		"agentName": agentName,
		"poolId":    poolID,
		"gitHubUrl": githubURL,
	}
	if ephemeral != nil {
		payload["ephemeral"] = ephemeral
	}
	return encodeTestJITPayload(t, payload)
}

func encodeTestJITPayload(t *testing.T, payload map[string]any) string {
	t.Helper()
	runnerJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	outerJSON, err := json.Marshal(map[string]string{
		".runner":      base64.StdEncoding.EncodeToString(runnerJSON),
		".credentials": base64.StdEncoding.EncodeToString([]byte(`{"scheme":"OAuth","data":{"clientId":"test"}}`)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(outerJSON)
}

func setupScaleJITTestService(t *testing.T, pools ...core.RunnerPool) (*Service, *store.SQLite) {
	t.Helper()
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	hub, err := agenthub.New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name: "compute", Provider: "docker", Capabilities: provider.Capabilities{
			Provider:       "docker",
			Capacity:       core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 100 << 30},
			IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
			Labels:         map[string]string{"isolation.container-trusted": "true"},
		},
	}); err != nil {
		t.Fatal(err)
	}
	for _, p := range pools {
		if err := db.UpsertPool(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	return &Service{Store: db, Hub: hub, Catalog: scaleJITFakeCatalog{}, Scheduler: scheduler.Scheduler{Store: db}}, db
}

func TestCreateScaleWorkerValidatesAndAuditsJITBinding(t *testing.T) {
	ctx := context.Background()
	res := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	repoPool := core.RunnerPool{
		ID: "pool-repo", Name: "repo",
		Scope:     core.GitHubScope{Kind: core.ScopeRepository, Owner: "Acme", Repository: "App"},
		Isolation: core.IsolationContainerTrusted, Resources: res, MaxConcurrency: 2, RunnerGroupID: 7,
	}
	orgPool := core.RunnerPool{
		ID: "pool-org", Name: "org",
		Scope:     core.GitHubScope{Kind: core.ScopeOrganization, Owner: "Acme"},
		Isolation: core.IsolationContainerTrusted, Resources: res, MaxConcurrency: 2, RunnerGroupID: 9,
		AllowedRepositories: []string{"Acme/App"}, GitHubInstallationID: 7, Labels: []string{"shared"}, ScaleSetName: "shared",
	}
	svc, db := setupScaleJITTestService(t, repoPool, orgPool)
	handler := svc.Handler()

	post := func(poolID, runnerName string, runnerID int64, jit, repo string) *httptest.ResponseRecorder {
		t.Helper()
		payload, err := json.Marshal(createScaleWorkerRequest{
			RunnerName:     runnerName,
			JITConfig:      jit,
			GitHubRunnerID: runnerID,
			Repository:     repo,
		})
		if err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/"+poolID+"/scale-workers", strings.NewReader(string(payload))))
		return w
	}

	// Valid repo-scoped JIT config (case-insensitive owner/repo).
	validRepoJIT := encodeTestScaleJITConfig(t, 101, "runner-repo-1", 7, "https://github.com/acme/app")
	if w := post("pool-repo", "runner-repo-1", 101, validRepoJIT, ""); w.Code != http.StatusAccepted {
		t.Fatalf("valid repo jit: status=%d body=%s", w.Code, w.Body.String())
	}

	// Valid org-scoped JIT config.
	validOrgJIT := encodeTestScaleJITConfig(t, 102, "runnerhub-pool-org.1", 9, "https://github.com/acme/")
	if w := post("pool-org", "runnerhub-pool-org.1", 102, validOrgJIT, "Acme/App"); w.Code != http.StatusAccepted {
		t.Fatalf("valid org jit: status=%d body=%s", w.Code, w.Body.String())
	}

	// Unpadded base64 + BOM + string IDs + string ephemeral should also be accepted.
	bomRunner := append([]byte("\xef\xbb\xbf"), []byte(`{"ephemeral":"true","agentId":"103","agentName":"runner-bom","poolId":"7","gitHubUrl":"https://github.com/acme/app"}`)...)
	outerBOM, _ := json.Marshal(map[string]string{".runner": base64.RawStdEncoding.EncodeToString(bomRunner)})
	bomJIT := base64.RawStdEncoding.EncodeToString(outerBOM)
	if w := post("pool-repo", "runner-bom", 103, bomJIT, ""); w.Code != http.StatusAccepted {
		t.Fatalf("valid BOM jit: status=%d body=%s", w.Code, w.Body.String())
	}

	// Non-warm creates must never fail on any encoding of ephemeral; warm creates
	// must accept boolean and string truthy values and reject false/missing/invalid.
	for _, tc := range []struct {
		name      string
		ephemeral any
		warm      bool
		wantOK    bool
	}{
		{"non-warm false bool", false, false, true},
		{"non-warm false string", "false", false, true},
		{"non-warm True string", "True", false, true},
		{"non-warm empty string", "", false, true},
		{"non-warm omitted", nil, false, true},
		{"non-warm unexpected", "unexpected", false, true},
		{"warm true bool", true, true, true},
		{"warm true string", "true", true, true},
		{"warm True string", "True", true, true},
		{"warm false bool", false, true, false},
		{"warm false string", "false", true, false},
		{"warm empty string", "", true, false},
		{"warm omitted", nil, true, false},
		{"warm unexpected", "unexpected", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			jit := encodeTestScaleJITConfigWithEphemeral(t, 200, "r-eph", 7, "https://github.com/acme/app", tc.ephemeral)
			err := validateScaleWorkerJITConfig(repoPool, createScaleWorkerRequest{
				RunnerName:     "r-eph",
				JITConfig:      jit,
				GitHubRunnerID: 200,
				Warm:           tc.warm,
			})
			if (err == nil) != tc.wantOK {
				t.Fatalf("validateScaleWorkerJITConfig(%s) = %v, wantOK=%t", tc.name, err, tc.wantOK)
			}
		})
	}

	// Rejected cases must return 4xx and be audited without leaking the raw JIT config.
	cases := []struct {
		name       string
		poolID     string
		runnerName string
		runnerID   int64
		repo       string
		jit        string
		wantStatus int
		wantDetail string
	}{
		{
			name: "malformed base64", poolID: "pool-repo", runnerName: "r1", runnerID: 1,
			jit: "not-valid-base64!!!", wantStatus: http.StatusBadRequest, wantDetail: "base64",
		},
		{
			name: "missing .runner", poolID: "pool-repo", runnerName: "r1", runnerID: 1,
			jit:        base64.StdEncoding.EncodeToString([]byte(`{"other":"value"}`)),
			wantStatus: http.StatusBadRequest, wantDetail: ".runner",
		},
		{
			name: "mismatched runnerName", poolID: "pool-repo", runnerName: "claimed", runnerID: 11,
			jit:        encodeTestScaleJITConfig(t, 11, "actual-other", 7, "https://github.com/acme/app"),
			wantStatus: http.StatusForbidden, wantDetail: "runnerName",
		},
		{
			name: "mismatched agentId", poolID: "pool-repo", runnerName: "r1", runnerID: 11,
			jit:        encodeTestScaleJITConfig(t, 99, "r1", 7, "https://github.com/acme/app"),
			wantStatus: http.StatusForbidden, wantDetail: "agentId",
		},
		{
			name: "mismatched runnerGroupId", poolID: "pool-org", runnerName: "r1", runnerID: 11, repo: "Acme/App",
			jit:        encodeTestScaleJITConfig(t, 11, "r1", 999, "https://github.com/acme"),
			wantStatus: http.StatusForbidden, wantDetail: "runnerGroupId",
		},
		{
			name: "different repository scope", poolID: "pool-repo", runnerName: "r1", runnerID: 11,
			jit:        encodeTestScaleJITConfig(t, 11, "r1", 7, "https://github.com/evil/repo"),
			wantStatus: http.StatusForbidden, wantDetail: "scope",
		},
		{
			name: "org jit used on repo pool", poolID: "pool-repo", runnerName: "r1", runnerID: 11,
			jit:        encodeTestScaleJITConfig(t, 11, "r1", 7, "https://github.com/acme"),
			wantStatus: http.StatusForbidden, wantDetail: "scope",
		},
		{
			name: "different organization scope", poolID: "pool-org", runnerName: "r1", runnerID: 11, repo: "Acme/App",
			jit:        encodeTestScaleJITConfig(t, 11, "r1", 9, "https://github.com/evil"),
			wantStatus: http.StatusForbidden, wantDetail: "scope",
		},
		{
			name: "repo jit used on org pool", poolID: "pool-org", runnerName: "r1", runnerID: 11, repo: "Acme/App",
			jit:        encodeTestScaleJITConfig(t, 11, "r1", 9, "https://github.com/acme/app"),
			wantStatus: http.StatusForbidden, wantDetail: "scope",
		},
		{
			name: "wrong organization host", poolID: "pool-org", runnerName: "r1", runnerID: 11,
			jit: encodeTestScaleJITConfig(t, 11, "r1", 9, "https://example.com/acme"), wantStatus: http.StatusForbidden, wantDetail: "github.com",
		},
		{
			name: "other pool in same group", poolID: "pool-org", runnerName: "runnerhub-other.1", runnerID: 11,
			jit: encodeTestScaleJITConfig(t, 11, "runnerhub-other.1", 9, "https://github.com/acme"), wantStatus: http.StatusForbidden, wantDetail: "organization pool",
		},
		{
			name: "missing organization runner id", poolID: "pool-org", runnerName: "runnerhub-pool-org.1",
			jit: encodeTestScaleJITConfig(t, 11, "runnerhub-pool-org.1", 9, "https://github.com/acme"), wantStatus: http.StatusForbidden, wantDetail: "githubRunnerId",
		},
		{
			name: "non-https github url", poolID: "pool-repo", runnerName: "r1", runnerID: 11,
			jit:        encodeTestScaleJITConfig(t, 11, "r1", 7, "http://github.com/acme/app"),
			wantStatus: http.StatusForbidden, wantDetail: "https",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := post(tc.poolID, tc.runnerName, tc.runnerID, tc.jit, tc.repo)
			if w.Code != tc.wantStatus {
				t.Fatalf("status=%d want=%d body=%s", w.Code, tc.wantStatus, w.Body.String())
			}
			events, err := db.ListAudit(ctx, 20)
			if err != nil {
				t.Fatal(err)
			}
			var found bool
			for _, ev := range events {
				if ev.Action == "scale_request_worker" && ev.ResourceID == tc.poolID && ev.Result == "denied" && strings.Contains(ev.SafeDetail, tc.wantDetail) {
					if strings.Contains(ev.SafeDetail, tc.jit) {
						t.Fatalf("audit leaked raw jitConfig: %s", ev.SafeDetail)
					}
					found = true
					break
				}
			}
			if !found {
				t.Fatalf("expected denied audit event containing %q, got %+v", tc.wantDetail, events)
			}
		})
	}
}
