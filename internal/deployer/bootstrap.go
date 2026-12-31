package deployer

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.yaml.in/yaml/v4"
)

const (
	defaultBootstrapRoot = "/data/deployer-bootstrap"
	defaultDeployerApp   = "runnerhub-deployer"
	defaultTargetID      = "runnerhub"
	defaultDeployPort    = 8790
	// The RunnerHub app only reaches RUNNING once every service is healthy.
	// The scale-set service starts its listeners about one every 10 seconds
	// (about 5 minutes for 39 pools), so 180s timed out healthy redeploys.
	bootstrapTimeoutSeconds      = 600
	bootstrapDrainTimeoutSeconds = 14400
)

var appNamePattern = regexp.MustCompile(`^[a-z]([-a-z0-9]*[a-z0-9])?$`)

type TrueNASBootstrapClient interface {
	EnsureCustomApp(context.Context, string, string) error
	FindAppMount(context.Context, string, string) (string, error)
}

type BootstrapClientFactory func(TrueNASConfig) (TrueNASBootstrapClient, error)

type BootstrapManager struct {
	autoMu           sync.Mutex
	bootstrapMu      sync.Mutex
	httpOnce         sync.Once
	defaultHTTP      *http.Client
	MaintenanceToken string
	Root             string
	NewClient        BootstrapClientFactory
	LegacyTrueNAS    TrueNASConfig // Optional connection settings for state written before they were persisted.
	HTTP             *http.Client
}

