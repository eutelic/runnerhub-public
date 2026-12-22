package deployer

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const outdatedCapabilitiesRoute = "Deployments capabilities route is outdated (HTTP 405)."

type BootstrapDiagnostics struct {
	BootstrapStatus
	Capabilities BootstrapCapabilities  `json:"capabilities"`
	RecentAudit  []BootstrapAuditResult `json:"recentAudit,omitempty"`
}

type BootstrapCapabilities struct {
	AsyncSelfRedeploy bool   `json:"async_self_redeploy"`
	MaintenanceGate   bool   `json:"maintenance_gate"`
	Source            string `json:"source"`
}

type BootstrapAuditResult struct {
	Target      string    `json:"target"`
	App         string    `json:"app"`
	Result      string    `json:"result"`
	CompletedAt time.Time `json:"completedAt"`
}

func (s *BootstrapStatus) markOutdated(reason string) {
	s.Outdated = true
	s.OutdatedReasons = append(s.OutdatedReasons, reason)
}

func (m *BootstrapManager) localBootstrapStatus() BootstrapStatus {
	root := m.bootstrapRoot()
	status := BootstrapStatus{Available: true}
	data, err := os.ReadFile(filepath.Join(root, "state.json"))
	if err != nil {
		if !os.IsNotExist(err) {
			status.Detail = "deployment bootstrap state is unreadable"
		}
		return status
	}
	var state bootstrapState
	if json.Unmarshal(data, &state) != nil || state.DeployerApp != defaultDeployerApp || state.TargetID != defaultTargetID {
		status.Detail = "deployment bootstrap state is invalid"
		return status
	}
	u, err := bootstrapDeployerURL(state.DeployerURL)
	if err != nil {
		status.Detail = err.Error()
		return status
	}
	status.Configured = true
	status.DeployerApp = state.DeployerApp
	status.DeployerURL = u.String()
	status.TargetID = state.TargetID
	status.ConfiguredAt = state.ConfiguredAt
	if state.RepairPending {
		status.markOutdated("A previous deployer repair has yet to finish.")
	}

	key, err := os.ReadFile(filepath.Join(root, "secrets", "runnerhub-maintenance-key"))
	if err != nil || len(bytes.TrimSpace(key)) == 0 {
		status.markOutdated("The standalone deployer maintenance key is missing, unreadable, or empty.")
	} else if token := strings.TrimSpace(m.MaintenanceToken); token != "" && string(bytes.TrimSpace(key)) != token {
		status.markOutdated("The standalone deployer maintenance key differs from the current control-plane key.")
	}
	policy, err := LoadPolicy(filepath.Join(root, "config", "deployments.json"))
	switch {
	case err != nil:
		status.markOutdated("The standalone deployer policy is missing or invalid.")
	case !policy.targets[state.TargetID].SelfRedeploy:
		status.markOutdated("The RunnerHub deployment policy does not enable coordinated self-redeployment.")
	}
	return status
}

func (m *BootstrapManager) httpClient() *http.Client {
	if m.HTTP != nil {
		return m.HTTP
	}
	m.httpOnce.Do(func() {
		m.defaultHTTP = &http.Client{
			Timeout: 3 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	})
	return m.defaultHTTP
}

func (m *BootstrapManager) probeBootstrapURL(ctx context.Context, deployerURL, path string) (int, error) {
	client := m.httpClient()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(deployerURL, "/")+path, nil)
	if err != nil {
		return 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	return resp.StatusCode, nil
}

func (m *BootstrapManager) checkBootstrapHealth(ctx context.Context, status *BootstrapStatus) bool {
	if !status.Configured {
		return false
	}
	code, err := m.probeBootstrapURL(ctx, status.DeployerURL, "/healthz")
	if err != nil {
		status.Detail = "standalone deployer is configured but unreachable"
		return false
	}
	if code != http.StatusOK {
		status.Detail = fmt.Sprintf("standalone deployer health returned HTTP %d", code)
		return false
	}
	return true
}

func (m *BootstrapManager) Status(ctx context.Context) BootstrapStatus {
	status := m.localBootstrapStatus()
	if !m.checkBootstrapHealth(ctx, &status) {
		return status
	}
	// This existing anonymous probe only identifies the route. A 401
	// confirms the expected authentication boundary without proving readiness.
	code, err := m.probeBootstrapURL(ctx, status.DeployerURL, "/api/v1/deployments/"+status.TargetID+"/capabilities")
	switch {
	case err != nil:
		status.Detail = "standalone deployer health succeeded but capabilities route is unreachable"
	case code == http.StatusUnauthorized:
		status.Healthy = true
		status.Detail = "standalone deployer is healthy; authenticated capability readiness is checked by publishing"
	case code == http.StatusMethodNotAllowed:
		status.markOutdated(outdatedCapabilitiesRoute)
		status.Detail = "standalone deployer is outdated: GET self-redeploy capabilities returned 405; update the standalone TrueNAS app"
	case code == http.StatusNotFound:
		status.Detail = "standalone deployer is missing the self-redeploy capabilities route; check the deployed image and URL"
	default:
		status.Detail = fmt.Sprintf("standalone deployer capabilities probe returned unexpected HTTP %d", code)
	}
	return status
}

func (m *BootstrapManager) Diagnostics(ctx context.Context) BootstrapDiagnostics {
	status := m.localBootstrapStatus()
	if m.checkBootstrapHealth(ctx, &status) {
		status.Healthy = true
		status.Detail = "standalone deployer answered its health check"
	}
	ready := status.Configured && !status.Outdated
	return BootstrapDiagnostics{
		BootstrapStatus: status,
		Capabilities:    BootstrapCapabilities{AsyncSelfRedeploy: ready, MaintenanceGate: ready, Source: "local_bootstrap_files"},
		RecentAudit:     recentBootstrapAudit(filepath.Join(m.bootstrapRoot(), "data", "deployments.jsonl")),
	}
}

func recentBootstrapAudit(path string) []BootstrapAuditResult {
	data, err := readDeploymentAuditTail(path)
	if err != nil {
		return nil
	}
	var results []BootstrapAuditResult
	for len(data) != 0 && len(results) < 10 {
		end := bytes.LastIndexByte(data, '\n')
		line := data[end+1:]
		data = data[:max(end, 0)]
		var record deploymentRecord
		if json.Unmarshal(line, &record) != nil || record.CompletedAt.IsZero() || !appNamePattern.MatchString(record.App) {
			continue
		}
		switch record.Result {
		case "success", "failed", "recovery_required":
			target := record.Target
			if !targetIDPattern.MatchString(target) {
				target = ""
			}
			results = append(results, BootstrapAuditResult{
				Target: target, App: record.App, Result: record.Result, CompletedAt: record.CompletedAt,
			})
		}
	}
	return results
}
