package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

const (
	testLatestDigest  = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	movedLatestDigest = "sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// latestOnlyTrueNAS implements only the APPS_WRITE latest path, so any
// fallback to the pinned FULL_ADMIN path fails the test.
type latestOnlyTrueNAS struct {
	mu          sync.Mutex
	verified    int
	redeploys   []string
	verifyErr   error
	redeployErr error
	pulled      string // digest that :latest resolved to; empty = requested
}

func (f *latestOnlyTrueNAS) RedeployAndWait(context.Context, string) error {
	return errors.New("plain redeploy must not be used for self-redeploy")
}
func (f *latestOnlyTrueNAS) VerifyLatestImageUpdate(context.Context, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.verified++
	return f.verifyErr
}
func (f *latestOnlyTrueNAS) RedeployLatestAndWait(_ context.Context, _ string, image string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.redeploys = append(f.redeploys, image)
	if f.redeployErr != nil {
		return "", f.redeployErr
	}
	if f.pulled != "" {
		return runnerHubControlRepository + "@" + f.pulled, nil
	}
	return image, nil
}

// dualTrueNAS reports a pinned Compose to the latest preflight and supports
// the pinned FULL_ADMIN path, like an install upgraded from pinned mode.
type dualTrueNAS struct {
	latestOnlyTrueNAS
	pinnedImages []string
}

func (f *dualTrueNAS) VerifyImmutableImageUpdate(context.Context, string, string) error { return nil }
func (f *dualTrueNAS) RedeployImageAndWait(_ context.Context, _ string, image string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pinnedImages = append(f.pinnedImages, image)
	return nil
}

func latestService(t *testing.T, m *maintenanceFake, nas TrueNAS) (*Service, func()) {
	t.Helper()
	return modeService(t, m, nas, "")
}

func modeService(t *testing.T, m *maintenanceFake, nas TrueNAS, mode string) (*Service, func()) {
	t.Helper()
	control := httptest.NewServer(http.HandlerFunc(m.serve))
	return &Service{Policy: selfPolicyMode(t, control.URL, mode), TrueNAS: nas,
		MaintenanceToken: "trusted-admin-key",
		AuditPath:        filepath.Join(t.TempDir(), "audits.jsonl")}, control.Close
}

func TestLatestSelfRedeployIsDefaultAndNeedsNoPinning(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{}
	s, stop := latestService(t, m, nas)
	defer stop()
	if rec := requestSelfRedeploy(s.Handler()); rec.Code != 202 {
		t.Fatalf("request %d: %s", rec.Code, rec.Body.String())
	}
	pollSelfResult(t, s, "success")
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if nas.verified != 1 || len(nas.redeploys) != 1 || nas.redeploys[0] != runnerHubControlRepository+"@"+testLatestDigest {
		t.Fatalf("verified=%d redeploys=%v", nas.verified, nas.redeploys)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused || m.resumeCount != 1 {
		t.Fatalf("admission not resumed: paused=%v resumes=%d", m.paused, m.resumeCount)
	}
}

func TestLatestSelfRedeployTrueNASPreflightFailureLeavesAdmissionsOpen(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{verifyErr: errors.New("control service is pinned")}
	s, stop := latestService(t, m, nas)
	defer stop()
	requestSelfRedeploy(s.Handler())
	pollSelfResult(t, s, "failed")
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused {
		t.Fatal("preflight failure paused CI")
	}
}

func TestLatestSelfRedeployAcceptsNewerPulledLatestAndReportsIt(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{pulled: movedLatestDigest}
	s, stop := latestService(t, m, nas)
	defer stop()
	requestSelfRedeploy(s.Handler())
	pollSelfResult(t, s, "success")
	rec, err := s.readSelfStatus("runnerhub")
	if err != nil || !strings.Contains(rec.Detail, movedLatestDigest) {
		t.Fatalf("deployed digest not reported: %+v %v", rec, err)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused || m.resumeCount != 1 {
		t.Fatalf("paused=%v resumes=%d", m.paused, m.resumeCount)
	}
}

func TestSelfRedeployModeValidation(t *testing.T) {
	base := Target{ID: "runnerhub", Repository: "eutelic/runnerhub", App: "runnerhub",
		Image: runnerHubControlLatest, TokenSHA256: strings.Repeat("a", 64)}
	for _, tc := range []struct {
		name string
		mut  func(*Target)
		ok   bool
	}{
		{"default", func(t *Target) { t.SelfRedeploy, t.MaintenanceURL = true, "http://nas:8788" }, true},
		{"pinned", func(t *Target) {
			t.SelfRedeploy, t.MaintenanceURL, t.SelfRedeployMode = true, "http://nas:8788", " Pinned "
		}, true},
		{"unknown", func(t *Target) {
			t.SelfRedeploy, t.MaintenanceURL, t.SelfRedeployMode = true, "http://nas:8788", "digest"
		}, false},
		{"without self redeploy", func(t *Target) { t.SelfRedeployMode = "latest" }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := base
			tc.mut(&target)
			p, err := NewPolicySet(Policy{Targets: []Target{target}})
			if (err == nil) != tc.ok {
				t.Fatalf("err=%v", err)
			}
			if tc.name == "pinned" && p.targets["runnerhub"].SelfRedeployMode != SelfRedeployPinned {
				t.Fatal("pinned mode not normalized")
			}
		})
	}
}

// fakeLatestNAS serves the TrueNAS JSON-RPC calls used by the latest path and
// fails the test on anything that could rewrite Compose or needs FULL_ADMIN.
func fakeLatestNAS(t *testing.T, composeImage, pulledDigest string) (*TrueNASClient, *[]string, func()) {
	t.Helper()
	return fakeLatestNASWith(t, latestNASOpts{compose: composeImage, pulled: pulledDigest})
}

type latestNASOpts struct {
	compose, pulled string
	// roles are reported the TrueNAS 25.10 way, under privilege.roles.
	roles []string
	// asyncJob makes app.pull_images answer at once with a job ID; the pull
	// only lands after core.get_jobs has reported RUNNING once.
	asyncJob   bool
	jobsDenied bool
	// onRead runs before each app.get_instance reply (e.g. to cancel).
	onRead func()
}

func fakeLatestNASWith(t *testing.T, o latestNASOpts) (*TrueNASClient, *[]string, func()) {
	t.Helper()
	composeImage, pulledDigest := o.compose, o.pulled
	if o.roles == nil {
		o.roles = []string{"APPS_READ", "APPS_WRITE"}
	}
	var mu sync.Mutex
	var methods []string
	pulled := false
	jobPolls := 0
	up := websocket.Upgrader{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			var req struct {
				ID     uint64          `json:"id"`
				Method string          `json:"method"`
				Params json.RawMessage `json:"params"`
			}
			if err := conn.ReadJSON(&req); err != nil {
				return
			}
			mu.Lock()
			methods = append(methods, req.Method)
			mu.Unlock()
			var out any
			switch req.Method {
			case "auth.login_ex":
				out = map[string]any{"response_type": "SUCCESS"}
			case "app.get_instance":
				if o.onRead != nil {
					o.onRead()
				}
				details := []any{map[string]any{"service_name": "control", "image": composeImage, "state": "running"},
					map[string]any{"service_name": "agent", "image": "ghcr.io/eutelic/runnerhub-agent:latest", "state": "running"}}
				out = map[string]any{"id": "runnerhub", "name": "runnerhub", "state": "RUNNING", "custom_app": true,
					"config": map[string]any{"services": map[string]any{
						"control": map[string]any{"image": composeImage},
						"agent":   map[string]any{"image": "ghcr.io/eutelic/runnerhub-agent:latest"},
					}},
					"active_workloads": map[string]any{"container_details": details}}
			case "app.pull_images":
				if !strings.Contains(string(req.Params), `"redeploy":true`) {
					t.Errorf("pull_images without redeploy: %s", req.Params)
				}
				if o.asyncJob {
					out = 42
				} else {
					pulled = true
					out = nil
				}
			case "auth.me":
				out = map[string]any{"pw_name": "runnerhub_deployer", "privilege": map[string]any{"roles": o.roles}}
			case "core.get_jobs":
				if o.jobsDenied {
					_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": 13, "message": "Not authorized"}})
					continue
				}
				if strings.Contains(string(req.Params), "-1") {
					out = []any{}
					break
				}
				jobPolls++
				state := "RUNNING"
				if jobPolls > 1 {
					state, pulled = "SUCCESS", true
				}
				out = []any{map[string]any{"id": 42, "state": state}}
			case "app.image.query":
				digest := movedLatestDigest
				if pulled {
					digest = pulledDigest
				}
				out = []any{
					map[string]any{"id": "sha256:old", "repo_tags": []string{}, "repo_digests": []string{runnerHubControlRepository + "@" + testLatestDigest}},
					map[string]any{"id": "sha256:new", "repo_tags": []string{runnerHubControlLatest}, "repo_digests": []string{runnerHubControlRepository + "@" + digest}},
				}
			default:
				t.Errorf("latest path made disallowed TrueNAS call %q", req.Method)
				return
			}
			_ = conn.WriteJSON(map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": out})
		}
	}))
	client, err := NewTrueNASClient(TrueNASConfig{Endpoint: "wss" + strings.TrimPrefix(server.URL, "https"),
		Username: "deployer", APIKey: "secret", InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	return client, &methods, server.Close
}

func TestTrueNASLatestRedeployPullsAndVerifiesDigest(t *testing.T) {
	client, methods, stop := fakeLatestNAS(t, runnerHubControlLatest, testLatestDigest)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := client.VerifyLatestImageUpdate(ctx, "runnerhub"); err != nil {
		t.Fatal(err)
	}
	got, err := client.RedeployLatestAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest)
	if err != nil || got != runnerHubControlRepository+"@"+testLatestDigest {
		t.Fatalf("got=%q err=%v", got, err)
	}
	joined := strings.Join(*methods, ",")
	if !strings.Contains(joined, "app.pull_images") || strings.Contains(joined, "app.update") {
		t.Fatalf("unexpected call sequence %s", joined)
	}
}

func TestTrueNASLatestRedeployReportsNewerPulledDigest(t *testing.T) {
	client, _, stop := fakeLatestNAS(t, runnerHubControlLatest, movedLatestDigest)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := client.RedeployLatestAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest)
	if err != nil || got != runnerHubControlRepository+"@"+movedLatestDigest {
		t.Fatalf("got=%q err=%v", got, err)
	}
}

