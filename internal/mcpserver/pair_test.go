package mcpserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestDashboardPairingUnlocksStableToolsWithoutRefreshingAndRevokesImmediately(t *testing.T) {
	var mu sync.Mutex
	var credential string
	var approved bool
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/mcp/pair/status":
			state := "unregistered"
			if credential != "" && r.Header.Get("Authorization") == "Bearer "+credential {
				if approved {
					state = "approved"
				} else {
					state = "pending"
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]string{"status": state})
		case "/api/v1/mcp/pair/request":
			var input struct {
				Name  string `json:"name"`
				Token string `json:"token"`
			}
			if err := json.NewDecoder(r.Body).Decode(&input); err != nil || input.Name == "" {
				http.Error(w, "invalid request", 400)
				return
			}
			credential = input.Token
			_ = json.NewEncoder(w).Encode(map[string]string{"status": "pending"})
		case "/api/v1/hosts":
			if !approved || r.Header.Get("Authorization") != "Bearer "+credential {
				http.Error(w, "unauthorized", 401)
				return
			}
			_, _ = w.Write([]byte("[]"))
		default:
			http.Error(w, "not found", 404)
		}
	}))
	defer api.Close()
	adapter, err := New(Config{BaseURL: api.URL, Pair: true, CredentialsFile: filepath.Join(t.TempDir(), "credentials.json"), Client: api.Client()})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	serverSide, clientSide := mcp.NewInMemoryTransports()
	ss, err := adapter.MCP().Connect(ctx, serverSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "paired-test-client"}, nil).Connect(ctx, clientSide, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	getTools := func() map[string]bool {
		t.Helper()
		list, err := cs.ListTools(ctx, &mcp.ListToolsParams{})
		if err != nil {
			t.Fatal(err)
		}
		names := map[string]bool{}
		for _, tool := range list.Tools {
			names[tool.Name] = true
		}
		return names
	}
	names := getTools()
	if !names["request_access"] || !names["runnerhub_list_hosts"] || names["runnerhub_request_worker"] {
		t.Fatalf("before approval: %v", names)
	}
	res, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "runnerhub_list_hosts", Arguments: map[string]any{}})
	if err != nil || !res.IsError {
		t.Fatalf("pending client accessed tool: %+v %v", res, err)
	}
	callAccess := func() {
		t.Helper()
		result, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "request_access", Arguments: map[string]any{"client_name": "Codex Test"}})
		if err != nil || result.IsError {
			t.Fatalf("request_access error=%v result=%+v", err, result)
		}
	}
	callAccess()
	mu.Lock()
	if credential == "" {
		mu.Unlock()
		t.Fatal("no pairing token created")
	}
	approved = true
	mu.Unlock()
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "runnerhub_list_hosts", Arguments: map[string]any{}})
	if err != nil || res.IsError {
		t.Fatalf("approved tool failed: %+v %v", res, err)
	}
	mu.Lock()
	approved = false
	mu.Unlock()
	res, err = cs.CallTool(ctx, &mcp.CallToolParams{Name: "runnerhub_list_hosts", Arguments: map[string]any{}})
	if err == nil && res != nil && !res.IsError {
		t.Fatal("revoked client still accessed tool")
	}
}

func TestPairingRequiresExplicitHTTPOptInForRemoteURL(t *testing.T) {
	path := filepath.Join(t.TempDir(), "creds.json")
	_, err := New(Config{BaseURL: "http://192.0.2.10:8788", Pair: true, CredentialsFile: path})
	if err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := New(Config{BaseURL: "http://192.0.2.10:8788", Pair: true, AllowHTTP: true, CredentialsFile: path}); err != nil {
		t.Fatalf("trusted LAN opt-in failed: %v", err)
	}
}

func TestPairedOperatorMustConfirmTheSpecificWorkerStart(t *testing.T) {
	var jobs atomic.Int32
	var approved atomic.Bool
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/mcp/pair/status":
			_, _ = w.Write([]byte(`{"status":"approved","scope":"operator"}`))
		case "/api/v1/mcp/worker-approvals":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id":"app-1","code":"app-1","status":"pending","approval_url":"/mcp/connections?worker_approval=app-1","expires_at":"2099-01-01T00:00:00Z"}`))
		case "/api/v1/mcp/worker-approvals/app-1":
			if !approved.Load() {
				_, _ = w.Write([]byte(`{"id":"app-1","code":"app-1","status":"pending","expires_at":"2099-01-01T00:00:00Z"}`))
				return
			}
			_, _ = w.Write([]byte(`{"id":"app-1","code":"app-1","status":"approved","token":"approval-tok-1","expires_at":"2099-01-01T00:00:00Z"}`))
		case "/api/v1/pools/pool-a/workers":
			if got := r.Header.Get("X-RunnerHub-MCP-Approval"); got != "approval-tok-1" {
				http.Error(w, "missing approval token", http.StatusForbidden)
				return
			}
			jobs.Add(1)
			_, _ = w.Write([]byte(`{"id":"worker"}`))
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer hub.Close()
	adapter, err := New(Config{BaseURL: hub.URL, Pair: true, CredentialsFile: filepath.Join(t.TempDir(), "credential.json")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.RememberApproval(t.Context()); err != nil {
		t.Fatal(err)
	}
	server, client := mcp.NewInMemoryTransports()
	ss, err := adapter.MCP().Connect(t.Context(), server, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer ss.Close()
	var confirm atomic.Bool
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "operator-test"}, &mcp.ClientOptions{
		ElicitationHandler: func(_ context.Context, request *mcp.ElicitRequest) (*mcp.ElicitResult, error) {
			if !strings.Contains(request.Params.Message, "pool-a") || !strings.Contains(request.Params.Message, "acme/app") {
				t.Errorf("confirmation omits the requested target: %s", request.Params.Message)
			}
			if !confirm.Load() {
				return &mcp.ElicitResult{Action: "decline"}, nil
			}
			return &mcp.ElicitResult{Action: "accept", Content: map[string]any{"confirm": true}}, nil
		},
	}).Connect(t.Context(), client, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	call := func() (*mcp.CallToolResult, error) {
		params := &mcp.CallToolParams{Name: "runnerhub_request_worker", Arguments: map[string]any{"pool_id": "pool-a", "repository": "acme/app"}}
		return cs.CallTool(t.Context(), params)
	}
	if result, err := call(); err != nil || !result.IsError || jobs.Load() != 0 {
		t.Fatalf("declined worker start got %+v, %v, jobs=%d", result, err, jobs.Load())
	}
	confirm.Store(true)
	// First confirmed call creates a pending controller approval without starting a worker yet.
	if result, err := call(); err != nil || result.IsError || jobs.Load() != 0 {
		t.Fatalf("pending worker approval got %+v, %v, jobs=%d", result, err, jobs.Load())
	}
	// Once controller approves, retrying with the same arguments sends X-RunnerHub-MCP-Approval and starts the worker.
	approved.Store(true)
	if result, err := call(); err != nil || result.IsError || jobs.Load() != 1 {
		if result != nil && len(result.Content) > 0 {
			t.Logf("worker tool response: %+v", result.Content[0])
		}
		t.Fatalf("confirmed worker start got %+v, %v, jobs=%d", result, err, jobs.Load())
	}
}
