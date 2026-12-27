package deployer

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/publicerr"
)

const (
	managementPrefix          = "/api/v1/managed-apps"
	managementTimestampHeader = "X-RunnerHub-Management-Timestamp"
	managementSignatureHeader = "X-RunnerHub-Management-Signature"
	managementNonceHeader     = "X-RunnerHub-Management-Nonce"
)

var managedDetailRedactions = []*regexp.Regexp{
	regexp.MustCompile(`(?i)(authorization\s*:\s*(?:bearer|token|basic)\s+)\S+`),
	regexp.MustCompile(`(?i)(bearer\s+)[A-Za-z0-9._~+/=-]+`),
	regexp.MustCompile(`(?i)\b(?:gh[pousr]_[A-Za-z0-9_]{20,}|github_pat_[A-Za-z0-9_]{20,})\b`),
	regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:token|secret|password|api[_-]?key|jit[_-]?config|private[_-]?key))(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;&]+)`),
	regexp.MustCompile(`\b[A-Za-z0-9_-]{20,}\.[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\b`),
}

func safeManagedDeploymentDetail(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	for i, pattern := range managedDetailRedactions {
		if i == 3 {
			value = pattern.ReplaceAllString(value, "$1$2[REDACTED]")
		} else if i == 0 || i == 1 {
			value = pattern.ReplaceAllString(value, "$1[REDACTED]")
		} else {
			value = pattern.ReplaceAllString(value, "[REDACTED]")
		}
	}
	return bounded(value, 256)
}

type ManagedDeploymentStatus struct {
	Result      string    `json:"result"`
	CompletedAt time.Time `json:"completedAt"`
	Detail      string    `json:"detail,omitempty"`
}

type ManagedApp struct {
	Deploying      bool                     `json:"deploying,omitempty"`
	Name           string                   `json:"name"`
	State          string                   `json:"state"`
	Enabled        bool                     `json:"enabled"`
	Protected      bool                     `json:"protected"`
	CustomApp      bool                     `json:"customApp"`
	Images         []string                 `json:"images"`
	LastDeployment *ManagedDeploymentStatus `json:"lastDeployment,omitempty"`
}

type managedSettings struct {
	Enabled []string `json:"enabled"`
}

type trueNASAppCatalog interface {
	ListApps(context.Context) ([]TrueNASApp, error)
}

// SignManagementRequest authenticates control-plane requests to the standalone
// deployer. The TrueNAS API key stays on the two trusted services and is never
// placed in an HTTP header. Workflow deployment tokens cannot sign requests.
func SignManagementRequest(req *http.Request, key []byte, body []byte) {
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	// A unique authenticated nonce makes captured requests non-replayable inside
	// the allowed clock-skew window. Both services require this v2 signature.
	nonce := rand.Text()
	req.Header.Set(managementTimestampHeader, timestamp)
	req.Header.Set(managementNonceHeader, nonce)
	req.Header.Set(managementSignatureHeader, managementSignature(key, req.Method, req.URL.EscapedPath(), timestamp, nonce, body))
}

func managementSignature(key []byte, method, path, timestamp, nonce string, body []byte) string {
	digest := sha256.Sum256(body)
	mac := hmac.New(sha256.New, key)
	_, _ = fmt.Fprintf(mac, "runnerhub-managed-apps-v2\n%s\n%s\n%s\n%s\n%x", method, path, timestamp, nonce, digest)
	return hex.EncodeToString(mac.Sum(nil))
}

func (s *Service) authenticatedManagementBody(w http.ResponseWriter, r *http.Request) ([]byte, bool) {
	if len(s.ManagementKey) == 0 || s.ManagedAppsPath == "" {
		http.Error(w, "management disabled", http.StatusServiceUnavailable)
		return nil, false
	}
	timestamp := r.Header.Get(managementTimestampHeader)
	unix, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil || unix < time.Now().Unix()-60 || unix > time.Now().Unix()+60 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	nonce := r.Header.Get(managementNonceHeader)
	if len(nonce) < 16 || len(nonce) > 128 {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	provided, err := hex.DecodeString(r.Header.Get(managementSignatureHeader))
	if err != nil || len(provided) != sha256.Size {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 4097))
	if err != nil || len(body) > 4096 {
		http.Error(w, "invalid request body", http.StatusBadRequest)
		return nil, false
	}
	expected, _ := hex.DecodeString(managementSignature(s.ManagementKey, r.Method, r.URL.EscapedPath(), timestamp, nonce, body))
	if !hmac.Equal(provided, expected) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	// Reject replayed requests even when the HMAC and timestamp are valid.
	// Keep bounded, short-lived nonce state in memory; a service restart
	// clears it but never creates a reusable token or credential.
	s.managementNonceMu.Lock()
	defer s.managementNonceMu.Unlock()
	if s.managementNonces == nil {
		s.managementNonces = make(map[string]int64)
	}
	if _, exists := s.managementNonces[nonce]; exists {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return nil, false
	}
	for k, expiration := range s.managementNonces {
		if expiration < time.Now().Unix() {
			delete(s.managementNonces, k)
		}
	}
	if len(s.managementNonces) >= 4096 {
		http.Error(w, "management request capacity exceeded", http.StatusServiceUnavailable)
		return nil, false
	}
	s.managementNonces[nonce] = unix + 60
	return body, true
}

// The TrueNAS RPC message is free-form and may echo request arguments.
// Preserve the operation and code, never the raw message or service key.
func (s *Service) managedDetail(detail string) string {
	if len(s.ManagementKey) != 0 {
		detail = strings.ReplaceAll(detail, string(s.ManagementKey), "[REDACTED]")
	}
	// The TrueNAS client's API key only equals the management key when both
	// come from the same bootstrap file, so redact it independently.
	if client, ok := s.TrueNAS.(*TrueNASClient); ok && client != nil && client.apiKey != "" {
		detail = strings.ReplaceAll(detail, client.apiKey, "[REDACTED]")
	}
	return safeManagedDeploymentDetail(detail)
}

func (s *Service) managedError(err error) string {
	var rpc *trueNASMethodError
	if errors.As(err, &rpc) {
		return fmt.Sprintf("TrueNAS %s failed (code %d); check the TrueNAS job log and app permissions", rpc.method, rpc.code)
	}
	publicerr.LogText("deployer", s.managedDetail(err.Error()))
	return publicDeploymentDetail(deployerReasons.Replace(publicerr.Describe(err)))
}

// deployerReasons rewords reasons for the deployer, which has its own log.
var deployerReasons = strings.NewReplacer(
	publicerr.Generic, "the deployer could not complete the request to TrueNAS; see the runnerhub-deployer log",
	publicerr.Network, "the deployer could not reach TrueNAS; check that TrueNAS is running, and its address and certificate, then see the runnerhub-deployer log",
	publicerr.File, "the deployer could not use its data folder; check the folder's permissions, then see the runnerhub-deployer log",
)

// publicDeploymentDetail replaces a detail that names an address or a path. The
// audit log of an older deployer still has some.
func publicDeploymentDetail(detail string) string {
	if publicerr.Reveals(detail) {
		return "TrueNAS did not complete this redeploy; check the app and its job log in TrueNAS"
	}
	return detail
}

func (s *Service) loadManaged() (map[string]bool, error) {
	s.managedMu.Lock()
	defer s.managedMu.Unlock()
	result := make(map[string]bool)
	data, err := os.ReadFile(s.ManagedAppsPath)
	if errors.Is(err, os.ErrNotExist) {
		return result, nil
	}
	if err != nil {
		return nil, err
	}
	var settings managedSettings
	if err := json.Unmarshal(data, &settings); err != nil {
		return nil, fmt.Errorf("invalid managed app settings: %w", err)
	}
	for _, name := range settings.Enabled {
		if !appNamePattern.MatchString(name) {
			return nil, errors.New("invalid app name in managed settings")
		}
		result[name] = true
	}
	return result, nil
}

func (s *Service) setManaged(name string, enabled bool) error {
	s.managedMu.Lock()
	defer s.managedMu.Unlock()
	current := managedSettings{}
	data, err := os.ReadFile(s.ManagedAppsPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(data) != 0 {
		if err := json.Unmarshal(data, &current); err != nil {
			return fmt.Errorf("invalid managed app settings: %w", err)
		}
	}
	known := make(map[string]bool, len(current.Enabled))
	for _, app := range current.Enabled {
		if !appNamePattern.MatchString(app) {
			return errors.New("invalid app name in managed settings")
		}
		known[app] = true
	}
	if enabled {
		known[name] = true
	} else {
		delete(known, name)
	}
	current.Enabled = current.Enabled[:0]
	for app := range known {
		current.Enabled = append(current.Enabled, app)
	}
	sort.Strings(current.Enabled)
	encoded, err := json.MarshalIndent(current, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.ManagedAppsPath), 0700); err != nil {
		return err
	}
	return writePrivateFile(s.ManagedAppsPath, append(encoded, '\n'))
}

func (s *Service) protectedApp(name string) bool {
	// The control plane must use the quiesced self-redeployment path, never
	// a direct app pull/redeploy that could interrupt running CI jobs.
	// This remains protected even when no workflow target is configured.
	if name == defaultDeployerApp || name == "runnerhub" || name == "runnerhub-control" {
		return true
	}
	if s.Policy != nil {
		for _, target := range s.Policy.targets {
			if target.App == name {
				return true // Existing workflow deployment targets keep their own authentication and lifecycle.
			}
		}
	}
	return false
}

// recentManagedDeploymentResults reconstructs the latest durable manual or
// automatic deployment outcome from the standalone deployer's audited JSONL.
// Read at most the last 2 MiB, never the full unbounded history, and ignore
// an incomplete first line when starting in the middle of the file. This is
// a recent history view; the audit log remains the source of full history.
func (s *Service) recentManagedDeploymentResults() (map[string]*ManagedDeploymentStatus, error) {
	results := map[string]*ManagedDeploymentStatus{}
	if strings.TrimSpace(s.AuditPath) == "" {
		return results, nil
	}
	s.auditMu.Lock()
	defer s.auditMu.Unlock()
	data, err := readDeploymentAuditTail(s.AuditPath)
	if err != nil {
		return nil, err
	}
	for _, raw := range bytes.Split(data, []byte{'\n'}) {
		if len(raw) == 0 {
			continue
		}
		var record deploymentRecord
		if json.Unmarshal(raw, &record) != nil || !appNamePattern.MatchString(record.App) ||
			record.CompletedAt.IsZero() || (record.Result != "success" && record.Result != "failed") {
			continue
		}
		results[record.App] = &ManagedDeploymentStatus{
			Result: record.Result, CompletedAt: record.CompletedAt, Detail: publicDeploymentDetail(s.managedDetail(record.Detail)),
		}
	}
	return results, nil
}

func readDeploymentAuditTail(path string) ([]byte, error) {
	file, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer file.Close()
	stat, err := file.Stat()
	if err != nil {
		return nil, err
	}
	const maxRead = int64(2 << 20)
	offset := stat.Size() - maxRead
	if offset < 0 {
		offset = 0
	}
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	data, err := io.ReadAll(io.LimitReader(file, maxRead))
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if firstEnd := bytes.IndexByte(data, '\n'); firstEnd >= 0 {
			data = data[firstEnd+1:]
		} else {
			return nil, nil
		}
	}
	return data, nil
}

func (s *Service) managedCatalog(ctx context.Context) ([]ManagedApp, error) {
	catalog, ok := s.TrueNAS.(trueNASAppCatalog)
	if !ok {
		return nil, errors.New("TrueNAS app discovery is unavailable")
	}
	apps, err := catalog.ListApps(ctx)
	if err != nil {
		return nil, err
	}
	enabled, err := s.loadManaged()
	if err != nil {
		return nil, err
	}
	lastDeployments, err := s.recentManagedDeploymentResults()
	if err != nil {
		return nil, fmt.Errorf("read deployment status: %w", err)
	}
	result := make([]ManagedApp, 0, len(apps))
	for _, app := range apps {
		if !appNamePattern.MatchString(app.Name) {
			continue
		}
		_, deploying := s.managedActive.Load(app.Name)
		result = append(result, ManagedApp{
			Deploying:      deploying,
			Name:           app.Name,
			State:          app.State,
			Enabled:        enabled[app.Name],
			Protected:      s.protectedApp(app.Name),
			CustomApp:      app.CustomApp,
			Images:         app.Images,
			LastDeployment: lastDeployments[app.Name],
		})
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Name < result[j].Name })
	return result, nil
}

func (s *Service) listManagedApps(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if _, ok := s.authenticatedManagementBody(w, r); !ok {
		return
	}
	apps, err := s.managedCatalog(r.Context())
	if err != nil {
		http.Error(w, "discover TrueNAS apps: "+s.managedError(err), http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"apps": apps})
}

func (s *Service) manageApp(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	body, ok := s.authenticatedManagementBody(w, r)
	if !ok {
		return
	}
	remainder := strings.TrimPrefix(r.URL.Path, managementPrefix+"/")
	parts := strings.Split(remainder, "/")
	if len(parts) != 2 || !appNamePattern.MatchString(parts[0]) || len(parts[0]) > 40 {
		http.NotFound(w, r)
		return
	}
	app, action := parts[0], parts[1]
	if s.protectedApp(app) {
		http.Error(w, "app is managed by the workflow deployer or is the deployer itself", http.StatusForbidden)
		return
	}
	switch action {
	case "enabled", "redeploy", "redeploy-latest", "redeploy-pinned":
	default:
		http.NotFound(w, r)
		return
	}
	// Serialize the enable bit with admission, including the inventory read.
	// Otherwise an old snapshot can authorize a pull after a successful
	// disable, or queue a second pull behind an already running one.
	lock := s.appLock(app)
	if !lock.TryLock() {
		http.Error(w, "app is busy; refresh its status before retrying", http.StatusConflict)
		return
	}
	defer lock.Unlock()
	if action != "enabled" {
		s.managedActive.Store(app, struct{}{})
		defer s.managedActive.Delete(app)
	}
	ctx, cancel := context.WithTimeout(r.Context(), latestCatalogTimeout)
	apps, err := s.managedCatalog(ctx)
	cancel()
	if err != nil {
		status := http.StatusBadGateway
		if action == "redeploy-latest" {
			// No pull started, so a later poll can retry this publication.
			status = http.StatusConflict
		}
		http.Error(w, "discover TrueNAS apps: "+s.managedError(err), status)
		return
	}
	if action == "redeploy-latest" {
		s.redeployLatest(w, r, app, body, apps)
		return
	}
	s.applyManagedAction(w, r, app, action, body, apps)
}

func (s *Service) applyManagedAction(w http.ResponseWriter, r *http.Request, app, action string, body []byte, apps []ManagedApp) {
	exists, enabled := false, false
	for _, item := range apps {
		if item.Name == app {
			exists, enabled = true, item.Enabled
			break
		}
	}
	// An app can drop out of the inventory while still enabled. Disabling must
	// always work for such an ID so a later app reusing it does not inherit
	// redeploy access; every other action needs the app to exist.
	if !exists && !(action == "enabled" && disablesApp(body)) {
		http.Error(w, "TrueNAS app not found", http.StatusNotFound)
		return
	}
	switch action {
	case "enabled":
		var input struct {
			Enabled *bool `json:"enabled"`
		}
		if err := json.Unmarshal(body, &input); err != nil || input.Enabled == nil {
			http.Error(w, "enabled boolean required", http.StatusBadRequest)
			return
		}
		if err := s.setManaged(app, *input.Enabled); err != nil {
			http.Error(w, "save app setting: "+s.managedError(err), http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": app, "enabled": *input.Enabled})
	case "redeploy-pinned":
		if !enabled {
			http.Error(w, "redeployment is not enabled for this app", http.StatusForbidden)
			return
		}
		var input struct {
			Image          string `json:"image"`
			PreviousDigest string `json:"previousDigest"`
			TargetDigest   string `json:"targetDigest"`
		}
		if err := json.Unmarshal(body, &input); err != nil || !ValidImageDigest(input.PreviousDigest) ||
			!ValidImageDigest(input.TargetDigest) || input.PreviousDigest == input.TargetDigest ||
			!strings.HasPrefix(strings.ToLower(input.Image), "ghcr.io/") {
			http.Error(w, "exact GHCR image and distinct verified SHA-256 digests required", http.StatusBadRequest)
			return
		}
		// The signed request cannot redirect a managed deployment to an
		// arbitrary image: that image must already be this app's image
		// or its previous verified immutable reference.
		base := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(input.Image)), ":latest")
		if !strings.HasSuffix(strings.ToLower(input.Image), ":latest") ||
			!ImageMatchesPublicationRepository(input.Image, strings.TrimPrefix(base, "ghcr.io/")) {
			http.Error(w, "invalid pinned publishing repository/image", http.StatusBadRequest)
			return
		}
		expectedPrevious := base + "@" + input.PreviousDigest
		imageAuthorized := false
		for _, item := range apps {
			if item.Name != app {
				continue
			}
			for _, installed := range item.Images {
				if strings.EqualFold(installed, input.Image) || strings.EqualFold(installed, expectedPrevious) {
					imageAuthorized = true
				}
			}
		}
		if !imageAuthorized {
			http.Error(w, "TrueNAS app image does not match the verified previous release", http.StatusConflict)
			return
		}
		pinned, ok := s.TrueNAS.(PinnedAppRedeployer)
		if !ok {
			http.Error(w, "pinned TrueNAS app updates unavailable on this deployment", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := detachedPullContext(r)
		defer cancel()
		record := deploymentRecord{ID: deploymentID(), Target: app, App: app, RequestedAt: time.Now().UTC(), Result: "failed"}
		err := pinned.RedeployPinnedAndWait(ctx, app, input.Image, input.PreviousDigest, input.TargetDigest)
		record.CompletedAt = time.Now().UTC()
		if err == nil {
			record.Result = "success"
		} else {
			record.Detail = s.managedError(err)
		}
		if auditErr := s.appendAudit(record); auditErr != nil {
			http.Error(w, "pinned deployment result is uncertain: audit persistence failed", http.StatusInternalServerError)
			return
		}
		if err != nil {
			http.Error(w, "pinned TrueNAS deployment failed: "+record.Detail, http.StatusBadGateway)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"name": app, "state": "deployed", "digest": input.TargetDigest})
	case "redeploy":
		s.redeployManual(w, r, app, body, enabled)
	default:
		http.NotFound(w, r)
	}
}

// disablesApp reports whether body is an {"enabled": false} request.
func disablesApp(body []byte) bool {
	var input struct {
		Enabled *bool `json:"enabled"`
	}
	return json.Unmarshal(body, &input) == nil && input.Enabled != nil && !*input.Enabled
}

// latestCatalogTimeout bounds inventory reads while holding the app lock.
var latestCatalogTimeout = 30 * time.Second

// SameLatestImage reports whether two references name the same repository's
// :latest tag. Registry hosts and repository paths compare case-insensitively
// (GHCR stores them lowercase), but tags are case-sensitive, so both must end
// in exactly ":latest".
func SameLatestImage(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return strings.HasSuffix(a, ":latest") && strings.HasSuffix(b, ":latest") && strings.EqualFold(a, b)
}

// latestRedeployEligible reports whether app may be pulled for an automatic
// :latest publication: enabled, unprotected, a RUNNING custom Compose app,
// and running exactly the expected image.
func latestRedeployEligible(apps []ManagedApp, app, image string) error {
	for _, item := range apps {
		if item.Name != app {
			continue
		}
		if !item.Enabled || item.Protected || !item.CustomApp || item.State != "RUNNING" {
			return errors.New("app is no longer an enabled, running custom Compose app")
		}
		for _, installed := range item.Images {
			if SameLatestImage(installed, image) {
				return nil
			}
		}
		return errors.New("app no longer runs the expected :latest image")
	}
	return errors.New("TrueNAS app not found")
}

// detachedPullContext bounds a TrueNAS pull by the 10-minute job limit but not
// by the browser request. TrueNAS keeps pulling after a client disconnects, so
// cancelling the wait would release the per-app lock and the Deploying flag
// while the job is still running and let a second pull or toggle in mid-job.
func detachedPullContext(r *http.Request) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
}

// pullRedeploy runs TrueNAS app.pull_images with redeploy for app and records
// the outcome. The caller holds the per-app lock. source is the publication
// behind an automatic redeploy, for the audit log; it is empty for a manual one.
func (s *Service) pullRedeploy(w http.ResponseWriter, r *http.Request, app string, source latestRedeployRequest) {
	ctx, cancel := detachedPullContext(r)
	defer cancel()
	record := deploymentRecord{
		ID: deploymentID(), Target: app, App: app, RequestedAt: time.Now().UTC(), Result: "failed",
		Repository: source.Repository, Image: source.Image, SHA: source.SHA, RunID: source.RunID,
	}
	err := s.TrueNAS.RedeployAndWait(ctx, app)
	record.CompletedAt = time.Now().UTC()
	if err == nil {
		record.Result = "success"
	} else {
		record.Detail = s.managedError(err)
	}
	if auditErr := s.appendAudit(record); auditErr != nil {
		http.Error(w, "deployment finished but audit persistence failed", http.StatusInternalServerError)
		return
	}
	if err != nil {
		http.Error(w, "TrueNAS redeploy failed: "+record.Detail, http.StatusBadGateway)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"name": app, "state": "deployed"})
}

// redeployManual handles "Redeploy now": an operator pull of the app's images.
func (s *Service) redeployManual(w http.ResponseWriter, r *http.Request, app string, body []byte, enabled bool) {
	if len(body) != 0 {
		http.Error(w, "redeploy request body must be empty", http.StatusBadRequest)
		return
	}
	if !enabled {
		http.Error(w, "redeployment is not enabled for this app", http.StatusForbidden)
		return
	}
	s.pullRedeploy(w, r, app, latestRedeployRequest{})
}

// latestRedeployRequest is the signed redeploy-latest body. Only Image decides
// anything; the rest identifies the publication in the audit log. Control
// planes from before those fields existed send only Image.
type latestRedeployRequest struct {
	Image      string `json:"image"`
	Repository string `json:"repository,omitempty"`
	SHA        string `json:"sha,omitempty"`
	RunID      string `json:"runId,omitempty"`
}

// redeployLatest handles automatic publishing: pull :latest only if, at
// execution time and under the per-app lock, the app is still an enabled
// custom Compose app running exactly the signed :latest image. The poll's
// inventory snapshot can be stale by the time this request runs.
func (s *Service) redeployLatest(w http.ResponseWriter, r *http.Request, app string, body []byte, current []ManagedApp) {
	var input latestRedeployRequest
	// The tag is case-sensitive: :LATEST is a different tag.
	if err := json.Unmarshal(body, &input); err != nil || !strings.HasPrefix(strings.ToLower(input.Image), "ghcr.io/") ||
		!strings.HasSuffix(input.Image, ":latest") {
		http.Error(w, "exact GHCR :latest image required", http.StatusBadRequest)
		return
	}
	if (input.Repository != "" && !autoRepositoryPattern.MatchString(input.Repository)) ||
		(input.SHA != "" && !commitSHAPattern.MatchString(input.SHA)) ||
		(input.RunID != "" && !runIDPattern.MatchString(input.RunID)) {
		http.Error(w, "invalid publication details", http.StatusBadRequest)
		return
	}
	if err := latestRedeployEligible(current, app, input.Image); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	s.pullRedeploy(w, r, app, input)
}
