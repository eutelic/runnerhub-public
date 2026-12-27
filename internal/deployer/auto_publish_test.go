package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

const baselineDigest = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
const updatedDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
const otherDigest = "sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"

type fakePublisher struct {
	meta  githubrunner.WorkflowRunMetadata
	found bool
	err   error
}

func (f *fakePublisher) LatestPublicationRun(_ context.Context, scope core.GitHubScope, workflow, branch string) (githubrunner.WorkflowRunMetadata, bool, error) {
	if scope.Owner != "eutelic" || scope.Repository != "sample-ingest" || workflow != "publish-images.yml" || branch != "main" {
		return githubrunner.WorkflowRunMetadata{}, false, nil
	}
	return f.meta, f.found, f.err
}

func autoTestRun(id int64, conclusion string) githubrunner.WorkflowRunMetadata {
	return githubrunner.WorkflowRunMetadata{
		ID: id, Attempt: 1, Status: "completed", Conclusion: conclusion,
		Event: "push", HeadBranch: "main",
		HeadSHA: "0123456789abcdef0123456789abcdef01234567",
		Path:    ".github/workflows/publish-images.yml@main",
	}
}

func newAutoTestManager(t *testing.T) (*BootstrapManager, *fakeManagedTrueNAS, *Service) {
	t.Helper()
	root := t.TempDir()
	fake := testManagedInventory()
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].Images = []string{"ghcr.io/eutelic/sample-ingest:latest"}
			fake.inventory[i].CustomApp = true
		}
	}
	svc := newManagedService(t, fake, t.TempDir())
	if err := svc.setManaged("sample-ingest", true); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(svc.Handler())
	t.Cleanup(server.Close)
	if err := os.MkdirAll(filepath.Join(root, "secrets"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secrets", "truenas-api-key"), svc.ManagementKey, 0600); err != nil {
		t.Fatal(err)
	}
	state, _ := json.Marshal(bootstrapState{DeployerURL: server.URL})
	if err := os.WriteFile(filepath.Join(root, "state.json"), state, 0600); err != nil {
		t.Fatal(err)
	}
	return &BootstrapManager{Root: root, HTTP: server.Client()}, fake, svc
}

func TestAutoPublishRedeploysOnlyNewVerifiedSuccess(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{App: "sample-ingest", Repository: "eutelic/sample-ingest", Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest", Branch: "main", LastRunID: 10, LastAttempt: 1}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	publisher := &fakePublisher{meta: autoTestRun(10, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatalf("historical success redeployed app: %v", fake.apps)
	}
	publisher.meta = autoTestRun(11, "success")
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 1 || fake.apps[0] != "sample-ingest" {
		t.Fatalf("redeploy count=%d apps=%v", len(fake.apps), fake.apps)
	}
	restarted := &BootstrapManager{Root: manager.Root, HTTP: manager.HTTP}
	if err := restarted.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 1 {
		t.Fatal("same publication replayed after restart")
	}
	rules, err := restarted.AutoPublishRules()
	if err != nil || len(rules) != 1 || rules[0].LastRunID != 11 || rules[0].LastResult != "deployed" {
		t.Fatalf("cursor not persisted: %+v %v", rules, err)
	}
	if err := restarted.DisableAutoPublish(rule.App); err != nil {
		t.Fatal(err)
	}
	publisher.meta = autoTestRun(12, "success")
	if err := restarted.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 1 {
		t.Fatal("auto publisher ran after disabling rule")
	}
}

func TestAutoPublishSkipsUnverifiedAndDisabledApp(t *testing.T) {
	manager, fake, service := newAutoTestManager(t)
	rule := AutoPublishRule{App: "sample-ingest", Repository: "eutelic/sample-ingest", Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest", Branch: "main"}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	publisher := &fakePublisher{meta: autoTestRun(20, "failure"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatal("failed publication triggered app redeploy")
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || rules[0].LastResult != "skipped-unverified" {
		t.Fatalf("unverified run should be recorded: %+v %v", rules, err)
	}
	publisher.meta = autoTestRun(21, "success")
	publisher.meta.Event = "pull_request"
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatal("PR workflow triggered app redeploy")
	}
	if err := service.setManaged("sample-ingest", false); err != nil {
		t.Fatal(err)
	}
	publisher.meta = autoTestRun(22, "success")
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatal("app disabled in standalone deployer but auto redeployed")
	}
}

