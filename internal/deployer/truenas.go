package deployer

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"
	"go.yaml.in/yaml/v4"
)

type TrueNAS interface {
	RedeployAndWait(context.Context, string) error
}

type TrueNASImageRedeployer interface {
	RedeployImageAndWait(context.Context, string, string) error
}

// ErrAppInstallMayBeInProgress means a TrueNAS app create/update was submitted,
// but its eventual completion is uncertain. Do not delete file-backed secrets
// while TrueNAS may still try to bind mount them.
var ErrAppInstallMayBeInProgress = errors.New("TrueNAS app install may still be in progress")

// ErrAppPortConflict means TrueNAS positively reported an install job failure
// caused by a host-port bind collision. Never infer this from remote TCP probes.
var ErrAppPortConflict = errors.New("TrueNAS reported an occupied application port")

type TrueNASConfig struct {
	Endpoint           string
	Username           string
	APIKey             string
	CAFile             string
	InsecureSkipVerify bool
}

type TrueNASClient struct {
	endpoint        string
	username        string
	apiKey          string
	dialer          websocket.Dialer
	nextID          atomic.Uint64
	callTimeout     time.Duration // test override; defaults to two minutes
	appPollInterval time.Duration // test override; defaults to two seconds
	appWaitTimeout  time.Duration // test override; defaults to two minutes
}

const defaultTrueNASCallTimeout = 2 * time.Minute

type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type trueNASMethodError struct {
	method string
	code   int
	msg    string
}

func (e *trueNASMethodError) Error() string {
	return fmt.Sprintf("rpc %s: %s (code %d)", e.method, e.msg, e.code)
}

type rpcResponse struct {
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func NewTrueNASClient(cfg TrueNASConfig) (*TrueNASClient, error) {
	if strings.TrimSpace(cfg.Username) == "" {
		return nil, errors.New("TrueNAS username is required")
	}
	return newTrueNASClient(cfg)
}

func newTrueNASClient(cfg TrueNASConfig) (*TrueNASClient, error) {
	cfg.Endpoint = strings.TrimSpace(cfg.Endpoint)
	cfg.Username = strings.TrimSpace(cfg.Username)
	cfg.APIKey = strings.TrimSpace(cfg.APIKey)
	u, err := url.Parse(cfg.Endpoint)
	if err != nil || u.Scheme != "wss" || u.Host == "" || u.User != nil {
		return nil, errors.New("RUNNERHUB_TRUENAS_URL must be an absolute wss:// URL")
	}
	if cfg.APIKey == "" {
		return nil, errors.New("TrueNAS API key is required")
	}

	tlsConfig := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		InsecureSkipVerify: cfg.InsecureSkipVerify, // #nosec G402 -- explicit operator opt-in for private/self-signed TrueNAS endpoints; CA pinning remains supported
	}
	if strings.TrimSpace(cfg.CAFile) != "" {
		pem, err := os.ReadFile(cfg.CAFile)
		if err != nil {
			return nil, fmt.Errorf("read TrueNAS CA file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("TrueNAS CA file did not contain a valid certificate")
		}
		tlsConfig.RootCAs = pool
	}

	return &TrueNASClient{
		endpoint: cfg.Endpoint,
		username: cfg.Username,
		apiKey:   cfg.APIKey,
		dialer: websocket.Dialer{
			HandshakeTimeout: 10 * time.Second,
			TLSClientConfig:  tlsConfig,
		},
	}, nil
}

func (c *TrueNASClient) RedeployAndWait(ctx context.Context, app string) error {
	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return fmt.Errorf("connect to TrueNAS: %w", err)
	}
	defer conn.Close()

	var auth struct {
		ResponseType string `json:"response_type"`
	}
	if err := c.call(ctx, conn, "auth.login_ex", []any{
		map[string]any{
			"mechanism": "API_KEY_PLAIN",
			"username":  c.username,
			"api_key":   c.apiKey,
			"login_options": map[string]any{
				"user_info": false,
			},
		},
	}, &auth); err != nil {
		return fmt.Errorf("authenticate to TrueNAS: %w", err)
	}
	if auth.ResponseType != "SUCCESS" {
		return fmt.Errorf("authenticate to TrueNAS: response_type=%s", auth.ResponseType)
	}

	// app.pull_images is a TrueNAS job. Depending on the server it answers
	// after completion or at once with a job ID; callJobAndWait handles both.
	if err := c.callJobAndWait(ctx, conn, "app.pull_images", []any{
		app,
		map[string]any{"redeploy": true},
	}); err != nil {
		return fmt.Errorf("pull/redeploy TrueNAS app %q: %w", app, err)
	}

	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		var state struct {
			State string `json:"state"`
		}
		if err := c.call(ctx, conn, "app.get_instance", []any{app, map[string]any{}}, &state); err != nil {
			return fmt.Errorf("inspect TrueNAS app %q: %w", app, err)
		}
		switch state.State {
		case "RUNNING":
			return nil
		case "CRASHED", "STOPPED":
			return fmt.Errorf("TrueNAS app %q entered state %s", app, state.State)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

type trueNASAppContainer struct {
	ID          string `json:"id"`
	ServiceName string `json:"service_name"`
	Image       string `json:"image"`
	State       string `json:"state"`
}

type trueNASAppInfo struct {
	Name            string         `json:"name"`
	ID              string         `json:"id"`
	State           string         `json:"state"`
	CustomApp       bool           `json:"custom_app"`
	Config          map[string]any `json:"config"`
	ActiveWorkloads struct {
		Images           []string              `json:"images"`
		ContainerDetails []trueNASAppContainer `json:"container_details"`
	} `json:"active_workloads"`
}

func replaceRunnerHubControlImage(compose, image string) (string, error) {
	const repository = "ghcr.io/eutelic/runnerhub-control"
	if !strings.HasPrefix(image, repository+"@") ||
		!imageDigestPattern.MatchString(strings.TrimPrefix(image, repository+"@")) {
		return "", errors.New("RunnerHub control image must be pinned by SHA-256 digest")
	}
	const anchor = "control: &control-image "
	lines := strings.Split(compose, "\n")
	replaced := 0
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, anchor) {
			continue
		}
		current := strings.TrimSpace(strings.TrimPrefix(trimmed, anchor))
		if !strings.HasPrefix(current, repository+":") && !strings.HasPrefix(current, repository+"@sha256:") {
			return "", errors.New("TrueNAS RunnerHub control image anchor does not use the expected image repository")
		}
		indent := line[:len(line)-len(strings.TrimLeft(line, " \t"))]
		lines[i] = indent + anchor + image
		replaced++
	}
	if replaced != 1 {
		return "", fmt.Errorf("expected one RunnerHub control image anchor in TrueNAS Compose config, found %d", replaced)
	}
	return strings.Join(lines, "\n"), nil
}

