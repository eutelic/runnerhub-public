package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestRevokeHostCredentialsAndHeartbeatRotation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	hub, err := agenthub.New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name: "compute-1", Provider: "docker",
		Capabilities: provider.Capabilities{Provider: "docker"},
	})
	if err != nil {
		t.Fatal(err)
	}

	svc := &Service{
		Store: db,
		Hub:   hub,
		Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
			"viewer-key":   {Name: "viewer", Role: auth.RoleViewer},
			"operator-key": {Name: "operator", Role: auth.RoleOperator},
			"admin-key":    {Name: "admin", Role: auth.RoleAdmin},
		}}),
	}
	handler := svc.Handler()

	// Heartbeat with initial token rotates to t2.
	hbBody, _ := json.Marshal(agent.Heartbeat{HostID: enrolled.HostID, Capabilities: provider.Capabilities{Provider: "docker"}})
	hbReq := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/heartbeat", strings.NewReader(string(hbBody)))
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	res := hbReq(enrolled.AgentToken)
	if res.Code != http.StatusNoContent {
		t.Fatalf("heartbeat status=%d body=%s", res.Code, res.Body.String())
	}
	rotated := res.Header().Get("X-RunnerHub-Agent-Token")
	if rotated == "" || rotated == enrolled.AgentToken {
		t.Fatalf("expected rotated token header, got %q", rotated)
	}

	// The rotation response above may have been lost: replaying the superseded
	// initial token inside the overlap re-delivers the same current token
	// without rotating again or extending its lifetime.
	replay := hbReq(enrolled.AgentToken)
	if replay.Code != http.StatusNoContent {
		t.Fatalf("overlap heartbeat status=%d body=%s", replay.Code, replay.Body.String())
	}
	if got := replay.Header().Get("X-RunnerHub-Agent-Token"); got != rotated {
		t.Fatalf("lost rotation must be recovered with the unchanged current token, got %q want %q", got, rotated)
	}

	// Once the current token has been used, the superseded token authenticates
	// during the overlap but is never handed a token.
	cmdReq := httptest.NewRequest(http.MethodGet, "/api/v1/agent/commands?host_id="+enrolled.HostID, nil)
	cmdReq.Header.Set("Authorization", "Bearer "+rotated)
	cmdRes := httptest.NewRecorder()
	handler.ServeHTTP(cmdRes, cmdReq)
	if cmdRes.Code != http.StatusOK {
		t.Fatalf("commands with rotated token: status=%d body=%s", cmdRes.Code, cmdRes.Body.String())
	}
	replay = hbReq(enrolled.AgentToken)
	if replay.Code != http.StatusNoContent {
		t.Fatalf("overlap heartbeat status=%d body=%s", replay.Code, replay.Body.String())
	}
	if got := replay.Header().Get("X-RunnerHub-Agent-Token"); got != "" {
		t.Fatalf("superseded token must not receive a token once the current one was used, got %q", got)
	}

	// Only admin may revoke host credentials.
	revokeReq := func(hostID, key string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/hosts/"+hostID+"/revoke-credentials", nil)
		req.Header.Set("Authorization", "Bearer "+key)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}
	if w := revokeReq(enrolled.HostID, "viewer-key"); w.Code != http.StatusForbidden {
		t.Fatalf("viewer revoke: status=%d want=403", w.Code)
	}
	if w := revokeReq(enrolled.HostID, "operator-key"); w.Code != http.StatusForbidden {
		t.Fatalf("operator revoke: status=%d want=403", w.Code)
	}
	if w := revokeReq("missing-host", "admin-key"); w.Code != http.StatusNotFound {
		t.Fatalf("missing host revoke: status=%d want=404", w.Code)
	}
	if w := revokeReq(enrolled.HostID, "admin-key"); w.Code != http.StatusOK {
		t.Fatalf("admin revoke: status=%d want=200 body=%s", w.Code, w.Body.String())
	}

	// Both current and overlap tokens are rejected immediately after revocation.
	if w := hbReq(rotated); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked current token heartbeat: status=%d want=401", w.Code)
	}
	if w := hbReq(enrolled.AgentToken); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked overlap token heartbeat: status=%d want=401", w.Code)
	}

	// Audit event is recorded.
	events, err := db.ListAudit(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	var audited bool
	for _, ev := range events {
		if ev.Action == "revoke_host_credentials" && ev.ResourceID == enrolled.HostID && ev.Result == "ok" {
			audited = true
			break
		}
	}
	if !audited {
		t.Fatalf("expected revoke_host_credentials audit event, got %+v", events)
	}

	// Host API response must not expose internal credential generation fields.
	hostsReq := httptest.NewRequest(http.MethodGet, "/api/v1/hosts", nil)
	hostsReq.Header.Set("Authorization", "Bearer viewer-key")
	hostsRes := httptest.NewRecorder()
	handler.ServeHTTP(hostsRes, hostsReq)
	if hostsRes.Code != http.StatusOK {
		t.Fatalf("list hosts: status=%d", hostsRes.Code)
	}
	body := hostsRes.Body.String()
	for _, secretField := range []string{"tokenGeneration", "previousTokenGeneration", "previousTokenExpiresAt", "credentialsRevokedAt"} {
		if strings.Contains(body, secretField) {
			t.Fatalf("hosts response leaked internal field %q: %s", secretField, body)
		}
	}

	// Revoking an archived host returns 409 Conflict.
	if err := db.UpsertHost(ctx, core.Host{ID: "archived-1", Name: "old", State: core.HostArchived}); err != nil {
		t.Fatal(err)
	}
	if w := revokeReq("archived-1", "admin-key"); w.Code != http.StatusConflict {
		t.Fatalf("archived host revoke: status=%d want=409", w.Code)
	}
}

// flakyHostUpdater is the production store shape with UpdateHost failing on
// demand, as when the database is briefly locked or unreachable.
type flakyHostUpdater struct {
	store.Store
	inner store.HostUpdater
	fail  atomic.Bool
}

func (f *flakyHostUpdater) UpdateHost(ctx context.Context, id string, mutate func(*core.Host) error) (core.Host, error) {
	if f.fail.Load() {
		return core.Host{}, errors.New("database is locked")
	}
	return f.inner.UpdateHost(ctx, id, mutate)
}

func TestAgentStorageFailureIsRetryable503NotUnauthorized(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	flaky := &flakyHostUpdater{Store: db, inner: db}
	hub, err := agenthub.New(flaky, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name: "compute-1", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t2, err := hub.RotateToken(ctx, enrolled.HostID, enrolled.AgentToken)
	if err != nil || t2 == "" {
		t.Fatalf("rotate: %q %v", t2, err)
	}
	handler := (&Service{Store: db, Hub: hub}).Handler()
	commands := func(token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/agent/commands?host_id="+enrolled.HostID, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		return w
	}

	flaky.fail.Store(true)
	res := commands(t2) // first use of the new generation cannot be recorded
	if res.Code != http.StatusServiceUnavailable {
		t.Fatalf("storage failure must be a retryable 503, got %d body=%s", res.Code, res.Body.String())
	}
	if res.Header().Get("Retry-After") == "" {
		t.Fatal("503 should carry Retry-After")
	}
	if res := commands("forged.token.value"); res.Code != http.StatusUnauthorized {
		t.Fatalf("a malformed credential is still 401, got %d", res.Code)
	}
	flaky.fail.Store(false)
	if res := commands(t2); res.Code != http.StatusOK {
		t.Fatalf("the agent's retry with the same credential must succeed, got %d body=%s", res.Code, res.Body.String())
	}
}
