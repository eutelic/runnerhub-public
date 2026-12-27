package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestPoolAdmissionWeightSettings(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pool := core.RunnerPool{
		ID: "p", Name: "pool", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"},
		Labels: []string{"runnerhub"}, Isolation: core.IsolationContainerTrusted, MaxConcurrency: 2, RunnerGroupID: 1,
	}
	if err := db.UpsertPool(ctx, pool); err != nil {
		t.Fatal(err)
	}
	handler := (&Service{Store: db, Catalog: apiFakeCatalog{}, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin,operator:operator")})}).Handler()
	posted := func(weight int) string {
		p := pool
		p.AdmissionWeight = weight
		body, err := json.Marshal(p)
		if err != nil {
			t.Fatal(err)
		}
		return string(body)
	}
	const patch, post = "PATCH /api/v1/pools/p/resources", "POST /api/v1/pools"
	for _, tc := range []struct {
		route, body, token string
		status, stored     int
	}{
		{patch, `{"admissionWeight":5}`, "operator", 403, 0},
		{patch, `{"admissionWeight":0}`, "admin", 400, 0},
		{patch, `{"admissionWeight":-1}`, "admin", 400, 0},
		{patch, `{"admissionWeight":11}`, "admin", 400, 0},
		{patch, `{"admissionWeight":10}`, "admin", 200, 10},
		{patch, `{"admissionWeight":5}`, "admin", 200, 5},
		{patch, `{"autoTuneResources":true}`, "operator", 200, 5},
		{patch, `{"admissionWeight":1}`, "operator", 403, 5},
		// Clients that predate the field post the pool without it.
		{post, posted(0), "operator", 201, 5},
		{post, posted(5), "operator", 201, 5},
		{post, posted(6), "operator", 403, 5},
		{post, posted(1), "operator", 403, 5},
		{post, posted(-1), "admin", 400, 5},
		{post, posted(11), "admin", 400, 5},
		{post, posted(6), "admin", 201, 6},
		{patch, `{"admissionWeight":1}`, "admin", 200, 0}, // the default is not stored
		{post, posted(1), "operator", 201, 0},
	} {
		method, path, _ := strings.Cut(tc.route, " ")
		req := httptest.NewRequest(method, path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+tc.token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		got, err := db.GetPool(ctx, pool.ID)
		if err != nil || w.Code != tc.status || got.AdmissionWeight != tc.stored {
			t.Fatalf("%s %s as %s: %d %s; stored weight %d, want %d and %d (%v)", tc.route, tc.body, tc.token, w.Code, w.Body, got.AdmissionWeight, tc.status, tc.stored, err)
		}
	}
	events, err := db.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	for action, detail := range map[string]string{"update_pool_resources": "admissionWeight=10 ", "create_pool": "admissionWeight=6 "} {
		if !slices.ContainsFunc(events, func(e core.AuditEvent) bool {
			return e.Action == action && strings.Contains(e.SafeDetail, detail)
		}) {
			t.Errorf("no %s audit entry with %q", action, detail)
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/pools/recommendations", nil)
	req.Header.Set("Authorization", "Bearer operator")
	handler.ServeHTTP(w, req)
	if !strings.Contains(w.Body.String(), `"admissionFairness":false`) {
		t.Fatalf("recommendations omit the fairness state: %d %s", w.Code, w.Body)
	}
}

// Pools written before weights existed read as weight 1 and are written back
// without the field. An older controller that knows no weight ignores it.
func TestPoolAdmissionWeightRecordCompatibility(t *testing.T) {
	var old core.RunnerPool
	if err := json.Unmarshal([]byte(`{"id":"p","name":"pool","maxConcurrency":2}`), &old); err != nil {
		t.Fatal(err)
	}
	if row, err := json.Marshal(old); err != nil || old.AdmissionTurnSize() != 1 || strings.Contains(string(row), "admissionWeight") {
		t.Fatalf("turn size %d, row %s, err %v", old.AdmissionTurnSize(), row, err)
	}
	for stored, want := range map[int]int{-3: 1, 0: 1, 1: 1, 7: 7, 10: 10, 500: 10} {
		if got := (core.RunnerPool{AdmissionWeight: stored}).AdmissionTurnSize(); got != want {
			t.Errorf("stored weight %d gives turns of %d, want %d", stored, got, want)
		}
	}
}
