package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func writeDeployerSelfStatus(t *testing.T, root, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(root, "data"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "data", "self-redeploy-runnerhub.json"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
}

func TestManualResumeGateFollowsDeployerSelfRedeployState(t *testing.T) {
	t.Run("enabled", func(t *testing.T) { testManualResumeGate(t, true) })
	// An installed redeployer keeps running when the feature is turned off.
	t.Run("turned off", func(t *testing.T) { testManualResumeGate(t, false) })
}

func testManualResumeGate(t *testing.T, enabled bool) {
	st, err := store.OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	root := t.TempDir()
	// A damaged bootstrap state.json must not hide the deployer status.
	if err := os.WriteFile(filepath.Join(root, "state.json"), []byte("{"), 0600); err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Scheduler: scheduler.Scheduler{Store: st},
		DeployerRoot: root,
		Auth: auth.New(auth.Config{APIKeys: map[string]auth.Principal{
			"maintenance-test-key": {Name: "test-admin", Role: auth.RoleAdmin},
			"viewer-test-key":      {Name: "test-viewer", Role: auth.RoleViewer},
		}}),
	}
	if enabled {
		svc.DeployerBootstrap = &deployer.BootstrapManager{Root: root}
	}
	handler := svc.Handler()
	pause := func() string {
		res := maintenanceRequest(handler, http.MethodPost, "/api/v1/maintenance/pause", "")
		if res.Code != 202 {
			t.Fatalf("pause %d: %s", res.Code, res.Body.String())
		}
		var out map[string]any
		_ = json.Unmarshal(res.Body.Bytes(), &out)
		return out["generation"].(string)
	}
	resume := func(body map[string]any) (int, string) {
		data, _ := json.Marshal(body)
		res := maintenanceRequest(handler, http.MethodPost, "/api/v1/maintenance/resume", string(data))
		return res.Code, res.Body.String()
	}
	viewerSnapshot := func() string {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/maintenance", nil)
		req.Header.Set("Authorization", "Bearer viewer-test-key")
		res := httptest.NewRecorder()
		handler.ServeHTTP(res, req)
		if res.Code != 200 {
			t.Fatalf("viewer snapshot %d: %s", res.Code, res.Body.String())
		}
		return res.Body.String()
	}

	for _, tc := range []struct {
		name, status, gate, result string
	}{
		{"in flight", `{"target":"runnerhub","result":"redeploying","detail":"wss://truenas.internal failure"}`, "blocked", "redeploying"},
		{"recovery required", `{"target":"runnerhub","result":"recovery_required","detail":"wss://truenas.internal failure"}`, "verify", "recovery_required"},
		{"unknown result", `{"target":"runnerhub","result":"something_new"}`, "blocked", "something_new"},
		{"unreadable", `{`, "blocked", "unverified"},
	} {
		writeDeployerSelfStatus(t, root, tc.status)
		gen := pause()
		snap := viewerSnapshot()
		if !strings.Contains(snap, `"manualResume":"`+tc.gate+`"`) || !strings.Contains(snap, `"result":"`+tc.result+`"`) {
			t.Fatalf("%s: snapshot gate: %s", tc.name, snap)
		}
		if strings.Contains(snap, "truenas.internal") || strings.Contains(snap, "detail") {
			t.Fatalf("%s: snapshot leaks deployer detail: %s", tc.name, snap)
		}
		if code, body := resume(map[string]any{"generation": gen, "manual": true}); code != 409 || !strings.Contains(body, "self_redeploy_unsettled") {
			t.Fatalf("%s: unforced manual resume: %d %s", tc.name, code, body)
		}
		if code, body := resume(map[string]any{"generation": gen, "manual": true, "force": true}); code != 200 {
			t.Fatalf("%s: forced manual resume: %d %s", tc.name, code, body)
		}
	}

	// The deployer's own resume (no manual flag) is never blocked by its
	// in-flight "resuming" status.
	writeDeployerSelfStatus(t, root, `{"target":"runnerhub","result":"resuming"}`)
	gen := pause()
	if code, body := resume(map[string]any{"generation": gen}); code != 200 {
		t.Fatalf("deployer resume: %d %s", code, body)
	}

	for _, settled := range []string{"success", "failed"} {
		writeDeployerSelfStatus(t, root, `{"target":"runnerhub","result":"`+settled+`"}`)
		gen = pause()
		if !strings.Contains(viewerSnapshot(), `"manualResume":"open"`) {
			t.Fatalf("%s: gate should be open", settled)
		}
		if code, body := resume(map[string]any{"generation": gen, "manual": true}); code != 200 {
			t.Fatalf("%s: manual resume: %d %s", settled, code, body)
		}
	}
}