func TestAutoPublishDoesNotRedeployAfterTrueNASImageChange(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest", Branch: "main",
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].Images = []string{"ghcr.io/eutelic/unrelated:latest"}
		}
	}
	publisher := &fakePublisher{meta: autoTestRun(30, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) > 0 {
		t.Fatalf("unrelated image was redeployed: %v", fake.apps)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || rules[0].LastResult != "skipped-image-mismatch" {
		t.Fatalf("want image mismatch status: %+v %v", rules, err)
	}
}

func TestAutoPublisherValidation(t *testing.T) {
	for _, tc := range []AutoPublishRule{
		{App: "runnerhub", Repository: "eutelic/foo", Workflow: "publish-images.yml", Branch: "develop"},
		{App: "sample-ingest", Repository: "../../other", Workflow: "publish-images.yml", Branch: "main"},
		{App: "sample-ingest", Repository: "eutelic/sample-ingest", Workflow: "../publish.yml", Branch: "main"},
	} {
		if err := validateAutoRule(tc); err == nil {
			t.Fatalf("unsafe auto-deployment rule accepted: %+v", tc)
		}
	}
}

func TestAutoPublishResultUpdatesLaterSortedApp(t *testing.T) {
	manager, _, _ := newAutoTestManager(t)
	first := AutoPublishRule{
		App: "alpha-app", Repository: "eutelic/alpha-app",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/alpha-app:latest",
		Branch: "main", LastRunID: 5, LastAttempt: 1,
	}
	later := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	for _, rule := range []AutoPublishRule{later, first} {
		if err := manager.SetAutoPublish(rule); err != nil {
			t.Fatal(err)
		}
	}
	check := func(wantLater string) {
		t.Helper()
		rules, err := manager.AutoPublishRules()
		if err != nil {
			t.Fatal(err)
		}
		if len(rules) != 2 || rules[0].App != "alpha-app" || rules[1].App != "sample-ingest" {
			t.Fatalf("rules must be sorted by app: %+v", rules)
		}
		if rules[0].LastRunID != 5 || rules[0].LastResult != "watching" || rules[0].LastDetail != "" {
			t.Fatalf("unrelated first app was changed: %+v", rules[0])
		}
		if rules[1].LastResult != wantLater {
			t.Fatalf("later app status=%q, want %q: %+v", rules[1].LastResult, wantLater, rules[1])
		}
	}
	for _, tc := range []struct {
		runID  int64
		result string
		cause  error
	}{
		{runID: 11, result: "deployed"},
		{runID: 12, result: "failed", cause: errors.New("simulated redeploy failure")},
	} {
		meta := autoTestRun(tc.runID, "success")
		claimed, err := manager.claimPublication(later, meta, "deploying", "")
		if err != nil || !claimed {
			t.Fatalf("claim later app run %d: claimed=%v err=%v", tc.runID, claimed, err)
		}
		if err := manager.publicationResult(later, meta, tc.result, tc.cause); err != nil {
			t.Fatalf("record later app run %d: %v", tc.runID, err)
		}
		check(tc.result)
		rules, err := manager.AutoPublishRules()
		if err != nil {
			t.Fatal(err)
		}
		if rules[1].LastRunID != tc.runID || rules[1].LastAttempt != 1 {
			t.Fatalf("incorrect publication cursor for later app: %+v", rules[1])
		}
		if tc.cause == nil && rules[1].LastDetail != "" ||
			tc.cause != nil && rules[1].LastDetail == "" {
			t.Fatalf("incorrect success/failure detail: %+v", rules[1])
		}
	}
}

func TestAutoPublishInFlightRunCompletesOnce(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	// The control-plane API intentionally uses a zero cursor when the newest
	// publishing workflow has not completed at the time the checkbox is enabled.
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main",
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	publisher := &fakePublisher{meta: autoTestRun(314, ""), found: true}
	publisher.meta.Status = "in_progress"
	for i := 0; i < 2; i++ {
		if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
			t.Fatal(err)
		}
	}
	if len(fake.apps) != 0 {
		t.Fatalf("in-progress publishing triggered premature redeploy: %v", fake.apps)
	}
	publisher.meta.Status = "completed"
	publisher.meta.Conclusion = "success"
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	restarted := &BootstrapManager{Root: manager.Root, HTTP: manager.HTTP}
	if err := restarted.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 1 {
		t.Fatalf("expected exactly one redeploy after publishing completed, got %v", fake.apps)
	}
	rules, err := restarted.AutoPublishRules()
	if err != nil || len(rules) != 1 || rules[0].LastRunID != 314 ||
		rules[0].LastResult != "deployed" {
		t.Fatalf("invalid persistent publishing cursor: %+v, err=%v", rules, err)
	}
}