func TestTrueNASLatestPreflightRejectsPinnedCompose(t *testing.T) {
	client, methods, stop := fakeLatestNAS(t, runnerHubControlRepository+"@"+movedLatestDigest, testLatestDigest)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.VerifyLatestImageUpdate(ctx, "runnerhub")
	if err == nil || !strings.Contains(err.Error(), ":latest") {
		t.Fatalf("expected :latest tracking error, got %v", err)
	}
	if strings.Contains(strings.Join(*methods, ","), "app.pull_images") {
		t.Fatal("preflight pulled images")
	}
}

func pinnedComposeErr() error {
	return fmt.Errorf("%w (%s@%s)", ErrControlImagePinned, runnerHubControlRepository, movedLatestDigest)
}

func TestAutoModeKeepsPinnedPathForUpgradedPinnedInstall(t *testing.T) {
	m := &maintenanceFake{}
	nas := &dualTrueNAS{latestOnlyTrueNAS: latestOnlyTrueNAS{verifyErr: pinnedComposeErr()}}
	s, stop := modeService(t, m, nas, "")
	defer stop()
	requestSelfRedeploy(s.Handler())
	pollSelfResult(t, s, "success")
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if len(nas.pinnedImages) != 1 || len(nas.redeploys) != 0 {
		t.Fatalf("pinned=%v latest=%v", nas.pinnedImages, nas.redeploys)
	}
}