func pinRunnerHubComposeConfig(config map[string]any, image string) (map[string]any, error) {
	const repo = "ghcr.io/eutelic/runnerhub-control"
	if !strings.HasPrefix(image, repo+"@") || !imageDigestPattern.MatchString(strings.TrimPrefix(image, repo+"@")) {
		return nil, errors.New("RunnerHub control image requires an immutable SHA-256 digest")
	}
	if len(config) == 0 {
		return nil, errors.New("TrueNAS did not return inspectable Compose configuration")
	}
	raw, err := json.Marshal(config)
	if err != nil {
		return nil, err
	}
	var changed map[string]any
	if err := json.Unmarshal(raw, &changed); err != nil {
		return nil, err
	}
	if _, ok := changed["include"]; ok {
		return nil, errors.New("compose include directives require manual review")
	}
	services, ok := changed["services"].(map[string]any)
	if !ok {
		return nil, errors.New("no Compose services")
	}
	control, ok := services["control"].(map[string]any)
	if !ok {
		return nil, errors.New("no RunnerHub control service")
	}
	current, ok := control["image"].(string)
	if !ok || (!strings.HasPrefix(current, repo+":") && !strings.HasPrefix(current, repo+"@sha256:")) {
		return nil, errors.New("control image repository differs from RunnerHub")
	}
	for name, value := range services {
		if name == "control" {
			continue
		}
		other, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("invalid Compose service %s", name)
		}
		if otherImage, ok := other["image"].(string); ok && (strings.HasPrefix(otherImage, repo+":") || strings.HasPrefix(otherImage, repo+"@")) {
			return nil, errors.New("control image also used by another service")
		}
	}
	control["image"] = image
	if ext, ok := changed["x-runnerhub-images"].(map[string]any); ok {
		if old, ok := ext["control"].(string); ok {
			if !strings.HasPrefix(old, repo+":") && !strings.HasPrefix(old, repo+"@sha256:") {
				return nil, errors.New("unexpected control image extension")
			}
			ext["control"] = image
		}
	}
	return changed, nil
}

type pinnedRunnerHubApp struct {
	Name            string         `json:"name"`
	ID              string         `json:"id"`
	State           string         `json:"state"`
	CustomApp       bool           `json:"custom_app"`
	Config          map[string]any `json:"config"`
	ActiveWorkloads struct {
		ContainerDetails []struct {
			ServiceName string `json:"service_name"`
			Image       string `json:"image"`
		} `json:"container_details"`
	} `json:"active_workloads"`
}

