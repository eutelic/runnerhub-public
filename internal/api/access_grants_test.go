package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/store"
)

// accessFixture serves the real handler with an owner session ("boss") and
// one granted session per role ("viewer", "operator", "admin").
type accessEnv struct {
	http.Handler
	store store.Store
	svc   *Service
	dir   string // GitHub auth state
}

func accessFixture(t *testing.T) accessEnv {
	t.Helper()
	dir := t.TempDir()
	write := func(name string, v any) {
		t.Helper()
		data, ok := v.([]byte)
		if !ok {
			var err error
			if data, err = json.Marshal(v); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	record := func(login string) map[string]any {
		return map[string]any{"login": login, "token": "token-" + login, "csrf": "csrf-" + login, "expiresAt": time.Now().Add(time.Hour)}
	}
	ids := map[string]int{"viewer": 1, "operator": 2, "admin": 3}
	granted, grants := map[string]any{}, []map[string]any{}
	for role, id := range ids {
		s := record(role)
		s["grantId"], s["userId"] = "grant-"+role, id
		granted[role] = s
		grants = append(grants, map[string]any{"id": "grant-" + role, "kind": "user", "name": role, "githubId": id,
			"role": role, "createdAt": time.Now(), "createdBy": "boss"})
	}
	write(githubauth.OwnerFileName, []byte("boss\n"))
	write(githubauth.GrantsFileName, map[string]any{"version": 1, "grants": grants})
	write("github-sessions.json", map[string]any{"version": 1, "sessions": map[string]any{"boss": record("boss")}, "grantedSessions": granted})

	oauth, err := githubauth.New(githubauth.Config{
		ClientID: "Iv1.test", ClientSecret: "test", AppSlug: "runnerhub-test", PublicURL: "https://runnerhub.test", StateDir: dir,
		HTTPClient: &http.Client{Transport: mcpOAuthTransport(func(r *http.Request) (*http.Response, error) {
			login := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer token-")
			status, body := 200, any(map[string]any{"id": ids[login], "login": login})
			switch r.URL.Path {
			case "/user":
			case "/users/friend":
				body = map[string]any{"id": 9, "login": "friend", "type": "User"}
			default:
				status, body = 404, map[string]any{}
			}
			data, _ := json.Marshal(body)
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(data))), Header: http.Header{}, Request: r}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	registry, err := mcpaccess.New(filepath.Join(dir, "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := &Service{Store: st, MCP: registry, GitHubAuth: oauth, DeployerBootstrap: &deployer.BootstrapManager{Root: t.TempDir()},
		Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin-key:admin:ops"), SessionAuthenticator: oauth.Authenticate})}
	oauth.SetAccessAuditor(AuditGitHubAccess(st))
	return accessEnv{svc.Handler(), st, svc, dir}
}

func accessCall(h http.Handler, sid, method, path, body string, csrf bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://runnerhub.test"+path, strings.NewReader(body))
	if sid == "admin-key" {
		req.Header.Set("Authorization", "Bearer admin-key")
	} else {
		req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: sid})
	}
	if csrf {
		req.Header.Set("X-RunnerHub-CSRF", "csrf-"+sid)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestGrantedRolesAreEnforcedAndAudited(t *testing.T) {
	h := accessFixture(t)
	st := h.store
	const pause = `{"reason":"test","ttlSeconds":600}`
	for _, tc := range []struct {
		method, path, body string
		allowed            string // lowest role allowed, or "owner"
		ok                 int    // status for those allowed
	}{
		{"GET", "/api/v1/pools", "", "viewer", 200},
		{"GET", "/api/v1/audit", "", "viewer", 200},
		{"POST", "/api/v1/hosts/drain", "{}", "operator", 200},
		{"GET", "/api/v1/deployer/status", "", "admin", 200},
		{"GET", "/api/v1/access-grants", "", "owner", 200},
		{"POST", "/api/v1/access-grants", `{"kind":"user","name":"friend","role":"admin"}`, "owner", 201},
		{"DELETE", "/api/v1/access-grants/none", "", "owner", 404},
		{"GET", "/mcp/connections", "", "owner", 200},
		{"POST", "/api/v1/deployer/install", "{}", "owner", 503},
		{"POST", "/api/v1/github/organization-pools", `{"organization":"acme","allowedRepositories":[]}`, "owner", 503},
		{"GET", "/auth/github/install", "", "owner", 302},
	} {
		rank := map[string]int{"viewer": 1, "operator": 2, "admin": 3, "boss": 4, "owner": 4}
		for _, who := range []string{"viewer", "operator", "admin", "boss"} {
			want := tc.ok
			if rank[who] < rank[tc.allowed] {
				want = http.StatusForbidden // Signed in, but not allowed.
			}
			if rec := accessCall(h, who, tc.method, tc.path, tc.body, true); rec.Code != want {
				t.Errorf("%s %s as %s = %d %s, want %d", tc.method, tc.path, who, rec.Code, rec.Body, want)
			}
		}
		want := http.StatusUnauthorized
		if tc.path == "/auth/github/install" {
			want = http.StatusFound // To the sign-in page.
		}
		if rec := accessCall(h, "nobody", tc.method, tc.path, tc.body, true); rec.Code != want {
			t.Errorf("%s %s signed out = %d, want %d", tc.method, tc.path, rec.Code, want)
		}
	}
	// Only one pause can be active, so the owner finds the admin's.
	for _, step := range []struct {
		who  string
		want int
	}{{"viewer", 403}, {"operator", 403}, {"admin", 202}, {"boss", 409}} {
		if rec := accessCall(h, step.who, "POST", "/api/v1/maintenance/pause", pause, true); rec.Code != step.want {
			t.Errorf("pause as %s = %d %s, want %d", step.who, rec.Code, rec.Body, step.want)
		}
	}
	for _, who := range []string{"operator", "boss"} {
		if rec := accessCall(h, who, "POST", "/api/v1/hosts/drain", "{}", false); rec.Code != http.StatusUnauthorized {
			t.Errorf("%s changed state without CSRF: %d", who, rec.Code)
		}
	}
	events, err := st.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range events {
		seen[e.Actor+" "+e.Action] = true
	}
	for _, want := range []string{"github:operator bulk_drain", "github:admin bulk_drain", "github:boss bulk_drain",
		"github:admin pause_runner_admission", "github:boss add_access_grant"} {
		if !seen[want] {
			t.Errorf("no audit event %q in %v", want, seen)
		}
	}
	if seen["github:viewer bulk_drain"] {
		t.Error("viewer action audited as done")
	}
}

func TestOwnerManagesGrantsOverHTTP(t *testing.T) {
	h := accessFixture(t)
	st := h.store
	if rec := accessCall(h, "boss", "POST", "/api/v1/access-grants", `{"kind":"user","name":"friend","role":"viewer"}`, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("grant added without CSRF: %d", rec.Code)
	}
	// Managing access needs the owner's own session, not just any admin key.
	if rec := accessCall(h, "admin-key", "GET", "/api/v1/access-grants", "", false); rec.Code != http.StatusForbidden {
		t.Fatalf("API key listed grants: %d", rec.Code)
	}
	rec := accessCall(h, "boss", "POST", "/api/v1/access-grants", `{"kind":"user","name":"friend","role":"viewer"}`, true)
	var added githubauth.AccessGrant
	if err := json.Unmarshal(rec.Body.Bytes(), &added); err != nil || rec.Code != http.StatusCreated || added.GitHubID != 9 {
		t.Fatalf("add = %d %s", rec.Code, rec.Body)
	}
	if rec := accessCall(h, "viewer", "GET", "/api/v1/pools", "", false); rec.Code != http.StatusOK {
		t.Fatalf("viewer = %d", rec.Code)
	}
	if rec := accessCall(h, "boss", "DELETE", "/api/v1/access-grants/grant-viewer", "", true); rec.Code != http.StatusNoContent {
		t.Fatalf("remove = %d %s", rec.Code, rec.Body)
	}
	if rec := accessCall(h, "viewer", "GET", "/api/v1/pools", "", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("session outlived its grant: %d", rec.Code)
	}
	var list []githubauth.AccessGrant
	rec = accessCall(h, "boss", "GET", "/api/v1/access-grants", "", false)
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil || len(list) != 3 {
		t.Fatalf("list = %d %s", rec.Code, rec.Body)
	}
	events, err := st.ListAudit(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var log []string
	for _, e := range events {
		log = append(log, e.Actor+" "+e.Action+" "+e.SafeDetail)
	}
	for _, want := range []string{"github:boss add_access_grant viewer for user friend", "github:boss remove_access_grant viewer for user viewer"} {
		if !strings.Contains(strings.Join(log, "\n"), want) {
			t.Errorf("no audit %q in %q", want, log)
		}
	}
}

// bearerAndSession sends both an admin API key and a browser session. The API
// key decides the request's principal; the session proves who the owner is.
func bearerAndSession(h http.Handler, sid, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "https://runnerhub.test"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer admin-key")
	req.Header.Set("X-RunnerHub-CSRF", "csrf-"+sid)
	req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: sid})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestOwnerActionsAreAuditedAsTheVerifiedOwner(t *testing.T) {
	h := accessFixture(t)
	h.svc.Catalog = sharedCatalog()
	if err := h.store.UpsertPool(t.Context(), sharedPool()); err != nil {
		t.Fatal(err)
	}
	rec := bearerAndSession(h, "boss", "POST", "/api/v1/access-grants", `{"kind":"user","name":"friend","role":"viewer"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("add = %d %s", rec.Code, rec.Body)
	}
	for _, call := range [][3]string{
		{"DELETE", "/api/v1/access-grants/grant-viewer", ""},
		{"POST", "/api/v1/pools/pool-org/learning/reset", ""},
		{"PATCH", "/api/v1/pools/pool-org/resources", `{"maxConcurrency":2}`},
		{"PUT", "/api/v1/pools/pool-org/image", `{"image":"ghcr.io/eutelic/runner@sha256:` + strings.Repeat("a", 64) + `"}`},
		{"POST", "/api/v1/github/organization-pools", `{"organization":"acme","enabled":false}`},
	} {
		if rec := bearerAndSession(h, "admin", call[0], call[1], call[2]); rec.Code != http.StatusForbidden {
			t.Errorf("%s %s with a granted admin session = %d %s", call[0], call[1], rec.Code, rec.Body)
		}
		if rec := bearerAndSession(h, "boss", call[0], call[1], call[2]); rec.Code >= 300 {
			t.Errorf("%s %s = %d %s", call[0], call[1], rec.Code, rec.Body)
		}
	}
	events, err := h.store.ListAudit(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, e := range events {
		seen[e.Action] = true
		if want := "github:boss"; e.Actor != want && e.Action != "access_session_ended" {
			t.Errorf("%s audited as %q, want %q", e.Action, e.Actor, want)
		}
	}
	for _, action := range []string{"add_access_grant", "remove_access_grant", "access_session_ended", "reset_resource_learning",
		"update_pool_resources", "update_pool_image", "configure_organization_pool"} {
		if !seen[action] {
			t.Errorf("no %s event in %v", action, seen)
		}
	}
}

func TestMCPConnectionsAndWorkerApprovalsByRole(t *testing.T) {
	h := accessFixture(t)
	const pending = "0123456789abcdef0123456789abcdef0123456789abcdef"
	if _, err := h.svc.MCP.Request(pending, "laptop", "192.0.2.1"); err != nil {
		t.Fatal(err)
	}
	device := h.svc.MCP.List()[0].RequestID
	form := func(who, action string) int {
		body := url.Values{"id": {device}, "action": {action}, "csrf": {"csrf-" + who}}
		req := httptest.NewRequest("POST", "https://runnerhub.test/mcp/connections", strings.NewReader(body.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Origin", "https://runnerhub.test")
		if who == "admin-key" {
			req.Header.Set("Authorization", "Bearer admin-key")
		} else {
			req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: who})
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for who, want := range map[string]int{"nobody": 401, "viewer": 403, "operator": 403, "admin": 403} {
		if code := form(who, "approve-viewer"); code != want {
			t.Errorf("POST /mcp/connections as %s = %d, want %d", who, code, want)
		}
	}
	if h.svc.MCP.List()[0].Approved {
		t.Fatal("a refused request approved the device")
	}
	if code := form("admin-key", "approve-viewer"); code != http.StatusSeeOther || !h.svc.MCP.List()[0].Approved {
		t.Errorf("API key approval = %d", code)
	}
	if code := form("boss", "revoke"); code != http.StatusSeeOther || len(h.svc.MCP.List()) != 0 {
		t.Errorf("owner revocation = %d", code)
	}

	// Operators may start workers, so they may also approve one start.
	app, err := h.svc.Auth.WorkerApprovals().Request("device-id", "laptop", "pool-a", "acme/app", "", false)
	if err != nil {
		t.Fatal(err)
	}
	decide := "/api/v1/mcp/worker-approvals/" + app.ID + "/decide"
	for _, step := range []struct {
		who  string
		csrf bool
		want int
	}{{"nobody", true, 401}, {"viewer", true, 403}, {"operator", false, 401}, {"operator", true, 200}} {
		if rec := accessCall(h, step.who, "POST", decide, `{"action":"approve"}`, step.csrf); rec.Code != step.want {
			t.Errorf("decide as %s csrf=%v = %d %s, want %d", step.who, step.csrf, rec.Code, rec.Body, step.want)
		}
	}
}

func TestAdminKeyStillActsAsOwner(t *testing.T) {
	h := accessFixture(t)
	if rec := accessCall(h, "admin-key", "GET", "/mcp/connections", "", false); rec.Code != http.StatusOK {
		t.Errorf("GET /mcp/connections = %d", rec.Code)
	}
	// Past the owner check, the request lacks the host to install on.
	if rec := accessCall(h, "admin-key", "POST", "/api/v1/deployer/install", "{}", false); rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "select the enrolled Docker host") {
		t.Errorf("POST /api/v1/deployer/install = %d %s", rec.Code, rec.Body)
	}
}

func TestGrantedSessionsStopWithoutAReadableOwner(t *testing.T) {
	h := accessFixture(t)
	owner := filepath.Join(h.dir, githubauth.OwnerFileName)
	pools := func(who string) int { return accessCall(h, who, "GET", "/api/v1/pools", "", false).Code }
	if pools("admin") != 200 || pools("viewer") != 200 {
		t.Fatal("granted sessions refused before the record was damaged")
	}
	if err := errors.Join(os.Remove(owner), os.Mkdir(owner, 0o700)); err != nil {
		t.Fatal(err)
	}
	for _, who := range []string{"viewer", "operator", "admin"} {
		if code := pools(who); code != http.StatusUnauthorized {
			t.Errorf("%s with an unreadable owner record = %d", who, code)
		}
	}
	if code := pools("admin-key"); code != 200 {
		t.Errorf("API key = %d", code)
	}
}

func TestEnrollmentRecordsWhoStartedIt(t *testing.T) {
	h := accessFixture(t)
	hub, err := agenthub.New(h.store, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	h.svc.Hub, h.svc.MachineBootstrapURL = hub, "https://runnerhub.test"
	fail := false
	h.svc.MachineBootstrap = bootstrapAttempt(func(req machinebootstrap.Request, token string) (core.Host, error) {
		resp, err := hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: req.HostName, Provider: "docker"})
		if err != nil || fail {
			return core.Host{}, errors.Join(err, errors.New("SSH failed after enrollment"))
		}
		return h.store.GetHost(context.Background(), resp.HostID)
	})
	body := func(name string) string {
		return `{"address":"` + name + `","user":"u","name":"` + name + `","hostKeyFingerprint":"SHA256:verified","password":"x"}`
	}
	if rec := accessCall(h, "operator", "POST", "/api/v1/hosts/bootstrap", body("one"), true); rec.Code != http.StatusForbidden {
		t.Fatalf("operator enrolled a host: %d", rec.Code)
	}
	if rec := accessCall(h, "admin", "POST", "/api/v1/hosts/bootstrap", body("one"), true); rec.Code != http.StatusCreated {
		t.Fatalf("enroll = %d %s", rec.Code, rec.Body)
	}
	fail = true // The agent joined although its setup failed: still attributable.
	if rec := accessCall(h, "admin", "POST", "/api/v1/hosts/bootstrap", body("two"), true); rec.Code != http.StatusBadGateway {
		t.Fatalf("late enrollment = %d %s", rec.Code, rec.Body)
	}
	if _, err := hub.Enroll(t.Context(), "0123456789abcdef", agent.EnrollRequest{Name: "three", Provider: "docker"}); err != nil {
		t.Fatal(err)
	}
	hosts, err := h.store.ListHosts(t.Context())
	if err != nil || len(hosts) != 3 {
		t.Fatalf("hosts = %+v err=%v", hosts, err)
	}
	want := map[string]string{"one": "github:admin", "two": "github:admin", "three": ""}
	for _, host := range hosts {
		if err := hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: host.ID}); err != nil {
			t.Fatal(err)
		}
		if got, err := h.store.GetHost(t.Context(), host.ID); err != nil || got.EnrolledBy != want[host.Name] {
			t.Errorf("%s enrolled by %q (%v), want %q", host.Name, got.EnrolledBy, err, want[host.Name])
		}
	}
	if rec := accessCall(h, "viewer", "GET", "/api/v1/hosts", "", false); !strings.Contains(rec.Body.String(), `"enrolledBy":"github:admin"`) {
		t.Errorf("host list has no enrolledBy: %s", rec.Body)
	}
	events, err := h.store.ListAudit(t.Context(), 100)
	if err != nil {
		t.Fatal(err)
	}
	enrolled := 0
	for _, e := range events {
		if e.Action == "bootstrap_host" {
			if enrolled++; e.Actor != "github:admin" {
				t.Errorf("enrollment audited as %q", e.Actor)
			}
		}
	}
	if enrolled != 2 {
		t.Errorf("%d enrollment events, want 2", enrolled)
	}
}
