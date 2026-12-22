package deployer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"go.yaml.in/yaml/v4"
)

var ErrBootstrapNotConfigured = errors.New("standalone deployer bootstrap state is missing; install the deployer first")

type trueNASDeployerRepairClient interface {
	DeployerCompose(context.Context, string) (string, error)
	UpdateDeployerApp(context.Context, string, string, string) error
}

func (m *BootstrapManager) Repair(ctx context.Context) (BootstrapResult, error) {
	m.bootstrapMu.Lock()
	defer m.bootstrapMu.Unlock()

	root := m.bootstrapRoot()
	if !filepath.IsAbs(root) {
		return BootstrapResult{}, errors.New("deployer bootstrap root must be absolute")
	}
	snapshots, err := snapshotBootstrapFiles(
		filepath.Join(root, "state.json"),
		filepath.Join(root, "config", "deployments.json"),
		filepath.Join(root, "secrets", "runnerhub-maintenance-key"),
	)
	if err != nil {
		return BootstrapResult{}, err
	}
	if !snapshots[0].exists {
		return BootstrapResult{}, ErrBootstrapNotConfigured
	}
	var state bootstrapState
	if json.Unmarshal(snapshots[0].data, &state) != nil || state.DeployerApp != defaultDeployerApp || state.TargetID != defaultTargetID {
		return BootstrapResult{}, errors.New("invalid standalone deployer bootstrap state")
	}
	deployerURL, err := bootstrapDeployerURL(state.DeployerURL)
	if err != nil {
		return BootstrapResult{}, err
	}
	policy, err := repairedBootstrapPolicy(snapshots[1].data, state.TargetID)
	if err != nil {
		return BootstrapResult{}, err
	}
	key, err := os.ReadFile(filepath.Join(root, "secrets", "truenas-api-key"))
	apiKey := strings.TrimSpace(string(key))
	if err != nil || apiKey == "" {
		return BootstrapResult{}, errors.New("stored TrueNAS API key is missing, unreadable, or empty")
	}
	maintenanceToken := strings.TrimSpace(m.MaintenanceToken)
	if maintenanceToken == "" {
		return BootstrapResult{}, errors.New("repair requires the configured RunnerHub control-plane admin key")
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	app, err := m.inspectBootstrapApp(ctx, state, deployerURL, apiKey)
	if err != nil {
		return BootstrapResult{}, err
	}
	if err := m.applyRepair(ctx, state, app, snapshots, policy, []byte(maintenanceToken+"\n")); err != nil {
		return BootstrapResult{}, err
	}
	return BootstrapResult{
		State: "configured", DeployerApp: state.DeployerApp, DeployerURL: state.DeployerURL, TargetID: state.TargetID,
	}, nil
}

func bootstrapDeployerURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" ||
		u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("invalid standalone deployer URL in bootstrap state")
	}
	return u, nil
}

// Read the original JSON alongside the typed policy so extra metadata and
// other targets survive a repair, including fields added by later releases.
func repairedBootstrapPolicy(data []byte, targetID string) ([]byte, error) {
	var policy Policy
	var fields map[string]json.RawMessage
	if json.Unmarshal(data, &policy) != nil || json.Unmarshal(data, &fields) != nil {
		return nil, errors.New("cannot parse existing deployment policy")
	}
	for i := range policy.Targets {
		target := &policy.Targets[i]
		if strings.TrimSpace(target.ID) != targetID {
			continue
		}
		maintenanceURL, err := bootstrapMaintenanceURL(target.HealthURL)
		if err != nil {
			return nil, err
		}
		updated := *target
		updated.SelfRedeploy = true
		updated.MaintenanceURL = maintenanceURL
		updated.DrainTimeoutSeconds = bootstrapDrainTimeoutSeconds
		updated.TimeoutSeconds = bootstrapTimeoutSeconds
		if updated == *target {
			_, err := NewPolicySet(policy)
			return data, err
		}
		*target = updated
		if _, err := NewPolicySet(policy); err != nil {
			return nil, err
		}
		return patchBootstrapPolicy(fields, i, updated)
	}
	return nil, errors.New("existing deployment policy is missing the saved RunnerHub target")
}