func TestAutoPublishInterruptedClaimRequiresManualRecovery(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	if claimed, err := manager.claimPublication(rule, autoTestRun(11, "success"), "deploying", ""); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	publisher := &fakePublisher{meta: autoTestRun(12, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatalf("newer publication ran during an active claim: %v", fake.apps)
	}
	manager.autoMu.Lock()
	file, err := manager.readAutoRulesLocked()
	if err == nil {
		file.Rules[0].UpdatedAt = time.Now().Add(-16 * time.Minute)
		err = manager.saveAutoRulesLocked(file)
	}
	manager.autoMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a control-plane restart after the TrueNAS call has an
	// unknown outcome. An unacknowledged earlier release must block newer
	// releases instead of silently advancing or issuing a duplicate call.
	restarted := &BootstrapManager{Root: manager.Root, HTTP: manager.HTTP}
	if err := restarted.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	rules, err := restarted.AutoPublishRules()
	if err != nil || len(rules) != 1 || rules[0].LastRunID != 11 ||
		rules[0].LastResult != "recovery-required" || rules[0].LastDetail == "" {
		t.Fatalf("missing durable recovery hold: %+v err=%v", rules, err)
	}
	if err := restarted.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatalf("recovery-required should not auto-redeploy: %v", fake.apps)
	}
	hold, err := restarted.AutoPublishHoldFor(rule.App)
	if err != nil || !hold.OK {
		t.Fatalf("hold=%+v err=%v", hold, err)
	}
	if err := restarted.RedeployManagedApp(context.Background(), rule.App); err != nil {
		t.Fatal(err)
	}
	if err := restarted.MarkManualAutoPublishRecovery(context.Background(), rule.App, hold); err != nil {
		t.Fatal(err)
	}
	if err := restarted.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 2 || fake.apps[0] != "sample-ingest" || fake.apps[1] != "sample-ingest" {
		t.Fatalf("expected manual reconciliation then one new release, got %v", fake.apps)
	}
	rules, err = restarted.AutoPublishRules()
	if err != nil || rules[0].LastRunID != 12 || rules[0].LastResult != "deployed" {
		t.Fatalf("new release not persisted after recovery: %+v err=%v", rules, err)
	}
}

