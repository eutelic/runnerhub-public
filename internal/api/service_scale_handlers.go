package api

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

type scaleSetStatusResponse struct {
	PoolID    string    `json:"poolId"`
	State     string    `json:"state"`
	Detail    string    `json:"detail,omitempty"`
	UpdatedAt time.Time `json:"updatedAt"`
	// Jobs is nil if the listener did not say, as listeners from before
	// automatic wake never do. That is not the same as no jobs.
	Jobs *listenerJobs `json:"jobs,omitempty"`
	// readySince is when the listener last became ready, as seen by this
	// process. It is zero while the listener is in any other state.
	readySince time.Time
}

// listenerJobs is what GitHub last told a pool's listener.
type listenerJobs struct {
	// Available is GitHub's count of jobs available to the scale set.
	Available  int       `json:"available"`
	ObservedAt time.Time `json:"observedAt"`
}

type scaleSetStatusRequest struct {
	PoolID string `json:"poolId"`
	State  string `json:"state"`
	Detail string `json:"detail,omitempty"`
	Jobs   *struct {
		Available int `json:"available"`
		// AgeSeconds is relative, so the two clocks need not agree.
		AgeSeconds int `json:"ageSeconds"`
	} `json:"jobs,omitempty"`
}

func (in scaleSetStatusRequest) listenerJobs(now time.Time) *listenerJobs {
	if in.State != "ready" || in.Jobs == nil || in.Jobs.Available < 0 || in.Jobs.AgeSeconds < 0 {
		return nil
	}
	age := time.Duration(min(in.Jobs.AgeSeconds, 24*60*60)) * time.Second
	return &listenerJobs{Available: in.Jobs.Available, ObservedAt: now.Add(-age)}
}

func (s *Service) setScaleSetStatus(poolID, state, detail string) (scaleSetStatusResponse, bool) {
	return s.recordListenerReport(poolID, state, detail, nil)
}

func (s *Service) recordListenerReport(poolID, state, detail string, jobs *listenerJobs) (scaleSetStatusResponse, bool) {
	v := scaleSetStatusResponse{PoolID: strings.TrimSpace(poolID), State: strings.TrimSpace(state), Detail: truncate(strings.TrimSpace(detail)), Jobs: jobs, UpdatedAt: time.Now().UTC()}
	s.scaleSetStatusMu.Lock()
	if s.scaleSetStatuses == nil {
		s.scaleSetStatuses = map[string]scaleSetStatusResponse{}
	}
	prev, ok := s.scaleSetStatuses[v.PoolID]
	if v.State == "ready" {
		v.readySince = v.UpdatedAt
		if prev.State == "ready" {
			v.readySince = prev.readySince
		}
	}
	changed := !ok || prev.State != v.State || prev.Detail != v.Detail
	s.scaleSetStatuses[v.PoolID] = v
	s.scaleSetStatusMu.Unlock()
	return v, changed
}

func (s *Service) scaleSetStatusSnapshot() map[string]scaleSetStatusResponse {
	s.scaleSetStatusMu.RLock()
	defer s.scaleSetStatusMu.RUnlock()
	return maps.Clone(s.scaleSetStatuses)
}

func (s *Service) scaleSetStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s.scaleSetStatusMu.RLock()
		out := make([]scaleSetStatusResponse, 0, len(s.scaleSetStatuses))
		for _, v := range s.scaleSetStatuses {
			out = append(out, v)
		}
		s.scaleSetStatusMu.RUnlock()
		writeJSON(w, 200, out)
		return
	}
	var in scaleSetStatusRequest
	if !decode(w, r, &in) {
		return
	}
	in.PoolID = strings.TrimSpace(in.PoolID)
	in.State = strings.ToLower(strings.TrimSpace(in.State))
	if in.PoolID == "" {
		problem(w, 400, errors.New("poolId is required"))
		return
	}
	switch in.State {
	case "pending", "starting", "ready", "backing_off", "error":
	default:
		problem(w, 400, errors.New("invalid scale-set state"))
		return
	}
	pool, err := s.Store.GetPool(r.Context(), in.PoolID)
	if err != nil {
		problem(w, 404, errors.New("runner pool not found"))
		return
	}
	if pool.ScaleSetDisabled {
		problem(w, http.StatusConflict, errors.New("scale set is disabled"))
		return
	}
	v, changed := s.recordListenerReport(in.PoolID, in.State, in.Detail, in.listenerJobs(time.Now().UTC()))
	if changed {
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: actor(r.Context()), Action: "scaleset_status", ResourceType: "pool", ResourceID: in.PoolID, Result: in.State, SafeDetail: v.Detail})
	}
	writeJSON(w, 200, v)
}

