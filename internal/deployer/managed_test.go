package deployer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type fakeManagedTrueNAS struct {
	fakeTrueNAS
	inventory []TrueNASApp
	listCalls int
	// onList runs before the nth ListApps call (1-based) returns.
	onList func(call int, f *fakeManagedTrueNAS)
	// stall makes ListApps block until its context ends.
	stall bool
}

func (f *fakeManagedTrueNAS) ListApps(ctx context.Context) ([]TrueNASApp, error) {
	f.listCalls++
	if f.onList != nil {
		f.onList(f.listCalls, f)
	}
	if f.stall {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return f.inventory, nil
}

// A fake custom app implements the same pinned endpoint as the TrueNAS
// client while recording the exact immutable image visible in app.query.
func (f *fakeManagedTrueNAS) RedeployPinnedAndWait(ctx context.Context, app, image, previousDigest, targetDigest string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	previousPinned := strings.TrimSuffix(strings.ToLower(image), ":latest") + "@" + previousDigest
	pinned := strings.TrimSuffix(strings.ToLower(image), ":latest") + "@" + targetDigest
	for i := range f.inventory {
		if f.inventory[i].Name != app {
			continue
		}
		for j, installed := range f.inventory[i].Images {
			if strings.EqualFold(installed, image) || strings.EqualFold(installed, previousPinned) {
				f.inventory[i].Images[j] = pinned
				f.apps = append(f.apps, app)
				return nil
			}
		}
	}
	return errors.New("pinned fake app image does not match previous release")
}

func newManagedService(t *testing.T, fake *fakeManagedTrueNAS, root string) *Service {
	t.Helper()
	return &Service{
		Policy:          testPolicy(t, "runnerhub-workflow-secret", ""),
		TrueNAS:         fake,
		AuditPath:       filepath.Join(root, "deployments.jsonl"),
		ManagementKey:   []byte("private-truenas-key"),
		ManagedAppsPath: filepath.Join(root, "managed-apps.json"),
	}
}

func signedManagedRequest(t *testing.T, key []byte, method, path, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	SignManagementRequest(req, key, []byte(body))
	return req
}

func testManagedInventory() *fakeManagedTrueNAS {
	return &fakeManagedTrueNAS{inventory: []TrueNASApp{
		{Name: "runnerhub-deployer", State: "RUNNING"},
		{Name: "sample-app", State: "RUNNING"},
		{Name: "sample-ingest", State: "RUNNING"},
		{Name: "jellyfin", State: "RUNNING"},
	}}
}

func TestManagedAppTogglePersistenceAndRedeploy(t *testing.T) {
	root := t.TempDir()
	fake := testManagedInventory()
	svc := newManagedService(t, fake, root)
	handler := svc.Handler()
	key := svc.ManagementKey

	list := httptest.NewRecorder()
	handler.ServeHTTP(list, signedManagedRequest(t, key, "GET", managementPrefix, ""))
	if list.Code != 200 {
		t.Fatalf("inventory code=%d body=%s", list.Code, list.Body.String())
	}
	var initial struct {
		Apps []ManagedApp `json:"apps"`
	}
	if err := json.Unmarshal(list.Body.Bytes(), &initial); err != nil {
		t.Fatal(err)
	}
	if len(initial.Apps) != 4 {
		t.Fatalf("discovered apps: %+v", initial.Apps)
	}
	for _, app := range initial.Apps {
		if app.Name == "sample-app" && !app.Protected {
			t.Fatal("existing workflow target must be protected")
		}
		if app.Name == "runnerhub-deployer" && !app.Protected {
			t.Fatal("deployer must not be self-managed")
		}
	}
	enablePath := managementPrefix + "/sample-ingest/enabled"
	enable := httptest.NewRecorder()
	handler.ServeHTTP(enable, signedManagedRequest(t, key, "POST", enablePath, `{"enabled":true}`))
	if enable.Code != 200 {
		t.Fatalf("enable code=%d body=%s", enable.Code, enable.Body.String())
	}

	mode, err := os.Stat(svc.ManagedAppsPath)
	if err != nil {
		t.Fatal(err)
	}
	if mode.Mode().Perm() != 0600 {
		t.Fatalf("settings mode=%o, want 0600", mode.Mode().Perm())
	}

	restarted := newManagedService(t, fake, root)
	loaded, err := restarted.managedCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, app := range loaded {
		if app.Name == "sample-ingest" {
			found = app.Enabled
		}
	}
	if !found {
		t.Fatal("enabled app setting not preserved across service restart")
	}
	redeploy := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(redeploy, signedManagedRequest(t, key, "POST", managementPrefix+"/sample-ingest/redeploy", ""))
	if redeploy.Code != 200 {
		t.Fatalf("redeploy code=%d body=%s", redeploy.Code, redeploy.Body.String())
	}
	fake.mu.Lock()
	if len(fake.apps) != 1 || fake.apps[0] != "sample-ingest" {
		t.Fatalf("redeploy targets=%v", fake.apps)
	}
	fake.mu.Unlock()
	// The last redeploy result is served from the durable audit after a
	// service restart; it must not depend on transient browser notifications.
	after, err := restarted.managedCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range after {
		if item.Name != "sample-ingest" {
			continue
		}
		if item.LastDeployment == nil || item.LastDeployment.Result != "success" ||
			item.LastDeployment.CompletedAt.IsZero() {
			t.Fatalf("missing durable manual redeploy status: %+v", item.LastDeployment)
		}
	}

	disable := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(disable, signedManagedRequest(t, key, "POST", enablePath, `{"enabled":false}`))
	if disable.Code != 200 {
		t.Fatalf("disable code=%d body=%s", disable.Code, disable.Body.String())
	}
	denied := httptest.NewRecorder()
	restarted.Handler().ServeHTTP(denied, signedManagedRequest(t, key, "POST", managementPrefix+"/sample-ingest/redeploy", ""))
	if denied.Code != http.StatusForbidden {
		t.Fatalf("disabled app redeploy status=%d, want 403", denied.Code)
	}
}

func TestManagedAppLastDeploymentResultIsScopedAndDurable(t *testing.T) {
	root := t.TempDir()
	service := newManagedService(t, testManagedInventory(), root)
	now := time.Now().UTC()
	for _, rec := range []deploymentRecord{
		{ID: "success-first", App: "sample-ingest", Result: "success", CompletedAt: now.Add(-time.Minute)},
		{ID: "failure-last", App: "sample-ingest", Result: "failed", Detail: "image pull failed", CompletedAt: now},
		{ID: "other-app", App: "jellyfin", Result: "success", CompletedAt: now},
	} {
		if err := service.appendAudit(rec); err != nil {
			t.Fatal(err)
		}
	}
	restarted := newManagedService(t, testManagedInventory(), root)
	apps, err := restarted.managedCatalog(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range apps {
		switch app.Name {
		case "sample-ingest":
			if app.LastDeployment == nil || app.LastDeployment.Result != "failed" ||
				app.LastDeployment.Detail != "image pull failed" || !app.LastDeployment.CompletedAt.Equal(now) {
				t.Fatalf("failed deploy result not preserved: %+v", app.LastDeployment)
			}
		case "jellyfin":
			if app.LastDeployment == nil || app.LastDeployment.Result != "success" {
				t.Fatalf("other app deployment missing: %+v", app.LastDeployment)
			}
		default:
			if app.LastDeployment != nil {
				t.Fatalf("app %q inherited unrelated deployment result: %+v", app.Name, app.LastDeployment)
			}
		}
	}
}

func TestManagedAppsRejectInvalidCredentialsAndProtectedTargets(t *testing.T) {
	fake := testManagedInventory()
	svc := newManagedService(t, fake, t.TempDir())
	handler := svc.Handler()
	key := svc.ManagementKey
	path := managementPrefix + "/sample-ingest/enabled"
	t.Run("unsigned", func(t *testing.T) {
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, httptest.NewRequest("POST", path, strings.NewReader(`{"enabled":true}`)))
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("code=%d", res.Code)
		}
	})
	t.Run("valid signature cannot be replayed", func(t *testing.T) {
		req := signedManagedRequest(t, key, "GET", managementPrefix, "")
		first := httptest.NewRecorder()
		handler.ServeHTTP(first, req)
		if first.Code != http.StatusOK {
			t.Fatalf("first request status=%d body=%s", first.Code, first.Body.String())
		}
		second := httptest.NewRecorder()
		duplicate := httptest.NewRequest("GET", managementPrefix, nil)
		duplicate.Header = req.Header.Clone()
		handler.ServeHTTP(second, duplicate)
		if second.Code != http.StatusUnauthorized {
			t.Fatalf("replayed management request status=%d", second.Code)
		}
		third := httptest.NewRecorder()
		handler.ServeHTTP(third, signedManagedRequest(t, key, "GET", managementPrefix, ""))
		if third.Code != http.StatusOK {
			t.Fatalf("fresh signed request status=%d", third.Code)
		}
	})
	t.Run("tampered body", func(t *testing.T) {
		req := signedManagedRequest(t, key, "POST", path, `{"enabled":false}`)
		req.Body = ioNopCloser(`{"enabled":true}`)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("code=%d", res.Code)
		}
	})
	t.Run("expired signature", func(t *testing.T) {
		req := signedManagedRequest(t, key, "GET", managementPrefix, "")
		req.Header.Set(managementTimestampHeader, "1000")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("code=%d", res.Code)
		}
	})
	t.Run("protected app", func(t *testing.T) {
		req := signedManagedRequest(t, key, "POST", managementPrefix+"/sample-app/enabled", `{"enabled":true}`)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusForbidden {
			t.Fatalf("code=%d", res.Code)
		}
	})
	t.Run("unknown app", func(t *testing.T) {
		req := signedManagedRequest(t, key, "POST", managementPrefix+"/missing/enabled", `{"enabled":true}`)
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != http.StatusNotFound {
			t.Fatalf("code=%d", res.Code)
		}
	})
}