func TestAutoPublishFailedClaimBlocksNewReleases(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	meta := autoTestRun(11, "success")
	if claimed, err := manager.claimPublication(rule, meta, "deploying", ""); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if err := manager.publicationResult(rule, meta, "failed", errors.New("TrueNAS unavailable")); err != nil {
		t.Fatal(err)
	}
	publisher := &fakePublisher{meta: autoTestRun(12, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 0 {
		t.Fatalf("later run bypassed failed claim: %v", fake.apps)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || rules[0].LastResult != "failed" || rules[0].LastRunID != 11 {
		t.Fatalf("failed release cursor lost: %+v err=%v", rules, err)
	}
	// This is called by the authenticated manual-redeploy endpoint after a
	// successful TrueNAS response, never as part of an automatic poll.
	hold, err := manager.AutoPublishHoldFor(rule.App)
	if err != nil || !hold.OK {
		t.Fatalf("hold=%+v err=%v", hold, err)
	}
	if err := manager.RedeployManagedApp(context.Background(), rule.App); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkManualAutoPublishRecovery(context.Background(), rule.App, hold); err != nil {
		t.Fatal(err)
	}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 2 {
		t.Fatalf("expected manual recovery and exactly one new publication: %v", fake.apps)
	}
}

func TestManualAutoPublishRecoveryRefusesUnverifiableTrueNASImages(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	meta := autoTestRun(11, "success")
	if claim, err := manager.claimPublication(rule, meta, "deploying", ""); err != nil || !claim {
		t.Fatalf("claim=%t err=%v", claim, err)
	}
	if err := manager.publicationResult(rule, meta, "failed", errors.New("updater interrupted")); err != nil {
		t.Fatal(err)
	}
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].Images = []string{"ghcr.io/eutelic/unrelated:latest"}
		}
	}
	hold, err := manager.AutoPublishHoldFor(rule.App)
	if err != nil || !hold.OK {
		t.Fatalf("hold=%+v err=%v", hold, err)
	}
	if err := manager.MarkManualAutoPublishRecovery(context.Background(), rule.App, hold); err == nil {
		t.Fatal("cleared recovery hold without verifying current TrueNAS image")
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || rules[0].LastResult != "failed" {
		t.Fatalf("invalid automatic recovery after unverifiable app: %+v err=%v", rules, err)
	}
}

func TestAutoPublishLatestModePullsWithoutRegistryOrPinning(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1, LastImageDigest: baselineDigest,
	}
	// Opting in needs no GHCR registry access, and a legacy digest baseline
	// is dropped.
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || len(rules) != 1 || rules[0].LastImageDigest != "" || rules[0].LastResult != "watching" {
		t.Fatalf("latest-mode rule: %+v %v", rules, err)
	}
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 1 || fake.apps[0] != "sample-ingest" {
		t.Fatalf("expected one pull redeploy, got %v", fake.apps)
	}
	// A pull redeploy keeps the app on :latest; a pinned update would have
	// rewritten its image to a digest.
	for _, app := range fake.inventory {
		if app.Name == "sample-ingest" && (len(app.Images) != 1 || app.Images[0] != rule.Image) {
			t.Fatalf("app image changed from :latest: %v", app.Images)
		}
	}
	rules, err = manager.AutoPublishRules()
	if err != nil || rules[0].LastResult != "deployed" || rules[0].LastRunID != 11 {
		t.Fatalf("deployment not recorded: %+v %v", rules, err)
	}
}

func TestAutoPublishSkipsAppPinnedToDigest(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	// A pull of :latest would not change an app pinned to a digest.
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].Images = []string{"ghcr.io/eutelic/sample-ingest@" + baselineDigest}
		}
	}
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || len(fake.apps) != 0 || rules[0].LastResult != "skipped-image-mismatch" {
		t.Fatalf("digest-pinned app must be skipped: rules=%+v apps=%v err=%v", rules, fake.apps, err)
	}
}

func setSampleIngest(fake *fakeManagedTrueNAS, state string, images ...string) {
	for i := range fake.inventory {
		if fake.inventory[i].Name == "sample-ingest" {
			fake.inventory[i].State = state
			fake.inventory[i].Images = images
		}
	}
}

func TestAutoPublishDefersStoppedAppWithoutConsumingRun(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	// TrueNAS reports no workload images for a stopped app.
	setSampleIngest(fake, "STOPPED")
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || len(fake.apps) != 0 || rules[0].LastRunID != 10 || rules[0].LastResult != "watching" {
		t.Fatalf("stopped app consumed the publication: rules=%+v apps=%v err=%v", rules, fake.apps, err)
	}
	setSampleIngest(fake, "RUNNING", rule.Image)
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if len(fake.apps) != 1 {
		t.Fatalf("publication not deployed once the app ran: %v", fake.apps)
	}
}

