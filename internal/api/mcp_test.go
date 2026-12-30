package api

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
)

func TestMCPPairingDashboardApprovalAndRevocation(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("admin-secret:admin:admin"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			id, name, scope, ok := registry.LookupGrant(token)
			if !ok {
				return auth.Principal{}, false
			}
			role := auth.RoleViewer
			if scope == "operator" {
				role = auth.RoleOperator
			}
			return auth.Principal{ID: id, Name: "mcp:" + id, DisplayName: name, Role: role, MCP: true}, true
		},
	})
	svc := &Service{MCP: registry, Auth: mgr}
	h := svc.Handler()
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	makeRequest := func(method, path string, body []byte, authorization, origin, contentType string) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://runnerhub.test"+path, bytes.NewReader(body))
		r.RemoteAddr = "10.0.0.9:2345"
		if authorization != "" {
			r.Header.Set("Authorization", "Bearer "+authorization)
		}
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	pairData, _ := json.Marshal(map[string]string{"name": "Codex Desktop", "token": token})
	res := makeRequest("POST", "/api/v1/mcp/pair/request", pairData, "", "", "application/json")
	if res.Code != 200 || registry.Status(token) != "pending" {
		t.Fatalf("pair status=%d %s", res.Code, res.Body.String())
	}
	res = makeRequest("GET", "/mcp/connections", nil, "", "", "")
	if res.Code != 401 {
		t.Fatalf("unauthenticated page=%d", res.Code)
	}
	res = makeRequest("GET", "/mcp/connections", nil, token, "", "")
	if res.Code != 401 {
		t.Fatalf("unapproved client accessed dashboard: %d", res.Code)
	}
	res = makeRequest("GET", "/mcp/connections", nil, "admin-secret", "", "")
	if res.Code != 200 || !strings.Contains(res.Body.String(), "Codex Desktop") {
		t.Fatalf("admin dashboard=%d %s", res.Code, res.Body.String())
	}
	id := registry.List()[0].RequestID
	form := url.Values{"id": {id}, "action": {"approve-viewer"}}.Encode()
	res = makeRequest("POST", "/mcp/connections", []byte(form), "admin-secret", "https://attacker.test", "application/x-www-form-urlencoded")
	if res.Code != 403 || registry.Status(token) != "pending" {
		t.Fatal("CSRF approval was accepted")
	}
	res = makeRequest("POST", "/mcp/connections", []byte(form), "admin-secret", "http://runnerhub.test", "application/x-www-form-urlencoded")
	if res.Code != 303 || registry.Status(token) != "approved" {
		t.Fatalf("admin approval=%d", res.Code)
	}
	res = makeRequest("GET", "/mcp/connections", nil, token, "", "")
	if res.Code != 403 {
		t.Fatalf("paired approved client accessed admin dashboard: %d", res.Code)
	}
	res = makeRequest("GET", "/api/v1/audit", nil, token, "", "")
	if res.Code != 403 {
		t.Fatalf("viewer accessed restricted endpoint: %d", res.Code)
	}
	id = registry.List()[0].RequestID
	form = url.Values{"id": {id}, "action": {"revoke"}}.Encode()
	res = makeRequest("POST", "/mcp/connections", []byte(form), "admin-secret", "http://runnerhub.test", "application/x-www-form-urlencoded")
	if res.Code != 303 || registry.Status(token) != "unregistered" {
		t.Fatalf("revocation=%d", res.Code)
	}
}

func TestMCPRequestCannotEscalateBySupplyingScope(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{MCP: registry, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin:admin")})}
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32))
	body, _ := json.Marshal(map[string]string{"name": "requester", "token": token, "scope": "operator"})
	req := httptest.NewRequest("POST", "/api/v1/mcp/pair/request", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	svc.Handler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("request failed: %d %s", rec.Code, rec.Body.String())
	}
	entries := registry.List()
	if len(entries) != 1 || entries[0].Approved || entries[0].Scope != "" {
		t.Fatalf("client specified its own privileges: %+v", entries)
	}
}

type mcpOAuthTransport func(*http.Request) (*http.Response, error)

