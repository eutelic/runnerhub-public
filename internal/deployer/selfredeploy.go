package deployer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type maintenanceSnapshot struct {
	Paused        bool   `json:"paused"`
	Generation    string `json:"generation"`
	ActiveWorkers int    `json:"activeWorkers"`
	Phase         string `json:"phase"`
	// ReadinessSupported is absent, so false, before /readyz existed.
	ReadinessSupported bool `json:"readinessSupported"`
}

// GitHub workflow clients never receive this trusted maintenance credential.
func (s *Service) maintenanceCall(ctx context.Context, t Target, method, path string, payload any) (maintenanceSnapshot, error) {
	if strings.TrimSpace(s.MaintenanceToken) == "" {
		return maintenanceSnapshot{}, errors.New("RunnerHub maintenance credential is not configured")
	}
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return maintenanceSnapshot{}, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, t.MaintenanceURL+path, body)
	if err != nil {
		return maintenanceSnapshot{}, err
	}
	req.Header.Set("Authorization", "Bearer "+s.MaintenanceToken)
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	client := s.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return maintenanceSnapshot{}, fmt.Errorf("contact RunnerHub maintenance control: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return maintenanceSnapshot{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return maintenanceSnapshot{}, fmt.Errorf("RunnerHub maintenance endpoint returned HTTP %d", resp.StatusCode)
	}
	var state maintenanceSnapshot
	if err := json.Unmarshal(raw, &state); err != nil {
		return maintenanceSnapshot{}, fmt.Errorf("decode maintenance state: %w", err)
	}
	return state, nil
}

func (s *Service) selfStatusPath(target string) string {
	return filepath.Join(filepath.Dir(s.AuditPath), "self-redeploy-"+target+".json")
}

func (s *Service) writeSelfStatus(rec deploymentRecord) error {
	if err := s.appendAudit(rec); err != nil {
		return err
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	path := s.selfStatusPath(rec.Target)
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".runnerhub-self-redeploy-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Service) readSelfStatus(target string) (deploymentRecord, error) {
	raw, err := os.ReadFile(s.selfStatusPath(target))
	if err != nil {
		return deploymentRecord{}, err
	}
	var rec deploymentRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return deploymentRecord{}, err
	}
	if rec.Target != target {
		return deploymentRecord{}, errors.New("deployment target does not match stored status")
	}
	return rec, nil
}

func ongoingSelfDeployment(result string) bool {
	switch result {
	case "queued", "pausing", "draining", "redeploying", "verifying", "resuming":
		return true
	default:
		return false
	}
}

func (s *Service) setSelfRunning(id string, running bool) {
	s.selfMu.Lock()
	defer s.selfMu.Unlock()
	if s.selfActive == nil {
		s.selfActive = map[string]bool{}
	}
	if running {
		s.selfActive[id] = true
	} else {
		delete(s.selfActive, id)
	}
}
func (s *Service) isSelfRunning(id string) bool {
	s.selfMu.Lock()
	defer s.selfMu.Unlock()
	return s.selfActive[id]
}

// Capability probe prevents a newer publishing workflow from asking an older
// synchronous deployer to restart RunnerHub before CI has drained.
func (s *Service) handleDeploymentCapabilities(w http.ResponseWriter, r *http.Request) {
	targetID := r.PathValue("target")
	target, ok := s.Policy.Authenticate(targetID, bearerToken(r.Header.Get("Authorization")))
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	ready := target.SelfRedeploy && strings.TrimSpace(s.MaintenanceToken) != ""
	writeJSON(w, 200, map[string]any{"async_self_redeploy": ready, "maintenance_gate": ready})
}

