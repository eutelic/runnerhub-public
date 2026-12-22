package auth

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPairedCredentialsHaveHardAPIAllowlist(t *testing.T) {
	m := New(Config{
		APIKeys: ParseKeys("admin-key:admin:real-admin"),
		PairedAuthenticator: func(token string) (Principal, bool) {
			switch token {
			case "viewer":
				return Principal{ID: "id-mcp:viewer", Name: "mcp:viewer", Role: RoleViewer, MCP: true}, true
			case "operator":
				return Principal{ID: "id-mcp:operator", Name: "mcp:operator", Role: RoleOperator, MCP: true}, true
			}
			return Principal{}, false
		},
	})
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	cases := []struct {
		token, method, path string
		want                int
	}{
		{"viewer", "GET", "/api/v1/runtime-health", 204},
		{"viewer", "GET", "/api/v1/workers/history", 204},
		{"viewer", "GET", "/api/v1/pools/pool-1/health", 204},
		{"viewer", "GET", "/api/v1/pools/pool-1/recommendation", 403},
		{"viewer", "GET", "/api/v1/pools/recommendations", 403},
		{"viewer", "POST", "/api/v1/pools/pool-1/workers", 403},
		{"viewer", "GET", "/api/v1/audit", 403},
		{"operator", "GET", "/api/v1/fleet/versions", 204},
		{"operator", "GET", "/api/v1/pools/pool-1/recommendation", 403},
		{"operator", "GET", "/api/v1/pools/recommendations", 403},
		{"operator", "POST", "/api/v1/pools/pool-1/workers", 403},
		{"operator", "POST", "/api/v1/mcp/worker-approvals", 204},
		{"operator", "GET", "/api/v1/mcp/worker-approvals/req-1", 204},
		{"operator", "POST", "/api/v1/mcp/worker-approvals/req-1/decide", 403},
		{"viewer", "POST", "/api/v1/mcp/worker-approvals", 403},
		{"operator", "POST", "/api/v1/pools/pool-1/scale-workers", 403},
		{"operator", "POST", "/api/v1/deployer/apps/demo/redeploy", 403},
		{"operator", "POST", "/api/v1/hosts/drain", 403},
		{"operator", "PUT", "/api/v1/pools/pool-1/image", 403},
		{"operator", "GET", "/api/v1/audit", 403},
		{"missing", "GET", "/api/v1/workers", 401},
	}
	for _, tc := range cases {
		t.Run(tc.token+"_"+tc.method+"_"+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.RemoteAddr = "10.0.0.20:1234"
			req.Header.Set("Authorization", "Bearer "+tc.token)
			res := httptest.NewRecorder()
			h.ServeHTTP(res, req)
			if res.Code != tc.want {
				t.Fatalf("got %d want %d", res.Code, tc.want)
			}
		})
	}
}

func TestPairingEndpointsDoNotBypassOtherAPIAuth(t *testing.T) {
	m := New(Config{APIKeys: ParseKeys("key:admin:real-admin")})
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		method, path string
		want         int
	}{
		{"GET", "/api/v1/mcp/pair/status", 204},
		{"POST", "/api/v1/mcp/pair/request", 204},
		{"POST", "/api/v1/mcp/pair/status", 401},
		{"GET", "/api/v1/mcp/pair/request", 401},
		{"GET", "/api/v1/hosts", 401},
	} {
		req := httptest.NewRequest(tc.method, tc.path, nil)
		req.RemoteAddr = "10.0.0.20:1234"
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		if res.Code != tc.want {
			t.Fatalf("%s %s: %d want %d", tc.method, tc.path, res.Code, tc.want)
		}
	}
}

