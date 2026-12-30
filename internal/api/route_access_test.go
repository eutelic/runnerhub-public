package api

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	cachepkg "github.com/eutelic/runnerhub/internal/cache"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/mcpaccess"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

type routeList []string

func (l *routeList) Handle(pattern string, _ http.Handler) { *l = append(*l, pattern) }
func (l *routeList) HandleFunc(pattern string, f func(http.ResponseWriter, *http.Request)) {
	l.Handle(pattern, http.HandlerFunc(f))
}

// openRoutes pass the sign-in check. Everything outside /api/ does, so a new
// page or endpoint there must be added here after making sure that it is public
// or checks its caller itself.
var openRoutes = map[string]bool{
	// A client that is being paired has no credential yet.
	"GET /api/v1/mcp/pair/status":   true,
	"POST /api/v1/mcp/pair/request": true,
	// Health, and the dashboard's own files.
	"GET /healthz": true, "GET /readyz": true, "/": true,
	// Signing in and creating the GitHub App.
	"GET /auth/github/status": true, "GET /auth/github/login": true, "GET /auth/github/callback": true,
	"POST /auth/github/confirm": true, "GET /auth/github/claim": true, "POST /auth/github/claim": true,
	"GET /auth/github/install": true, "GET /auth/github/setup": true, "POST /auth/logout": true,
	"/setup/github-app": true, "/setup/github-app/callback": true, "POST /setup/github-app/confirm": true,
	// Checks the caller itself.
	"GET /mcp/connections": true, "POST /mcp/connections": true,
}

// Every other route needs a credential, viewers change nothing, and the
// credentials of people and agents do not work for each other's routes. Agent
// routes answer 401 to many incomplete requests, so each needs one here that
// its own credential gets past.
func TestRouteAccess(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	const enrollment = "0123456789abcdef"
	hub, err := agenthub.New(st, enrollment, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	host, err := hub.Enroll(t.Context(), enrollment, agent.EnrollRequest{Name: "test-host", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}})
	if err != nil {
		t.Fatal(err)
	}
	worker := core.Worker{ID: "worker", HostID: host.HostID, PoolID: "pool", State: core.WorkerBusy}
	if err := st.UpsertWorker(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	registry, err := mcpaccess.New(filepath.Join(t.TempDir(), "access.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Service{
		Store: st, Hub: hub, MCP: registry,
		Cache:              &cachepkg.Store{Root: t.TempDir(), MaxBytes: 1 << 20},
		Auth:               auth.New(auth.Config{APIKeys: auth.ParseKeys("viewer-key:viewer:reader,admin-key:admin:owner")}),
		Readiness:          http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }),
		Static:             http.NotFoundHandler(),
		AgentUpdateEnabled: true,
	}
	var patterns routeList
	s.registerRoutes(&patterns)
	if len(patterns) < 100 {
		t.Fatalf("found only %d routes", len(patterns))
	}
	s.Static = nil
	h := s.Handler()
	param := regexp.MustCompile(`\{[^}]+\}`)
	for _, pattern := range patterns {
		t.Run(pattern, func(t *testing.T) {
			method, path, ok := strings.Cut(pattern, " ")
			if !ok {
				method, path = "GET", pattern
			}
			path = param.ReplaceAllString(path, "missing")
			body, agentKey := "{}", host.AgentToken
			if strings.HasPrefix(path, "/api/v1/agent/") {
				switch path {
				case "/api/v1/agent/enroll":
					body, agentKey = `{"name":"another-host","provider":"docker","capabilities":{"provider":"docker","os":"linux","architecture":"amd64"}}`, enrollment
				case "/api/v1/agent/results":
					body = fmt.Sprintf(`{"workerId":%q,"ok":true}`, worker.ID)
				case "/api/v1/agent/commands", "/api/v1/agent/update-status":
					path += "?host_id=" + host.HostID + "&operation_id=missing"
				case "/api/v1/agent/update-recovery-start", "/api/v1/agent/update-result":
					body = fmt.Sprintf(`{"hostId":%q,"operationId":"missing"}`, host.HostID)
				default:
					body = fmt.Sprintf(`{"hostId":%q}`, host.HostID)
				}
			}
			var codes []int
			for _, key := range []string{"", "viewer-key", "admin-key", agentKey} {
				r := httptest.NewRequest(method, path, strings.NewReader(body))
				r.Header.Set("Content-Type", "application/json")
				if key != "" {
					r.Header.Set("Authorization", "Bearer "+key)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				codes = append(codes, w.Code)
			}
			if openRoutes[pattern] {
				return
			}
			if !strings.HasPrefix(path, "/api/v1/") {
				t.Fatal("this route is open to everyone: move it under /api/v1/ or add it to openRoutes")
			}
			anonymous, viewer, admin, agentToken := codes[0], codes[1], codes[2], codes[3]
			if anonymous != http.StatusUnauthorized {
				t.Errorf("without a credential: %d, want 401", anonymous)
			}
			if strings.HasPrefix(path, "/api/v1/agent/") {
				if viewer != http.StatusUnauthorized || admin != http.StatusUnauthorized {
					t.Errorf("API keys reach an agent route: viewer %d, admin %d, want 401", viewer, admin)
				}
				if agentToken == http.StatusUnauthorized {
					t.Error("the agent's own credential is refused, so this checks nothing: give the route a usable request above")
				}
				return
			}
			if agentToken != http.StatusUnauthorized {
				t.Errorf("an agent token reaches it: %d, want 401", agentToken)
			}
			if method != http.MethodGet && viewer != http.StatusForbidden {
				t.Errorf("a viewer can call it: %d, want 403", viewer)
			}
			if admin == http.StatusUnauthorized {
				t.Errorf("an administrator is not recognized: %d", admin)
			}
		})
	}
}