func TestExplicitLatestModeRefusesPinnedComposeBeforePause(t *testing.T) {
	m := &maintenanceFake{}
	nas := &dualTrueNAS{latestOnlyTrueNAS: latestOnlyTrueNAS{verifyErr: pinnedComposeErr()}}
	s, stop := modeService(t, m, nas, SelfRedeployLatest)
	defer stop()
	requestSelfRedeploy(s.Handler())
	pollSelfResult(t, s, "failed")
	m.mu.Lock()
	defer m.mu.Unlock()
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if m.paused || len(nas.pinnedImages) != 0 {
		t.Fatalf("paused=%v pinned=%v", m.paused, nas.pinnedImages)
	}
}

func TestLatestRedeployFailureBeforeActivationResumesAdmissions(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{redeployErr: notActivated(errors.New("connect to TrueNAS: refused"))}
	s, stop := latestService(t, m, nas)
	defer stop()
	requestSelfRedeploy(s.Handler())
	pollSelfResult(t, s, "failed")
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused || m.resumeCount != 1 {
		t.Fatalf("paused=%v resumes=%d", m.paused, m.resumeCount)
	}
}

func TestLatestRedeployFailureAfterActivationKeepsAdmissionsPaused(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{redeployErr: errors.New("pull/redeploy TrueNAS app: job failed")}
	s, stop := latestService(t, m, nas)
	defer stop()
	requestSelfRedeploy(s.Handler())
	pollSelfResult(t, s, "recovery_required")
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.paused || m.resumeCount != 0 {
		t.Fatalf("paused=%v resumes=%d", m.paused, m.resumeCount)
	}
}