func patchBootstrapPolicy(fields map[string]json.RawMessage, index int, target Target) ([]byte, error) {
	var targets []map[string]json.RawMessage
	if err := json.Unmarshal(fields["targets"], &targets); err != nil {
		return nil, errors.New("cannot parse existing deployment policy targets")
	}
	for field, value := range map[string]any{
		"self_redeploy": target.SelfRedeploy, "maintenance_url": target.MaintenanceURL,
		"drain_timeout_seconds": target.DrainTimeoutSeconds, "timeout_seconds": target.TimeoutSeconds,
	} {
		targets[index][field], _ = json.Marshal(value)
	}
	fields["targets"], _ = json.Marshal(targets)
	data, err := json.MarshalIndent(fields, "", "  ")
	return append(data, '\n'), err
}

type bootstrapApp struct {
	client     trueNASDeployerRepairClient
	connection bootstrapConnection
	previous   string
	desired    string
}

func (m *BootstrapManager) inspectBootstrapApp(ctx context.Context, state bootstrapState, deployerURL *url.URL, apiKey string) (bootstrapApp, error) {
	cfg := m.LegacyTrueNAS
	cfg.APIKey = apiKey
	if state.TrueNAS != nil {
		cfg = state.TrueNAS.config(apiKey)
		cfg.CAFile = m.LegacyTrueNAS.CAFile
	}
	if cfg.Endpoint == "" {
		host := deployerURL.Hostname()
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		cfg.Endpoint = (&url.URL{Scheme: "wss", Host: host, Path: "/api/current"}).String()
	}
	if !bootstrapEndpointMatches(cfg.Endpoint, deployerURL) {
		return bootstrapApp{}, errors.New("TrueNAS API endpoint must use wss and the saved deployer hostname")
	}
	client, err := m.repairClient(cfg)
	if err != nil {
		return bootstrapApp{}, errors.New("cannot configure TrueNAS client for deployer repair")
	}
	compose, err := client.DeployerCompose(ctx, state.DeployerApp)
	if err != nil {
		return bootstrapApp{}, err
	}
	connection, hostRoot, port, err := parseBootstrapCompose(compose)
	if err != nil {
		return bootstrapApp{}, err
	}
	if !bootstrapEndpointMatches(connection.Endpoint, deployerURL) ||
		(deployerURL.Port() != "" && deployerURL.Port() != strconv.Itoa(port)) {
		return bootstrapApp{}, errors.New("existing TrueNAS Compose endpoint or published port differs from bootstrap state")
	}
	updateConfig := connection.config(apiKey)
	updateConfig.CAFile = cfg.CAFile
	client, err = m.repairClient(updateConfig)
	if err != nil {
		return bootstrapApp{}, errors.New("cannot configure TrueNAS client with the existing deployer settings")
	}
	ghcr := parseBootstrapGHCR(compose)
	return bootstrapApp{
		client: client, connection: connection, previous: compose,
		desired: bootstrapComposeWithGHCR(hostRoot, connection.Endpoint, connection.Username, connection.InsecureSkipVerify, port, ghcr),
	}, nil
}

func bootstrapEndpointMatches(endpoint string, deployerURL *url.URL) bool {
	u, err := url.Parse(endpoint)
	return err == nil && u.Scheme == "wss" && u.User == nil && u.RawQuery == "" && u.Fragment == "" &&
		strings.EqualFold(u.Hostname(), deployerURL.Hostname())
}

func (m *BootstrapManager) repairClient(cfg TrueNASConfig) (trueNASDeployerRepairClient, error) {
	var client TrueNASBootstrapClient
	var err error
	if m.NewClient == nil {
		client, err = newTrueNASClient(cfg)
	} else {
		client, err = m.NewClient(cfg)
	}
	if err != nil {
		return nil, err
	}
	repair, ok := client.(trueNASDeployerRepairClient)
	if !ok {
		return nil, errors.New("TrueNAS client cannot inspect and update the existing deployer")
	}
	return repair, nil
}