func (f mcpOAuthTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMCPDeviceConsentAfterGitHubLoginUsesBrowserCSRF(t *testing.T) {
	dir := t.TempDir()
	registry, err := mcpaccess.New(filepath.Join(dir, "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://runnerhub.test"
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{5}, 32))
	if _, err := registry.Request(token, "Device with GitHub login", "loopback"); err != nil {
		t.Fatal(err)
	}
	oauth, err := githubauth.New(githubauth.Config{
		ClientID: "Iv1.test", ClientSecret: "test", AppSlug: "runnerhub-test",
		PublicURL: origin, StateDir: dir, Owner: "owner", HTTPClient: &http.Client{Transport: mcpOAuthTransport(func(r *http.Request) (*http.Response, error) {
			payload := ""
			switch r.URL.Path {
			case "/login/oauth/access_token":
				payload = `{"access_token":"fixture-oauth"}`
			case "/user":
				payload = `{"login":"owner"}`
			default:
				t.Fatalf("unexpected OAuth request %s", r.URL)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(payload)), Header: make(http.Header)}, nil
		})},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler := (&Service{MCP: registry, GitHubAuth: oauth, Auth: auth.New(auth.Config{SessionAuthenticator: oauth.Authenticate})}).Handler()
	id := registry.List()[0].RequestID
	link := "/mcp/connections?request=" + id
	fetch := func(path string, cookie *http.Cookie) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, origin+path, nil)
		if cookie != nil {
			req.AddCookie(cookie)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	redirect := fetch(link, nil)
	if redirect.Code != http.StatusFound {
		t.Fatalf("consent did not require login: %d", redirect.Code)
	}
	login := fetch(redirect.Header().Get("Location"), nil)
	session := confirmMCPLogin(t, handler, origin, login, link)
	page := fetch(link, session)
	if got := page.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("approval page referrer policy = %q, want same-origin for browser form POSTs", got)
	}
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || len(match) != 2 {
		t.Fatalf("approval page has no browser CSRF token: %d", page.Code)
	}
	post := func(csrf string) int {
		t.Helper()
		fields := url.Values{"id": {id}, "action": {"approve-viewer"}, "csrf": {csrf}}
		req := httptest.NewRequest(http.MethodPost, origin+"/mcp/connections", strings.NewReader(fields.Encode()))
		req.AddCookie(session)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res.Code
	}
	if got := post("invalid"); got != http.StatusUnauthorized {
		t.Fatalf("invalid browser CSRF returned %d", got)
	}
	if got := post(match[1]); got != http.StatusSeeOther || registry.Status(token) != "approved" {
		t.Fatalf("one-click browser approval returned %d", got)
	}
}

func TestMCPWorkerApprovalLifecycle(t *testing.T) {
	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("admin-key:admin:admin,impostor-key:operator:mcp:dev1,impostor-admin-key:admin:mcp:dev1"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			switch token {
			case "mcp-op-1":
				return auth.Principal{ID: "id-mcp:dev1", Name: "mcp:dev1", Role: auth.RoleOperator, MCP: true}, true
			case "mcp-op-2":
				return auth.Principal{ID: "id-mcp:dev2", Name: "mcp:dev2", Role: auth.RoleOperator, MCP: true}, true
			}
			return auth.Principal{}, false
		},
	})
	handler := (&Service{Auth: mgr}).Handler()

	doReq := func(method, path, bearer, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		var rBody io.Reader
		if body != "" {
			rBody = strings.NewReader(body)
		}
		req := httptest.NewRequest(method, path, rBody)
		req.RemoteAddr = "10.0.0.5:1234"
		if bearer != "" {
			req.Header.Set("Authorization", "Bearer "+bearer)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Paired operator creates a pending worker-start approval.
	createRes := doReq(http.MethodPost, "/api/v1/mcp/worker-approvals", "mcp-op-1", `{"pool_id":"pool-a","repository":"acme/app"}`, nil)
	if createRes.Code != http.StatusCreated {
		t.Fatalf("create approval = %d: %s", createRes.Code, createRes.Body.String())
	}
	var created struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(createRes.Body.Bytes(), &created); err != nil || created.ID == "" || created.Status != "pending" {
		t.Fatalf("unexpected create response: %s (%v)", createRes.Body.String(), err)
	}

	// Paired operator cannot self-approve.
	if res := doReq(http.MethodPost, "/api/v1/mcp/worker-approvals/"+created.ID+"/decide", "mcp-op-1", `{"action":"approve"}`, nil); res.Code != http.StatusForbidden {
		t.Fatalf("self-approve = %d, want 403", res.Code)
	}

	// Another paired device cannot read the approval.
	if res := doReq(http.MethodGet, "/api/v1/mcp/worker-approvals/"+created.ID, "mcp-op-2", "", nil); res.Code != http.StatusNotFound {
		t.Fatalf("other device status = %d, want 404", res.Code)
	}

	// A non-MCP principal that merely shares the device's actor name cannot
	// read the approval, even as an operator or administrator.
	for _, key := range []string{"impostor-key", "impostor-admin-key"} {
		if res := doReq(http.MethodGet, "/api/v1/mcp/worker-approvals/"+created.ID, key, "", nil); res.Code != http.StatusForbidden {
			t.Fatalf("same-named non-MCP principal %s status = %d, want 403", key, res.Code)
		}
	}

	// Even the matching grant must still have operator scope when polling.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/mcp/worker-approvals/"+created.ID, nil)
	req.SetPathValue("id", created.ID)
	viewer := auth.Principal{ID: "id-mcp:dev1", Name: "mcp:dev1", Role: auth.RoleViewer, MCP: true}
	rec := httptest.NewRecorder()
	(&Service{Auth: mgr}).mcpWorkerApprovalStatus(rec, req.WithContext(auth.WithPrincipal(req.Context(), viewer)))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("paired viewer status = %d, want 403", rec.Code)
	}

	// Admin approves the request.
	if res := doReq(http.MethodPost, "/api/v1/mcp/worker-approvals/"+created.ID+"/decide", "admin-key", `{"action":"approve"}`, nil); res.Code != http.StatusOK {
		t.Fatalf("admin approve = %d: %s", res.Code, res.Body.String())
	}

	// Owning device polls and receives the single-use token.
	pollRes := doReq(http.MethodGet, "/api/v1/mcp/worker-approvals/"+created.ID, "mcp-op-1", "", nil)
	if pollRes.Code != http.StatusOK {
		t.Fatalf("poll = %d: %s", pollRes.Code, pollRes.Body.String())
	}
	var polled struct {
		Status string `json:"status"`
		Token  string `json:"token"`
	}
	if err := json.Unmarshal(pollRes.Body.Bytes(), &polled); err != nil || polled.Status != "approved" || polled.Token == "" {
		t.Fatalf("unexpected poll response: %s (%v)", pollRes.Body.String(), err)
	}

	// Without token, worker start is rejected by auth middleware.
	if res := doReq(http.MethodPost, "/api/v1/pools/pool-a/workers", "mcp-op-1", `{"repository":"acme/app"}`, nil); res.Code != http.StatusForbidden {
		t.Fatalf("worker start without approval token = %d, want 403", res.Code)
	}

	// With token, auth middleware accepts and consumes it (handler returns 503 because GitHub is nil in this unit test, proving auth passed).
	if res := doReq(http.MethodPost, "/api/v1/pools/pool-a/workers", "mcp-op-1", `{"repository":"acme/app"}`, map[string]string{
		auth.MCPWorkerApprovalHeader: polled.Token,
	}); res.Code != http.StatusServiceUnavailable {
		t.Fatalf("worker start with approval token = %d, want 503 (past auth)", res.Code)
	}

	// Replaying the consumed token is rejected by auth middleware.
	if res := doReq(http.MethodPost, "/api/v1/pools/pool-a/workers", "mcp-op-1", `{"repository":"acme/app"}`, map[string]string{
		auth.MCPWorkerApprovalHeader: polled.Token,
	}); res.Code != http.StatusForbidden {
		t.Fatalf("replayed approval token = %d, want 403", res.Code)
	}
}

