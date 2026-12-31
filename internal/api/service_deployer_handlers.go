package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	deployerStatusCacheTTL     = 15 * time.Second
	deployerStatusProbeTimeout = 10 * time.Second
)

type deployerStatusCacheEntry struct {
	status    deployer.BootstrapStatus
	expiresAt time.Time
	valid     bool
}

type deployerStatusFlight struct {
	done   chan struct{}
	gen    uint64
	status deployer.BootstrapStatus
}

var errDeployerOperationActive = errors.New("another deployer install or repair operation is still active; inspect GET /api/v1/operations")

// errDeployerDisabled answers every TrueNAS redeployer request while
// DeployerBootstrap is nil.
var errDeployerDisabled = errors.New("the TrueNAS redeployer is turned off on this RunnerHub (RUNNERHUB_DEPLOYER_ENABLED)")

func (s *Service) invalidateDeployerStatusCache() {
	s.deployerStatusMu.Lock()
	s.deployerStatusGen++
	s.deployerStatusCache = deployerStatusCacheEntry{}
	s.deployerStatusFlight = nil
	s.deployerStatusMu.Unlock()
}

func (s *Service) cachedDeployerStatus(ctx context.Context) (deployer.BootstrapStatus, error) {
	now := time.Now().UTC()
	s.deployerStatusMu.Lock()
	if s.deployerStatusCache.valid && s.deployerStatusCache.expiresAt.After(now) {
		status := s.deployerStatusCache.status
		s.deployerStatusMu.Unlock()
		return status, nil
	}
	flight := s.deployerStatusFlight
	if flight == nil {
		flight = &deployerStatusFlight{done: make(chan struct{}), gen: s.deployerStatusGen}
		s.deployerStatusFlight = flight
		go s.runDeployerStatusProbe(ctx, flight)
	}
	done := flight.done
	s.deployerStatusMu.Unlock()
	select {
	case <-done:
		return flight.status, nil
	case <-ctx.Done():
		return deployer.BootstrapStatus{}, ctx.Err()
	}
}

func (s *Service) runDeployerStatusProbe(requestCtx context.Context, flight *deployerStatusFlight) {
	probeCtx, cancel := context.WithTimeout(context.WithoutCancel(requestCtx), deployerStatusProbeTimeout)
	defer cancel()
	status := s.DeployerBootstrap.Status(probeCtx)

	s.deployerStatusMu.Lock()
	flight.status = status
	if probeCtx.Err() == nil && s.deployerStatusGen == flight.gen {
		s.deployerStatusCache = deployerStatusCacheEntry{
			status:    status,
			expiresAt: time.Now().UTC().Add(deployerStatusCacheTTL),
			valid:     true,
		}
	}
	if s.deployerStatusFlight == flight {
		s.deployerStatusFlight = nil
	}
	close(flight.done)
	s.deployerStatusMu.Unlock()
}