func ioNopCloser(value string) *nopReader { return &nopReader{bytes.NewBufferString(value)} }

type nopReader struct{ *bytes.Buffer }

func (n *nopReader) Close() error { return nil }

func TestBootstrapManagerUsesExistingDeployerCredential(t *testing.T) {
	fake := testManagedInventory()
	root := t.TempDir()
	svc := newManagedService(t, fake, t.TempDir())
	server := httptest.NewServer(svc.Handler())
	defer server.Close()

	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secrets", "truenas-api-key"), svc.ManagementKey, 0600); err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(bootstrapState{DeployerURL: server.URL, ConfiguredAt: time.Now()})
	if err := os.WriteFile(filepath.Join(root, "state.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	manager := &BootstrapManager{Root: root, HTTP: server.Client()}
	if err := manager.SetManagedApp(context.Background(), "jellyfin", true); err != nil {
		t.Fatal(err)
	}
	apps, err := manager.ManagedApps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, app := range apps {
		if app.Name == "jellyfin" {
			found = app.Enabled
		}
	}
	if !found {
		t.Fatal("manager did not enable jellyfin through the standalone deployer")
	}
	if err := manager.RedeployManagedApp(context.Background(), "jellyfin"); err != nil {
		t.Fatal(err)
	}
}

func TestManagedAppsProtectRunnerHubControlPlaneWithoutWorkflowTarget(t *testing.T) {
	fake := testManagedInventory()
	fake.inventory = append(fake.inventory,
		TrueNASApp{Name: "runnerhub", State: "RUNNING"},
		TrueNASApp{Name: "runnerhub-control", State: "RUNNING"},
	)
	svc := newManagedService(t, fake, t.TempDir())
	// The policy fixture contains another workflow target, not RunnerHub.
	// The control app must remain protected even without a matching target.
	for _, app := range []string{"runnerhub", "runnerhub-control"} {
		t.Run(app, func(t *testing.T) {
			if !svc.protectedApp(app) {
				t.Fatal("control-plane app must never use manual redeployment")
			}
			path := managementPrefix + "/" + app + "/enabled"
			res := httptest.NewRecorder()
			svc.Handler().ServeHTTP(res,
				signedManagedRequest(t, svc.ManagementKey, "POST", path, `{"enabled":true}`))
			if res.Code != http.StatusForbidden {
				t.Fatalf("enable status=%d, want 403", res.Code)
			}
		})
	}
}

func TestManagedAppPinnedRedeployRequiresAuthenticationAndEnabledApp(t *testing.T) {
	fake := testManagedInventory()
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].Images = []string{"ghcr.io/eutelic/sample-ingest:latest"}
		}
	}
	svc := newManagedService(t, fake, t.TempDir())
	path := managementPrefix + "/sample-ingest/redeploy-pinned"
	payload := `{"image":"ghcr.io/eutelic/sample-ingest:latest","previousDigest":"` + baselineDigest + `","targetDigest":"` + updatedDigest + `"}`
	response := httptest.NewRecorder()
	svc.Handler().ServeHTTP(response, signedManagedRequest(t, svc.ManagementKey, "POST", path, payload))
	if response.Code != http.StatusForbidden || len(fake.apps) != 0 {
		t.Fatalf("disabled pinned app deployed: status=%d apps=%v", response.Code, fake.apps)
	}
	if err := svc.setManaged("sample-ingest", true); err != nil {
		t.Fatal(err)
	}
	unauthorized := httptest.NewRecorder()
	unauthorizedReq := httptest.NewRequest("POST", path, strings.NewReader(payload))
	svc.Handler().ServeHTTP(unauthorized, unauthorizedReq)
	if unauthorized.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned pinned redeploy accepted: %d", unauthorized.Code)
	}
	valid := httptest.NewRecorder()
	svc.Handler().ServeHTTP(valid, signedManagedRequest(t, svc.ManagementKey, "POST", path, payload))
	if valid.Code != http.StatusOK || len(fake.apps) != 1 {
		t.Fatalf("pinned deployment status=%d body=%s apps=%v", valid.Code, valid.Body.String(), fake.apps)
	}
	if fake.inventory[2].Images[0] != "ghcr.io/eutelic/sample-ingest@"+updatedDigest {
		t.Fatalf("expected pinned inventory, got %v", fake.inventory[2].Images)
	}
	stale := httptest.NewRecorder()
	svc.Handler().ServeHTTP(stale, signedManagedRequest(t, svc.ManagementKey, "POST", path, payload))
	if stale.Code != http.StatusConflict || len(fake.apps) != 1 {
		t.Fatalf("accepted pinned deployment with outdated source: %d apps=%v", stale.Code, fake.apps)
	}
}