func TestTrueNASLatestRedeployTrackingFailureIsNotActivated(t *testing.T) {
	client, methods, stop := fakeLatestNAS(t, runnerHubControlRepository+"@"+movedLatestDigest, testLatestDigest)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := client.RedeployLatestAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest)
	if !errors.Is(err, ErrNotActivated) || !errors.Is(err, ErrControlImagePinned) {
		t.Fatalf("expected not-activated pinned error, got %v", err)
	}
	if strings.Contains(strings.Join(*methods, ","), "app.pull_images") {
		t.Fatal("pulled despite failed tracking check")
	}
}

func TestCheckLatestTrackingIsCaseSensitive(t *testing.T) {
	info := latestRunnerHubApp{ID: "runnerhub", State: "RUNNING", CustomApp: true,
		Config: map[string]any{"services": map[string]any{"control": map[string]any{"image": "ghcr.io/eutelic/runnerhub-control:LATEST"}}}}
	if err := checkLatestTracking("runnerhub", info); err == nil {
		t.Fatal(":LATEST accepted as :latest")
	}
}

func TestBootstrapReinstallKeepsExplicitSelfRedeployMode(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "deployments.json")
	if got := existingSelfRedeployMode(path); got != "" {
		t.Fatalf("missing policy mode=%q", got)
	}
	for _, mode := range []string{"pinned", "latest", ""} {
		data, _ := json.Marshal(Policy{Targets: []Target{{ID: "runnerhub", SelfRedeployMode: mode}}})
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		if got := existingSelfRedeployMode(path); got != mode {
			t.Fatalf("mode %q preserved as %q", mode, got)
		}
	}
}

func TestTrueNASLatestRedeployWaitsForAsyncPullJob(t *testing.T) {
	client, methods, stop := fakeLatestNASWith(t, latestNASOpts{compose: runnerHubControlLatest, pulled: testLatestDigest, asyncJob: true})
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := client.RedeployLatestAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(*methods, ",")
	if strings.Count(joined, "core.get_jobs") < 2 || strings.Index(joined, "app.image.query") < strings.LastIndex(joined, "core.get_jobs") {
		t.Fatalf("verified before the pull job finished: %s", joined)
	}
}