func TestAutoPublishResavePreservesCursorAndHold(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	// A configuration request that read GitHub before the poll claimed run
	// 11 must not rewind the cursor and deploy run 11 again.
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || len(fake.apps) != 1 || rules[0].LastRunID != 11 || rules[0].LastResult != "deployed" {
		t.Fatalf("re-save replayed or rewound: rules=%+v apps=%v err=%v", rules, fake.apps, err)
	}
	// Holds survive a same-mapping save and block a mapping change.
	meta := autoTestRun(12, "success")
	if claimed, err := manager.claimPublication(rule, meta, "deploying", ""); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if err := manager.publicationResult(rule, meta, "failed", errors.New("TrueNAS unavailable")); err != nil {
		t.Fatal(err)
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	if rules, _ := manager.AutoPublishRules(); rules[0].LastResult != "failed" {
		t.Fatalf("same-mapping save cleared hold: %+v", rules)
	}
	changed := rule
	changed.Workflow = "publish-image.yml"
	if err := manager.SetAutoPublish(changed); err == nil {
		t.Fatal("mapping change accepted while a deployment is unresolved")
	}
	// A claim never succeeds while a hold is recorded.
	if claimed, err := manager.claimPublication(rule, autoTestRun(13, "success"), "deploying", ""); err != nil || claimed {
		t.Fatalf("claimed through a hold: claimed=%v err=%v", claimed, err)
	}
}

func TestManualRecoveryClearsOnlyHoldThatPredatesThePull(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	// The operator starts a manual pull with no hold in place...
	hold, err := manager.AutoPublishHoldFor(rule.App)
	if err != nil || hold.OK {
		t.Fatalf("unexpected hold %+v err=%v", hold, err)
	}
	// ...meanwhile a newer publication fails against the busy app lock.
	meta := autoTestRun(11, "success")
	if claimed, err := manager.claimPublication(rule, meta, "deploying", ""); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	if err := manager.publicationResult(rule, meta, "failed", errors.New("deployment already in progress")); err != nil {
		t.Fatal(err)
	}
	// The earlier manual pull finishing must not clear the newer failure.
	if err := manager.MarkManualAutoPublishRecovery(context.Background(), rule.App, hold); err != nil {
		t.Fatal(err)
	}
	if rules, _ := manager.AutoPublishRules(); rules[0].LastResult != "failed" {
		t.Fatalf("overlapping manual pull cleared a newer hold: %+v", rules)
	}
	// A snapshot of a hold that changes before recovery completes is refused.
	stale, err := manager.AutoPublishHoldFor(rule.App)
	if err != nil || !stale.OK {
		t.Fatalf("hold=%+v err=%v", stale, err)
	}
	if err := manager.publicationResult(rule, meta, "recovery-required", errors.New("changed")); err != nil {
		t.Fatal(err)
	}
	if err := manager.MarkManualAutoPublishRecovery(context.Background(), rule.App, stale); err == nil {
		t.Fatal("recovery cleared a hold that changed during the manual pull")
	}
	_ = fake
}

func TestAutoPublishLegacyDigestBlockedRuleDeploysNextRun(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	// A rule saved by the digest-pinned implementation, left blocked on a
	// digest check; it must not need re-enabling.
	legacy := autoRulesFile{Rules: []AutoPublishRule{{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
		LastImageDigest: baselineDigest, LastResult: "blocked-image-digest", LastDetail: "unauthorized",
	}}}
	manager.autoMu.Lock()
	err := manager.saveAutoRulesLocked(legacy)
	manager.autoMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || len(fake.apps) != 1 || rules[0].LastResult != "deployed" {
		t.Fatalf("legacy blocked rule did not deploy: rules=%+v apps=%v err=%v", rules, fake.apps, err)
	}
}

func TestAutoPublishRequeuesRunRefusedBeforePull(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	// The app stops after the poll read the inventory: the deployer's
	// under-lock recheck refuses, and TrueNAS never pulls.
	fake.listCalls = 0
	// Call 1 is the poll's inventory read; call 2 is the deployer's
	// under-lock recheck.
	fake.onList = func(call int, f *fakeManagedTrueNAS) {
		if call == 2 {
			setSampleIngest(f, "STOPPED")
		}
	}
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); !errors.Is(err, ErrAutoRedeployNotStarted) {
		t.Fatalf("want not-started error, got %v", err)
	}
	rules, err := manager.AutoPublishRules()
	if err != nil || len(fake.apps) != 0 || rules[0].LastRunID != 10 || rules[0].LastResult != "deferred" || rules[0].LastDetail == "" {
		t.Fatalf("refused run must be requeued: rules=%+v apps=%v err=%v", rules, fake.apps, err)
	}
	fake.onList = nil
	setSampleIngest(fake, "RUNNING", rule.Image)
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if rules, _ := manager.AutoPublishRules(); len(fake.apps) != 1 || rules[0].LastResult != "deployed" || rules[0].LastRunID != 11 {
		t.Fatalf("requeued run did not deploy: rules=%+v apps=%v", rules, fake.apps)
	}
}