func TestSafeManagedDeploymentDetailRedactsCredentials(t *testing.T) {
	for _, input := range []string{
		"request failed: Authorization: Bearer very-secret-value",
		"token=do-not-show-this",
		"RUNNERHUB_DEPLOY_TOKEN=deploy-secret-do-not-show-this",
		"GitHub PAT ghp_123456789012345678901234567890123456",
		"service response: eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTY3ODkwIn0.signaturevalue123456",
	} {
		got := safeManagedDeploymentDetail(input)
		if strings.Contains(got, "very-secret-value") || strings.Contains(got, "do-not-show-this") ||
			strings.Contains(got, "deploy-secret-do-not-show-this") ||
			strings.Contains(got, "ghp_123456789012345678901234567890123456") ||
			strings.Contains(got, "eyJhbGciOiJIUzI1NiJ9") {
			t.Fatalf("sensitive value was not redacted: %q", got)
		}
	}
	if got := safeManagedDeploymentDetail("image pull failed"); got != "image pull failed" {
		t.Fatalf("ordinary diagnostic changed: %q", got)
	}
}

func TestManagedAppLatestRedeployRechecksImageUnderLock(t *testing.T) {
	fake := testManagedInventory()
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].Images = []string{"ghcr.io/eutelic/sample-ingest:latest"}
			fake.inventory[i].CustomApp = true
		}
	}
	svc := newManagedService(t, fake, t.TempDir())
	path := managementPrefix + "/sample-ingest/redeploy-latest"
	payload := `{"image":"ghcr.io/eutelic/sample-ingest:latest"}`
	send := func(body string) int {
		res := httptest.NewRecorder()
		svc.Handler().ServeHTTP(res, signedManagedRequest(t, svc.ManagementKey, "POST", path, body))
		return res.Code
	}
	if code := send(payload); code != http.StatusConflict || len(fake.apps) != 0 {
		t.Fatalf("disabled app pulled: %d apps=%v", code, fake.apps)
	}
	if err := svc.setManaged("sample-ingest", true); err != nil {
		t.Fatal(err)
	}
	unsigned := httptest.NewRecorder()
	svc.Handler().ServeHTTP(unsigned, httptest.NewRequest("POST", path, strings.NewReader(payload)))
	if unsigned.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned latest redeploy accepted: %d", unsigned.Code)
	}
	for _, bad := range []string{`{}`, `{"image":"ghcr.io/eutelic/sample-ingest@` + baselineDigest + `"}`, `{"image":"docker.io/x/y:latest"}`,
		`{"image":"ghcr.io/eutelic/sample-ingest:latest","repository":"not a repository"}`,
		`{"image":"ghcr.io/eutelic/sample-ingest:latest","sha":"main"}`, `{"image":"ghcr.io/eutelic/sample-ingest:latest","runId":"x"}`} {
		if code := send(bad); code != http.StatusBadRequest {
			t.Fatalf("bad body %s: %d", bad, code)
		}
	}
	if code := send(`{"image":"ghcr.io/eutelic/sample-ingest:LATEST"}`); code != http.StatusBadRequest {
		t.Fatalf("uppercase tag accepted as :latest: %d", code)
	}
	// The image changes after the handler's first catalog read but before the
	// under-lock recheck, as if another change landed mid-request.
	// redeploy-latest reads the catalog once, under the lock.
	fake.onList = func(call int, f *fakeManagedTrueNAS) {
		f.inventory[2].Images = []string{"ghcr.io/eutelic/unrelated:latest"}
	}
	fake.listCalls = 0
	if code := send(payload); code != http.StatusConflict || len(fake.apps) != 0 {
		t.Fatalf("pulled an app whose image changed under the lock: %d apps=%v", code, fake.apps)
	}
	fake.onList = nil
	fake.inventory[2].Images = []string{"ghcr.io/eutelic/sample-ingest:latest"}
	// A stalled TrueNAS recheck times out and releases the per-app lock.
	defer func(previous time.Duration) { latestCatalogTimeout = previous }(latestCatalogTimeout)
	latestCatalogTimeout = 50 * time.Millisecond
	fake.stall = true
	fake.listCalls = 0
	if code := send(payload); code != http.StatusConflict || len(fake.apps) != 0 {
		t.Fatalf("stalled recheck: %d apps=%v", code, fake.apps)
	}
	// A discovery failure is a pre-pull 409, never a 502 that the control
	// plane would treat as a possibly started pull.
	fake.onList = func(int, *fakeManagedTrueNAS) {}
	fake.stall = false
	if code := send(payload); code != http.StatusOK || len(fake.apps) != 1 {
		t.Fatalf("eligible latest redeploy: %d apps=%v", code, fake.apps)
	}
	if fake.inventory[2].Images[0] != "ghcr.io/eutelic/sample-ingest:latest" {
		t.Fatalf("latest redeploy rewrote the image: %v", fake.inventory[2].Images)
	}
}