func TestTrueNASLatestPreflightRequiresAppsWriteAndJobVisibility(t *testing.T) {
	for name, o := range map[string]latestNASOpts{
		"apps-read-only": {roles: []string{"APPS_READ"}},
		"jobs-hidden":    {jobsDenied: true},
	} {
		t.Run(name, func(t *testing.T) {
			o.compose, o.pulled = runnerHubControlLatest, testLatestDigest
			client, methods, stop := fakeLatestNASWith(t, o)
			defer stop()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := client.VerifyLatestImageUpdate(ctx, "runnerhub"); err == nil {
				t.Fatal("preflight passed")
			}
			if strings.Contains(strings.Join(*methods, ","), "app.pull_images") {
				t.Fatal("preflight pulled images")
			}
		})
	}
}

func TestLatestTrackingTreatsCommitTagAsPinned(t *testing.T) {
	for _, tag := range []string{"sha-0123456789abcdef0123456789abcdef01234567", "sha-2481de0"} {
		info := latestRunnerHubApp{ID: "runnerhub", State: "RUNNING", CustomApp: true,
			Config: map[string]any{"services": map[string]any{"control": map[string]any{
				"image": runnerHubControlRepository + ":" + tag}}}}
		if err := checkLatestTracking("runnerhub", info); !errors.Is(err, ErrControlImagePinned) {
			t.Fatalf("commit tag %s not routed to pinned fallback: %v", tag, err)
		}
	}
	info := latestRunnerHubApp{ID: "runnerhub", State: "RUNNING", CustomApp: true,
		Config: map[string]any{"services": map[string]any{"control": map[string]any{
			"image": runnerHubControlRepository + ":sha-2481de"}}}}
	if err := checkLatestTracking("runnerhub", info); errors.Is(err, ErrControlImagePinned) {
		t.Fatal("6-character tag treated as a published commit tag")
	}
}

func TestPinnedRedeployFailureBeforeUpdateIsNotActivated(t *testing.T) {
	client, methods, stop := fakeLatestNAS(t, "docker.io/library/other:1", testLatestDigest)
	defer stop()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err := client.RedeployImageAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest)
	if !errors.Is(err, ErrNotActivated) {
		t.Fatalf("expected not-activated failure, got %v", err)
	}
	if strings.Contains(strings.Join(*methods, ","), "app.update") {
		t.Fatal("submitted app.update")
	}
}

func TestWaitAppRunningToleratesDeployingState(t *testing.T) {
	states := []string{"DEPLOYING", "RUNNING"}
	reads := 0
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := waitAppRunning(ctx, func() (string, error) {
		s := states[reads]
		reads++
		return s, nil
	}, func(s string) string { return s })
	if err != nil || got != "RUNNING" || reads != 2 {
		t.Fatalf("got=%q reads=%d err=%v", got, reads, err)
	}
	if _, err := waitAppRunning(ctx, func() (string, error) { return "CRASHED", nil }, func(s string) string { return s }); err == nil {
		t.Fatal("crashed app accepted")
	}
}

func TestSelfRedeployBudgetReservesFullDeployAfterSlowDrainAndChecks(t *testing.T) {
	target := Target{TimeoutSeconds: 120, DrainTimeoutSeconds: 3600}
	// Worst case before the deploy starts: the preflight at its limit and the
	// drain finishing at its deadline, plus a few seconds for pause calls.
	before := selfRedeployCheckTimeout + target.DrainTimeout() + 10*time.Second
	remaining := selfRedeployBudget(target) - before
	if remaining < 2*target.Timeout() {
		t.Fatalf("only %s left for deploy and health; need %s", remaining, 2*target.Timeout())
	}
}

func TestTrueNASLatestRedeployCanceledDuringFinalReadSubmitsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	client, methods, stop := fakeLatestNASWith(t, latestNASOpts{compose: runnerHubControlLatest, pulled: testLatestDigest, onRead: cancel})
	defer stop()
	_, err := client.RedeployLatestAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest)
	if !errors.Is(err, ErrNotActivated) || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected not-activated cancellation, got %v", err)
	}
	if strings.Contains(strings.Join(*methods, ","), "app.pull_images") {
		t.Fatal("pull submitted after cancellation")
	}
}

