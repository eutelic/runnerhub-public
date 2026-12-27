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
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// deploymentRepos answers GitHub lookups per repository, so one app's
// publishing run is never served for another app's repository.
type deploymentRepos struct {
	*apiFakeGH
	runs map[string]githubrunner.WorkflowRunMetadata
	err  error
}

func (g *deploymentRepos) LatestPublicationRun(_ context.Context, scope core.GitHubScope, workflow, branch string) (githubrunner.WorkflowRunMetadata, bool, error) {
	if g.err != nil {
		return githubrunner.WorkflowRunMetadata{}, false, g.err
	}
	run, ok := g.runs[scope.Owner+"/"+scope.Repository]
	if !ok || workflow != "publish-image.yml" || branch != "main" {
		return githubrunner.WorkflowRunMetadata{}, false, githubrunner.ErrNotFound
	}
	return run, true, nil
}

func (g *deploymentRepos) ListPublicationWorkflows(context.Context, core.GitHubScope) ([]string, error) {
	return []string{"ci.yml", "publish-image.yml"}, nil
}

type deploymentCatalog struct{ preflightFakeCatalog }

func (deploymentCatalog) GetRepository(_ context.Context, owner, name string) (githubrunner.Repository, error) {
	return githubrunner.Repository{FullName: owner + "/" + name, Private: true, DefaultBranch: "main"}, nil
}

