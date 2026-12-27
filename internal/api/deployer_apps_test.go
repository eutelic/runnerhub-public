package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gorilla/websocket"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

const managedTestKey = "synthetic-nas-credential"

type deploymentNAS struct {
	pulls, jobs, checks atomic.Int32
	fail                atomic.Bool

	mu        sync.Mutex
	inventory []map[string]any // nil serves the default apps below
	pulled    []string
}

func (nas *deploymentNAS) apps() []map[string]any {
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if nas.inventory != nil {
		return nas.inventory
	}
	return []map[string]any{
		nasApp("demo", "RUNNING", "ghcr.io/acme/demo:latest"),
		{"id": "other", "state": "RUNNING"},
		{"id": "runnerhub", "state": "RUNNING"},
		{"id": "runnerhub-deployer", "state": "RUNNING"},
	}
}

func (nas *deploymentNAS) set(inventory ...map[string]any) {
	nas.mu.Lock()
	defer nas.mu.Unlock()
	nas.inventory = inventory
}

func (nas *deploymentNAS) pulledApps() string {
	nas.mu.Lock()
	defer nas.mu.Unlock()
	return strings.Join(nas.pulled, ",")
}

// nasApp is an app.query row for a custom Compose app. Its config holds the
// service credential so that a leak of the raw row is caught.
func nasApp(id, state string, images ...string) map[string]any {
	return map[string]any{"id": id, "name": id, "state": state, "custom_app": true,
		"active_workloads": map[string]any{"images": images},
		"config":           map[string]string{"private": managedTestKey}}
}

