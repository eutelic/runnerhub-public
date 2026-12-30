package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/githubauth"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
)

func approvalTestHandler(t *testing.T) (http.Handler, *auth.Manager) {
	t.Helper()
	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("admin-key:admin:admin,op-key:operator:op"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			switch token {
			case "mcp-op-1":
				return auth.Principal{ID: "id-mcp:dev1", Name: "mcp:<b>dev1</b>", Role: auth.RoleOperator, MCP: true}, true
			case "mcp-op-2":
				return auth.Principal{ID: "id-mcp:dev2", Name: "mcp:dev2", Role: auth.RoleOperator, MCP: true}, true
			}
			return auth.Principal{}, false
		},
	})
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	return (&Service{Auth: mgr, MCP: registry}).Handler(), mgr
}

func doApproval(h http.Handler, method, path, bearer, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "http://runnerhub.test"+path, strings.NewReader(body))
	req.RemoteAddr = "10.0.0.5:1234"
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestWorkerApprovalReviewPageFollowsApprovalURL(t *testing.T) {
	h, _ := approvalTestHandler(t)
	create := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", "mcp-op-1",
		`{"pool_id":"pool-a","repository":"acme/<script>x</script>","workflow":"ci.yml","public":true}`,
		map[string]string{"Content-Type": "application/json"})
	if create.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", create.Code, create.Body.String())
	}
	var created struct {
		ID, Code     string
		ApprovalURL  string `json:"approval_url"`
		StatusFields string `json:"status"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}

	// Unauthenticated, MCP and non-admin callers cannot see the page.
	for _, bearer := range []string{"", "mcp-op-1", "op-key"} {
		if rec := doApproval(h, "GET", created.ApprovalURL, bearer, "", nil); rec.Code == http.StatusOK {
			t.Fatalf("bearer %q reached the approval page", bearer)
		}
	}

	page := doApproval(h, "GET", created.ApprovalURL, "admin-key", "", nil)
	body := page.Body.String()
	if page.Code != http.StatusOK {
		t.Fatalf("page = %d %s", page.Code, body)
	}
	for _, want := range []string{"pool-a", "ci.yml", "Public repository: <span class=\"warning\">yes", created.Code, "Approve worker start", "Requested", "Expires"} {
		if !strings.Contains(body, want) {
			t.Errorf("page missing %q", want)
		}
	}
	if strings.Contains(body, "<script>x") || strings.Contains(body, "<b>dev1</b>") {
		t.Fatalf("untrusted values were not HTML-escaped: %s", body)
	}
	if !strings.Contains(body, "&lt;script&gt;x") || !strings.Contains(body, "&lt;b&gt;dev1&lt;/b&gt;") {
		t.Fatal("escaped values not rendered")
	}

	// The decision form: cross-origin is refused, same-origin approves once.
	form := url.Values{"id": {created.ID}, "action": {"worker-approve"}}.Encode()
	ct := "application/x-www-form-urlencoded"
	if rec := doApproval(h, "POST", "/mcp/connections", "admin-key", form, map[string]string{"Origin": "https://evil.test", "Content-Type": ct}); rec.Code != http.StatusForbidden {
		t.Fatalf("cross-origin approval = %d", rec.Code)
	}
	if rec := doApproval(h, "POST", "/mcp/connections", "op-key", form, map[string]string{"Origin": "http://runnerhub.test", "Content-Type": ct}); rec.Code == http.StatusSeeOther {
		t.Fatal("non-admin approved through the page")
	}
	if rec := doApproval(h, "POST", "/mcp/connections", "mcp-op-1", form, map[string]string{"Origin": "http://runnerhub.test", "Content-Type": ct}); rec.Code == http.StatusSeeOther {
		t.Fatal("device approved its own request")
	}
	status := doApproval(h, "GET", "/api/v1/mcp/worker-approvals/"+created.ID, "mcp-op-1", "", nil)
	if !strings.Contains(status.Body.String(), `"pending"`) {
		t.Fatalf("approval decided early: %s", status.Body.String())
	}
	if rec := doApproval(h, "POST", "/mcp/connections", "admin-key", form, map[string]string{"Origin": "http://runnerhub.test", "Content-Type": ct}); rec.Code != http.StatusSeeOther {
		t.Fatalf("admin approve = %d %s", rec.Code, rec.Body.String())
	}
	status = doApproval(h, "GET", "/api/v1/mcp/worker-approvals/"+created.ID, "mcp-op-1", "", nil)
	if !strings.Contains(status.Body.String(), `"approved"`) || !strings.Contains(status.Body.String(), `"token"`) {
		t.Fatalf("approval not granted: %s", status.Body.String())
	}
	// A second decision (replay) and the stale link both fail.
	if rec := doApproval(h, "POST", "/mcp/connections", "admin-key", form, map[string]string{"Origin": "http://runnerhub.test", "Content-Type": ct}); rec.Code != http.StatusNotFound {
		t.Fatalf("replayed decision = %d", rec.Code)
	}
	if rec := doApproval(h, "GET", created.ApprovalURL, "admin-key", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("stale link = %d", rec.Code)
	}
}

func TestWorkerApprovalDenyFormAndList(t *testing.T) {
	h, _ := approvalTestHandler(t)
	create := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", "mcp-op-2", `{"pool_id":"pool-b","repository":"acme/app"}`, map[string]string{"Content-Type": "application/json"})
	var created struct{ ID string }
	_ = json.Unmarshal(create.Body.Bytes(), &created)

	if rec := doApproval(h, "GET", "/api/v1/mcp/worker-approvals", "mcp-op-2", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("device listed approvals: %d", rec.Code)
	}
	list := doApproval(h, "GET", "/api/v1/mcp/worker-approvals", "op-key", "", nil)
	if list.Code != http.StatusOK || !strings.Contains(list.Body.String(), `"pool_id":"pool-b"`) || !strings.Contains(list.Body.String(), `"repository":"acme/app"`) {
		t.Fatalf("list = %d %s", list.Code, list.Body.String())
	}
	if strings.Contains(list.Body.String(), "token") {
		t.Fatal("list leaked a token field")
	}
	// The admin overview page lists pending approvals without a link.
	if page := doApproval(h, "GET", "/mcp/connections", "admin-key", "", nil); !strings.Contains(page.Body.String(), "acme/app") {
		t.Fatalf("overview does not list pending approvals: %s", page.Body.String())
	}
	form := url.Values{"id": {created.ID}, "action": {"worker-deny"}}.Encode()
	rec := doApproval(h, "POST", "/mcp/connections", "admin-key", form, map[string]string{"Origin": "http://runnerhub.test", "Content-Type": "application/x-www-form-urlencoded"})
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("deny = %d", rec.Code)
	}
	if status := doApproval(h, "GET", "/api/v1/mcp/worker-approvals/"+created.ID, "mcp-op-2", "", nil); status.Code != http.StatusNotFound {
		t.Fatalf("denied approval still visible: %d", status.Code)
	}
}

func TestWorkerApprovalPerDeviceLimitReturns429(t *testing.T) {
	h, _ := approvalTestHandler(t)
	post := func(bearer string, i int) int {
		return doApproval(h, "POST", "/api/v1/mcp/worker-approvals", bearer, fmt.Sprintf(`{"pool_id":"pool-a","repository":"acme/r%d"}`, i), map[string]string{"Content-Type": "application/json"}).Code
	}
	var last int
	for i := 0; i < 6; i++ {
		last = post("mcp-op-1", i)
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("device flood = %d", last)
	}
	if got := post("mcp-op-2", 0); got != http.StatusCreated {
		t.Fatalf("other device blocked: %d", got)
	}
}

func TestClientSourceHonorsForwardedForOnlyFromTrustedProxy(t *testing.T) {
	trusted, err := ParseTrustedProxies("127.0.0.1, 10.0.0.0/8, fe80::/64, ::ffff:192.0.2.0/120")
	if err != nil || len(trusted) != 4 {
		t.Fatalf("parse = %v %v", trusted, err)
	}
	svc := &Service{TrustedProxies: trusted}
	src := func(remote string, xff ...string) string {
		r := httptest.NewRequest("POST", "/", nil)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return svc.clientSource(r)
	}
	srcCtx := func(ctx context.Context, remote string, xff ...string) string {
		r := httptest.NewRequest("POST", "/", nil).WithContext(ctx)
		r.RemoteAddr = remote
		for _, v := range xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		return svc.clientSource(r)
	}
	cases := []struct{ name, got, want string }{
		{"untrusted peer ignores XFF", src("203.0.113.5:99", "1.2.3.4"), "203.0.113.5"},
		{"trusted proxy uses XFF", src("127.0.0.1:99", "198.51.100.9"), "198.51.100.9"},
		{"mapped prefix matches IPv4 peer", src("192.0.2.15:99", "198.51.100.9"), "198.51.100.9"},
		{"spoofed left entries ignored", src("127.0.0.1:99", "1.1.1.1, 198.51.100.9"), "198.51.100.9"},
		{"chained trusted hops skipped", src("10.0.0.2:99", "198.51.100.9, 10.0.0.7"), "198.51.100.9"},
		{"chained trusted hop with port", src("10.0.0.2:99", "198.51.100.9:54321, 10.0.0.7:8080"), "198.51.100.9"},
		{"multiple header lines", src("127.0.0.1:99", "6.6.6.6", "198.51.100.9"), "198.51.100.9"},
		{"trailing empty hop skipped", src("127.0.0.1:99", "198.51.100.9, "), "198.51.100.9"},
		{"empty second header line skipped", src("127.0.0.1:99", "198.51.100.9", "  "), "198.51.100.9"},
		{"all empty XFF keeps proxy", src("127.0.0.1:99", " , "), "127.0.0.1"},
		{"ipv4 hop with port", src("127.0.0.1:99", "198.51.100.9:54321"), "198.51.100.9"},
		{"bracketed ipv6 hop", src("127.0.0.1:99", "[2001:db8:1:2::1]"), "2001:db8:1:2::/64"},
		{"bracketed ipv6 hop with port", src("127.0.0.1:99", "[2001:db8:1:2::1]:54321"), "2001:db8:1:2::/64"},
		{"bracketed mapped ipv4 hop with port", src("127.0.0.1:99", "[::ffff:198.51.100.9]:54321"), "198.51.100.9"},
		{"link-local proxy with zone matches CIDR", src("[fe80::1%eth0]:1234", "198.51.100.9"), "198.51.100.9"},
		{"zone in XFF hop rejected", src("127.0.0.1:99", "fe80::1%eth0"), "127.0.0.1"},
		{"bracketed zone in XFF hop rejected", src("127.0.0.1:99", "[fe80::1%eth0]:443"), "127.0.0.1"},
		{"malformed XFF keeps proxy", src("127.0.0.1:99", "not-an-ip"), "127.0.0.1"},
		{"malformed right hop stops chain", src("127.0.0.1:99", "198.51.100.9, not-an-ip"), "127.0.0.1"},
		{"no XFF keeps proxy", src("127.0.0.1:99"), "127.0.0.1"},
		{"ipv6 collapses to /64", src("127.0.0.1:99", "2001:db8:1:2:aaaa:bbbb:cccc:dddd"), "2001:db8:1:2::/64"},
		{"trusted unix proxy uses XFF when configured", srcCtx(auth.WithTrustedOIDCProxy(context.Background()), "@", "198.51.100.9, 10.0.0.7"), "198.51.100.9"},
		{"unmarked unix socket ignores XFF", src("@", "198.51.100.9"), "@"},
	}
	for _, c := range cases {
		if c.got != c.want {
			t.Errorf("%s: got %q want %q", c.name, c.got, c.want)
		}
	}
	noProxies := &Service{}
	req := httptest.NewRequest("POST", "/", nil).WithContext(auth.WithTrustedOIDCProxy(context.Background()))
	req.RemoteAddr = "@"
	req.Header.Set("X-Forwarded-For", "198.51.100.9")
	if got := noProxies.clientSource(req); got != "@" {
		t.Fatalf("unix proxy without TrustedProxies honored XFF: %q", got)
	}
	if _, err := ParseTrustedProxies("nonsense"); err == nil {
		t.Fatal("invalid proxy accepted")
	}
	_ = netip.Prefix{}
}

func TestWorkerApprovalCreateRejectsOversizedOrControlChars(t *testing.T) {
	h, _ := approvalTestHandler(t)
	tooLong := strings.Repeat("a", 257)
	for _, payload := range []string{
		fmt.Sprintf(`{"pool_id":%q}`, tooLong),
		fmt.Sprintf(`{"pool_id":"pool-a","repository":%q}`, tooLong),
		fmt.Sprintf(`{"pool_id":"pool-a","workflow":%q}`, tooLong),
		`{"pool_id":"pool\na"}`,
		`{"pool_id":"pool-a","repository":"acme/app\r"}`,
		`{"pool_id":"pool-a","workflow":"ci\u0000.yml"}`,
	} {
		rec := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", "mcp-op-1", payload, map[string]string{"Content-Type": "application/json"})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("payload %s = %d, want 400", payload, rec.Code)
		}
	}
}

func TestWorkerApprovalAfterGitHubLoginUsesBrowserCSRF(t *testing.T) {
	dir := t.TempDir()
	registry, err := mcpaccess.New(filepath.Join(dir, "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	const origin = "https://runnerhub.test"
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
	mgr := auth.New(auth.Config{
		SessionAuthenticator: oauth.Authenticate,
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			switch token {
			case "mcp-op-1":
				return auth.Principal{ID: "id-mcp:dev1", Name: "mcp:dev1", Role: auth.RoleOperator, MCP: true}, true
			}
			return auth.Principal{}, false
		},
	})
	handler := (&Service{MCP: registry, GitHubAuth: oauth, Auth: mgr}).Handler()

	createApproval := func(repo string) (string, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, origin+"/api/v1/mcp/worker-approvals", strings.NewReader(fmt.Sprintf(`{"pool_id":"pool-a","repository":%q}`, repo)))
		req.Header.Set("Authorization", "Bearer mcp-op-1")
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusCreated {
			t.Fatalf("create approval = %d %s", rec.Code, rec.Body.String())
		}
		var out struct {
			ID          string `json:"id"`
			ApprovalURL string `json:"approval_url"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		return out.ID, out.ApprovalURL
	}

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

	// Reject malformed / open-redirect worker_approval values.
	for _, bad := range []string{"https://evil.test", "//evil.test", "../admin", "too-short"} {
		if rec := fetch("/mcp/connections?worker_approval="+url.QueryEscape(bad), nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("bad worker_approval %q got %d, want 401", bad, rec.Code)
		}
	}
	approveID, approveURL := createApproval("acme/approve")
	redirect := fetch(approveURL, nil)
	if redirect.Code != http.StatusFound || redirect.Header().Get("Location") != "/auth/github/login?worker_approval="+approveID {
		t.Fatalf("unauthenticated worker_approval redirect = %d %q", redirect.Code, redirect.Header().Get("Location"))
	}
	login := fetch(redirect.Header().Get("Location"), nil)
	session := confirmMCPLogin(t, handler, origin, login, approveURL)

	loginBad := fetch("/auth/github/login?worker_approval="+url.QueryEscape("https://evil.test"), nil)
	badStateTarget, err := url.Parse(loginBad.Header().Get("Location"))
	if err != nil || badStateTarget.Query().Get("state") == "" || len(loginBad.Result().Cookies()) != 1 {
		t.Fatalf("missing OAuth state for bad target test: %v", err)
	}
	badCallback := fetch("/auth/github/callback?code=fixture&state="+url.QueryEscape(badStateTarget.Query().Get("state")), loginBad.Result().Cookies()[0])
	if badCallback.Code != http.StatusFound || badCallback.Header().Get("Location") != "/" {
		t.Fatalf("bad worker_approval redirected to %q, want /", badCallback.Header().Get("Location"))
	}

	page := fetch(approveURL, session)
	match := regexp.MustCompile(`name="csrf" value="([^"]+)"`).FindStringSubmatch(page.Body.String())
	if page.Code != http.StatusOK || len(match) != 2 {
		t.Fatalf("worker approval page missing CSRF token: %d", page.Code)
	}
	postDecision := func(id, action, csrf string) int {
		t.Helper()
		fields := url.Values{"id": {id}, "action": {action}}
		if csrf != "" {
			fields.Set("csrf", csrf)
		}
		req := httptest.NewRequest(http.MethodPost, origin+"/mcp/connections", strings.NewReader(fields.Encode()))
		req.AddCookie(session)
		req.Header.Set("Origin", origin)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		return res.Code
	}
	if got := postDecision(approveID, "worker-approve", ""); got != http.StatusUnauthorized {
		t.Fatalf("missing CSRF on worker-approve returned %d, want 401", got)
	}
	if got := postDecision(approveID, "worker-approve", "invalid"); got != http.StatusUnauthorized {
		t.Fatalf("invalid CSRF on worker-approve returned %d, want 401", got)
	}
	if got := postDecision(approveID, "worker-approve", match[1]); got != http.StatusSeeOther {
		t.Fatalf("valid CSRF on worker-approve returned %d, want 303", got)
	}
	poll := doApproval(handler, "GET", "/api/v1/mcp/worker-approvals/"+approveID, "mcp-op-1", "", nil)
	if poll.Code != http.StatusOK || !strings.Contains(poll.Body.String(), `"approved"`) {
		t.Fatalf("worker approval not approved: %d %s", poll.Code, poll.Body.String())
	}

	denyID, _ := createApproval("acme/deny")
	if got := postDecision(denyID, "worker-deny", ""); got != http.StatusUnauthorized {
		t.Fatalf("missing CSRF on worker-deny returned %d, want 401", got)
	}
	if got := postDecision(denyID, "worker-deny", "invalid"); got != http.StatusUnauthorized {
		t.Fatalf("invalid CSRF on worker-deny returned %d, want 401", got)
	}
	if got := postDecision(denyID, "worker-deny", match[1]); got != http.StatusSeeOther {
		t.Fatalf("valid CSRF on worker-deny returned %d, want 303", got)
	}
	if status := doApproval(handler, "GET", "/api/v1/mcp/worker-approvals/"+denyID, "mcp-op-1", "", nil); status.Code != http.StatusNotFound {
		t.Fatalf("denied worker approval still visible: %d", status.Code)
	}
}