func TestAutoPublishOldDeployerWithoutLatestActionRequeues(t *testing.T) {
	manager, fake, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	// An older deployer answers 404 for the unknown redeploy-latest action.
	real := manager.HTTP.Transport
	manager.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.HasSuffix(req.URL.Path, "/redeploy-latest") {
			return &http.Response{StatusCode: http.StatusNotFound, Body: io.NopCloser(strings.NewReader("404 page not found")), Request: req}, nil
		}
		return real.RoundTrip(req)
	})
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	err := manager.AutoPublishOnce(context.Background(), publisher)
	if !errors.Is(err, ErrAutoRedeployNotStarted) || !strings.Contains(err.Error(), "redeploy runnerhub-deployer") {
		t.Fatalf("want upgrade hint, got %v", err)
	}
	rules, rerr := manager.AutoPublishRules()
	if rerr != nil || len(fake.apps) != 0 || rules[0].LastRunID != 10 || rules[0].LastResult != "deferred" {
		t.Fatalf("old deployer must not create a hold: %+v %v", rules, rerr)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestAutoPublishResaveKeepsStrandedClaimDeadline(t *testing.T) {
	manager, _, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	if claimed, err := manager.claimPublication(rule, autoTestRun(11, "success"), "deploying", ""); err != nil || !claimed {
		t.Fatalf("claim=%v err=%v", claimed, err)
	}
	manager.autoMu.Lock()
	file, err := manager.readAutoRulesLocked()
	if err == nil {
		file.Rules[0].UpdatedAt = time.Now().Add(-16 * time.Minute)
		err = manager.saveAutoRulesLocked(file)
	}
	manager.autoMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	if held, err := manager.autoPublicationNeedsReview(rule, time.Now().UTC()); err != nil || !held {
		t.Fatalf("held=%v err=%v", held, err)
	}
	if rules, _ := manager.AutoPublishRules(); rules[0].LastResult != "recovery-required" {
		t.Fatalf("re-save extended a stranded claim: %+v", rules)
	}
}

func TestAutoPublishLatestTagIsCaseSensitive(t *testing.T) {
	if !SameLatestImage("ghcr.io/Eutelic/Sample-Ingest:latest", "ghcr.io/eutelic/sample-ingest:latest") {
		t.Fatal("repository path should compare case-insensitively")
	}
	if SameLatestImage("ghcr.io/eutelic/sample-ingest:LATEST", "ghcr.io/eutelic/sample-ingest:latest") {
		t.Fatal(":LATEST is a different tag")
	}
	manager, fake, _ := newAutoTestManager(t)
	upper := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:LATEST",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(upper); err == nil {
		t.Fatal("configured an uppercase :LATEST tag")
	}
	// A legacy rule saved with :LATEST stays readable but never deploys.
	manager.autoMu.Lock()
	err := manager.saveAutoRulesLocked(autoRulesFile{Rules: []AutoPublishRule{upper}})
	manager.autoMu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.AutoPublishRules(); err != nil {
		t.Fatalf("legacy uppercase rule unreadable: %v", err)
	}
	publisher := &fakePublisher{meta: autoTestRun(11, "success"), found: true}
	if err := manager.AutoPublishOnce(context.Background(), publisher); err != nil {
		t.Fatal(err)
	}
	if rules, _ := manager.AutoPublishRules(); len(fake.apps) != 0 || rules[0].LastResult != "skipped-image-mismatch" {
		t.Fatalf("uppercase tag deployed: %+v apps=%v", rules, fake.apps)
	}
}