// RedeployImageAndWait marks every failure before app.update is submitted as
// ErrNotActivated (nothing changed); later failures keep CI paused.
func (c *TrueNASClient) RedeployImageAndWait(ctx context.Context, app, image string) error {
	if !appNamePattern.MatchString(app) || len(app) > 40 {
		return notActivated(errors.New("invalid TrueNAS app name"))
	}
	if !strings.HasPrefix(image, "ghcr.io/eutelic/runnerhub-control@") || !imageDigestPattern.MatchString(strings.TrimPrefix(image, "ghcr.io/eutelic/runnerhub-control@")) {
		return notActivated(errors.New("control image must be an immutable SHA-256 digest"))
	}
	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return notActivated(fmt.Errorf("connect to TrueNAS: %w", err))
	}
	defer conn.Close()
	var auth struct {
		ResponseType string `json:"response_type"`
	}
	if err := c.call(ctx, conn, "auth.login_ex", []any{map[string]any{"mechanism": "API_KEY_PLAIN", "username": c.username, "api_key": c.apiKey, "login_options": map[string]any{"user_info": false}}}, &auth); err != nil {
		return notActivated(fmt.Errorf("authenticate to TrueNAS: %w", err))
	}
	if auth.ResponseType != "SUCCESS" {
		return notActivated(errors.New("TrueNAS authentication failed"))
	}
	readApp := func() (pinnedRunnerHubApp, error) {
		var info pinnedRunnerHubApp
		err := c.call(ctx, conn, "app.get_instance", []any{app, map[string]any{"extra": map[string]any{"retrieve_config": true}}}, &info)
		return info, err
	}
	before, err := readApp()
	if err != nil {
		return notActivated(fmt.Errorf("inspect TrueNAS app: %w", err))
	}
	if (before.ID != app && before.Name != app) || !before.CustomApp || before.State != "RUNNING" {
		return notActivated(errors.New("self-redeployment requires a running custom TrueNAS app"))
	}
	updated, err := pinRunnerHubComposeConfig(before.Config, image)
	if err != nil {
		return notActivated(err)
	}
	check, err := readApp()
	if err != nil {
		return notActivated(fmt.Errorf("recheck TrueNAS Compose config: %w", err))
	}
	if !check.CustomApp || check.State != "RUNNING" || !reflect.DeepEqual(check.Config, before.Config) {
		return notActivated(errors.New("TrueNAS app config changed before pinned update"))
	}
	if err := ctx.Err(); err != nil {
		return notActivated(err)
	}
	if err := c.callJobAndWait(ctx, conn, "app.update", []any{app, map[string]any{"custom_compose_config": updated}}); err != nil {
		return fmt.Errorf("update TrueNAS image: %w", err)
	}
	after, err := waitAppRunning(ctx, readApp, func(a pinnedRunnerHubApp) string { return a.State })
	if err != nil {
		return fmt.Errorf("verify TrueNAS image update: %w", err)
	}
	if !after.CustomApp || after.State != "RUNNING" {
		return errors.New("TrueNAS app not RUNNING after update")
	}
	services, ok := after.Config["services"].(map[string]any)
	if !ok {
		return errors.New("updated Compose config unavailable")
	}
	control, ok := services["control"].(map[string]any)
	if !ok || control["image"] != image {
		return errors.New("TrueNAS did not persist immutable control image")
	}
	count := 0
	for _, container := range after.ActiveWorkloads.ContainerDetails {
		if container.ServiceName == "control" {
			if container.Image != image {
				return errors.New("running control container does not match pinned digest")
			}
			count++
		}
	}
	if count != 1 {
		return errors.New("TrueNAS did not report exactly one matching control container")
	}
	return nil
}

type TrueNASApp struct {
	Name      string   `json:"name"`
	State     string   `json:"state"`
	CustomApp bool     `json:"customApp"`
	Images    []string `json:"images"`
}

// ListApps returns the installed TrueNAS application inventory. The caller
// must authenticate as the management service; no TrueNAS credentials are
// returned to the web dashboard.
func (c *TrueNASClient) ListApps(ctx context.Context) ([]TrueNASApp, error) {
	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to TrueNAS: %w", err)
	}
	defer conn.Close()

	var auth struct {
		ResponseType string `json:"response_type"`
	}
	if err := c.call(ctx, conn, "auth.login_ex", []any{
		map[string]any{
			"mechanism":     "API_KEY_PLAIN",
			"username":      c.username,
			"api_key":       c.apiKey,
			"login_options": map[string]any{"user_info": false},
		},
	}, &auth); err != nil {
		return nil, fmt.Errorf("authenticate to TrueNAS: %w", err)
	}
	if auth.ResponseType != "SUCCESS" {
		return nil, fmt.Errorf("authenticate to TrueNAS: response_type=%s", auth.ResponseType)
	}

	var apps []trueNASAppInfo
	if err := c.call(ctx, conn, "app.query", []any{[]any{}, map[string]any{}}, &apps); err != nil {
		return nil, fmt.Errorf("query TrueNAS apps: %w", err)
	}
	return managedInventory(apps), nil
}

// TrueNAS addresses app.pull_images by ID. Never grant access by a display
// name, or combine ambiguous rows into one app's authorization and images.
func managedInventory(apps []trueNASAppInfo) []TrueNASApp {
	counts := make(map[string]int, len(apps))
	for _, app := range apps {
		counts[app.ID]++
	}
	result := make([]TrueNASApp, 0, len(apps))
	for _, app := range apps {
		if counts[app.ID] != 1 || !appNamePattern.MatchString(app.ID) || len(app.ID) > 40 ||
			(app.Name != "" && app.Name != app.ID) {
			continue
		}
		result = append(result, TrueNASApp{Name: app.ID, State: app.State, CustomApp: app.CustomApp, Images: app.ActiveWorkloads.Images})
	}
	return result
}