func parseBootstrapCompose(compose string) (bootstrapConnection, string, int, error) {
	var config struct {
		Services struct {
			Deployer struct {
				Environment struct {
					Endpoint string `yaml:"RUNNERHUB_TRUENAS_URL"`
					Username string `yaml:"RUNNERHUB_TRUENAS_USERNAME"`
					Insecure string `yaml:"RUNNERHUB_TRUENAS_TLS_INSECURE_SKIP_VERIFY"`
				}
				Ports []struct {
					Published string
					Target    int
				}
				Volumes []struct {
					Type   string
					Source string
					Target string
				}
			}
		}
	}
	if !isRunnerHubDeployerCompose(compose) || yaml.Unmarshal([]byte(compose), &config) != nil {
		return bootstrapConnection{}, "", 0, errors.New("existing app does not have recognizable RunnerHub deployer Compose")
	}
	service := config.Services.Deployer
	connection := bootstrapConnection{Endpoint: service.Environment.Endpoint, Username: service.Environment.Username}
	if insecure := service.Environment.Insecure; insecure != "" {
		var err error
		connection.InsecureSkipVerify, err = strconv.ParseBool(insecure)
		if err != nil {
			return bootstrapConnection{}, "", 0, errors.New("existing deployer Compose has an invalid TrueNAS TLS setting")
		}
	}
	if connection.Username == "" || len(service.Ports) != 1 || service.Ports[0].Target != 8080 {
		return bootstrapConnection{}, "", 0, errors.New("existing deployer Compose is missing the TrueNAS service user or published port")
	}
	port, err := strconv.Atoi(service.Ports[0].Published)
	if err != nil || port < 1024 || port > 65535 {
		return bootstrapConnection{}, "", 0, errors.New("existing deployer Compose has an invalid published port")
	}
	for _, mount := range service.Volumes {
		if mount.Target != "/data" || mount.Type != "bind" {
			continue
		}
		hostRoot, ok := strings.CutSuffix(mount.Source, "/data")
		if ok && filepath.Base(hostRoot) == "deployer-bootstrap" && validateHostDataPath(hostRoot) == nil {
			return connection, hostRoot, port, nil
		}
	}
	return bootstrapConnection{}, "", 0, errors.New("existing deployer Compose is missing its bootstrap data bind mount")
}

func (m *BootstrapManager) applyRepair(ctx context.Context, state bootstrapState, app bootstrapApp, snapshots []bootstrapFileSnapshot, policy, key []byte) error {
	update := state.RepairPending || !equalBootstrapCompose(app.previous, app.desired) ||
		!bytes.Equal(policy, snapshots[1].data) || !bytes.Equal(key, snapshots[2].data) ||
		snapshots[1].mode != 0600 || snapshots[2].mode != 0600
	if !update {
		code, err := m.probeBootstrapURL(ctx, state.DeployerURL, "/api/v1/deployments/"+state.TargetID+"/capabilities")
		update = err == nil && code == http.StatusMethodNotAllowed
	}
	state.TrueNAS = &app.connection
	state.RepairPending = update
	stateBytes, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	err = applyBootstrapFiles(snapshots, [][]byte{append(stateBytes, '\n'), policy, key}, func() error {
		if !update {
			return nil
		}
		return app.client.UpdateDeployerApp(ctx, state.DeployerApp, app.previous, app.desired)
	})
	if err != nil {
		// SCALE can store the new Compose before its job fails to recreate
		// the containers. Restore that config after the files are restored.
		if errors.Is(err, errDeployerUpdateJobFailed) && !equalBootstrapCompose(app.previous, app.desired) {
			if restoreErr := app.restoreCompose(ctx, state.DeployerApp); restoreErr != nil {
				return errors.Join(err, restoreErr)
			}
		}
		return err
	}
	if !update {
		return nil
	}
	state.RepairPending = false
	stateBytes, err = json.MarshalIndent(state, "", "  ")
	if err != nil {
		return err
	}
	if err := writePrivateFile(snapshots[0].path, append(stateBytes, '\n')); err != nil {
		return fmt.Errorf("record completed deployer repair: %w", err)
	}
	return nil
}

func (app bootstrapApp) restoreCompose(ctx context.Context, name string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	current, err := app.client.DeployerCompose(ctx, name)
	if err != nil {
		return errors.New("cannot verify TrueNAS Compose after the failed repair")
	}
	if equalBootstrapCompose(current, app.previous) {
		return nil
	}
	if !equalBootstrapCompose(current, app.desired) {
		return errors.New("TrueNAS Compose changed during the failed repair; review it before retrying")
	}
	if err := app.client.UpdateDeployerApp(ctx, name, current, app.previous); err != nil {
		return errors.New("could not restore the previous TrueNAS Compose; inspect the app before retrying")
	}
	return nil
}