func TestManagedInventoryRequiresUnambiguousIDs(t *testing.T) {
	apps := managedInventory([]trueNASAppInfo{
		{ID: "ok", Name: "ok"}, {ID: "id-only"}, {Name: "missing-id"},
		{ID: "runnerhub", Name: "alias"}, {ID: "alias", Name: "runnerhub"},
		{ID: "duplicate"}, {ID: "duplicate"}, {ID: "../invalid"},
	})
	if len(apps) != 2 || apps[0].Name != "ok" || apps[1].Name != "id-only" {
		t.Fatalf("ambiguous management targets: %+v", apps)
	}
}

func TestManagedAppLocksBeforeDiscoveryAndReportsProgress(t *testing.T) {
	fake := testManagedInventory()
	svc := newManagedService(t, fake, t.TempDir())
	if err := svc.setManaged("sample-ingest", true); err != nil {
		t.Fatal(err)
	}
	handler := svc.Handler()
	// Hold the first inventory read. A competing request must be refused
	// before discovery, not wait for its own query and then pull again.
	entered, release := make(chan struct{}), make(chan struct{})
	fake.onList = func(call int, _ *fakeManagedTrueNAS) {
		if call == 1 {
			close(entered)
			<-release
		}
	}
	send := func(path, body string) int {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, signedManagedRequest(t, svc.ManagementKey, "POST", managementPrefix+path, body))
		return out.Code
	}
	done := make(chan int, 1)
	go func() { done <- send("/sample-ingest/redeploy", "") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("redeploy did not query inventory")
	}
	for _, tc := range []struct{ path, body string }{
		{"/sample-ingest/redeploy", ""},
		{"/sample-ingest/redeploy-latest", `{"image":"ghcr.io/acme/demo:latest"}`},
		{"/sample-ingest/enabled", `{"enabled":false}`},
	} {
		if got := send(tc.path, tc.body); got != http.StatusConflict {
			t.Errorf("%s during deployment: %d", tc.path, got)
		}
	}
	if fake.listCalls != 1 {
		t.Errorf("busy app triggered %d discovery calls", fake.listCalls)
	}
	if got := send("/jellyfin/enabled", `{"enabled":true}`); got != 200 {
		t.Errorf("unrelated app blocked: %d", got)
	}
	checkProgress := func(active bool) {
		t.Helper()
		apps, err := svc.managedCatalog(context.Background())
		if err != nil {
			t.Error(err)
		}
		for _, app := range apps {
			if app.Deploying != (active && app.Name == "sample-ingest") {
				t.Errorf("wrong progress for %s: %v", app.Name, app.Deploying)
			}
		}
	}
	checkProgress(true)
	close(release)
	if got := <-done; got != 200 {
		t.Fatalf("initial deploy: %d", got)
	}
	checkProgress(false)
	if got := send("/sample-ingest/enabled", `{"enabled":false}`); got != 200 {
		t.Fatalf("disable: %d", got)
	}
	if got := send("/sample-ingest/redeploy", ""); got != 403 || len(fake.apps) != 1 {
		t.Fatalf("after disable: %d pulls=%v", got, fake.apps)
	}
}