func TestPinnedRedeployCanceledBeforeUpdateSubmitsNothing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	reads := 0
	client, methods, stop := fakeLatestNASWith(t, latestNASOpts{compose: runnerHubControlLatest, pulled: testLatestDigest,
		onRead: func() {
			reads++
			if reads == 2 { // the recheck right before app.update
				cancel()
			}
		}})
	defer stop()
	err := client.RedeployImageAndWait(ctx, "runnerhub", runnerHubControlRepository+"@"+testLatestDigest)
	if !errors.Is(err, ErrNotActivated) {
		t.Fatalf("expected not-activated cancellation, got %v", err)
	}
	if strings.Contains(strings.Join(*methods, ","), "app.update") {
		t.Fatal("app.update submitted after cancellation")
	}
}

type sequenceDigestResolver struct {
	mu      sync.Mutex
	digests []string
	calls   int
}

func (r *sequenceDigestResolver) Digest(_ context.Context, image string) (string, error) {
	if image != runnerHubControlLatest {
		return "", fmt.Errorf("unexpected image lookup %q", image)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	idx := r.calls
	r.calls++
	if idx >= len(r.digests) {
		idx = len(r.digests) - 1
	}
	return r.digests[idx], nil
}

func TestLatestSelfRedeployWithResolverRefusesBeforePauseOnMismatch(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{}
	s, stop := latestService(t, m, nas)
	defer stop()
	resolver := &sequenceDigestResolver{digests: []string{movedLatestDigest}}
	s.ImageResolver = resolver

	if rec := requestSelfRedeploy(s.Handler()); rec.Code != 202 {
		t.Fatalf("request %d: %s", rec.Code, rec.Body.String())
	}
	pollSelfResult(t, s, "failed")

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused || m.resumeCount != 0 {
		t.Fatalf("preflight mismatch paused CI: paused=%v resumeCount=%d", m.paused, m.resumeCount)
	}
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if len(nas.redeploys) != 0 {
		t.Fatalf("unexpected redeploys: %v", nas.redeploys)
	}
}

func TestLatestSelfRedeployWithResolverAbortsAndResumesAfterDrainIfMoved(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{}
	s, stop := latestService(t, m, nas)
	defer stop()
	resolver := &sequenceDigestResolver{digests: []string{testLatestDigest, movedLatestDigest}}
	s.ImageResolver = resolver

	if rec := requestSelfRedeploy(s.Handler()); rec.Code != 202 {
		t.Fatalf("request %d: %s", rec.Code, rec.Body.String())
	}
	pollSelfResult(t, s, "failed")

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.paused || m.resumeCount != 1 {
		t.Fatalf("expected pause and resume: paused=%v resumeCount=%d", m.paused, m.resumeCount)
	}
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if len(nas.redeploys) != 0 {
		t.Fatalf("unexpected redeploys after :latest moved: %v", nas.redeploys)
	}
}

func TestLatestSelfRedeployWithResolverChecksTwiceAndDeploysWhenUnchanged(t *testing.T) {
	m := &maintenanceFake{}
	nas := &latestOnlyTrueNAS{}
	s, stop := latestService(t, m, nas)
	defer stop()
	resolver := &sequenceDigestResolver{digests: []string{testLatestDigest, testLatestDigest}}
	s.ImageResolver = resolver

	if rec := requestSelfRedeploy(s.Handler()); rec.Code != 202 {
		t.Fatalf("request %d: %s", rec.Code, rec.Body.String())
	}
	pollSelfResult(t, s, "success")

	resolver.mu.Lock()
	calls := resolver.calls
	resolver.mu.Unlock()
	if calls != 2 {
		t.Fatalf("expected 2 digest checks, got %d", calls)
	}
	nas.mu.Lock()
	defer nas.mu.Unlock()
	if len(nas.redeploys) != 1 {
		t.Fatalf("expected 1 redeploy, got %v", nas.redeploys)
	}
}