func TestPairRequestRateLimitIsPerClientBehindTrustedProxy(t *testing.T) {
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	trusted, _ := ParseTrustedProxies("127.0.0.1")
	h := (&Service{MCP: registry, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("a:admin")}), TrustedProxies: trusted}).Handler()
	pair := func(remote, xff string, n int) *httptest.ResponseRecorder {
		tok := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{byte(n)}, 32))
		body, _ := json.Marshal(map[string]string{"name": "dev", "token": tok})
		r := httptest.NewRequest("POST", "/api/v1/mcp/pair/request", bytes.NewReader(body))
		r.RemoteAddr = remote
		r.Header.Set("Content-Type", "application/json")
		if xff != "" {
			r.Header.Set("X-Forwarded-For", xff)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	var limited *httptest.ResponseRecorder
	for n := 1; n <= 12 && limited == nil; n++ {
		if rec := pair("127.0.0.1:1", "198.51.100.1", n); rec.Code == http.StatusTooManyRequests {
			limited = rec
		}
	}
	if limited == nil || limited.Header().Get("Retry-After") == "" {
		t.Fatal("abusive client was never rate limited with a 429")
	}
	if rec := pair("127.0.0.1:1", "198.51.100.2", 200); rec.Code != http.StatusOK {
		t.Fatalf("a different client behind the proxy was locked out: %d", rec.Code)
	}
	// Direct callers cannot dodge the limit by forging the header.
	for n := 1; n <= 12; n++ {
		pair("203.0.113.8:1", fmt.Sprintf("9.9.9.%d", n), 100+n)
	}
	if rec := pair("203.0.113.8:1", "9.9.9.200", 230); rec.Code != http.StatusTooManyRequests {
		t.Fatalf("forged X-Forwarded-For bypassed the limit: %d", rec.Code)
	}
}