func (c *TrueNASClient) FindAppMount(ctx context.Context, app, destination string) (string, error) {
	app = strings.TrimSpace(app)
	destination = strings.TrimSpace(destination)
	if app == "" || destination == "" {
		return "", errors.New("TrueNAS app name and mount destination are required")
	}

	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("connect to TrueNAS: %w", err)
	}
	defer conn.Close()

	var auth struct {
		ResponseType string `json:"response_type"`
	}
	if err := c.call(ctx, conn, "auth.login_ex", []any{
		map[string]any{
			"mechanism": "API_KEY_PLAIN",
			"username":  c.username,
			"api_key":   c.apiKey,
			"login_options": map[string]any{
				"user_info": false,
			},
		},
	}, &auth); err != nil {
		return "", fmt.Errorf("authenticate to TrueNAS: %w", err)
	}
	if auth.ResponseType != "SUCCESS" {
		return "", fmt.Errorf("authenticate to TrueNAS: response_type=%s", auth.ResponseType)
	}

	var instance struct {
		ActiveWorkloads struct {
			ContainerDetails []struct {
				ServiceName  string `json:"service_name"`
				VolumeMounts []struct {
					Source      string `json:"source"`
					Destination string `json:"destination"`
					Type        string `json:"type"`
				} `json:"volume_mounts"`
			} `json:"container_details"`
		} `json:"active_workloads"`
	}
	if err := c.call(ctx, conn, "app.get_instance", []any{app, map[string]any{}}, &instance); err != nil {
		return "", fmt.Errorf("inspect TrueNAS app %q: %w", app, err)
	}

	find := func(serviceOnly bool) string {
		for _, container := range instance.ActiveWorkloads.ContainerDetails {
			if serviceOnly && container.ServiceName != "control" {
				continue
			}
			for _, mount := range container.VolumeMounts {
				if mount.Destination != destination || mount.Source == "" {
					continue
				}
				if strings.HasPrefix(mount.Source, "/mnt/") {
					return filepath.Clean(mount.Source)
				}
			}
		}
		return ""
	}
	if source := find(true); source != "" {
		return source, nil
	}
	if source := find(false); source != "" {
		return source, nil
	}
	return "", fmt.Errorf("TrueNAS app %q does not expose a host /mnt mount for %s", app, destination)
}

func (c *TrueNASClient) bootstrapAppSession(ctx context.Context) (*websocket.Conn, error) {
	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to TrueNAS: %w", err)
	}
	if err := c.authenticateBootstrapApp(ctx, conn); err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

func (c *TrueNASClient) authenticateBootstrapApp(ctx context.Context, conn *websocket.Conn) error {
	if c.username == "" {
		// Old state only has the key. On TrueNAS versions that supported
		// this bootstrap format, key-only login lets us read the username
		// and TLS settings from the app before attempting any update.
		var ok bool
		if err := c.call(ctx, conn, "auth.login_with_api_key", []any{c.apiKey}, &ok); err != nil || !ok {
			return errors.New("TrueNAS key-only login failed")
		}
		return nil
	}
	var auth struct {
		ResponseType string `json:"response_type"`
	}
	if err := c.call(ctx, conn, "auth.login_ex", []any{
		map[string]any{
			"mechanism":     "API_KEY_PLAIN",
			"username":      c.username,
			"api_key":       c.apiKey,
			"login_options": map[string]any{"user_info": false},
		},
	}, &auth); err != nil {
		return fmt.Errorf("authenticate to TrueNAS: %w", err)
	}
	if auth.ResponseType != "SUCCESS" {
		return fmt.Errorf("authenticate to TrueNAS: response_type=%s", auth.ResponseType)
	}
	return nil
}

// lookupStandaloneDeployer checks ownership before allowing an in-place write.
func (c *TrueNASClient) lookupStandaloneDeployer(ctx context.Context, conn *websocket.Conn, app string) (string, error) {
	_, compose, err := c.lookupStandaloneDeployerInfo(ctx, conn, app)
	return compose, err
}

func (c *TrueNASClient) lookupStandaloneDeployerInfo(ctx context.Context, conn *websocket.Conn, app string) (*trueNASAppInfo, string, error) {
	var apps []trueNASAppInfo
	if err := c.call(ctx, conn, "app.query", []any{[]any{[]any{"id", "=", app}}, map[string]any{"extra": map[string]any{"retrieve_config": true}}}, &apps); err != nil {
		return nil, "", fmt.Errorf("query TrueNAS apps: %w", err)
	}
	for _, candidate := range apps {
		if candidate.Name != app && candidate.ID != app {
			continue
		}
		if !candidate.CustomApp {
			return nil, "", fmt.Errorf("TrueNAS app %q already exists but is not a custom app", app)
		}
		compose, err := standaloneDeployerCompose(candidate.Config)
		if err != nil || !isRunnerHubDeployerCompose(compose) {
			return nil, "", fmt.Errorf("TrueNAS app %q already exists but is not an identifiable RunnerHub deployer; refusing to overwrite it", app)
		}
		snapshot := candidate
		return &snapshot, compose, nil
	}
	return nil, "", nil
}