func (s *Service) handleDeploymentStatus(w http.ResponseWriter, r *http.Request) {
	targetID := r.PathValue("target")
	token := bearerToken(r.Header.Get("Authorization"))
	target, ok := s.Policy.Authenticate(targetID, token)
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if !target.SelfRedeploy {
		http.Error(w, "status is available only for RunnerHub self-redeployment", http.StatusNotFound)
		return
	}
	rec, err := s.readSelfStatus(targetID)
	if errors.Is(err, os.ErrNotExist) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "cannot read deployment status", 500)
		return
	}
	if ongoingSelfDeployment(rec.Result) && !s.isSelfRunning(targetID) {
		rec.Result = "recovery_required"
		rec.Detail = "Standalone deployer restarted or lost its active operation; verify TrueNAS and RunnerHub maintenance state before recovery"
	}
	writeJSON(w, 200, rec)
}

// The standalone deployer survives RunnerHub's restart. The requesting CI
// job finishes after the 202 response, so it cannot deadlock the drain.
func (s *Service) runSelfRedeploy(parent context.Context, t Target, rec deploymentRecord, lock *sync.Mutex) {
	defer lock.Unlock()
	defer s.setSelfRunning(t.ID, false)
	ctx, cancel := context.WithTimeout(parent, selfRedeployBudget(t))
	defer cancel()
	record := func(state, detail string) {
		rec.Result = state
		rec.Detail = bounded(detail, 300)
		if !ongoingSelfDeployment(state) {
			rec.CompletedAt = time.Now().UTC()
		}
		// The CI request returns before this goroutine runs, so the log and
		// the status endpoint are the only places a failure is visible.
		log.Printf("self-redeploy %s target=%s sha=%s run=%s state=%s detail=%q",
			rec.ID, rec.Target, rec.SHA, rec.RunID, state, rec.Detail)
		if err := s.writeSelfStatus(rec); err != nil {
			log.Printf("self-redeploy %s: persist status %s: %v", rec.ID, state, err)
		}
	}
	// Check the TrueNAS app and the requested image before pausing new CI
	// work, so a doomed redeploy never strands CI at the end of the drain.
	preflightCtx, preflightCancel := context.WithTimeout(ctx, selfRedeployCheckTimeout)
	pinned, preflightErr := s.selfRedeployPreflight(preflightCtx, t, rec.Image)
	preflightCancel()
	if preflightErr != nil {
		record("failed", "TrueNAS redeploy preflight failed before pausing CI: "+safeDetail(preflightErr))
		return
	}
	record("pausing", "Pausing new RunnerHub CI admissions")
	paused, err := s.maintenanceCall(ctx, t, http.MethodPost, "/api/v1/maintenance/pause", nil)
	if err != nil {
		// A timeout or lost response does not prove that the pause failed.
		// The control plane may have persisted the admission gate already.
		// Never report an ordinary failure that could strand CI admissions.
		record("recovery_required", "Maintenance pause response was ambiguous; inspect the persisted admission state before retrying: "+safeDetail(err))
		return
	}
	if !paused.Paused || paused.Generation == "" {
		record("recovery_required", "Maintenance pause was not confirmed; inspect the control-plane state")
		return
	}
	generation := paused.Generation
	resumeBeforeRedeploy := func(cause error) {
		recoverCtx, recoverCancel := context.WithTimeout(context.WithoutCancel(parent), 15*time.Second)
		defer recoverCancel()
		_, resumeErr := s.maintenanceCall(recoverCtx, t, http.MethodPost, "/api/v1/maintenance/resume",
			map[string]string{"generation": generation})
		if resumeErr != nil {
			record("recovery_required", "Drain failed and could not restore admissions: "+safeDetail(resumeErr))
			return
		}
		record("failed", "Aborted before TrueNAS changed anything; CI admissions resumed: "+safeDetail(cause))
	}
	if !s.drainSelfRedeploy(ctx, t, generation, record, resumeBeforeRedeploy) {
		return
	}
	if !pinned && s.ImageResolver != nil {
		checkCtx, cancelCheck := context.WithTimeout(ctx, selfRedeployCheckTimeout)
		digestErr := s.verifyLatestDigest(checkCtx, rec.Image)
		cancelCheck()
		if digestErr != nil {
			resumeBeforeRedeploy(digestErr)
			return
		}
	}
	record("redeploying", "All workers drained; redeploying RunnerHub via TrueNAS")
	// Bound the app update separately: its deadline must not inherit the
	// four-hour CI drain budget if TrueNAS stops responding.
	deployCtx, stopDeploy := context.WithTimeout(ctx, t.Timeout())
	deployed, err := s.selfRedeployImage(deployCtx, t, rec.Image, pinned)
	stopDeploy()
	if errors.Is(err, ErrNotActivated) {
		resumeBeforeRedeploy(err)
		return
	}
	// Every check of the new control plane shares one t.Timeout(), as reserved
	// by selfRedeployBudget.
	verifyCtx, stopVerify := context.WithTimeout(ctx, t.Timeout())
	defer stopVerify()
	var proof readinessProof
	if err == nil {
		err = s.verifySelfRedeploy(verifyCtx, t, generation, &proof, record)
	}
	if err != nil {
		record("recovery_required", "TrueNAS redeploy or health verification failed; admission remains paused: "+safeDetail(err))
		return
	}
	record("resuming", "RunnerHub is verified; checking maintenance generation before resuming admissions")
	state, err := s.maintenanceCall(ctx, t, http.MethodGet, "/api/v1/maintenance", nil)
	if err == nil && state.ReadinessSupported && !proof.ready {
		// An older container answered until now; the new one must prove itself.
		proof.supported = true
		if err := s.waitForReadiness(verifyCtx, t, generation, &proof); err != nil {
			record("recovery_required", "RunnerHub readiness verification failed; admission remains paused: "+safeDetail(err))
			return
		}
		state, err = s.maintenanceCall(ctx, t, http.MethodGet, "/api/v1/maintenance", nil)
	}
	if err != nil || !state.Paused || state.Generation != generation || state.ActiveWorkers != 0 {
		record("recovery_required", "Post-redeploy maintenance state is unverified; manual review required")
		return
	}
	_, err = s.maintenanceCall(ctx, t, http.MethodPost, "/api/v1/maintenance/resume", map[string]string{"generation": generation})
	if err != nil {
		record("recovery_required", "RunnerHub healthy but admissions could not be resumed: "+safeDetail(err))
		return
	}
	detail := "RunnerHub redeployed, health verified, and new CI admission resumed"
	if deployed != "" && deployed != rec.Image {
		// Latest mode trusts whatever :latest TrueNAS pulled; a newer publish
		// may have moved it after this request.
		detail += "; deployed " + deployed + " instead of requested " + rec.Image
	}
	record("success", detail)
}

