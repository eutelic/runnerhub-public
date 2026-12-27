package deployer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/githubrunner"
)

// The control service reaches its existing standalone deployer over the saved
// private-network URL. Requests are authenticated using a short-lived HMAC
// signed with the TrueNAS service key already persisted by bootstrap, without
// requiring the operator to paste new secrets into GitHub or the dashboard.
func (m *BootstrapManager) managedRequest(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	root := strings.TrimSpace(m.Root)
	if root == "" {
		root = defaultBootstrapRoot
	}
	stateBytes, err := os.ReadFile(filepath.Join(root, "state.json"))
	if err != nil {
		return nil, fmt.Errorf("deployer is not configured: %w", err)
	}
	var state bootstrapState
	if err := json.Unmarshal(stateBytes, &state); err != nil {
		return nil, fmt.Errorf("invalid deployer state: %w", err)
	}
	u, err := url.Parse(state.DeployerURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
		return nil, errors.New("invalid standalone deployer URL")
	}
	if !strings.HasPrefix(path, managementPrefix) || strings.ContainsAny(path, "?#") {
		return nil, errors.New("invalid management path")
	}
	key, err := os.ReadFile(filepath.Join(root, "secrets", "truenas-api-key"))
	if err != nil {
		return nil, fmt.Errorf("read deployer management credential: %w", err)
	}
	secret := []byte(strings.TrimSpace(string(key)))
	if len(secret) == 0 {
		return nil, errors.New("deployer management credential is empty")
	}

	request, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(u.String(), "/")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if len(body) != 0 {
		request.Header.Set("Content-Type", "application/json")
	}
	SignManagementRequest(request, secret, body)
	client := m.HTTP
	if client == nil {
		client = &http.Client{Timeout: 12 * time.Minute}
	}
	response, err := client.Do(request)
	if err != nil {
		return nil, fmt.Errorf("contact standalone TrueNAS deployer: %w", err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 256<<10))
	if err != nil {
		return nil, err
	}
	if response.StatusCode != http.StatusOK {
		// Older deployers may return unfiltered TrueNAS errors.
		detail := strings.ReplaceAll(string(data), string(secret), "[REDACTED]")
		return nil, managedStatusError{status: response.StatusCode, detail: safeManagedDeploymentDetail(detail)}
	}
	return data, nil
}

func (m *BootstrapManager) ManagedApps(ctx context.Context) ([]ManagedApp, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := m.managedRequest(ctx, http.MethodGet, managementPrefix, nil)
	if err != nil {
		return nil, err
	}
	var result struct {
		Apps []ManagedApp `json:"apps"`
	}
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("invalid deployer app listing: %w", err)
	}
	for _, app := range result.Apps {
		// An older deployer sends its raw errors.
		if app.LastDeployment != nil {
			app.LastDeployment.Detail = publicDeploymentDetail(app.LastDeployment.Detail)
		}
	}
	return result.Apps, nil
}