func standaloneDeployerCompose(config map[string]any) (string, error) {
	if raw, ok := config["custom_compose_config_string"].(string); ok {
		return raw, nil
	}
	// TrueNAS SCALE stores the parsed mapping under config even when the
	// installer submitted custom_compose_config_string.
	var compose bytes.Buffer
	encoder := yaml.NewEncoder(&compose)
	encoder.SetIndent(2)
	err := encoder.Encode(config)
	return compose.String(), err
}

func equalBootstrapCompose(first, second string) bool {
	if strings.TrimSpace(first) == strings.TrimSpace(second) {
		return true
	}
	var left, right map[string]any
	return yaml.Unmarshal([]byte(first), &left) == nil && yaml.Unmarshal([]byte(second), &right) == nil &&
		reflect.DeepEqual(left, right)
}

func (c *TrueNASClient) DeployerCompose(ctx context.Context, app string) (string, error) {
	conn, err := c.bootstrapAppSession(ctx)
	if err != nil {
		return "", errors.New("cannot connect to or authenticate with TrueNAS using the saved bootstrap settings; check the API address, certificate trust, and stored key")
	}
	defer conn.Close()
	compose, err := c.lookupStandaloneDeployer(ctx, conn, app)
	if err != nil || compose == "" {
		return "", errors.New("cannot read the existing RunnerHub deployer custom app Compose from TrueNAS; check app identity and permissions")
	}
	return compose, nil
}

func (c *TrueNASClient) UpdateDeployerApp(ctx context.Context, app, previous, compose string) error {
	if c.username == "" || previous == "" {
		return errors.New("the existing deployer Compose and TrueNAS service user are required")
	}
	err := c.ensureCustomApp(ctx, app, compose, &previous)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrAppInstallMayBeInProgress):
		return ErrAppInstallMayBeInProgress
	case errors.Is(err, ErrAppPortConflict):
		return errors.Join(ErrAppPortConflict, errDeployerUpdateJobFailed)
	case errors.Is(err, errDeployerUpdateJobFailed):
		return errDeployerUpdateJobFailed
	case errors.Is(err, errEditedDeployerCompose):
		return errEditedDeployerCompose
	default:
		return errors.New("TrueNAS rejected or failed the standalone deployer update; inspect the app job and update permissions on TrueNAS")
	}
}

var (
	errEditedDeployerCompose   = errors.New("existing deployer Compose changed during repair; retry after reviewing the app")
	errDeployerUpdateJobFailed = errors.New("the TrueNAS deployer update job failed; inspect the app job history")
)

func (c *TrueNASClient) EnsureCustomApp(ctx context.Context, app, compose string) error {
	return c.ensureCustomApp(ctx, app, compose, nil)
}