func TestAutoPublishReleaseRestoresCursorReplacedByClaim(t *testing.T) {
	manager, _, _ := newAutoTestManager(t)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	stale := rule // the poll's snapshot, cursor 10
	// The operator disables and re-enables with a newer baseline (20)
	// between the poll's snapshot and its claim of run 21.
	if err := manager.DisableAutoPublish(rule.App); err != nil {
		t.Fatal(err)
	}
	rebased := rule
	rebased.LastRunID = 20
	if err := manager.SetAutoPublish(rebased); err != nil {
		t.Fatal(err)
	}
	meta := autoTestRun(21, "success")
	claimed, prior, err := manager.claimPublicationPrior(stale, meta, "deploying", "")
	if err != nil || !claimed || prior.RunID != 20 {
		t.Fatalf("claimed=%v prior=%+v err=%v", claimed, prior, err)
	}
	if err := manager.releaseUnstartedClaim(stale, meta, prior, ErrAutoRedeployNotStarted); err != nil {
		t.Fatal(err)
	}
	if rules, _ := manager.AutoPublishRules(); rules[0].LastRunID != 20 || rules[0].LastResult != "deferred" {
		t.Fatalf("release rewound past the newer baseline: %+v", rules)
	}
}

type lookupTokens struct{ err error }

func (l lookupTokens) Token(context.Context, core.GitHubScope) (string, error) {
	return "synthetic-token", l.err
}

type publisherFunc func() (githubrunner.WorkflowRunMetadata, bool, error)

func (f publisherFunc) LatestPublicationRun(context.Context, core.GitHubScope, string, string) (githubrunner.WorkflowRunMetadata, bool, error) {
	return f()
}

func watchSampleIngest(t *testing.T, manager *BootstrapManager) AutoPublishRule {
	t.Helper()
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: "eutelic/sample-ingest",
		Workflow: "publish-images.yml", Image: "ghcr.io/eutelic/sample-ingest:latest",
		Branch: "main", LastRunID: 10, LastAttempt: 1,
	}
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	return rule
}