type BootstrapRequest struct {
	Endpoint           string `json:"endpoint"`
	Port               int    `json:"port,omitempty"`
	PortCheckHostID    string `json:"portCheckHostId,omitempty"`
	Username           string `json:"username"`
	APIKey             string `json:"apiKey"`
	HostDataPath       string `json:"hostDataPath"`
	RunnerHubApp       string `json:"runnerHubApp"`
	HealthURL          string `json:"healthUrl"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
}

type BootstrapResult struct {
	State              string `json:"state"`
	DeployerApp        string `json:"deployerApp"`
	DeployerURL        string `json:"deployerUrl"`
	TargetID           string `json:"targetId"`
	WorkflowToken      string `json:"workflowToken,omitempty"`
	WorkflowSecretName string `json:"workflowSecretName,omitempty"`
}

type BootstrapStatus struct {
	Available       bool      `json:"available"`
	Disabled        bool      `json:"disabled,omitempty"` // turned off with RUNNERHUB_DEPLOYER_ENABLED
	Configured      bool      `json:"configured"`
	Healthy         bool      `json:"healthy"`
	DeployerApp     string    `json:"deployerApp,omitempty"`
	DeployerURL     string    `json:"deployerUrl,omitempty"`
	TargetID        string    `json:"targetId,omitempty"`
	ConfiguredAt    time.Time `json:"configuredAt,omitempty"`
	Detail          string    `json:"detail,omitempty"`
	Outdated        bool      `json:"outdated"`
	OutdatedReasons []string  `json:"outdatedReasons,omitempty"`
}

type bootstrapState struct {
	DeployerApp   string               `json:"deployerApp"`
	DeployerURL   string               `json:"deployerUrl"`
	TargetID      string               `json:"targetId"`
	ConfiguredAt  time.Time            `json:"configuredAt"`
	TrueNAS       *bootstrapConnection `json:"trueNAS,omitempty"`
	RepairPending bool                 `json:"repairPending,omitempty"`
}

type bootstrapConnection struct {
	Endpoint           string `json:"endpoint"`
	Username           string `json:"username"`
	InsecureSkipVerify bool   `json:"insecureSkipVerify"`
}

func (c bootstrapConnection) config(apiKey string) TrueNASConfig {
	return TrueNASConfig{Endpoint: c.Endpoint, Username: c.Username, InsecureSkipVerify: c.InsecureSkipVerify, APIKey: apiKey}
}

type bootstrapFileSnapshot struct {
	path   string
	data   []byte
	mode   os.FileMode
	exists bool
}

func snapshotBootstrapFile(path string) (bootstrapFileSnapshot, error) {
	snapshot := bootstrapFileSnapshot{path: path}
	info, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return snapshot, nil
	}
	if err != nil {
		return snapshot, fmt.Errorf("inspect existing deployer bootstrap file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return snapshot, fmt.Errorf("existing deployer bootstrap path is not a regular file: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return snapshot, fmt.Errorf("read existing deployer bootstrap file: %w", err)
	}
	snapshot.data = data
	snapshot.mode = info.Mode().Perm()
	snapshot.exists = true
	return snapshot, nil
}

func restoreBootstrapFiles(snapshots []bootstrapFileSnapshot) error {
	var restoreErr error
	for _, snapshot := range snapshots {
		if snapshot.exists {
			if err := writePrivateFile(snapshot.path, snapshot.data); err != nil {
				restoreErr = errors.Join(restoreErr, err)
				continue
			}
			if err := os.Chmod(snapshot.path, snapshot.mode); err != nil {
				restoreErr = errors.Join(restoreErr, err)
			}
			continue
		}
		if err := os.Remove(snapshot.path); err != nil && !errors.Is(err, os.ErrNotExist) {
			restoreErr = errors.Join(restoreErr, err)
		}
	}
	return restoreErr
}

// applyBootstrapFiles replaces changed files and rolls back on a definite
// failure. Ambiguous TrueNAS jobs may still mount the new files.
func applyBootstrapFiles(snapshots []bootstrapFileSnapshot, data [][]byte, updateApp func() error) error {
	var changed []bootstrapFileSnapshot
	rollback := func(cause error) error {
		if err := restoreBootstrapFiles(changed); err != nil {
			return fmt.Errorf("%w; restore previous deployer bootstrap files: %v", cause, err)
		}
		return cause
	}
	for i, snapshot := range snapshots {
		if snapshot.exists && snapshot.mode == 0600 && bytes.Equal(snapshot.data, data[i]) {
			continue
		}
		if err := writePrivateFile(snapshot.path, data[i]); err != nil {
			return rollback(err)
		}
		changed = append(changed, snapshot)
	}
	if err := updateApp(); err != nil {
		if errors.Is(err, ErrAppInstallMayBeInProgress) {
			return fmt.Errorf("%w (bootstrap files retained while TrueNAS may still be starting)", err)
		}
		return rollback(err)
	}
	return nil
}

func snapshotBootstrapFiles(paths ...string) ([]bootstrapFileSnapshot, error) {
	snapshots := make([]bootstrapFileSnapshot, 0, len(paths))
	for _, path := range paths {
		snapshot, err := snapshotBootstrapFile(path)
		if err != nil {
			return nil, err
		}
		snapshots = append(snapshots, snapshot)
	}
	return snapshots, nil
}

func (m *BootstrapManager) bootstrapRoot() string {
	if root := strings.TrimSpace(m.Root); root != "" {
		return root
	}
	return defaultBootstrapRoot
}

func (m *BootstrapManager) bootstrapClient(cfg TrueNASConfig) (TrueNASBootstrapClient, error) {
	if m.NewClient != nil {
		return m.NewClient(cfg)
	}
	return NewTrueNASClient(cfg)
}

func bootstrapMaintenanceURL(healthURL string) (string, error) {
	health, err := url.Parse(strings.TrimSpace(healthURL))
	if err != nil || (health.Scheme != "http" && health.Scheme != "https") || health.Host == "" || health.User != nil {
		return "", errors.New("health URL must be an absolute http(s) URL without credentials")
	}
	if health.Path != "/healthz" || health.RawQuery != "" || health.Fragment != "" {
		return "", errors.New("RunnerHub health URL must end in /healthz for coordinated self-redeployment")
	}
	health.Path = ""
	health.RawPath = ""
	health.RawQuery = ""
	health.Fragment = ""
	return health.String(), nil
}

func (m *BootstrapManager) Install(ctx context.Context, req BootstrapRequest) (BootstrapResult, error) {
	m.bootstrapMu.Lock()
	defer m.bootstrapMu.Unlock()
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 3*time.Minute)
		defer cancel()
	}
	req.Endpoint = strings.TrimSpace(req.Endpoint)
	req.Username = strings.TrimSpace(req.Username)
	req.APIKey = strings.TrimSpace(req.APIKey)
	req.HostDataPath = strings.TrimSpace(req.HostDataPath)
	req.RunnerHubApp = strings.TrimSpace(req.RunnerHubApp)
	req.HealthURL = strings.TrimSpace(req.HealthURL)
	if req.RunnerHubApp == "" {
		req.RunnerHubApp = "runnerhub"
	}
	if req.Endpoint == "" || req.Username == "" || req.APIKey == "" || req.HealthURL == "" {
		return BootstrapResult{}, errors.New("TrueNAS URL, username, API key, and health URL are required")
	}
	if !appNamePattern.MatchString(req.RunnerHubApp) || len(req.RunnerHubApp) > 40 {
		return BootstrapResult{}, errors.New("RunnerHub TrueNAS app name is invalid")
	}
	if req.Port == 0 {
		req.Port = defaultDeployPort
	}
	if req.Port < 1024 || req.Port > 65535 {
		return BootstrapResult{}, errors.New("redeployer port must be between 1024 and 65535")
	}
	endpoint, err := url.Parse(req.Endpoint)
	if err != nil || endpoint.Scheme != "wss" || endpoint.Host == "" {
		return BootstrapResult{}, errors.New("TrueNAS URL must be an absolute wss:// URL")
	}
	maintenanceURL, err := bootstrapMaintenanceURL(req.HealthURL)
	if err != nil {
		return BootstrapResult{}, err
	}
	connection := bootstrapConnection{Endpoint: req.Endpoint, Username: req.Username, InsecureSkipVerify: req.InsecureSkipVerify}
	client, err := m.bootstrapClient(connection.config(req.APIKey))
	if err != nil {
		return BootstrapResult{}, err
	}
	// The workflow token never grants access to the maintenance gate.
	maintenanceToken := strings.TrimSpace(m.MaintenanceToken)
	if maintenanceToken == "" {
		return BootstrapResult{}, errors.New("RunnerHub self-redeployment requires the control-plane admin key; install from a configured trusted RunnerHub control instance")
	}
	// Preflight before any directory, secret, policy, or state write and
	// before app.create/app.update, so a reserved port changes nothing.
	if err := checkTrueNASUsedPorts(ctx, client, req.Port, m.MatchesConfiguredPort(req.Endpoint, req.Port)); err != nil {
		return BootstrapResult{}, err
	}
	if req.HostDataPath == "" {
		req.HostDataPath, err = client.FindAppMount(ctx, req.RunnerHubApp, "/data")
		if err != nil {
			return BootstrapResult{}, fmt.Errorf("auto-detect RunnerHub TrueNAS data path: %w", err)
		}
	}
	if err := validateHostDataPath(req.HostDataPath); err != nil {
		return BootstrapResult{}, err
	}

	root := m.bootstrapRoot()
	if !filepath.IsAbs(root) {
		return BootstrapResult{}, errors.New("deployer bootstrap root must be absolute")
	}
	hostRoot := filepath.Join(req.HostDataPath, "deployer-bootstrap")
	configDir := filepath.Join(root, "config")
	secretsDir := filepath.Join(root, "secrets")
	dataDir := filepath.Join(root, "data")
	for _, dir := range []string{configDir, secretsDir, dataDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return BootstrapResult{}, fmt.Errorf("create deployer bootstrap directory: %w", err)
		}
	}

	tokenBytes := make([]byte, 32)
	if _, err := rand.Read(tokenBytes); err != nil {
		return BootstrapResult{}, fmt.Errorf("generate deployment token: %w", err)
	}
	token := hex.EncodeToString(tokenBytes)
	sum := sha256.Sum256([]byte(token))
	policy := Policy{Targets: []Target{{
		ID:                  defaultTargetID,
		Repository:          "eutelic/runnerhub",
		App:                 req.RunnerHubApp,
		Image:               "ghcr.io/eutelic/runnerhub-control:latest",
		TokenSHA256:         hex.EncodeToString(sum[:]),
		HealthURL:           req.HealthURL,
		TimeoutSeconds:      bootstrapTimeoutSeconds,
		SelfRedeploy:        true,
		MaintenanceURL:      maintenanceURL,
		DrainTimeoutSeconds: bootstrapDrainTimeoutSeconds,
		SelfRedeployMode:    existingSelfRedeployMode(filepath.Join(configDir, "deployments.json")),
	}}}
	policyBytes, err := json.MarshalIndent(policy, "", "  ")
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("encode deployment policy: %w", err)
	}
	policyBytes = append(policyBytes, '\n')

	deployerURL := deployerHTTPURL(endpoint, req.Port)
	state := bootstrapState{
		DeployerApp:  defaultDeployerApp,
		DeployerURL:  deployerURL,
		TargetID:     defaultTargetID,
		ConfiguredAt: time.Now().UTC(),
		TrueNAS:      &connection,
	}
	stateBytes, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return BootstrapResult{}, fmt.Errorf("encode deployment bootstrap state: %w", err)
	}
	stateBytes = append(stateBytes, '\n')

	keyPath := filepath.Join(secretsDir, "truenas-api-key")
	maintenanceKeyPath := filepath.Join(secretsDir, "runnerhub-maintenance-key")
	policyPath := filepath.Join(configDir, "deployments.json")
	statePath := filepath.Join(root, "state.json")
	snapshots, err := snapshotBootstrapFiles(keyPath, maintenanceKeyPath, policyPath, statePath)
	if err != nil {
		return BootstrapResult{}, err
	}
	var ghcr bootstrapGHCRAuth
	if reader, ok := client.(interface {
		DeployerCompose(context.Context, string) (string, error)
	}); ok {
		if existingCompose, readErr := reader.DeployerCompose(ctx, defaultDeployerApp); readErr == nil && existingCompose != "" {
			ghcr = parseBootstrapGHCR(existingCompose)
		}
	}
	compose := bootstrapComposeWithGHCR(hostRoot, req.Endpoint, req.Username, req.InsecureSkipVerify, req.Port, ghcr)
	err = applyBootstrapFiles(snapshots, [][]byte{[]byte(req.APIKey + "\n"), []byte(maintenanceToken + "\n"), policyBytes, stateBytes}, func() error {
		if err := client.EnsureCustomApp(ctx, defaultDeployerApp, compose); err != nil {
			if errors.Is(err, ErrAppPortConflict) {
				return fmt.Errorf("redeployer port %d is occupied on the TrueNAS host; choose a different port: %w", req.Port, err)
			}
			return fmt.Errorf("install standalone deployer: %w", err)
		}
		return nil
	})
	if err != nil {
		return BootstrapResult{}, err
	}

	return BootstrapResult{
		State:              "configured",
		DeployerApp:        defaultDeployerApp,
		DeployerURL:        deployerURL,
		TargetID:           defaultTargetID,
		WorkflowToken:      token,
		WorkflowSecretName: "RUNNERHUB_DEPLOY_TOKEN",
	}, nil
}

// MatchesConfiguredPort permits a safe in-place update of the *same* known
// deployer port. The TrueNAS installer separately verifies the existing app
// is an identifiable RunnerHub deployer before replacing its Compose config.
// The endpoint hostname must match the prior bootstrap to avoid allowing an
// occupied port on a different TrueNAS host through this exception.
func (m *BootstrapManager) MatchesConfiguredPort(endpoint string, port int) bool {
	root := m.bootstrapRoot()
	data, err := os.ReadFile(filepath.Join(root, "state.json"))
	if err != nil {
		return false
	}
	var previous bootstrapState
	if json.Unmarshal(data, &previous) != nil || previous.DeployerApp != defaultDeployerApp || previous.TargetID != defaultTargetID {
		return false
	}
	u, err := url.Parse(strings.TrimSpace(endpoint))
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil {
		return false
	}
	return strings.EqualFold(previous.DeployerURL, deployerHTTPURL(u, port))
}

func validateHostDataPath(path string) error {
	if !strings.HasPrefix(path, "/mnt/") || strings.ContainsAny(path, "\r\n\t") {
		return errors.New("RunnerHub data path must be an absolute TrueNAS /mnt path")
	}
	clean := filepath.Clean(path)
	if clean != path || strings.Contains(path, "/../") || strings.HasSuffix(path, "/..") {
		return errors.New("RunnerHub data path must be normalized and must not contain parent traversal")
	}
	for _, part := range strings.Split(strings.TrimPrefix(path, "/mnt/"), "/") {
		if part == "" {
			return errors.New("RunnerHub data path contains an empty path component")
		}
		for _, r := range part {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("._-", r) {
				continue
			}
			return errors.New("RunnerHub data path contains unsupported characters")
		}
	}
	return nil
}

func deployerHTTPURL(endpoint *url.URL, port int) string {
	return "http://" + net.JoinHostPort(endpoint.Hostname(), strconv.Itoa(port))
}

type bootstrapGHCRAuth struct {
	Username  string
	TokenFile string
	Secret    string
	HostFile  string
}

var composeSecretNamePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

func parseBootstrapGHCR(compose string) bootstrapGHCRAuth {
	var doc struct {
		Services struct {
			Deployer struct {
				Environment struct {
					GHCRUsername  string `yaml:"RUNNERHUB_GHCR_USERNAME"`
					GHCRTokenFile string `yaml:"RUNNERHUB_GHCR_TOKEN_FILE"`
				} `yaml:"environment"`
				Secrets []any `yaml:"secrets"`
			} `yaml:"deployer"`
		} `yaml:"services"`
		Secrets map[string]struct {
			File string `yaml:"file"`
		} `yaml:"secrets"`
	}
	if yaml.Unmarshal([]byte(compose), &doc) != nil {
		return bootstrapGHCRAuth{}
	}
	username := strings.TrimSpace(doc.Services.Deployer.Environment.GHCRUsername)
	tokenFile := strings.TrimSpace(doc.Services.Deployer.Environment.GHCRTokenFile)
	if username == "" || tokenFile == "" || strings.ContainsAny(username+tokenFile, "\r\n") {
		return bootstrapGHCRAuth{}
	}
	auth := bootstrapGHCRAuth{
		Username:  username,
		TokenFile: tokenFile,
	}
	if targetSecret, ok := strings.CutPrefix(tokenFile, "/run/secrets/"); ok && targetSecret != "" && !strings.Contains(targetSecret, "/") {
		for _, entry := range doc.Services.Deployer.Secrets {
			var source string
			switch s := entry.(type) {
			case string:
				if s == targetSecret {
					source = s
				}
			case map[string]any:
				src, _ := s["source"].(string)
				tgt, _ := s["target"].(string)
				if tgt == targetSecret || (tgt == "" && src == targetSecret) {
					source = src
				}
			}
			if source == "" || source == "truenas-api-key" || source == "runnerhub-maintenance-key" ||
				!composeSecretNamePattern.MatchString(source) {
				continue
			}
			if hostFile := strings.TrimSpace(doc.Secrets[source].File); hostFile != "" && !strings.ContainsAny(hostFile, "\r\n") {
				auth.Secret = source
				auth.HostFile = hostFile
				break
			}
		}
	}
	return auth
}

func bootstrapCompose(hostRoot, endpoint, username string, insecure bool, port int) string {
	return bootstrapComposeWithGHCR(hostRoot, endpoint, username, insecure, port, bootstrapGHCRAuth{})
}

func bootstrapComposeWithGHCR(hostRoot, endpoint, username string, insecure bool, port int, ghcr bootstrapGHCRAuth) string {
	q := func(v string) string { return strconv.Quote(v) }
	ghcrEnv := ""
	ghcrServiceSecret := ""
	ghcrTopSecret := ""
	if ghcr.Username != "" && ghcr.TokenFile != "" {
		ghcrEnv = fmt.Sprintf("\n      RUNNERHUB_GHCR_USERNAME: %s\n      RUNNERHUB_GHCR_TOKEN_FILE: %s", q(ghcr.Username), q(ghcr.TokenFile))
		if ghcr.Secret != "" && ghcr.HostFile != "" {
			ghcrServiceSecret = "\n      - " + ghcr.Secret
			ghcrTopSecret = fmt.Sprintf("\n  %s:\n    file: %s", ghcr.Secret, q(ghcr.HostFile))
		}
	}
	return fmt.Sprintf(`services:
  init-data:
    image: ghcr.io/eutelic/runnerhub-deployer:latest
    pull_policy: always
    user: "0:0"
    entrypoint: ["/bin/sh", "-ec"]
    command: ["mkdir -p /data && chown 10001:10001 /data"]
    restart: "no"
    volumes:
      - type: bind
        source: %s
        target: /data

  deployer:
    image: ghcr.io/eutelic/runnerhub-deployer:latest
    pull_policy: always
    restart: unless-stopped
    depends_on:
      init-data:
        condition: service_completed_successfully
    ports:
      - target: 8080
        published: %s
        protocol: tcp
    environment:
      RUNNERHUB_DEPLOY_HTTP_ADDR: 0.0.0.0:8080
      RUNNERHUB_DEPLOY_POLICY_FILE: /config/deployments.json
      RUNNERHUB_DEPLOY_AUDIT_FILE: /data/deployments.jsonl
      RUNNERHUB_TRUENAS_URL: %s
      RUNNERHUB_TRUENAS_USERNAME: %s
      RUNNERHUB_TRUENAS_API_KEY_FILE: /run/secrets/truenas-api-key
      RUNNERHUB_MAINTENANCE_TOKEN_FILE: /run/secrets/runnerhub-maintenance-key
      RUNNERHUB_TRUENAS_TLS_INSECURE_SKIP_VERIFY: %s%s
    secrets:
      - truenas-api-key
      - runnerhub-maintenance-key%s
    volumes:
      - type: bind
        source: %s
        target: /data
      - type: bind
        source: %s
        target: /config/deployments.json
        read_only: true
    healthcheck:
      test: ["CMD", "curl", "--fail", "--silent", "http://127.0.0.1:8080/healthz"]
      interval: 10s
      timeout: 3s
      retries: 12
      start_period: 5s

secrets:
  truenas-api-key:
    file: %s
  runnerhub-maintenance-key:
    file: %s%s
`,
		q(filepath.Join(hostRoot, "data")),
		q(strconv.Itoa(port)),
		q(endpoint),
		q(username),
		q(strconv.FormatBool(insecure)),
		ghcrEnv,
		ghcrServiceSecret,
		q(filepath.Join(hostRoot, "data")),
		q(filepath.Join(hostRoot, "config", "deployments.json")),
		q(filepath.Join(hostRoot, "secrets", "truenas-api-key")),
		q(filepath.Join(hostRoot, "secrets", "runnerhub-maintenance-key")),
		ghcrTopSecret,
	)
}

func writePrivateFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".runnerhub-deployer-*")
	if err != nil {
		return fmt.Errorf("create deployer bootstrap file: %w", err)
	}
	name := tmp.Name()
	defer os.Remove(name)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("persist deployer bootstrap file: %w", err)
	}
	return nil
}

// existingSelfRedeployMode keeps an operator's explicit self_redeploy_mode
// when the standalone deployer is reinstalled over an earlier policy.
func existingSelfRedeployMode(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	var existing Policy
	if json.Unmarshal(data, &existing) != nil {
		return ""
	}
	for _, target := range existing.Targets {
		if strings.TrimSpace(target.ID) != defaultTargetID {
			continue
		}
		switch mode := strings.ToLower(strings.TrimSpace(target.SelfRedeployMode)); mode {
		case SelfRedeployLatest, SelfRedeployPinned:
			return mode
		}
	}
	return ""
}