// readinessProof is what the control plane has shown since the update.
type readinessProof struct {
	supported bool // Something showed that it serves /readyz. Never cleared.
	ready     bool // /readyz said ready.
}

// verifySelfRedeploy waits for the restarted control plane to be live, then ready.
func (s *Service) verifySelfRedeploy(ctx context.Context, t Target, generation string, proof *readinessProof, record func(string, string)) error {
	record("verifying", "Waiting for the updated RunnerHub to become healthy and ready")
	if t.HealthURL != "" {
		if err := s.waitForHealth(ctx, t.HealthURL); err != nil {
			return err
		}
	}
	return s.waitForReadiness(ctx, t, generation, proof)
}

// waitForReadiness polls until the control plane itself says it is ready. A
// proxy's error, redirect or sign-in page is never taken as an answer.
//
// A control plane older than /readyz passes on its health check alone, but only
// while nothing since the update has shown readiness support: its authenticated
// maintenance answer lacks the capability and /readyz gives its plain 404. One
// answer is not enough, as the old container may still be the one replying.
func (s *Service) waitForReadiness(ctx context.Context, t Target, generation string, proof *readinessProof) error {
	last := "/readyz did not answer; check the control container"
	for {
		state, stateErr := s.maintenanceCall(ctx, t, http.MethodGet, "/api/v1/maintenance", nil)
		known := stateErr == nil && state.Paused && state.Generation == generation
		proof.supported = proof.supported || (stateErr == nil && state.ReadinessSupported)
		answer, err := s.readReadiness(ctx, t.MaintenanceURL+"/readyz")
		proof.supported = proof.supported || (err == nil && answer.fromReadinessEndpoint())
		switch {
		case ctx.Err() != nil: // Keep the last real answer for the error.
		case !known:
			last = "its maintenance state could not be read (a different maintenance generation or none); check the control container log and any proxy"
			if stateErr != nil {
				last = "its maintenance state could not be read (" + safeDetail(stateErr) + "); check the control container log and any proxy"
			}
		case err != nil:
		case answer.ready():
			proof.ready = true
			return nil
		case answer.fromReadinessEndpoint():
			last = "/readyz reports " + answer.status + "; see the readiness line in the control container log"
		case answer.plain404 && !proof.supported:
			log.Printf("self-redeploy: the control plane predates /readyz; relying on its health check")
			return nil
		case answer.plain404:
			last = "/readyz returned HTTP 404 after RunnerHub showed that it supports readiness"
		default:
			last = fmt.Sprintf("/readyz returned HTTP %d that is not from RunnerHub; let a proxy pass /readyz without sign-in or redirects", answer.code)
		}
		if !sleepContext(ctx, 2*time.Second) {
			return errors.New("RunnerHub is live but not confirmed ready: " + last)
		}
	}
}