type scaleSetConfigResponse struct {
	RegistrationURL   string   `json:"registrationUrl"`
	Name              string   `json:"name"`
	Labels            []string `json:"labels,omitempty"`
	RunnerGroup       string   `json:"runnerGroup,omitempty"`
	PoolID            string   `json:"poolId"`
	MinRunners        int      `json:"minRunners"`
	MaxRunners        int      `json:"maxRunners"`
	AppInstallationID int64    `json:"appInstallationId"`

	RunnerGroupID       int64    `json:"runnerGroupId,omitempty"`
	AllowedRepositories []string `json:"allowedRepositories,omitempty"`

	// SessionRefresh changes when the stuck-job watchdog wants the listener to
	// reopen its GitHub message session. Listeners restart on any change.
	SessionRefresh string `json:"sessionRefresh,omitempty"`
}

const installationRetryHint = " RunnerHub also retries this automatically while the GitHub App is installed on the repository."

func missingInstallationDetail(p core.RunnerPool) string {
	if p.Scope.Kind == core.ScopeOrganization {
		return "GitHub App installation mapping is missing; reconnect the organization before enabling this shared pool."
	}
	if p.Scope.Kind == core.ScopeRepository && isPublisherPool(p) {
		return "GitHub App installation mapping is missing for this publisher. In Repositories, open Publisher runner and enable or disable the publisher." + installationRetryHint
	}
	return "GitHub App installation mapping is missing; reconnect this repository to register its scale set." + installationRetryHint
}

// scaleSetGroup returns the verified organization runner group, or nil for a
// repository pool. Organization pools get the same shared-pool checks as
// onboarding: isolation allowlist, binding, and routing conflicts.
func (s *Service) scaleSetGroup(ctx context.Context, p core.RunnerPool, pools []core.RunnerPool) (*githubrunner.RunnerGroup, error) {
	if p.EffectiveTrust() != core.TrustTrusted {
		return nil, core.ErrUntrustedIsolation
	}
	if err := s.Policy.ValidatePool(p); err != nil {
		return nil, err
	}
	if p.Scope.Kind == core.ScopeOrganization {
		if len(p.AllowedRepositories) == 0 {
			return nil, errors.New("organization pool needs an explicit private repository allowlist and verified runner group")
		}
		if err := s.checkOrganizationPool(p, pools); err != nil {
			return nil, err
		}
	}
	posture, err := s.checkAssignment(ctx, p, true)
	if err != nil {
		return nil, err
	}
	if !posture.Safe || len(posture.Warnings) > 0 {
		return nil, errors.New(strings.Join(append(posture.Reasons, posture.Warnings...), "; "))
	}
	if p.Scope.Kind == core.ScopeRepository {
		return nil, nil
	}
	if posture.RunnerGroup == nil || strings.TrimSpace(posture.RunnerGroup.Name) == "" || posture.RunnerGroup.ID != p.RunnerGroupID {
		return nil, errors.New("organization runner group name could not be verified")
	}
	return posture.RunnerGroup, nil
}

