package deployer

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const privateDetail = "connect to TrueNAS: dial tcp 10.9.8.7:443: open /run/private/ca.pem"

func checkPublicDetail(t *testing.T, text, reason string) {
	t.Helper()
	if !strings.Contains(text, reason) || strings.Contains(text, "10.9.8.7") || strings.Contains(text, "/run/private") {
		t.Errorf("got %q, want %q", text, reason)
	}
}

func TestManagedErrorHidesInternalErrors(t *testing.T) {
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)
	svc := newManagedService(t, testManagedInventory(), t.TempDir())
	checkPublicDetail(t, svc.managedError(errors.New(privateDetail+" key=private-truenas-key")), "TrueNAS")
	if !strings.Contains(logged.String(), privateDetail) || strings.Contains(logged.String(), "private-truenas-key") {
		t.Fatalf("log: %s", &logged)
	}
	const job = "TrueNAS app.pull_images job 7 did not finish: context deadline exceeded"
	if got := svc.managedError(errors.New(job)); got != job {
		t.Errorf("fixed reason became %q", got)
	}

	// The settings path is a file's child, so the setting cannot be saved.
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0600); err != nil {
		t.Fatal(err)
	}
	svc.ManagedAppsPath = filepath.Join(file, "managed-apps.json")
	out := httptest.NewRecorder()
	svc.Handler().ServeHTTP(out, signedManagedRequest(t, svc.ManagementKey, http.MethodPost, managementPrefix+"/sample-ingest/enabled", `{"enabled":false}`))
	if out.Code != 500 && out.Code != 502 || strings.Contains(out.Body.String(), file) || !strings.Contains(logged.String(), file) {
		t.Fatalf("%d %s, log %s", out.Code, out.Body, &logged)
	}
}

// Records from before the upgrade hold the raw error.
func TestOldDeploymentDetailIsReplaced(t *testing.T) {
	root := t.TempDir()
	svc := newManagedService(t, testManagedInventory(), root)
	if err := svc.appendAudit(deploymentRecord{ID: "old", App: "sample-ingest", Result: "failed", Detail: privateDetail, CompletedAt: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	apps, err := svc.managedCatalog(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	for _, app := range apps {
		if app.Name == "sample-ingest" {
			if app.LastDeployment == nil || app.LastDeployment.Result != "failed" {
				t.Fatalf("result lost: %+v", app)
			}
			checkPublicDetail(t, app.LastDeployment.Detail, "check the app and its job log in TrueNAS")
			return
		}
	}
	t.Fatal("app missing")
}

func TestOldPublishingDetailIsReplacedAndTheHoldStays(t *testing.T) {
	for _, tc := range []struct{ result, detail, reason string }{
		{"failed", "standalone deployer returned HTTP 502: " + privateDetail, "use Redeploy now"},
		{"failed", "standalone deployer returned HTTP 502: raw TrueNAS text", "use Redeploy now"},
		{"deferred", "automatic redeploy not started: " + privateDetail, "tries again"},
		{"skipped-unverified", privateDetail, "check the app in TrueNAS"},
	} {
		manager := &BootstrapManager{Root: t.TempDir()}
		rule := watchSampleIngest(t, manager)
		rule.LastResult, rule.LastDetail = tc.result, tc.detail
		data, err := json.Marshal(autoRulesFile{Rules: []AutoPublishRule{rule}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(manager.autoRulesPath(), data, 0600); err != nil {
			t.Fatal(err)
		}
		rules, err := manager.AutoPublishRules()
		if err != nil {
			t.Fatal(err)
		}
		got := rules[0]
		checkPublicDetail(t, got.LastDetail, tc.reason)
		if strings.Contains(got.LastDetail, "raw TrueNAS") {
			t.Errorf("raw text kept: %q", got.LastDetail)
		}
		if got.LastDetail = ""; got.LastResult != tc.result || got.LastRunID != rule.LastRunID || got.LastAttempt != rule.LastAttempt || !sameAutoMapping(got, rule) {
			t.Errorf("state changed: %+v", got)
		}
	}
}

// Details that this version writes must survive a reload unchanged.
func TestCurrentPublishingDetailIsKept(t *testing.T) {
	errs := []error{errInvalidManagedApp, errors.New("connection lost")}
	for status := 400; status < 600; status++ {
		errs = append(errs, managedStatusError{status: status, detail: privateDetail})
	}
	for _, err := range errs {
		for result, detail := range map[string]string{"failed": PublicManagedFailure(err) + resumeAutoPublish, "deferred": PublicManagedFailure(err)} {
			saved := safeDetail(errors.New(detail))
			if got := publicPublicationDetail(AutoPublishRule{LastResult: result, LastDetail: saved}); got != detail {
				t.Fatalf("%s %q became %q", result, detail, got)
			}
		}
	}
}