// TestDeploymentsEndToEnd drives #197 the way the owner does: browser requests
// over HTTP to the control plane, signed HTTP to the standalone deployer, and
// the deployer's TLS WebSocket client to a fake TrueNAS. Only GitHub and
// TrueNAS are fakes. "restart" replaces both services and keeps only their files.
func TestDeploymentsEndToEnd(t *testing.T) {
	ctx := context.Background()
	const workflowToken = "synthetic-workflow-credential"
	runnerhub := map[string]any{"id": "runnerhub", "state": "RUNNING"}
	demo := nasApp("demo", "RUNNING", "ghcr.io/acme/demo:latest")
	second := nasApp("second", "RUNNING", "ghcr.io/acme/second:latest")
	nas := &deploymentNAS{}
	nas.set(demo, second, runnerhub)
	client := nas.client(t)

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secrets", "truenas-api-key"), []byte(managedTestKey), 0600); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte(workflowToken))
	policy, err := deployer.NewPolicySet(deployer.Policy{Targets: []deployer.Target{{
		ID: "runnerhub", App: "runnerhub", Repository: "acme/runnerhub", Image: "ghcr.io/acme/runnerhub:latest",
		TokenSHA256: hex.EncodeToString(hash[:]), SelfRedeploy: true, MaintenanceURL: "http://runnerhub.test",
	}}})
	if err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(root, "runnerhub.db")
	auditLog := filepath.Join(root, "deployments.jsonl")
	good := func(id int64, repository string) githubrunner.WorkflowRunMetadata {
		return githubrunner.WorkflowRunMetadata{ID: id, Attempt: 1, Status: "completed", Conclusion: "success",
			HeadBranch: "main", Event: "push", HeadSHA: strings.Repeat("a", 40),
			Path: repository + "/.github/workflows/publish-image.yml@main"}
	}
	gh := &deploymentRepos{apiFakeGH: &apiFakeGH{}, runs: map[string]githubrunner.WorkflowRunMetadata{
		"acme/demo": good(10, "acme/demo"), "acme/second": good(20, "acme/second"),
	}}
	sessions := newPreflightGitHubManager(t, http.NotFound)

	var (
		manager     *deployer.BootstrapManager
		control     *httptest.Server
		deployerURL string
		stop        = func() {}
	)
	restart := func() {
		t.Helper()
		stop()
		st, err := store.OpenSQLite(db)
		if err != nil {
			t.Fatal(err)
		}
		nasDeployer := httptest.NewServer((&deployer.Service{TrueNAS: client, Policy: policy,
			ManagementKey: []byte(managedTestKey), AuditPath: auditLog,
			ManagedAppsPath: filepath.Join(root, "managed-apps.json")}).Handler())
		deployerURL = nasDeployer.URL
		if err := os.WriteFile(filepath.Join(root, "state.json"), []byte(`{"deployerUrl":"`+deployerURL+`"}`), 0600); err != nil {
			t.Fatal(err)
		}
		manager = &deployer.BootstrapManager{Root: root}
		control = httptest.NewServer((&Service{Store: st, DeployerBootstrap: manager, GitHub: gh, Catalog: deploymentCatalog{},
			Auth: auth.New(auth.Config{SessionAuthenticator: sessions.Authenticate})}).Handler())
		stop = func() {
			control.Close()
			nasDeployer.Close()
			_ = st.Close()
		}
	}
	restart()
	defer func() { stop() }()

	checkSafe := func(where, text string) {
		t.Helper()
		for _, private := range []string{managedTestKey, workflowToken, hex.EncodeToString(hash[:]), "sensitive middleware detail", "gho_"} {
			if strings.Contains(text, private) {
				t.Fatalf("credential or private detail in %s", where)
			}
		}
	}
	browser := func(method, path, body string, want int) string {
		t.Helper()
		req, err := http.NewRequest(method, control.URL+"/api/v1/deployer/apps"+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "sess-1"})
		req.Header.Set("X-RunnerHub-CSRF", "csrf-1")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		headers, _ := json.Marshal(resp.Header)
		checkSafe("a browser response", string(data)+string(headers))
		if resp.StatusCode != want {
			t.Fatalf("%s %s: got %d want %d (%s)", method, path, resp.StatusCode, want, data)
		}
		return string(data)
	}
	type row struct {
		deployer.ManagedApp
		Automatic *deployer.AutoPublishRule `json:"automatic"`
	}
	app := func(name string) row {
		t.Helper()
		var list struct{ Apps []row }
		if err := json.Unmarshal([]byte(browser("GET", "", "", 200)), &list); err != nil {
			t.Fatal(err)
		}
		for _, item := range list.Apps {
			if item.Name == name {
				return item
			}
		}
		t.Fatalf("app %s not discovered: %+v", name, list.Apps)
		return row{}
	}
	pulls := func(want string) {
		t.Helper()
		if got := nas.pulledApps(); got != want {
			t.Fatalf("pulled apps %q, want %q", got, want)
		}
	}
	poll := func() {
		t.Helper()
		if err := manager.AutoPublishOnce(ctx, gh); err != nil {
			t.Fatal(err)
		}
	}
	const (
		on, off = `{"enabled":true}`, `{"enabled":false}`
		rule    = `{"enabled":true,"repository":"acme/demo","image":"ghcr.io/acme/demo:latest"}`
	)

	// Discovery: nothing is enabled until the owner asks for it.
	if a := app("demo"); a.Enabled || a.Protected || !a.CustomApp || a.State != "RUNNING" || len(a.Images) != 1 {
		t.Fatalf("discovered app: %+v", a)
	}
	if !app("runnerhub").Protected {
		t.Fatal("RunnerHub itself is not protected")
	}
	browser("POST", "/demo/redeploy", "", 403)
	pulls("")

	// Enable, then one click, for an app that is not RunnerHub.
	browser("POST", "/demo/enabled", on, 200)
	browser("POST", "/demo/redeploy", "", 200)
	pulls("demo")
	if a := app("demo"); a.LastDeployment == nil || a.LastDeployment.Result != "success" {
		t.Fatalf("last deployment: %+v", a.LastDeployment)
	}

	// Demo's authorization is worth nothing for the second app.
	browser("POST", "/second/redeploy", "", 403)
	signed := func(signedPath, sentPath string) int {
		t.Helper()
		req, err := http.NewRequest("POST", deployerURL+signedPath, nil)
		if err != nil {
			t.Fatal(err)
		}
		deployer.SignManagementRequest(req, []byte(managedTestKey), nil)
		req.URL.Path = sentPath
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	browser("POST", "/second/enabled", on, 200)
	const demoPath, secondPath = "/api/v1/managed-apps/demo/redeploy", "/api/v1/managed-apps/second/redeploy"
	if code := signed(demoPath, secondPath); code != 401 {
		t.Fatalf("a request signed for demo was accepted for second: %d", code)
	}
	pulls("demo")
	if code := signed(demoPath, demoPath); code != 200 {
		t.Fatalf("the same request for demo itself: %d", code)
	}
	pulls("demo,demo")
	for _, path := range []string{secondPath, "/api/v1/deployments/second", "/api/v1/deployments/demo"} {
		req, err := http.NewRequest("POST", deployerURL+path, strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+workflowToken)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("RunnerHub's workflow token on %s: %d", path, resp.StatusCode)
		}
	}
	// Nor can one app be linked to the other's image or repository.
	browser("POST", "/second/automatic", rule, 403)
	browser("POST", "/demo/automatic", strings.Replace(rule, `"acme/demo"`, `"acme/second"`, 1), 400)
	browser("POST", "/runnerhub/automatic", rule, 403)

	// Opting in does not deploy the release that already exists.
	browser("POST", "/demo/automatic", rule, 200)
	poll()
	pulls("demo,demo")
	restart()
	if a := app("demo"); !a.Enabled || a.Automatic == nil || a.Automatic.LastRunID != 10 || a.LastDeployment == nil {
		t.Fatalf("settings lost in restart: %+v", a)
	}

	// A new verified publish deploys that app only, and only once.
	gh.runs["acme/demo"] = good(11, "acme/demo")
	poll()
	pulls("demo,demo,demo")
	restart()
	poll()
	pulls("demo,demo,demo")
	if a := app("demo"); a.Automatic.LastResult != "deployed" {
		t.Fatalf("automatic result: %+v", a.Automatic)
	}
	log, err := os.ReadFile(auditLog)
	if err != nil {
		t.Fatal(err)
	}
	if text := string(log); !strings.Contains(text, `"repository":"acme/demo","image":"ghcr.io/acme/demo:latest","sha":"`+strings.Repeat("a", 40)+`","run_id":"11"`) {
		t.Fatalf("audit log does not name the publication: %s", text)
	}

	// Runs that must never deploy, each with a reason the owner can read.
	id := int64(12)
	for _, tc := range []struct {
		name, result, reason string
		change               func(*githubrunner.WorkflowRunMetadata)
		image                string
	}{
		{name: "failed run", result: "skipped-unverified", reason: `ended with "failure"`,
			change: func(run *githubrunner.WorkflowRunMetadata) { run.Conclusion = "failure" }},
		{name: "wrong branch", result: "skipped-unverified", reason: `ran on branch "feature"`,
			change: func(run *githubrunner.WorkflowRunMetadata) { run.HeadBranch = "feature" }},
		{name: "wrong repository", result: "skipped-unverified", reason: `belongs to "acme/second/`,
			change: func(run *githubrunner.WorkflowRunMetadata) { run.Path = good(1, "acme/second").Path }},
		{name: "wrong workflow", result: "skipped-unverified", reason: `ci.yml`,
			change: func(run *githubrunner.WorkflowRunMetadata) { run.Path = ".github/workflows/ci.yml" }},
		{name: "pull request", result: "skipped-unverified", reason: `started by "pull_request"`,
			change: func(run *githubrunner.WorkflowRunMetadata) { run.Event = "pull_request" }},
		{name: "short commit SHA", result: "skipped-unverified", reason: "no full commit SHA",
			change: func(run *githubrunner.WorkflowRunMetadata) { run.HeadSHA = "abc1234" }},
		{name: "wrong image", result: "skipped-image-mismatch", reason: "does not run that image",
			change: func(*githubrunner.WorkflowRunMetadata) {}, image: "ghcr.io/acme/unrelated:latest"},
	} {
		run := good(id, "acme/demo")
		tc.change(&run)
		gh.runs["acme/demo"] = run
		if tc.image != "" {
			nas.set(nasApp("demo", "RUNNING", tc.image), second, runnerhub)
		}
		poll()
		pulls("demo,demo,demo")
		if a := app("demo").Automatic; a.LastRunID != id || a.LastResult != tc.result || !strings.Contains(a.LastDetail, tc.reason) {
			t.Fatalf("%s: %+v", tc.name, a)
		}
		id++
	}

	// Waiting states are visible and keep the run for later.
	waiting := func(want string) {
		t.Helper()
		pulls("demo,demo,demo")
		if a := app("demo").Automatic; a.LastRunID != id-1 || !strings.Contains(a.Waiting, want) || (want == "") != (a.Waiting == "") {
			t.Fatalf("waiting %q: %+v", want, a)
		}
	}
	nas.set(demo, second, runnerhub)
	gh.err = githubrunner.ErrNotFound
	if err := manager.AutoPublishOnce(ctx, gh); err == nil {
		t.Fatal("GitHub lookup failure was not reported")
	}
	waiting("Actions-read access")
	gh.err = nil
	poll()
	waiting("")
	run := good(id, "acme/demo")
	run.Status, run.Conclusion = "in_progress", ""
	gh.runs["acme/demo"] = run
	poll()
	waiting("has not finished")
	gh.runs["acme/demo"] = good(id, "acme/demo")
	nas.set(nasApp("demo", "STOPPED"), second, runnerhub)
	poll()
	waiting("STOPPED")
	nas.set(demo, second, runnerhub)
	poll()
	pulls("demo,demo,demo,demo")

	// A failed pull says so, holds newer releases, and one click recovers.
	nas.fail.Store(true)
	gh.runs["acme/demo"] = good(id+1, "acme/demo")
	if err := manager.AutoPublishOnce(ctx, gh); err == nil {
		t.Fatal("failed pull was not reported")
	}
	if a := app("demo"); a.Automatic.LastResult != "failed" || !strings.Contains(a.Automatic.LastDetail, "TrueNAS did not complete the request") ||
		a.Automatic.Waiting != "" || a.LastDeployment.Result != "failed" {
		t.Fatalf("failed deployment: %+v %+v", a.Automatic, a.LastDeployment)
	}
	nas.fail.Store(false)
	gh.runs["acme/demo"] = good(id+2, "acme/demo")
	restart()
	poll()
	pulls("demo,demo,demo,demo,demo")
	browser("POST", "/demo/redeploy", "", 200)
	if a := app("demo").Automatic; a.LastResult != "recovered-manually" {
		t.Fatalf("manual recovery: %+v", a)
	}

	// Disabling survives a restart, stops both paths and touches nothing else.
	const total = "demo,demo,demo,demo,demo,demo"
	browser("POST", "/demo/enabled", off, 200)
	restart()
	poll()
	browser("POST", "/demo/redeploy", "", 403)
	pulls(total)
	if a := app("demo"); a.Enabled || a.Automatic != nil || a.State != "RUNNING" {
		t.Fatalf("after disable: %+v", a)
	}
	if !app("second").Enabled {
		t.Fatal("disabling demo disabled second")
	}

	log, err = os.ReadFile(auditLog)
	if err != nil {
		t.Fatal(err)
	}
	checkSafe("the deployer audit log", string(log))
	st, err := store.OpenSQLite(db)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	events, err := st.ListAudit(ctx, 100)
	if err != nil {
		t.Fatal(err)
	}
	refused := false
	for _, event := range events {
		checkSafe("the control-plane audit", event.SafeDetail)
		refused = refused || event.Action == "enable_auto_publish" && event.Result == "error" && event.ResourceID == "second"
	}
	if !refused {
		t.Fatal("refused automatic-publishing change was not audited")
	}
}
