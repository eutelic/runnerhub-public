package api

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
)

// Two paired grants may share a display name; approvals must still be bound to
// the unique grant identity.
func sameNameHandler(t *testing.T) http.Handler {
	t.Helper()
	mgr := auth.New(auth.Config{
		APIKeys: auth.ParseKeys("admin-key:admin:admin"),
		PairedAuthenticator: func(token string) (auth.Principal, bool) {
			switch token {
			case "grant-a":
				return auth.Principal{ID: "grant-id-a", Name: "mcp:laptop", Role: auth.RoleOperator, MCP: true}, true
			case "grant-b":
				return auth.Principal{ID: "grant-id-b", Name: "mcp:laptop", Role: auth.RoleOperator, MCP: true}, true
			case "grant-noid":
				return auth.Principal{Name: "mcp:laptop", Role: auth.RoleOperator, MCP: true}, true
			}
			return auth.Principal{}, false
		},
	})
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "grants.json"))
	if err != nil {
		t.Fatal(err)
	}
	return (&Service{Auth: mgr, MCP: registry}).Handler()
}

func createApprovalID(t *testing.T, h http.Handler, bearer, body string) string {
	t.Helper()
	rec := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", bearer, body, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	var out struct{ ID string }
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.ID
}

func TestWorkerApprovalsBindToGrantNotDisplayName(t *testing.T) {
	h := sameNameHandler(t)
	body := `{"pool_id":"pool-a","repository":"acme/app"}`
	idA := createApprovalID(t, h, "grant-a", body)
	// Identical request from the same-named grant must not dedup onto A's.
	idB := createApprovalID(t, h, "grant-b", body)
	if idA == idB {
		t.Fatal("same-named grants were deduplicated onto one approval")
	}
	// B cannot read A's approval.
	if rec := doApproval(h, "GET", "/api/v1/mcp/worker-approvals/"+idA, "grant-b", "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("grant B read grant A's approval: %d", rec.Code)
	}
	// Per-requester caps are per grant.
	for i := 0; i < 3; i++ {
		createApprovalID(t, h, "grant-a", `{"pool_id":"pool-a","repository":"acme/r`+string(rune('a'+i))+`"}`)
	}
	rec := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", "grant-a", `{"pool_id":"pool-a","repository":"acme/over"}`, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("grant A cap = %d", rec.Code)
	}
	createApprovalID(t, h, "grant-b", `{"pool_id":"pool-a","repository":"acme/other"}`)

	// Approve A's; B's token consumption must fail, A's succeed.
	if rec := doApproval(h, "POST", "/api/v1/mcp/worker-approvals/"+idA+"/decide", "admin-key", `{"action":"approve"}`, nil); rec.Code != http.StatusOK {
		t.Fatalf("approve = %d", rec.Code)
	}
	poll := doApproval(h, "GET", "/api/v1/mcp/worker-approvals/"+idA, "grant-a", "", nil)
	var polled struct{ Token string }
	_ = json.Unmarshal(poll.Body.Bytes(), &polled)
	if polled.Token == "" {
		t.Fatalf("no token: %s", poll.Body.String())
	}
	hdr := map[string]string{auth.MCPWorkerApprovalHeader: polled.Token}
	if rec := doApproval(h, "POST", "/api/v1/pools/pool-a/workers", "grant-b", `{"repository":"acme/app"}`, hdr); rec.Code != http.StatusForbidden {
		t.Fatalf("grant B consumed grant A's token: %d", rec.Code)
	}
	if rec := doApproval(h, "POST", "/api/v1/pools/pool-a/workers", "grant-a", `{"repository":"acme/app"}`, hdr); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("grant A could not consume its own token: %d", rec.Code)
	}
}

func TestWorkerApprovalFailsClosedWithoutGrantID(t *testing.T) {
	h := sameNameHandler(t)
	rec := doApproval(h, "POST", "/api/v1/mcp/worker-approvals", "grant-noid", `{"pool_id":"pool-a"}`, map[string]string{"Content-Type": "application/json"})
	if rec.Code != http.StatusForbidden {
		t.Fatalf("ID-less principal created approval: %d", rec.Code)
	}
	if rec := doApproval(h, "GET", "/api/v1/mcp/worker-approvals/ABCDEFGHIJKLMNOPQRSTUVWXYZ", "grant-noid", "", nil); rec.Code != http.StatusForbidden {
		t.Fatalf("ID-less principal polled approval: %d", rec.Code)
	}
}

func TestFocusedWorkerApprovalPageRendersOnlyThatApproval(t *testing.T) {
	h := sameNameHandler(t)
	var ids []string
	for _, repo := range []string{"acme/one", "acme/two", "acme/three"} {
		who := "grant-a"
		if repo == "acme/two" {
			who = "grant-b"
		}
		ids = append(ids, createApprovalID(t, h, who, `{"pool_id":"pool-a","repository":"`+repo+`"}`))
	}
	page := doApproval(h, "GET", "/mcp/connections?worker_approval="+ids[1], "admin-key", "", nil)
	body := page.Body.String()
	if page.Code != http.StatusOK {
		t.Fatalf("focused page = %d", page.Code)
	}
	if !strings.Contains(body, "acme/two") || strings.Contains(body, "acme/one") || strings.Contains(body, "acme/three") {
		t.Fatalf("focused page did not render exactly one approval: %s", body)
	}
	if n := strings.Count(body, `value="worker-approve"`); n != 1 {
		t.Fatalf("focused page has %d approve buttons", n)
	}
	if strings.Contains(body, ids[0]) || strings.Contains(body, ids[2]) {
		t.Fatal("focused page leaked unrelated approval ids")
	}
	// Overview keeps the full list.
	overview := doApproval(h, "GET", "/mcp/connections", "admin-key", "", nil).Body.String()
	if n := strings.Count(overview, `value="worker-approve"`); n != 3 {
		t.Fatalf("overview has %d approve buttons, want 3", n)
	}
}