// The saved waiting text reaches the browser, so it names the kind of failure
// and never the response body, a file path or an address.
func TestAutoPublishWaitingHidesLookupErrors(t *testing.T) {
	status := http.StatusForbidden
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"message":"raw upstream body"}`)
	}))
	defer server.Close()
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	for _, tc := range []struct {
		name, url, want string
		status          int
		tokenErr        error
	}{
		{name: "denied", url: server.URL, status: 403, want: "denied access (HTTP 403)"},
		{name: "throttled", url: server.URL, status: 429, want: "rate limiting RunnerHub (HTTP 429)"},
		{name: "server error", url: server.URL, status: 500, want: "returned HTTP 500"},
		{name: "missing", url: server.URL, status: 404, want: "cannot find publish-images.yml"},
		{name: "token file", url: server.URL, status: 403, want: "GitHub App token",
			tokenErr: &fs.PathError{Op: "open", Path: "/run/private/app.pem", Err: fs.ErrPermission}},
		{name: "network", url: closed.URL, want: "could not be reached"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status = tc.status
			manager, _, _ := newAutoTestManager(t)
			watchSampleIngest(t, manager)
			backend, err := githubrunner.NewHTTPBackendWithBaseURL(nil, lookupTokens{tc.tokenErr}, tc.url)
			if err != nil {
				t.Fatal(err)
			}
			if err := manager.AutoPublishOnce(context.Background(), backend); err == nil {
				t.Fatal("the full error must still reach the server log")
			}
			saved, err := os.ReadFile(manager.autoRulesPath())
			if err != nil {
				t.Fatal(err)
			}
			for _, private := range []string{"raw upstream body", "/run/private", "127.0.0.1", "synthetic-token"} {
				if strings.Contains(string(saved), private) {
					t.Errorf("saved settings leak %q: %s", private, saved)
				}
			}
			rules, err := manager.AutoPublishRules()
			if err != nil || !strings.Contains(rules[0].Waiting, tc.want) || !strings.HasSuffix(rules[0].Waiting, "Checking again automatically.") {
				t.Fatalf("waiting: %+v %v", rules, err)
			}
		})
	}
}

func TestAutoPublishShutdownIsNotAReason(t *testing.T) {
	manager, _, _ := newAutoTestManager(t)
	watchSampleIngest(t, manager)
	ctx, cancel := context.WithCancel(context.Background())
	err := manager.AutoPublishOnce(ctx, publisherFunc(func() (githubrunner.WorkflowRunMetadata, bool, error) {
		cancel()
		return githubrunner.WorkflowRunMetadata{}, false, ctx.Err()
	}))
	rules, readErr := manager.AutoPublishRules()
	if !errors.Is(err, context.Canceled) || readErr != nil || rules[0].Waiting != "" || rules[0].LastResult != "watching" {
		t.Fatalf("shutdown recorded: %+v err=%v read=%v", rules, err, readErr)
	}
}

func TestAutoPublishLongNamesKeepTheAdvice(t *testing.T) {
	long := strings.Repeat("a", 100)
	rule := AutoPublishRule{
		App: "sample-ingest", Repository: long + "/" + long, Workflow: long[:96] + ".yml",
		Image: "ghcr.io/" + long + "/" + long + ":latest", Branch: "main",
	}
	run := autoTestRun(1<<62, "success")
	run.Path = rule.Repository + "/.github/workflows/other.yml@main"
	manager, _, _ := newAutoTestManager(t)
	if err := manager.SetAutoPublish(rule); err != nil {
		t.Fatal(err)
	}
	last := func() AutoPublishRule {
		rules, err := manager.AutoPublishRules()
		if err != nil {
			t.Fatal(err)
		}
		return rules[0]
	}
	poll := func(meta githubrunner.WorkflowRunMetadata, lookupErr error) {
		_ = manager.AutoPublishOnce(context.Background(), publisherFunc(func() (githubrunner.WorkflowRunMetadata, bool, error) {
			return meta, true, lookupErr
		}))
	}
	poll(run, githubrunner.ErrNotFound)
	if got := last().Waiting; !strings.HasSuffix(got, "Checking again automatically.") {
		t.Errorf("missing workflow: %q", got)
	}
	poll(run, nil)
	if got := last().LastDetail; !strings.HasSuffix(got, "Nothing was redeployed.") {
		t.Errorf("unverified: %q", got)
	}
	run = autoTestRun(1<<62+1, "success")
	run.Path = ".github/workflows/" + rule.Workflow
	poll(run, nil)
	if got := last().LastDetail; !strings.HasSuffix(got, "then use Redeploy now.") || !strings.Contains(got, ":latest") {
		t.Errorf("image mismatch: %q", got)
	}
}

// LastDetail reaches the browser; the returned error goes to the server log.
func TestAutoPublishResultHidesDeployerErrors(t *testing.T) {
	const private = "dial tcp 10.9.8.7:8790: open /run/private/ca.pem"
	for _, tc := range []struct {
		name, result, reason string
		status               int
	}{
		{name: "pull failed", status: 502, result: "failed", reason: "TrueNAS did not complete"},
		{name: "connection lost", result: "failed", reason: "did not answer"},
		{name: "refused", status: 409, result: "deferred", reason: "busy"},
		{name: "old deployer", status: 404, result: "deferred", reason: "redeploy runnerhub-deployer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			manager, _, _ := newAutoTestManager(t)
			watchSampleIngest(t, manager)
			real := manager.HTTP.Transport
			manager.HTTP.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if !strings.HasSuffix(req.URL.Path, "/redeploy-latest") {
					return real.RoundTrip(req)
				}
				if tc.status == 0 {
					return nil, errors.New(private)
				}
				return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(private)), Request: req}, nil
			})
			err := manager.AutoPublishOnce(context.Background(), &fakePublisher{meta: autoTestRun(11, "success"), found: true})
			if err == nil || !strings.Contains(err.Error(), private) {
				t.Fatalf("server log lost the full error: %v", err)
			}
			rules, readErr := manager.AutoPublishRules()
			if readErr != nil || rules[0].LastResult != tc.result || !strings.Contains(rules[0].LastDetail, tc.reason) {
				t.Fatalf("rule: %+v %v", rules, readErr)
			}
			for _, secret := range []string{"10.9.8.7", "/run/private", "127.0.0.1"} {
				if strings.Contains(rules[0].LastDetail, secret) {
					t.Errorf("detail leaks %q: %s", secret, rules[0].LastDetail)
				}
			}
			if tc.result == "failed" && !strings.HasSuffix(rules[0].LastDetail, "resume automatic publishing") {
				t.Errorf("advice cut off: %q", rules[0].LastDetail)
			}
		})
	}
}