func TestMCPConnectionsFocusedViewsAreExclusive(t *testing.T) {
	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("admin-key:admin:admin"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			if token == "mcp-op-1" {
				return auth.Principal{ID: "id-mcp:dev1", Name: "mcp:dev1", Role: auth.RoleOperator, MCP: true}, true
			}
			return auth.Principal{}, false
		},
	})
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	h := (&Service{Auth: mgr, MCP: registry}).Handler()
	token := base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	if _, err := registry.Request(token, "pairing-laptop", "local"); err != nil {
		t.Fatal(err)
	}
	deviceID := registry.List()[0].RequestID
	create := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", "mcp-op-1",
		`{"pool_id":"pool-zeta","repository":"acme/widgets","workflow":"ci.yml"}`,
		map[string]string{"Content-Type": "application/json"})
	if create.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", create.Code, create.Body.String())
	}
	var created struct {
		ApprovalURL string `json:"approval_url"`
	}
	if err := json.Unmarshal(create.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		t.Helper()
		rec := doApproval(h, "GET", path, "admin-key", "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d %s", path, rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	overview := get("/mcp/connections")
	if !strings.Contains(overview, "pairing-laptop") || !strings.Contains(overview, "pool-zeta") {
		t.Fatal("overview must show both the device request and the worker approval")
	}
	device := get("/mcp/connections?request=" + url.QueryEscape(deviceID))
	if !strings.Contains(device, "pairing-laptop") || strings.Contains(device, "pool-zeta") {
		t.Fatalf("focused device view must show only the device: %s", device)
	}
	worker := get(created.ApprovalURL)
	if !strings.Contains(worker, "pool-zeta") || strings.Contains(worker, "pairing-laptop") {
		t.Fatalf("focused worker view must show only the approval: %s", worker)
	}
}