// Exercise the real TLS WebSocket client, including asynchronous TrueNAS jobs.
// An unexpected RPC (in particular app.update) fails the test.
func (nas *deploymentNAS) client(t *testing.T) *deployer.TrueNASClient {
	t.Helper()
	upgrader := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     uint64
				Method string
				Params json.RawMessage
			}
			if conn.ReadJSON(&req) != nil {
				return
			}
			resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
			switch req.Method {
			case "auth.login_ex":
				if !strings.Contains(string(req.Params), managedTestKey) {
					t.Error("missing TrueNAS service credential")
				}
				resp["result"] = map[string]string{"response_type": "SUCCESS"}
			case "app.query":
				resp["result"] = nas.apps()
			case "app.pull_images":
				var params []any
				_ = json.Unmarshal(req.Params, &params)
				app, _ := params[0].(string)
				if string(req.Params) != `["`+app+`",{"redeploy":true}]` || (app != "demo" && app != "second") {
					t.Errorf("unexpected pull %s", req.Params)
				}
				nas.mu.Lock()
				nas.pulled = append(nas.pulled, app)
				nas.mu.Unlock()
				nas.pulls.Add(1)
				if nas.fail.Load() {
					resp["error"] = map[string]any{"code": 42, "message": "sensitive middleware detail " + managedTestKey}
				} else {
					resp["result"] = 123
				}
			case "core.get_jobs":
				nas.jobs.Add(1)
				resp["result"] = []map[string]any{{"id": 123, "state": "SUCCESS"}}
			case "app.get_instance":
				if p := string(req.Params); p != `["demo",{}]` && p != `["second",{}]` {
					t.Errorf("unexpected health check %s", req.Params)
				}
				nas.checks.Add(1)
				resp["result"] = map[string]string{"state": "RUNNING"}
			default:
				t.Errorf("unexpected TrueNAS method %s", req.Method)
				return
			}
			if err := conn.WriteJSON(resp); err != nil {
				t.Error(err)
				return
			}
		}
	}))
	t.Cleanup(server.Close)
	client, err := deployer.NewTrueNASClient(deployer.TrueNASConfig{
		Endpoint: "wss" + strings.TrimPrefix(server.URL, "https"), Username: "deployer",
		APIKey: managedTestKey, InsecureSkipVerify: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return client
}

type deploymentGitHub struct {
	*apiFakeGH
	*fakeWorkflowRuns
}

func TestManagedAppDashboardSmoke(t *testing.T) {
	nas := &deploymentNAS{}
	client := nas.client(t)
	root := t.TempDir()
	hash := sha256.Sum256([]byte("synthetic-workflow-credential"))
	policy, err := deployer.NewPolicySet(deployer.Policy{Targets: []deployer.Target{{
		ID: "runnerhub", App: "runnerhub", Repository: "acme/runnerhub", Image: "ghcr.io/acme/runnerhub:latest",
		TokenSHA256: hex.EncodeToString(hash[:]), SelfRedeploy: true, MaintenanceURL: "http://runnerhub.test",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secrets", "truenas-api-key"), []byte(managedTestKey), 0600); err != nil {
		t.Fatal(err)
	}
	audit := filepath.Join(root, "deployments.jsonl")
	start := func() *deployer.BootstrapManager {
		svc := &deployer.Service{TrueNAS: client, Policy: policy, ManagementKey: []byte(managedTestKey),
			ManagedAppsPath: filepath.Join(root, "managed-apps.json"), AuditPath: audit}
		server := httptest.NewServer(svc.Handler())
		t.Cleanup(server.Close)
		if err := os.WriteFile(filepath.Join(root, "state.json"), []byte(`{"deployerUrl":"`+server.URL+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		return &deployer.BootstrapManager{Root: root, HTTP: server.Client()}
	}
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	sessions := newPreflightGitHubManager(t, http.NotFound)
	const workflow = "publish-image.yml"
	run := githubrunner.WorkflowRunMetadata{ID: 10, Attempt: 1, Status: "completed", Conclusion: "success", HeadBranch: "main",
		Event: "push", HeadSHA: strings.Repeat("a", 40), Path: ".github/workflows/" + workflow + "@main"}
	gh := &deploymentGitHub{&apiFakeGH{}, &fakeWorkflowRuns{workflows: []string{workflow}, runs: map[string]githubrunner.WorkflowRunMetadata{workflow: run}}}
	svc := &Service{Store: st, DeployerBootstrap: start(), GitHub: gh,
		Catalog: preflightFakeCatalog{repo: githubrunner.Repository{FullName: "acme/demo", Private: true, DefaultBranch: "main"}},
		Auth: auth.New(auth.Config{SessionAuthenticator: sessions.Authenticate,
			APIKeys: auth.ParseKeys("operator:operator:operator,viewer:viewer:viewer,scaler:scaler:scaler")})}
	handler := svc.Handler()
	checkSafe := func(body string) {
		t.Helper()
		for _, private := range []string{managedTestKey, "sensitive middleware detail", "synthetic-workflow-credential", hex.EncodeToString(hash[:]), "gho_", "workflowToken", "apiKey"} {
			if strings.Contains(body, private) {
				t.Fatal("sensitive data in dashboard response or audit")
			}
		}
	}
	request := func(path, body, user string, want int) string {
		t.Helper()
		method := "POST"
		if path == "" {
			method = "GET"
		}
		req := httptest.NewRequest(method, "/api/v1/deployer/apps"+path, strings.NewReader(body))
		switch user {
		case "session", "no-csrf":
			req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "sess-1"})
			if user == "session" {
				req.Header.Set("X-RunnerHub-CSRF", "csrf-1")
			}
		case "":
		default:
			req.Header.Set("Authorization", "Bearer "+user)
		}
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, req)
		checkSafe(out.Body.String())
		if out.Code != want {
			t.Fatalf("%s %s as %q: got %d want %d (%s)", method, path, user, out.Code, want, out.Body.String())
		}
		return out.Body.String()
	}
	const enable = `{"enabled":true}`
	for _, path := range []string{"", "/demo/enabled", "/demo/redeploy", "/demo/automatic"} {
		request(path, "", "", 401)
		for _, role := range []string{"viewer", "operator", "scaler"} {
			request(path, "", role, 403)
		}
		if path != "" {
			request(path, enable, "no-csrf", 401)
		}
	}
	list := func() deployer.ManagedApp {
		t.Helper()
		var data struct{ Apps []deployer.ManagedApp }
		if err := json.Unmarshal([]byte(request("", "", "session", 200)), &data); err != nil {
			t.Fatal(err)
		}
		if len(data.Apps) != 4 || data.Apps[0].Name != "demo" || !data.Apps[2].Protected || !data.Apps[3].Protected || data.Apps[1].Enabled {
			t.Fatalf("unexpected discovery: %+v", data.Apps)
		}
		return data.Apps[0]
	}
	if list().Enabled {
		t.Fatal("newly discovered target enabled by default")
	}
	request("/missing/enabled", enable, "session", 404)
	request("/runnerhub/enabled", enable, "session", 403)
	request("/runnerhub-deployer/redeploy", "", "session", 403)
	request("/demo/enabled", enable, "session", 200)
	request("/other/redeploy", "", "session", 403)
	request("/demo/redeploy", `{"app":"other"}`, "session", 400)
	if nas.pulls.Load() != 0 {
		t.Fatal("unauthorized pull")
	}
	// An empty chunked body has ContentLength -1 and must still be accepted.
	chunked := httptest.NewRequest("POST", "/api/v1/deployer/apps/demo/redeploy", io.NopCloser(strings.NewReader("")))
	chunked.ContentLength = -1
	chunked.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "sess-1"})
	chunked.Header.Set("X-RunnerHub-CSRF", "csrf-1")
	chunkedOut := httptest.NewRecorder()
	handler.ServeHTTP(chunkedOut, chunked)
	if chunkedOut.Code != 200 {
		t.Fatalf("empty chunked redeploy: %d %s", chunkedOut.Code, chunkedOut.Body.String())
	}
	svc.DeployerBootstrap = start()
	app := list()
	if !app.Enabled || app.LastDeployment == nil || app.LastDeployment.Result != "success" {
		t.Fatalf("after restart: %+v", app)
	}
	const rule = `{"enabled":true,"repository":"acme/demo","image":"ghcr.io/acme/demo:latest"}`
	request("/demo/automatic", strings.Replace(rule, "acme/demo", "acme/other", 1), "session", 400)
	request("/demo/automatic", rule, "session", 200)
	svc.DeployerBootstrap = start()
	poll := func(want int32) {
		t.Helper()
		gh.runs[workflow] = run
		if err := svc.DeployerBootstrap.AutoPublishOnce(context.Background(), gh); err != nil {
			t.Fatal(err)
		}
		if nas.pulls.Load() != want || nas.jobs.Load() != want || nas.checks.Load() != want {
			t.Fatalf("expected %d verified pulls, got pulls=%d jobs=%d checks=%d", want, nas.pulls.Load(), nas.jobs.Load(), nas.checks.Load())
		}
	}
	poll(1)
	run.ID++
	run.Event = "pull_request"
	poll(1)
	run.ID++
	run.Event = "push"
	poll(2)
	poll(2)
	nas.fail.Store(true)
	request("/demo/redeploy", "", "session", 502)
	if last := list().LastDeployment; last == nil || last.Result != "failed" || !strings.Contains(last.Detail, "app.pull_images") {
		t.Fatalf("missing safe failure: %+v", last)
	}
	request("/demo/enabled", `{"enabled":false}`, "session", 200)
	svc.DeployerBootstrap = start()
	request("/demo/redeploy", "", "session", 403)
	rules, err := svc.DeployerBootstrap.AutoPublishRules()
	if err != nil || len(rules) != 0 || list().Enabled || nas.pulls.Load() != 3 {
		t.Fatalf("disable did not persist: %v", err)
	}
	log, err := os.ReadFile(audit)
	if err != nil {
		t.Fatal(err)
	}
	checkSafe(string(log))
	events, err := st.ListAudit(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, event := range events {
		checkSafe(event.SafeDetail)
		if event.Actor == "github:octo" && event.ResourceID == "demo" {
			seen[event.Action+"/"+event.Result] = true
		}
	}
	for _, key := range []string{"configure_truenas_redeploy/ok", "enable_auto_publish/ok", "redeploy_truenas_app/ok", "redeploy_truenas_app/error"} {
		if !seen[key] {
			t.Errorf("missing audit %s", key)
		}
	}
}
