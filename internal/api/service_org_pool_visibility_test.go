package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestOrgRunnerAccessErrorExplainsPermission(t *testing.T) {
	for _, status := range []int{403, 404} {
		got := orgRunnerAccessError(fmt.Errorf("wrapped: %w", &githubrunner.CatalogStatusError{Status: status})).Error()
		for _, want := range []string{"Self-hosted runners: read & write", "organization_self_hosted_runners", "organization owner must approve"} {
			if !strings.Contains(got, want) {
				t.Fatalf("status %d message %q missing %q", status, got, want)
			}
		}
		if strings.Contains(strings.ToLower(got), "bearer") || strings.Contains(strings.ToLower(got), "token") {
			t.Fatalf("message leaks credential wording: %q", got)
		}
	}
	other := errors.New("boom")
	if orgRunnerAccessError(other) != other {
		t.Fatal("non-permission errors must pass through")
	}
	if err := orgRunnerAccessError(&githubrunner.CatalogStatusError{Status: 500}); strings.Contains(err.Error(), "Self-hosted") {
		t.Fatalf("500 must not claim a permission problem: %v", err)
	}
}

func TestPoolRoutingConflictsFlagsSharedAndDedicatedPools(t *testing.T) {
	shared := core.RunnerPool{ID: "o", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"},
		Labels: []string{"runnerhub-org"}, AllowedRepositories: []string{"acme/app", "acme/other"}}
	dedicated := core.RunnerPool{ID: "r", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"RunnerHub-Org"}}
	unrelated := core.RunnerPool{ID: "u", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "other"},
		Labels: []string{"runnerhub-publisher"}}
	all := []core.RunnerPool{shared, dedicated, unrelated}
	want := []string{"acme/app"}
	if got := poolRoutingConflicts(shared, all); !reflect.DeepEqual(got, want) {
		t.Fatalf("shared conflicts = %v, want %v", got, want)
	}
	if got := poolRoutingConflicts(dedicated, all); !reflect.DeepEqual(got, want) {
		t.Fatalf("dedicated conflicts = %v, want %v", got, want)
	}
	if got := poolRoutingConflicts(unrelated, all); got != nil {
		t.Fatalf("unrelated conflicts = %v", got)
	}
	dedicated.ScaleSetDisabled = true
	if got := poolRoutingConflicts(shared, []core.RunnerPool{shared, dedicated}); got != nil {
		t.Fatalf("disabled pool must not conflict: %v", got)
	}
}

func TestOrgRunnerAccessErrorKeepsThrottlingAndExplains404(t *testing.T) {
	for _, throttled := range []*githubrunner.CatalogStatusError{{Status: 403, RateLimited: true}, {Status: 429, RateLimited: true}} {
		if err := orgRunnerAccessError(throttled); err != error(throttled) {
			t.Fatalf("throttled %d must pass through, got %v", throttled.Status, err)
		}
	}
	got := orgRunnerAccessError(&githubrunner.CatalogStatusError{Status: 404}).Error()
	if !strings.Contains(got, "still exist") || !strings.Contains(got, "organization_self_hosted_runners") {
		t.Fatalf("404 guidance = %q", got)
	}
}

func TestOnboardingIgnoresOrgPoolsWithoutExplicitMembership(t *testing.T) {
	legacy := core.RunnerPool{ID: "legacy", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}}
	listed := core.RunnerPool{ID: "listed", Scope: core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}, AllowedRepositories: []string{"ACME/App"}}
	got := matchingRepositoryPools("acme", "app", []core.RunnerPool{legacy, listed})
	if len(got) != 1 || got[0].ID != "listed" {
		t.Fatalf("matched = %+v", got)
	}
	if got := matchingRepositoryPools("acme", "other", []core.RunnerPool{legacy, listed}); len(got) != 0 {
		t.Fatalf("empty allowlist matched another repository: %+v", got)
	}
}

func TestRuntimeHealthCarriesRoutingConflictsForPoolsTable(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	base := core.RunnerPool{Labels: []string{"runnerhub-org"}, Isolation: core.IsolationContainerTrusted,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}, MaxConcurrency: 1, RunnerGroupID: 1}
	shared, dedicated := base, base
	shared.ID, shared.Name = "pool-org", "org"
	shared.Scope = core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"}
	shared.AllowedRepositories = []string{"acme/app"}
	dedicated.ID, dedicated.Name = "pool-repo", "repo"
	dedicated.Scope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}
	for _, p := range []core.RunnerPool{shared, dedicated} {
		if err := st.UpsertPool(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{Store: st}
	rr := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/runtime-health", nil))
	var got []struct {
		PoolID           string   `json:"poolId"`
		State            string   `json:"state"`
		RoutingConflicts []string `json:"routingConflicts"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", rr.Code, err, rr.Body.String())
	}
	if len(got) != 2 || got[0].State == "" {
		t.Fatalf("runtime=%+v", got)
	}
	for _, item := range got {
		if !reflect.DeepEqual(item.RoutingConflicts, []string{"acme/app"}) {
			t.Fatalf("pool %s conflicts=%v", item.PoolID, item.RoutingConflicts)
		}
	}
}

func TestOrgRunnerAccessErrorThrottledMessageIsSanitized(t *testing.T) {
	got := orgRunnerAccessError(&githubrunner.CatalogStatusError{Status: 403, RateLimited: true}).Error()
	if !strings.Contains(got, "rate limited") || strings.Contains(got, "Self-hosted") {
		t.Fatalf("throttled message = %q", got)
	}
}