func TestPairedBearerDoesNotFallBackToLoopbackAdmin(t *testing.T) {
	approved := true
	m := New(Config{PairedAuthenticator: func(token string) (Principal, bool) {
		return Principal{ID: "id-mcp:device", Name: "mcp:device", Role: RoleViewer, MCP: true}, approved && token == "device"
	}})
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	call := func(method, path string) int {
		req := httptest.NewRequest(method, path, nil)
		req.RemoteAddr = "127.0.0.1:8123"
		req.Header.Set("Authorization", "Bearer device")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	for _, endpoint := range []string{
		"/api/v1/mcp/live-queue", "/api/v1/mcp/workers/worker-1", "/api/v1/pools/health",
		"/api/v1/maintenance", "/api/v1/fleet-alerts", "/api/v1/repositories/acme/app/ci-efficiency",
		"/api/v1/latency",
	} {
		if got := call("GET", endpoint); got != http.StatusNoContent {
			t.Errorf("%s: %d", endpoint, got)
		}
	}
	if got := call("POST", "/api/v1/pools/a/workers"); got != http.StatusForbidden {
		t.Fatalf("viewer worker start got %d", got)
	}
	approved = false
	if got := call("GET", "/api/v1/mcp/live-queue"); got != http.StatusUnauthorized {
		t.Fatalf("revoked bearer got %d", got)
	}
}

func TestPairedOperatorWorkerStartRequiresSingleUseBoundApproval(t *testing.T) {
	now := time.Unix(1700000000, 0).UTC()
	approvals := NewWorkerApprovalStore()
	approvals.now = func() time.Time { return now }

	m := New(Config{
		WorkerApprovals: approvals,
		PairedAuthenticator: func(token string) (Principal, bool) {
			switch token {
			case "dev-a":
				return Principal{ID: "id-mcp:device-a", Name: "mcp:device-a", Role: RoleOperator, MCP: true}, true
			case "dev-b":
				return Principal{ID: "id-mcp:device-b", Name: "mcp:device-b", Role: RoleOperator, MCP: true}, true
			}
			return Principal{}, false
		},
	})
	var seenBody string
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))

	postWorker := func(bearer, poolID, body, approvalToken string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/pools/"+poolID+"/workers", bytes.NewBufferString(body))
		req.RemoteAddr = "10.0.0.20:1234"
		req.Header.Set("Authorization", "Bearer "+bearer)
		if approvalToken != "" {
			req.Header.Set(MCPWorkerApprovalHeader, approvalToken)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}

	tok, err := approvals.IssueApproved("id-mcp:device-a", "mcp:device-a", "pool-1", "acme/app", "ci.yml", false)
	if err != nil || tok == "" {
		t.Fatalf("IssueApproved err=%v tok=%q", err, tok)
	}

	// Wrong device, wrong pool, wrong request payload must fail without consuming token.
	if got := postWorker("dev-b", "pool-1", `{"repository":"acme/app","workflow":"ci.yml"}`, tok); got != http.StatusForbidden {
		t.Fatalf("wrong device got %d, want 403", got)
	}
	if got := postWorker("dev-a", "pool-2", `{"repository":"acme/app","workflow":"ci.yml"}`, tok); got != http.StatusForbidden {
		t.Fatalf("wrong pool got %d, want 403", got)
	}
	if got := postWorker("dev-a", "pool-1", `{"repository":"acme/other","workflow":"ci.yml"}`, tok); got != http.StatusForbidden {
		t.Fatalf("wrong repository got %d, want 403", got)
	}
	if got := postWorker("dev-a", "pool-1", `{"repository":"acme/app","workflow":"ci.yml","public":true}`, tok); got != http.StatusForbidden {
		t.Fatalf("wrong public flag got %d, want 403", got)
	}

	// Exact match succeeds and preserves request body for downstream handler.
	wantBody := `{"workflow":"ci.yml","repository":"acme/app"}`
	if got := postWorker("dev-a", "pool-1", wantBody, tok); got != http.StatusNoContent {
		t.Fatalf("valid approval got %d, want 204", got)
	}
	// The downstream handler receives the canonical values that were approved.
	if wantCanon := `{"repository":"acme/app","workflow":"ci.yml","public":false}`; seenBody != wantCanon {
		t.Fatalf("downstream body = %q, want %q", seenBody, wantCanon)
	}

	// Single-use: replay must fail.
	if got := postWorker("dev-a", "pool-1", wantBody, tok); got != http.StatusForbidden {
		t.Fatalf("replay got %d, want 403", got)
	}

	// Expired token must fail.
	expiredTok, err := approvals.IssueApproved("id-mcp:device-a", "mcp:device-a", "pool-1", "acme/app", "ci.yml", false)
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(3 * time.Minute)
	if got := postWorker("dev-a", "pool-1", wantBody, expiredTok); got != http.StatusForbidden {
		t.Fatalf("expired token got %d, want 403", got)
	}
}

func TestWorkerStartConsumptionCanonicalizesAndValidatesLikeCreation(t *testing.T) {
	approvals := NewWorkerApprovalStore()
	m := New(Config{
		WorkerApprovals: approvals,
		PairedAuthenticator: func(token string) (Principal, bool) {
			return Principal{ID: "id-dev", Name: "mcp:dev", Role: RoleOperator, MCP: true}, token == "dev"
		},
	})
	var seenBody string
	h := m.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		seenBody = string(b)
		w.WriteHeader(http.StatusNoContent)
	}))
	post := func(body, tok string) int {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/pools/pool-1/workers", bytes.NewBufferString(body))
		req.RemoteAddr = "10.0.0.20:1234"
		req.Header.Set("Authorization", "Bearer dev")
		req.Header.Set(MCPWorkerApprovalHeader, tok)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	tok, err := approvals.IssueApproved("id-dev", "mcp:dev", "pool-1", "acme/app", "ci.yml", false)
	if err != nil {
		t.Fatal(err)
	}
	// Invalid values are rejected before the token is consumed.
	for _, body := range []string{
		`{"repository":"acme/app\u0000","workflow":"ci.yml"}`,
		`{"repository":"acme/app","workflow":"ci\nyml"}`,
		`{"repository":"` + strings.Repeat("a", maxWorkerApprovalFieldLen+1) + `","workflow":"ci.yml"}`,
		`{"repository":"acme/app","workflow":"ci.yml","extra":1}`,
		`{"repository":"acme/app","workflow":"ci.yml"} {}`,
	} {
		if got := post(body, tok); got != http.StatusBadRequest {
			t.Fatalf("body %.40q = %d, want 400", body, got)
		}
	}
	// Padded whitespace canonicalizes to the approved values, and the handler
	// sees the trimmed values rather than the padded originals.
	if got := post(`{"repository":"  acme/app ","workflow":" ci.yml"}`, tok); got != http.StatusNoContent {
		t.Fatalf("canonicalized request = %d", got)
	}
	if want := `{"repository":"acme/app","workflow":"ci.yml","public":false}`; seenBody != want {
		t.Fatalf("handler body = %q, want %q", seenBody, want)
	}
}