func TestManagedTargetCannotBeCalledByWorkflowToken(t *testing.T) {
	fake := testManagedInventory()
	svc := newManagedService(t, fake, t.TempDir())
	if err := svc.setManaged("sample-ingest", true); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{managementPrefix + "/sample-ingest/redeploy", "/api/v1/deployments/sample-ingest"} {
		req := httptest.NewRequest("POST", path, nil)
		req.Header.Set("Authorization", "Bearer runnerhub-workflow-secret")
		out := httptest.NewRecorder()
		svc.Handler().ServeHTTP(out, req)
		if out.Code != http.StatusUnauthorized || len(fake.apps) != 0 {
			t.Fatalf("workflow authorized for %s: %d", path, out.Code)
		}
	}
}

// A browser reload cancels the request context, but TrueNAS keeps pulling.
// The per-app lock and Deploying flag must stay held until the job ends.
func TestManagedAppRedeployOutlivesCancelledRequest(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{"manual", "/sample-ingest/redeploy", ""},
		{"latest", "/sample-ingest/redeploy-latest", `{"image":"ghcr.io/acme/demo:latest"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := testManagedInventory()
			fake.inventory[2].CustomApp = true
			fake.inventory[2].Images = []string{"ghcr.io/acme/demo:latest"}
			fake.block = make(chan struct{})
			svc := newManagedService(t, fake, t.TempDir())
			if err := svc.setManaged("sample-ingest", true); err != nil {
				t.Fatal(err)
			}
			handler := svc.Handler()
			ctx, cancel := context.WithCancel(context.Background())
			req := signedManagedRequest(t, svc.ManagementKey, "POST", managementPrefix+tc.path, tc.body).WithContext(ctx)
			out := httptest.NewRecorder()
			done := make(chan struct{})
			go func() { handler.ServeHTTP(out, req); close(done) }()
			deadline := time.Now().Add(3 * time.Second)
			for {
				fake.mu.Lock()
				pulling := len(fake.apps) == 1
				fake.mu.Unlock()
				if pulling {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("pull did not start")
				}
				time.Sleep(5 * time.Millisecond)
			}
			cancel() // the admin closes the tab mid-pull
			select {
			case <-done:
				t.Fatal("handler returned before the TrueNAS job finished")
			case <-time.After(200 * time.Millisecond):
			}
			if _, deploying := svc.managedActive.Load("sample-ingest"); !deploying {
				t.Error("Deploying cleared while the pull is still running")
			}
			retry := httptest.NewRecorder()
			handler.ServeHTTP(retry, signedManagedRequest(t, svc.ManagementKey, "POST", managementPrefix+"/sample-ingest/enabled", `{"enabled":false}`))
			if retry.Code != http.StatusConflict {
				t.Errorf("toggle accepted mid-pull: %d", retry.Code)
			}
			close(fake.block)
			<-done
			if _, deploying := svc.managedActive.Load("sample-ingest"); deploying {
				t.Error("Deploying still set after the job ended")
			}
			results, err := svc.recentManagedDeploymentResults()
			if err != nil || results["sample-ingest"] == nil || results["sample-ingest"].Result != "success" {
				t.Errorf("job result not recorded as success: %v %+v", err, results["sample-ingest"])
			}
		})
	}
}

// An enabled app that dropped out of the TrueNAS inventory must still be
// disableable; enabling and redeploying an absent app stay refused.
func TestManagedAppCanBeDisabledAfterLeavingInventory(t *testing.T) {
	fake := testManagedInventory()
	svc := newManagedService(t, fake, t.TempDir())
	if err := svc.setManaged("gone-app", true); err != nil {
		t.Fatal(err)
	}
	handler := svc.Handler()
	send := func(path, body string) int {
		out := httptest.NewRecorder()
		handler.ServeHTTP(out, signedManagedRequest(t, svc.ManagementKey, "POST", managementPrefix+path, body))
		return out.Code
	}
	if got := send("/gone-app/enabled", `{"enabled":true}`); got != http.StatusNotFound {
		t.Errorf("enabling absent app: %d", got)
	}
	if got := send("/gone-app/redeploy", ""); got != http.StatusNotFound {
		t.Errorf("redeploying absent app: %d", got)
	}
	if got := send("/gone-app/enabled", `{"enabled":false}`); got != http.StatusOK {
		t.Fatalf("disabling absent app: %d", got)
	}
	enabled, err := svc.loadManaged()
	if err != nil || enabled["gone-app"] {
		t.Errorf("absent app still enabled: %v %v", enabled, err)
	}
	if got := send("/runnerhub-deployer/enabled", `{"enabled":false}`); got != http.StatusForbidden {
		t.Errorf("protected app disable: %d", got)
	}
}

func TestManagedDetailRedactsTrueNASClientKey(t *testing.T) {
	svc := &Service{ManagementKey: []byte("management-key"), TrueNAS: &TrueNASClient{apiKey: "truenas-client-key"}}
	got := svc.managedDetail("failed management-key and truenas-client-key echoed")
	if strings.Contains(got, "management-key") || strings.Contains(got, "truenas-client-key") {
		t.Fatalf("key leaked: %q", got)
	}
}