func (m *BootstrapManager) SetManagedApp(ctx context.Context, app string, enabled bool) error {
	if !appNamePattern.MatchString(app) || len(app) > 40 {
		return errInvalidManagedApp
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	body, _ := json.Marshal(map[string]bool{"enabled": enabled})
	_, err := m.managedRequest(ctx, http.MethodPost, managementPrefix+"/"+app+"/enabled", body)
	return err
}

func (m *BootstrapManager) RedeployManagedApp(ctx context.Context, app string) error {
	if !appNamePattern.MatchString(app) || len(app) > 40 {
		return errInvalidManagedApp
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute+latestCatalogTimeout+30*time.Second)
	defer cancel()
	_, err := m.managedRequest(ctx, http.MethodPost, managementPrefix+"/"+app+"/redeploy", nil)
	return err
}

// managedStatusError is a non-200 answer from the standalone deployer.
type managedStatusError struct {
	status int
	detail string
}

func (e managedStatusError) Error() string {
	return fmt.Sprintf("standalone deployer returned HTTP %d: %s", e.status, e.detail)
}

// PublicManagedFailure describes a failed deployer request without its detail,
// which can hold addresses and server paths.
func PublicManagedFailure(err error) string {
	if errors.Is(err, errInvalidManagedApp) {
		return errInvalidManagedApp.Error()
	}
	var status managedStatusError
	if !errors.As(err, &status) {
		return "the standalone deployer could not be reached or did not answer; check that it is installed and running, then see the RunnerHub server log"
	}
	reason := "the standalone deployer refused or failed the request; see the RunnerHub server log"
	switch status.status {
	case http.StatusUnauthorized:
		reason = "the standalone deployer rejected RunnerHub's credential; check that both use the same setup and that their clocks agree"
	case http.StatusForbidden:
		reason = "the app is protected or is not enabled for redeploy"
	case http.StatusNotFound:
		reason = "the standalone deployer cannot find the app or is too old for this request; if the app exists, redeploy runnerhub-deployer to update it"
	case http.StatusConflict:
		reason = "the app is busy, is not running the expected image, or could not be checked in TrueNAS; refresh its status"
	case http.StatusBadGateway:
		reason = "TrueNAS did not complete the request; check the app and its job log in TrueNAS"
	}
	return fmt.Sprintf("%s (HTTP %d)", reason, status.status)
}

// isPublicManagedFailure reports whether text came from PublicManagedFailure.
func isPublicManagedFailure(text string) bool {
	if text == PublicManagedFailure(nil) || text == errInvalidManagedApp.Error() {
		return true
	}
	at := strings.LastIndex(text, " (HTTP ")
	if at < 0 {
		return false
	}
	status, err := strconv.Atoi(strings.TrimSuffix(text[at+len(" (HTTP "):], ")"))
	return err == nil && text == PublicManagedFailure(managedStatusError{status: status})
}

var errInvalidManagedApp = errors.New("invalid TrueNAS app name")

// ManagedActionStatus distinguishes pre-pull refusals from service failures.
// A deployer authentication failure is between services, not a browser 401.
func ManagedActionStatus(err error) int {
	var status managedStatusError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusForbidden, http.StatusNotFound, http.StatusConflict:
			return status.status
		}
	}
	return http.StatusBadGateway
}

// ErrAutoRedeployNotStarted marks an automatic redeploy that the deployer
// refused before asking TrueNAS to pull anything (busy app lock, app no longer
// eligible, or a deployer too old to know redeploy-latest). The publication
// can safely be retried on a later poll.
var ErrAutoRedeployNotStarted = errors.New("automatic redeploy was not started")

// RedeployManagedAppLatest asks the standalone deployer to pull :latest for
// an automatic publication. The deployer rechecks, under its per-app lock,
// that the app still runs exactly the rule's image before pulling. Refusals
// that happen before any pull wrap ErrAutoRedeployNotStarted. The publication
// is sent only so the deployer's audit log can name it.
func (m *BootstrapManager) RedeployManagedAppLatest(ctx context.Context, rule AutoPublishRule, meta githubrunner.WorkflowRunMetadata) error {
	app := rule.App
	if !appNamePattern.MatchString(app) || len(app) > 40 {
		return errInvalidManagedApp
	}
	// The deployer may spend latestCatalogTimeout rechecking under the lock
	// before its 10-minute pull; leave room for both plus the response.
	ctx, cancel := context.WithTimeout(ctx, 10*time.Minute+latestCatalogTimeout+30*time.Second)
	defer cancel()
	body, err := json.Marshal(latestRedeployRequest{
		Image: rule.Image, Repository: rule.Repository, SHA: meta.HeadSHA, RunID: strconv.FormatInt(meta.ID, 10),
	})
	if err != nil {
		return err
	}
	_, err = m.managedRequest(ctx, http.MethodPost, managementPrefix+"/"+app+"/redeploy-latest", body)
	var status managedStatusError
	if errors.As(err, &status) {
		switch status.status {
		case http.StatusNotFound:
			// Unknown action on a deployer from before redeploy-latest, or the
			// app vanished; either way nothing was pulled.
			return fmt.Errorf("%w: the standalone deployer does not support automatic :latest redeploys or cannot find the app; redeploy runnerhub-deployer to upgrade it (%w)", ErrAutoRedeployNotStarted, err)
		case http.StatusBadRequest, http.StatusForbidden, http.StatusConflict:
			return fmt.Errorf("%w: %w", ErrAutoRedeployNotStarted, err)
		}
	}
	return err
}