func TestMCPDuplicateDeviceNamesCannotCrossAccessApprovalsOrShareAuditActor(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "mcp_access.json"))
	if err != nil {
		t.Fatal(err)
	}
	tok1 := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{11}, 32))
	tok2 := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{22}, 32))
	const sharedName = "RunnerHub MCP · shared-host"
	if _, err := registry.Request(tok1, sharedName, "10.0.0.1"); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Request(tok2, sharedName, "10.0.0.2"); err != nil {
		t.Fatal(err)
	}
	for _, entry := range registry.List() {
		if err := registry.Decide(entry.RequestID, "approve-operator"); err != nil {
			t.Fatal(err)
		}
	}
	id1, _, _, ok1 := registry.LookupGrant(tok1)
	id2, _, _, ok2 := registry.LookupGrant(tok2)
	if !ok1 || !ok2 {
		t.Fatal("failed to lookup paired grants")
	}

	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("admin-key:admin:admin"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			id, name, scope, ok := registry.LookupGrant(token)
			if !ok {
				return auth.Principal{}, false
			}
			role := auth.RoleViewer
			if scope == "operator" {
				role = auth.RoleOperator
			}
			return auth.Principal{ID: id, Name: "mcp:" + id, DisplayName: name, Role: role, MCP: true}, true
		},
	})
	svc := &Service{MCP: registry, Auth: mgr}
	handler := svc.Handler()

	doReq := func(method, path, bearer, body string, headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.RemoteAddr = "10.0.0.5:1234"
		req.Header.Set("Authorization", "Bearer "+bearer)
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	createRes := doReq(http.MethodPost, "/api/v1/mcp/worker-approvals", tok1, `{"pool_id":"pool-a","repository":"acme/app"}`, nil)
	if createRes.Code != http.StatusCreated {
		t.Fatalf("create approval = %d: %s", createRes.Code, createRes.Body.String())
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(createRes.Body.Bytes(), &created); err != nil || created.ID == "" {
		t.Fatalf("unexpected create response: %s", createRes.Body.String())
	}

	// Second device with identical display name must NOT read or obtain the first device's approval.
	if res := doReq(http.MethodGet, "/api/v1/mcp/worker-approvals/"+created.ID, tok2, "", nil); res.Code != http.StatusNotFound {
		t.Fatalf("second device with same name polled first device approval: %d", res.Code)
	}

	if res := doReq(http.MethodPost, "/api/v1/mcp/worker-approvals/"+created.ID+"/decide", "admin-key", `{"action":"approve"}`, nil); res.Code != http.StatusOK {
		t.Fatalf("admin approve = %d", res.Code)
	}
	pollRes := doReq(http.MethodGet, "/api/v1/mcp/worker-approvals/"+created.ID, tok1, "", nil)
	var polled struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(pollRes.Body.Bytes(), &polled); err != nil || polled.Token == "" {
		t.Fatalf("device 1 failed to retrieve token: %s", pollRes.Body.String())
	}

	// Even with the approval token, device 2 cannot consume device 1's approval.
	if res := doReq(http.MethodPost, "/api/v1/pools/pool-a/workers", tok2, `{"repository":"acme/app"}`, map[string]string{
		auth.MCPWorkerApprovalHeader: polled.Token,
	}); res.Code != http.StatusForbidden {
		t.Fatalf("second device with same name consumed first device approval: %d", res.Code)
	}

	// Audit actor identity for each device must be distinct and bound to its server-generated request ID.
	r1 := httptest.NewRequest(http.MethodGet, "/api/v1/pools", nil)
	r1.Header.Set("Authorization", "Bearer "+tok1)
	p1, err := mgr.Authenticate(r1)
	if err != nil {
		t.Fatal(err)
	}
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/pools", nil)
	r2.Header.Set("Authorization", "Bearer "+tok2)
	p2, err := mgr.Authenticate(r2)
	if err != nil {
		t.Fatal(err)
	}
	if actor(auth.WithPrincipal(r1.Context(), p1)) != "mcp:"+id1 ||
		actor(auth.WithPrincipal(r2.Context(), p2)) != "mcp:"+id2 ||
		actor(auth.WithPrincipal(r1.Context(), p1)) == actor(auth.WithPrincipal(r2.Context(), p2)) {
		t.Fatalf("audit actors collided or leaked display name: %q vs %q", p1.Name, p2.Name)
	}
}

func confirmMCPLogin(t *testing.T, handler http.Handler, origin string, login *httptest.ResponseRecorder, destination string) *http.Cookie {
	t.Helper()
	target, err := url.Parse(login.Header().Get("Location"))
	if err != nil || target.Query().Get("state") == "" {
		t.Fatalf("missing OAuth state: %v", err)
	}
	// The OAuth transaction is bound to the browser that began it, and a
	// first owner must confirm the GitHub account before a session exists.
	bound := login.Result().Cookies()
	if len(bound) != 1 {
		t.Fatalf("login did not set the browser-binding cookie: %v", bound)
	}
	callbackReq := httptest.NewRequest(http.MethodGet, origin+"/auth/github/callback?code=fixture&state="+url.QueryEscape(target.Query().Get("state")), nil)
	callbackReq.AddCookie(bound[0])
	ask := httptest.NewRecorder()
	handler.ServeHTTP(ask, callbackReq)
	var confirmCookie *http.Cookie
	for _, c := range ask.Result().Cookies() {
		if c.Name == "runnerhub_owner_confirm" && c.MaxAge > 0 {
			confirmCookie = c
		}
	}
	confirmCSRF := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(ask.Body.String())
	if ask.Code != http.StatusOK || confirmCookie == nil || len(confirmCSRF) != 2 || !strings.Contains(ask.Body.String(), "@owner") {
		t.Fatalf("first owner was not asked to confirm: %d %q", ask.Code, ask.Body.String())
	}
	confirmReq := httptest.NewRequest(http.MethodPost, origin+"/auth/github/confirm", strings.NewReader(url.Values{"csrf": {confirmCSRF[1]}}.Encode()))
	confirmReq.AddCookie(confirmCookie)
	confirmReq.Header.Set("Origin", origin)
	confirmReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	callback := httptest.NewRecorder()
	handler.ServeHTTP(callback, confirmReq)
	cookies := []*http.Cookie{}
	for _, c := range callback.Result().Cookies() {
		if c.Name == "runnerhub_session" {
			cookies = append(cookies, c)
		}
	}
	if callback.Code != http.StatusFound || callback.Header().Get("Location") != destination || len(cookies) != 1 {
		t.Fatalf("OAuth callback did not resume requested flow: %d %s", callback.Code, callback.Header().Get("Location"))
	}

	return cookies[0]
}