func (s *Service) scaleSetConfigs(w http.ResponseWriter, r *http.Request) {
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, 500, err)
		return
	}
	refreshes, err := s.sessionRefreshes(r.Context())
	if err != nil {
		// Without the stored values every refreshed listener would restart.
		// An error makes the manager keep its current listeners instead.
		problem(w, 500, err)
		return
	}
	out := []scaleSetConfigResponse{}
	for _, p := range pools {
		if p.Scope.Kind != core.ScopeRepository && p.Scope.Kind != core.ScopeOrganization {
			continue
		}
		if p.EffectiveTrust() == core.TrustUntrusted {
			s.setScaleSetStatus(p.ID, "disabled", core.ErrUntrustedIsolation.Error())
			continue
		}
		if p.ScaleSetDisabled {
			detail := "scale set is disabled; re-enable this publisher or profile to register its listener"
			status, changed := s.setScaleSetStatus(p.ID, "disabled", detail)
			if changed {
				_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: "control", Action: "scaleset_configuration", ResourceType: "pool", ResourceID: p.ID, Result: "disabled", SafeDetail: status.Detail})
			}
			continue
		}
		if p.GitHubInstallationID <= 0 {
			detail := missingInstallationDetail(p)
			status, changed := s.setScaleSetStatus(p.ID, "error", detail)
			if changed {
				_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: "control", Action: "scaleset_configuration", ResourceType: "pool", ResourceID: p.ID, Result: "error", SafeDetail: status.Detail})
			}
			continue
		}
		group, err := s.scaleSetGroup(r.Context(), p, pools)
		if err != nil {
			status, changed := s.setScaleSetStatus(p.ID, "error", "assignment security check failed: "+truncate(publicerr.Reason("scaleset_configuration for pool "+p.ID, err)))
			if changed {
				_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{Actor: "control", Action: "scaleset_configuration", ResourceType: "pool", ResourceID: p.ID, Result: "error", SafeDetail: status.Detail})
			}
			continue
		}
		cfg := scaleSetConfigResponse{
			RegistrationURL: "https://github.com/" + p.Scope.Owner + "/" + p.Scope.Repository,
			Name:            firstNonEmpty(strings.TrimSpace(p.ScaleSetName), "runnerhub"), Labels: p.Labels, PoolID: p.ID,
			MinRunners: p.WarmCeiling(), MaxRunners: p.MaxConcurrency, AppInstallationID: p.GitHubInstallationID, SessionRefresh: refreshes[p.ID],
		}
		if p.Scope.Kind == core.ScopeOrganization {
			// A disable or edit may have committed during GitHub preflight.
			if s.confirmOrganizationPool(r.Context(), p) != nil {
				continue
			}
			cfg.RegistrationURL = "https://github.com/" + p.Scope.Owner
			cfg.RunnerGroup = group.Name
			cfg.RunnerGroupID = group.ID
			cfg.AllowedRepositories = p.AllowedRepositories
		}
		out = append(out, cfg)
	}
	writeJSON(w, 200, out)
}
func (s *Service) runnerGroups(w http.ResponseWriter, r *http.Request) {
	if s.Catalog == nil {
		problem(w, 503, errors.New("github catalog is not configured"))
		return
	}
	v, err := s.Catalog.ListRunnerGroups(r.Context(), r.URL.Query().Get("org"))
	if err != nil {
		problem(w, 502, orgRunnerAccessError(err))
		return
	}
	writeJSON(w, 200, v)
}
func (s *Service) audit(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	v, err := s.Store.ListAudit(r.Context(), limit)
	if err != nil {
		problem(w, 500, err)
		return
	}
	writeJSON(w, 200, v)
}
func (s *Service) metrics(w http.ResponseWriter, r *http.Request) {
	current := telemetry.Snapshot{Scope: "process-local-volatile"}
	if s.Metrics != nil {
		current = s.Metrics.Snapshot()
	}
	response := struct {
		telemetry.Snapshot
		ProviderDeleteHistory *store.ProviderDeleteSummary `json:"providerDeleteHistory,omitempty"`
	}{Snapshot: current}
	if reader, ok := s.Store.(store.ProviderDeleteSummaryReader); ok {
		summary, err := reader.ProviderDeleteSummary(r.Context())
		if err != nil {
			problem(w, http.StatusInternalServerError, errors.New("failed to load durable provider-delete evidence"))
			return
		}
		response.ProviderDeleteHistory = &summary
	}
	writeJSON(w, 200, response)
}