func (c *TrueNASClient) ensureCustomApp(ctx context.Context, app, compose string, previous *string) error {
	app = strings.TrimSpace(app)
	compose = strings.TrimSpace(compose)
	if app == "" || compose == "" {
		return errors.New("TrueNAS custom app name and Compose configuration are required")
	}
	conn, err := c.bootstrapAppSession(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	before, installed, err := c.lookupStandaloneDeployerInfo(ctx, conn, app)
	if err != nil {
		return err
	}
	if previous != nil && (installed == "" || !equalBootstrapCompose(installed, *previous)) {
		return errEditedDeployerCompose
	}

	var installJobResult json.RawMessage
	var installJobID int64
	method, params := bootstrapAppUpdate(app, compose, installed, previous != nil)
	if err := c.callWithJob(ctx, conn, method, params, &installJobResult, &installJobID); err != nil {
		var rpcErr *trueNASMethodError
		if errors.As(err, &rpcErr) {
			if installJobID > 0 {
				return fmt.Errorf("%w: TrueNAS rejected %s", errDeployerUpdateJobFailed, method)
			}
			return err
		}
		return fmt.Errorf("%w: %s for TrueNAS custom app %q: %w", ErrAppInstallMayBeInProgress, method, app, err)
	}

	// Job methods can report their ID in a collection_update notification or
	// as a numeric response. Keep the ID so terminal failures can be reported
	// without waiting for an unrelated 2-minute app-state timeout.
	if installJobID == 0 && len(installJobResult) > 0 {
		var returnedID int64
		if json.Unmarshal(installJobResult, &returnedID) == nil && returnedID > 0 {
			installJobID = returnedID
		}
	}

	return c.waitBootstrapApp(ctx, conn, app, installJobID, before)
}

func (c *TrueNASClient) checkBootstrapJob(ctx context.Context, conn *websocket.Conn, app string, installJobID int64) (pending, confirmed bool, err error) {
	if installJobID <= 0 {
		return false, false, nil
	}
	var jobs []struct {
		ID          int64  `json:"id"`
		State       string `json:"state"`
		Error       string `json:"error"`
		LogsExcerpt string `json:"logs_excerpt"`
	}
	// A service account might lack CORE_READ; in that case, job status is
	// unavailable and the caller must require observable app-level evidence.
	if err := c.call(ctx, conn, "core.get_jobs", []any{[]any{[]any{"id", "=", installJobID}}}, &jobs); err != nil {
		return false, false, nil
	}
	for _, job := range jobs {
		if job.ID != installJobID {
			continue
		}
		switch job.State {
		case "FAILED", "ABORTED":
			if trueNASPortBindConflict(job.Error, job.LogsExcerpt) {
				return false, false, fmt.Errorf("%w: app %q install job failed to bind a host port", ErrAppPortConflict, app)
			}
			// Job errors/logs can contain credentials or host details; never
			// return the raw text to the dashboard.
			return false, false, fmt.Errorf("%w: app %q entered job state %s", errDeployerUpdateJobFailed, app, strings.ToLower(job.State))
		case "RUNNING", "WAITING":
			return true, false, nil
		case "SUCCESS":
			return false, true, nil
		}
	}
	return false, false, nil
}

func appWorkloadChanged(before, after trueNASAppInfo) bool {
	if len(after.ActiveWorkloads.ContainerDetails) > 0 {
		beforeDetails := make([]string, len(before.ActiveWorkloads.ContainerDetails))
		for i, c := range before.ActiveWorkloads.ContainerDetails {
			beforeDetails[i] = c.ID + "|" + c.ServiceName + "|" + c.Image
		}
		afterDetails := make([]string, len(after.ActiveWorkloads.ContainerDetails))
		for i, c := range after.ActiveWorkloads.ContainerDetails {
			afterDetails[i] = c.ID + "|" + c.ServiceName + "|" + c.Image
		}
		slices.Sort(beforeDetails)
		slices.Sort(afterDetails)
		if !slices.Equal(beforeDetails, afterDetails) {
			return true
		}
	}
	if len(after.ActiveWorkloads.Images) > 0 {
		beforeImages := slices.Clone(before.ActiveWorkloads.Images)
		afterImages := slices.Clone(after.ActiveWorkloads.Images)
		slices.Sort(beforeImages)
		slices.Sort(afterImages)
		if !slices.Equal(beforeImages, afterImages) {
			return true
		}
	}
	return false
}

func bootstrapAppReady(before *trueNASAppInfo, instance trueNASAppInfo, jobConfirmed, sawTransition bool) bool {
	return before == nil || jobConfirmed || sawTransition || appWorkloadChanged(*before, instance)
}

func (c *TrueNASClient) waitBootstrapApp(ctx context.Context, conn *websocket.Conn, app string, installJobID int64, before *trueNASAppInfo) error {
	// Creating a TrueNAS app is asynchronous. Querying get_instance before
	// it has registered produces Invalid params, which would cause bootstrap
	// rollback to remove the API-key file while TrueNAS is still starting it.
	// app.query tolerates a not-yet-created app and lets us wait for RUNNING.
	pollInterval := c.appPollInterval
	if pollInterval <= 0 {
		pollInterval = 2 * time.Second
	}
	waitTimeout := c.appWaitTimeout
	if waitTimeout <= 0 {
		waitTimeout = 2 * time.Minute
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	deadline := time.NewTimer(waitTimeout)
	defer deadline.Stop()
	sawTransition := before != nil && before.State != "RUNNING"
	jobConfirmed := false
	for {
		jobPending := false
		if !jobConfirmed {
			pending, confirmed, err := c.checkBootstrapJob(ctx, conn, app, installJobID)
			if err != nil {
				return err
			}
			jobPending = pending
			jobConfirmed = confirmed
		}

		var instances []trueNASAppInfo
		if err := c.call(ctx, conn, "app.query", []any{[]any{}, map[string]any{}}, &instances); err != nil {
			return fmt.Errorf("%w: inspect TrueNAS app %q: %w", ErrAppInstallMayBeInProgress, app, err)
		}
		found := false
		for _, instance := range instances {
			if instance.Name != app && instance.ID != app {
				continue
			}
			found = true
			if instance.State != "RUNNING" {
				sawTransition = true
			}
			switch instance.State {
			case "RUNNING":
				if !jobPending && bootstrapAppReady(before, instance, jobConfirmed, sawTransition) {
					return nil
				}
			case "CRASHED", "STOPPED", "ERROR":
				if !jobPending {
					return fmt.Errorf("%w: app %q entered state %s", errDeployerUpdateJobFailed, app, instance.State)
				}
			}
			break
		}
		if !found {
			sawTransition = true
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: waiting for app %q: %w", ErrAppInstallMayBeInProgress, app, ctx.Err())
		case <-deadline.C:
			if before != nil && !jobConfirmed && !sawTransition {
				return fmt.Errorf("%w: could not confirm TrueNAS app %q update within %s (job status unavailable and no container or state change observed)", ErrAppInstallMayBeInProgress, app, waitTimeout)
			}
			return fmt.Errorf("%w: app %q did not reach RUNNING within %s; check TrueNAS app lifecycle logs", ErrAppInstallMayBeInProgress, app, waitTimeout)
		case <-ticker.C:
		}
	}
}

func bootstrapAppUpdate(app, compose, installed string, repair bool) (string, []any) {
	if installed == "" {
		return "app.create", []any{map[string]any{
			"app_name": app, "custom_app": true, "custom_compose_config_string": compose,
		}}
	}
	if repair && equalBootstrapCompose(installed, compose) {
		// The container reads policy and secrets at startup. A restart is
		// also needed when only the bind-mounted files have changed.
		return "app.redeploy", []any{app}
	}
	return "app.update", []any{app, map[string]any{"custom_compose_config_string": compose}}
}

// isRunnerHubDeployerCompose fails closed when the existing TrueNAS app does
// not advertise the expected RunnerHub deployer image.
func isRunnerHubDeployerCompose(compose string) bool {
	// Reject duplicate deployer sections or image keys. A permissive scan could
	// accept an earlier trusted image while Compose uses a later override.
	inServices := false
	inDeployer := false
	seenServices := false
	seenDeployer := false
	seenImage := false
	validImage := false
	for _, line := range strings.Split(compose, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.Contains(line, "\t") {
			return false
		}
		// YAML directives and merge keys can change mapping interpretation beyond
		// this intentionally narrow ownership scanner. Require manual review.
		if strings.HasPrefix(trimmed, "%YAML") || strings.HasPrefix(trimmed, "%TAG") ||
			strings.HasPrefix(trimmed, "<<:") {
			return false
		}
		// Multiple YAML documents can replace the trusted services mapping.
		// This lightweight ownership scanner must not interpret only one document.
		if trimmed == "---" || trimmed == "..." || strings.HasPrefix(trimmed, "--- ") || strings.HasPrefix(trimmed, "... ") {
			return false
		}
		indent := len(line) - len(strings.TrimLeft(line, " "))
		// Explicit YAML mapping keys can spell an ownership-critical key as
		// "? image" followed by ": other-image". Do not trust an earlier
		// image declaration when this scanner cannot interpret the override.
		if (indent == 0 || (inServices && indent == 2) || (inDeployer && indent == 4)) &&
			(strings.HasPrefix(trimmed, "? ") || trimmed == "?" || strings.HasPrefix(trimmed, ": ")) {
			return false
		}
		// Quoted YAML keys can override an earlier trusted declaration.
		// Reject alternate spellings of ownership-critical mapping keys.
		// Quoted YAML mapping keys may contain escapes (e.g. "im\\u0061ge")
		// that this lightweight ownership scanner cannot resolve safely.
		// Fail closed rather than accepting an overriding escaped key.
		if (indent == 0 || (inServices && indent == 2) || (inDeployer && indent == 4)) &&
			(len(trimmed) > 0 && (trimmed[0] == '"' || trimmed[0] == '\'')) {
			return false
		}
		// A second services/deployer/image key with an inline value (including
		// aliases and flow mappings) is still a YAML override. Do not require
		// the exact block-style "key:" spelling to detect it.
		if (indent == 0 && strings.HasPrefix(trimmed, "services:")) ||
			(inServices && indent == 2 && strings.HasPrefix(trimmed, "deployer:")) ||
			(inDeployer && indent == 4 && strings.HasPrefix(trimmed, "image:")) {
			keyName, value, _ := strings.Cut(trimmed, ":")
			if strings.TrimSpace(value) != "" && keyName != "image" {
				return false
			}
		}
		// A mapping key followed by a YAML comment is still a declaration.
		// In particular, "deployer: # override" must not evade duplicate
		// ownership checks merely because it is not spelled "deployer:".
		if (indent == 0 && strings.HasPrefix(trimmed, "services:")) ||
			(inServices && indent == 2 && strings.HasPrefix(trimmed, "deployer:")) ||
			(inDeployer && indent == 4 && strings.HasPrefix(trimmed, "image:")) {
			_, suffix, _ := strings.Cut(trimmed, ":")
			if strings.HasPrefix(strings.TrimSpace(suffix), "#") {
				return false
			}
		}
		key, _, hasColon := strings.Cut(trimmed, ":")
		if hasColon {
			// YAML permits whitespace before the mapping colon. Reject alternate
			// spellings of ownership keys rather than missing an effective override.
			if strings.TrimRight(key, " ") != key {
				canonical := strings.TrimSpace(key)
				if (indent == 0 && canonical == "services") ||
					(inServices && indent == 2 && canonical == "deployer") ||
					(inDeployer && indent == 4 && canonical == "image") {
					return false
				}
			}
			// YAML also permits whitespace between a quoted key and its colon.
			// Normalize it before checking for ownership-critical aliases.
			normalized := strings.Trim(strings.TrimSpace(key), "\"'")
			if key != normalized && ((indent == 0 && normalized == "services") ||
				(inServices && indent == 2 && normalized == "deployer") ||
				(inDeployer && indent == 4 && normalized == "image")) {
				return false
			}
		}
		if indent == 0 {
			if trimmed == "services:" {
				if seenServices {
					return false // duplicate top-level YAML key can override the trusted service
				}
				seenServices = true
			}
			inServices = trimmed == "services:"
			inDeployer = false
			continue
		}
		if !inServices {
			continue
		}
		if indent == 2 {
			inDeployer = trimmed == "deployer:"
			if inDeployer {
				if seenDeployer {
					return false
				}
				seenDeployer = true
			}
			continue
		}
		if !inDeployer || indent != 4 || !strings.HasPrefix(trimmed, "image:") {
			continue
		}
		if seenImage {
			return false
		}
		seenImage = true
		image := strings.TrimSpace(strings.TrimPrefix(trimmed, "image:"))
		// Only strip balanced matching YAML quotes. strings.Trim would
		// accept malformed mixed or unmatched quotes as trusted ownership.
		if len(image) >= 2 && ((image[0] == '\'' && image[len(image)-1] == '\'') ||
			(image[0] == '"' && image[len(image)-1] == '"')) {
			image = image[1 : len(image)-1]
		}
		const digestPrefix = "ghcr.io/eutelic/runnerhub-deployer@sha256:"
		validImage = image == "ghcr.io/eutelic/runnerhub-deployer:latest" ||
			(strings.HasPrefix(image, digestPrefix) && validSHA256Digest(image[len(digestPrefix):]))
	}
	return seenDeployer && seenImage && validImage
}

// validSHA256Digest rejects truncated or malformed image references before an
// existing TrueNAS app can be treated as owned by RunnerHub.
func validSHA256Digest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	for _, char := range digest {
		if (char < '0' || char > '9') && (char < 'a' || char > 'f') {
			return false
		}
	}
	return true
}

func trueNASPortBindConflict(details ...string) bool {
	for _, detail := range details {
		lower := strings.ToLower(detail)
		for _, marker := range []string{
			"port is already allocated", "port has already been allocated",
			"address already in use", "port is already in use",
			"port is in use", "port already allocated",
		} {
			if strings.Contains(lower, marker) {
				return true
			}
		}
	}
	return false
}

func (c *TrueNASClient) call(ctx context.Context, conn *websocket.Conn, method string, params any, out any) error {
	return c.callWithJob(ctx, conn, method, params, out, nil)
}

// callWithJob records only the ID of a job correlated to this exact RPC
// request; unrelated notifications must never affect its outcome.
func (c *TrueNASClient) callWithJob(ctx context.Context, conn *websocket.Conn, method string, params any, out any, jobID *int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	callCtx := ctx
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := c.callTimeout
		if timeout <= 0 {
			timeout = defaultTrueNASCallTimeout
		}
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	if deadline, ok := callCtx.Deadline(); ok {
		_ = conn.SetWriteDeadline(deadline)
		_ = conn.SetReadDeadline(deadline)
	}
	stop := context.AfterFunc(callCtx, func() {
		if nc := conn.NetConn(); nc != nil {
			_ = nc.SetDeadline(time.Now())
		}
		_ = conn.Close()
	})
	defer stop()

	id := c.nextID.Add(1)
	request := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"method":  method,
		"params":  params,
	}
	if err := conn.WriteJSON(request); err != nil {
		if callErr := callCtx.Err(); callErr != nil {
			return callErr
		}
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return err
	}

	for {
		var response rpcResponse
		if err := conn.ReadJSON(&response); err != nil {
			if callErr := callCtx.Err(); callErr != nil {
				return callErr
			}
			if errors.Is(err, os.ErrDeadlineExceeded) {
				return context.DeadlineExceeded
			}
			return err
		}
		if len(response.ID) == 0 {
			if jobID != nil && response.Method == "collection_update" {
				var event struct {
					Collection string `json:"collection"`
					Fields     struct {
						ID         int64             `json:"id"`
						MessageIDs []json.RawMessage `json:"message_ids"`
					} `json:"fields"`
				}
				if json.Unmarshal(response.Params, &event) == nil && event.Collection == "core.get_jobs" && event.Fields.ID > 0 {
					for _, rawID := range event.Fields.MessageIDs {
						var numeric uint64
						if json.Unmarshal(rawID, &numeric) == nil && numeric == id {
							*jobID = event.Fields.ID
							break
						}
					}
				}
			}
			continue
		}
		var responseID uint64
		if err := json.Unmarshal(response.ID, &responseID); err != nil || responseID != id {
			continue
		}
		if response.Error != nil {
			msg := strings.TrimSpace(response.Error.Message)
			if msg == "" {
				msg = "TrueNAS method call failed"
			}
			return &trueNASMethodError{method: method, code: response.Error.Code, msg: msg}
		}
		if out == nil || len(response.Result) == 0 || string(response.Result) == "null" {
			return nil
		}
		if err := json.Unmarshal(response.Result, out); err != nil {
			return fmt.Errorf("decode %s response: %w", method, err)
		}
		return nil
	}
}
