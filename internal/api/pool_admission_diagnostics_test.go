package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestPoolAdmissionDiagnostics(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	svc := &Service{Store: db, AdmissionFairness: true, Auth: auth.New(auth.Config{
		APIKeys: auth.ParseKeys("scale:scaler,viewer:viewer,admin:admin,operator:operator"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			return auth.Principal{Role: auth.RoleViewer, MCP: true}, token == "paired"
		},
	})}
	now := time.Now().UTC()
	resources := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	if err := db.UpsertHost(ctx, core.Host{ID: "host", Provider: "docker", State: core.HostOnline, LastSeenAt: now, Capacity: resources}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"repo", "org", "disabled", "expired"} {
		pool := core.RunnerPool{ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: id},
			ScaleSetDisabled: id == "disabled", MaxConcurrency: 3, Isolation: core.IsolationContainerTrusted, Resources: resources}
		if id == "org" {
			pool.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
			pool.AllowedRepositories = []string{"acme/private"}
		}
		if err := db.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
		svc.setScaleSetStatus(id, "ready", "listener details excluded")
	}
	svc.recordAdmissionIntent("disabled", 1, now.Add(-time.Minute))
	svc.recordAdmissionIntent("expired", 1, now.Add(-admissionDemandTTL))
	svc.recordAdmissionIntent("org", 1, now.Add(-time.Second))
	svc.recordAdmissionIntent("repo", 2, now)
	handler := svc.Handler()
	const base = "/api/v1/pools/health"
	const path = base + "?includeAdmission=true"
	get := func(token, url string, want int) string {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, url, nil)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != want {
			t.Fatalf("GET %s: got %d want %d: %s", url, w.Code, want, w.Body.String())
		}
		return w.Body.String()
	}
	get("", path, http.StatusUnauthorized)
	get("scale", path, http.StatusForbidden)
	get("scale", path+"&pool=repo", http.StatusForbidden)
	for _, url := range []string{base, "/api/v1/pools/repo/health?includeAdmission=true"} {
		if strings.Contains(get("scale", url, http.StatusOK), `"admission":`) {
			t.Fatalf("scaler received diagnostics from %s", url)
		}
	}
	read := func(token, url string) map[string]*scheduler.PoolAdmission {
		t.Helper()
		body := get(token, url, http.StatusOK)
		if strings.Contains(body, "listener details excluded") || strings.Contains(body, "acme/private") {
			t.Fatalf("leaked listener detail or allowlist: %s", body)
		}
		var rows []struct {
			ID        string                   `json:"poolId"`
			Admission *scheduler.PoolAdmission `json:"admission"`
		}
		if err := json.Unmarshal([]byte(body), &rows); err != nil {
			t.Fatal(err)
		}
		out := map[string]*scheduler.PoolAdmission{}
		for _, row := range rows {
			if row.Admission != nil {
				out[row.ID] = row.Admission
			}
		}
		return out
	}
	all := read("viewer", path)
	if len(all) != 3 || all["disabled"] != nil || all["expired"] == nil || all["expired"].Target != nil || all["expired"].Unmet != nil {
		t.Fatalf("wrong active pools or stale report: %+v", all)
	}
	if org := all["org"]; org == nil || org.Scope.Kind != core.ScopeOrganization || org.WaitReason != "none" || len(org.EligibleDomains) != 1 {
		t.Fatalf("organization admission: %+v", org)
	}
	for _, token := range []string{"admin", "operator", "paired"} {
		filtered := read(token, path+"&pool=repo&includeQueue=true")
		row := filtered["repo"]
		if len(filtered) != 1 || row == nil || row.WaitReason != "higher_priority_reservation" || row.MaxConcurrency != 3 || *row.Target != 2 || *row.Unmet != 2 {
			t.Fatalf("filtered out competing org or changed turns: %+v", row)
		}
	}
	svc.scaleSetStatuses["repo"] = scaleSetStatusResponse{State: "ready", UpdatedAt: now.Add(-listenerStatusFreshness - time.Second)}
	if row := read("viewer", path)["repo"]; row.ListenerState != "stale" || row.WaitReason != "missing_listener" {
		t.Fatalf("listener expiry: %+v", row)
	}
}