func (s *Service) deployerStatus(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		// The dashboard hides its Deployments page for everyone when the
		// feature is off, so the refusal says which of the two it is.
		if s.DeployerBootstrap == nil {
			problem(w, 403, errDeployerDisabled)
			return
		}
		problem(w, 403, errors.New("deployer configuration requires admin access"))
		return
	}
	if s.DeployerBootstrap == nil {
		writeJSON(w, 200, deployer.BootstrapStatus{Disabled: true, Detail: errDeployerDisabled.Error()})
		return
	}
	status, err := s.cachedDeployerStatus(r.Context())
	if err != nil {
		return
	}
	writeJSON(w, 200, status)
}
func (s *Service) installDeployer(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, 403, errors.New("deployer installation requires admin access"))
		return
	}
	// The deployer sends the control plane's admin key to the health URL's
	// host, so choosing that URL must not be open to a revocable grant.
	if !auth.PrincipalFrom(r.Context()).CanActAsOwner() {
		problem(w, 403, errors.New("only the RunnerHub owner can install the deployer"))
		return
	}
	if s.DeployerBootstrap == nil {
		problem(w, 503, errDeployerDisabled)
		return
	}
	var in deployer.BootstrapRequest
	if !decode(w, r, &in) {
		return
	}
	port := in.Port
	if port == 0 {
		port = defaultRedeployerPort
	}
	if strings.TrimSpace(in.PortCheckHostID) == "" {
		problem(w, http.StatusServiceUnavailable, errors.New("select the enrolled Docker host that matches this TrueNAS URL; install is blocked until host-side port preflight is available"))
		return
	}
	portResult, err := s.probeTrueNASHostPort(r.Context(), in.PortCheckHostID, port)
	if err != nil {
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "preflight_deployer_port", ResourceType: "host", ResourceID: in.PortCheckHostID, Result: "unknown", SafeDetail: fmt.Sprintf("port %d: %s", port, truncate(err.Error()))})
		problem(w, http.StatusServiceUnavailable, err)
		return
	}
	if portResult.Status != "available" {
		// The existing standalone deployer legitimately owns its listening
		// port during an in-place upgrade. Only bypass the collision guard
		// for the previously configured host + port, when a live deployer
		// answers both health and the expected deployer protocol.
		// EnsureCustomApp still verifies the TrueNAS app's Compose identity
		// before permitting any update of that app.
		sameAppUpgrade := false
		if portResult.Status == "occupied" && s.DeployerBootstrap.MatchesConfiguredPort(in.Endpoint, port) {
			status := s.DeployerBootstrap.Status(r.Context())
			// An old-but-live deployer cannot pass the new readiness check.
			// Its explicit 405 is acceptable during a controlled upgrade.
			sameAppUpgrade = status.Configured && status.DeployerApp == "runnerhub-deployer" &&
				(status.Healthy || strings.Contains(status.Detail, "capabilities returned 405"))
		}
		if !sameAppUpgrade {
			_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "preflight_deployer_port", ResourceType: "host", ResourceID: in.PortCheckHostID, Result: "occupied", SafeDetail: fmt.Sprintf("port %d is occupied", port)})
			s.deployerPortConflict(w, r, in, port, "another listener on the TrueNAS host", "; to update an existing deployer, use its original TrueNAS endpoint and port")
			return
		}
	}
	opID, ok := s.beginDeployerOperation(w, r, store.OperationKindDeployerInstall, in.PortCheckHostID,
		"Installing or upgrading the standalone RunnerHub deployer; no step-level progress is reported.")
	if !ok {
		return
	}
	result, err := s.DeployerBootstrap.Install(r.Context(), in)
	s.invalidateDeployerStatusCache()
	s.finishDeployerOperation(context.WithoutCancel(r.Context()), opID, store.OperationKindDeployerInstall, in.PortCheckHostID, err != nil)
	if errors.Is(err, deployer.ErrAppPortConflict) {
		// Either the TrueNAS app.used_ports preflight rejected the port (no
		// app call, no secret writes) or the install job lost a bind race.
		source := "a TrueNAS app"
		if conflict, ok := deployer.AsPortConflict(err); ok {
			source = conflict.Source
		}
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "install_deployer", ResourceType: "deployment", ResourceID: "runnerhub-deployer", Result: "port_conflict", SafeDetail: fmt.Sprintf("port %d is occupied", port)})
		s.deployerPortConflict(w, r, in, port, source, "")
		return
	}
	if err != nil {
		// Not logged either: TrueNAS can echo request arguments in its errors.
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "install_deployer", ResourceType: "deployment", ResourceID: "runnerhub-deployer", Result: "error", SafeDetail: "installation failed; the error was returned to the owner who started it"})
		problemForRequester(w, 502, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "install_deployer", ResourceType: "deployment", ResourceID: result.DeployerApp, Result: "ok", SafeDetail: result.DeployerURL})
	writeJSON(w, 201, result)
}

func (s *Service) repairDeployer(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("deployer repair requires admin access"))
		return
	}
	if s.DeployerBootstrap == nil {
		problem(w, http.StatusServiceUnavailable, errDeployerDisabled)
		return
	}
	event := core.AuditEvent{Actor: actor(r.Context()), Action: "repair_deployer", ResourceType: "deployment", ResourceID: "runnerhub-deployer", Result: "ok"}
	opID, ok := s.beginDeployerOperation(w, r, store.OperationKindDeployerRepair, "",
		"Repairing the standalone RunnerHub deployer in place; no step-level progress is reported.")
	if !ok {
		return
	}
	result, err := s.DeployerBootstrap.Repair(r.Context())
	s.invalidateDeployerStatusCache()
	s.finishDeployerOperation(context.WithoutCancel(r.Context()), opID, store.OperationKindDeployerRepair, "", err != nil)
	if err != nil {
		event.Result = "error"
	}
	if s.Store != nil {
		_ = s.Store.AppendAudit(r.Context(), event)
	}
	if err != nil {
		code := http.StatusBadGateway
		if errors.Is(err, deployer.ErrBootstrapNotConfigured) {
			code = http.StatusConflict
		}
		problemForRequester(w, code, err)
		return
	}
	writeJSON(w, http.StatusOK, result)
}

func (s *Service) mcpDeployerStatus(w http.ResponseWriter, r *http.Request) {
	if s.DeployerBootstrap == nil {
		writeJSON(w, http.StatusOK, deployer.BootstrapDiagnostics{
			BootstrapStatus: deployer.BootstrapStatus{Disabled: true, Detail: errDeployerDisabled.Error()},
			Capabilities:    deployer.BootstrapCapabilities{Source: "local_bootstrap_files"},
		})
		return
	}
	writeJSON(w, http.StatusOK, s.DeployerBootstrap.Diagnostics(r.Context()))
}