type readinessAnswer struct {
	code     int
	status   string // Empty when the body is not a readiness answer.
	plain404 bool   // What a RunnerHub without /readyz answers.
}

func (a readinessAnswer) ready() bool {
	return a.code == http.StatusOK && a.status == "ready"
}

func (a readinessAnswer) fromReadinessEndpoint() bool {
	return a.ready() || (a.code == http.StatusServiceUnavailable && (a.status == "starting" || a.status == "unready"))
}

func (s *Service) readReadiness(ctx context.Context, readyURL string) (readinessAnswer, error) {
	client := http.Client{Timeout: 5 * time.Second}
	if s.HTTPClient != nil {
		client = *s.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
	if err != nil {
		return readinessAnswer{}, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return readinessAnswer{}, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return readinessAnswer{}, err
	}
	var body struct {
		Status string `json:"status"`
	}
	if json.Unmarshal(raw, &body) != nil {
		body.Status = ""
	}
	return readinessAnswer{code: resp.StatusCode, status: body.Status,
		// Go's own 404 with the header RunnerHub sets on every response. A
		// proxy written in Go answers with the same text but not the header.
		plain404: resp.StatusCode == http.StatusNotFound && strings.TrimSpace(string(raw)) == "404 page not found" &&
			resp.Header.Get("X-Frame-Options") == "DENY"}, nil
}

// sleepContext reports false when ctx ended first.
func sleepContext(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (s *Service) drainSelfRedeploy(ctx context.Context, t Target, generation string, record func(string, string), resumeBeforeRedeploy func(error)) bool {
	drainCtx, drainCancel := context.WithTimeout(ctx, t.DrainTimeout())
	defer drainCancel()
	lastCount := -1
	for {
		state, checkErr := s.maintenanceCall(drainCtx, t, http.MethodGet, "/api/v1/maintenance", nil)
		if checkErr != nil {
			resumeBeforeRedeploy(checkErr)
			return false
		}
		if !state.Paused || state.Generation != generation {
			record("recovery_required", "Maintenance generation changed during drain; refusing redeploy")
			return false
		}
		if state.ActiveWorkers < 0 {
			record("recovery_required", "Invalid negative active worker count")
			return false
		}
		if state.ActiveWorkers != lastCount {
			record("draining", fmt.Sprintf("Waiting for %d active workers to finish and clean up", state.ActiveWorkers))
			lastCount = state.ActiveWorkers
		}
		if state.ActiveWorkers == 0 && state.Phase == "ready_to_redeploy" {
			break
		}
		select {
		case <-drainCtx.Done():
			resumeBeforeRedeploy(drainCtx.Err())
			return false
		case <-time.After(3 * time.Second):
		}
	}
	if ctx.Err() != nil {
		resumeBeforeRedeploy(ctx.Err())
		return false
	}
	return true
}

// selfRedeployPreflight decides the update method for this run and proves it
// can work before CI is paused. It reports whether the pinned path is used.
func (s *Service) selfRedeployPreflight(ctx context.Context, t Target, image string) (bool, error) {
	pinnedPreflight := func() (bool, error) {
		verifier, ok := s.TrueNAS.(TrueNASImagePreflight)
		if !ok {
			return true, errors.New("TrueNAS client has no immutable-update capability preflight")
		}
		return true, verifier.VerifyImmutableImageUpdate(ctx, t.App, image)
	}
	if t.SelfRedeployMode == SelfRedeployPinned {
		return pinnedPreflight()
	}
	verifier, ok := s.TrueNAS.(TrueNASLatestRedeployer)
	if !ok {
		if t.SelfRedeployMode == "" {
			return pinnedPreflight()
		}
		return false, errors.New("TrueNAS client does not support latest-tag RunnerHub redeploys")
	}
	err := verifier.VerifyLatestImageUpdate(ctx, t.App)
	if t.SelfRedeployMode == "" && errors.Is(err, ErrControlImagePinned) {
		// A previous pinned deploy left Compose on @sha256; keep using the
		// pinned path rather than silently breaking an upgraded install.
		return pinnedPreflight()
	}
	if err != nil {
		return false, err
	}
	if err := s.verifyLatestDigest(ctx, image); err != nil {
		return false, err
	}
	return false, nil
}

func (s *Service) verifyLatestDigest(ctx context.Context, image string) error {
	if s.ImageResolver == nil {
		return nil
	}
	expected, err := validLatestControlImage(image)
	if err != nil {
		return err
	}
	resolved, err := s.ImageResolver.Digest(ctx, runnerHubControlLatest)
	if err != nil {
		return fmt.Errorf("verify GHCR %s digest: %w", runnerHubControlLatest, err)
	}
	if resolved != expected {
		return fmt.Errorf("GHCR %s resolved to %s, expected %s", runnerHubControlLatest, resolved, expected)
	}
	return nil
}

// selfRedeployImage returns the control image reference that ended up running.
func (s *Service) selfRedeployImage(ctx context.Context, t Target, image string, pinned bool) (string, error) {
	if pinned {
		redeployer, ok := s.TrueNAS.(TrueNASImageRedeployer)
		if !ok {
			return "", notActivated(errors.New("TrueNAS client does not support immutable RunnerHub image updates"))
		}
		return image, redeployer.RedeployImageAndWait(ctx, t.App, image)
	}
	redeployer, ok := s.TrueNAS.(TrueNASLatestRedeployer)
	if !ok {
		return "", notActivated(errors.New("TrueNAS client does not support latest-tag RunnerHub redeploys"))
	}
	return redeployer.RedeployLatestAndWait(ctx, t.App, image)
}

// selfRedeployCheckTimeout bounds the pre-deploy preflight check.
const selfRedeployCheckTimeout = 20 * time.Second

// selfRedeployBudget is the whole operation's deadline. It reserves the drain,
// the preflight, the pause/resume calls, and a full t.Timeout() each for the
// TrueNAS deploy and the health wait, so a slow drain or check can never cut
// the deploy short.
func selfRedeployBudget(t Target) time.Duration {
	return t.DrainTimeout() + 2*selfRedeployCheckTimeout + 2*t.Timeout() + 30*time.Second
}
