package api

import (
	"errors"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

// poolHealthAll shares one placement snapshot across all pool diagnoses.
// Historical runtime state cannot establish current host eligibility.
func (s *Service) poolHealthAll(w http.ResponseWriter, r *http.Request) {
	includeAdmission := r.URL.Query().Get("includeAdmission") == "true"
	if includeAdmission {
		// The scaler role sits outside the human role hierarchy. Never
		// expose cross-pool turns or placement details to a listener.
		switch auth.PrincipalFrom(r.Context()).Role {
		case auth.RoleViewer, auth.RoleOperator, auth.RoleAdmin:
		default:
			problem(w, http.StatusForbidden, errors.New("pool admission diagnostics require read access"))
			return
		}
	}
	pools, err := s.Store.ListPools(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	allPools := pools
	if id := r.URL.Query().Get("pool"); id != "" {
		for _, pool := range pools {
			if pool.ID == id {
				pools = []core.RunnerPool{pool}
				break
			}
		}
		if len(pools) != 1 || pools[0].ID != id {
			problem(w, http.StatusNotFound, errors.New("pool not found"))
			return
		}
	}
	hosts, workers, err := s.Store.PlacementSnapshot(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}

	maintenance, err := s.maintenanceState(r.Context())
	if err != nil {
		problem(w, http.StatusServiceUnavailable, err)
		return
	}
	now := time.Now().UTC()
	includeQueue := r.URL.Query().Get("includeQueue") == "true"
	history := core.RunnerRefusalWindow
	if includeQueue {
		// summarizeRecentPoolQueue and the loop below discard workers with
		// StartedAt before now-7d. Because row updated_at >= StartedAt for all
		// writes, windowing at 7d+24h returns a strict superset with identical output.
		history = 7*24*time.Hour + workerWindowSkewMargin
	}
	historicalWorkers, err := s.listWorkersForWindow(r.Context(), now.Add(-history))
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	refusals := core.RunnerRefusals(historicalWorkers, now)
	demand := s.warmDemandSnapshot(now)
	var admission scheduler.AdmissionDiagnostics
	var statuses map[string]scaleSetStatusResponse
	if includeAdmission {
		admission = scheduler.NewAdmissionDiagnostics(allPools, hosts, workers, demand, s.AdmissionFairness, now)
		statuses = s.scaleSetStatusSnapshot()
	}
	type poolHealthView struct {
		fleet.Health
		poolWarmStatus
		Admission   *scheduler.PoolAdmission `json:"admission,omitempty"`
		RecentQueue *poolQueueEvidence       `json:"recentQueue,omitempty"`
		// RoutingConflicts lists repositories reachable through both a shared
		// organization pool and a dedicated repository pool on one label.
		RoutingConflicts []string `json:"routingConflicts,omitempty"`
	}
	result := make([]poolHealthView, 0, len(pools))
	var historyByPool map[string][]core.Worker
	if includeQueue {
		historyByPool = make(map[string][]core.Worker)
		for _, worker := range historicalWorkers {
			if !worker.StartedAt.Before(now.Add(-7 * 24 * time.Hour)) {
				historyByPool[worker.PoolID] = append(historyByPool[worker.PoolID], worker)
			}
		}
	}
	s.refreshWarmHistory(r.Context(), now, pools...)
	for _, pool := range pools {
		health := fleet.PoolHealth(pool, hosts, workers, now)
		if maintenance.Paused {
			health.MaintenancePaused = true
			health.Healthy = false
			health.Reasons = append(health.Reasons, "RunnerHub maintenance: new CI admissions paused for self-redeployment")
			health.CapacityLimit = min(health.CapacityLimit, health.ActiveWorkers)
		}
		item := poolHealthView{Health: health, poolWarmStatus: s.poolWarmStatusFromMemory(pool, allPools, hosts, workers, demand, maintenance.Paused, now), RoutingConflicts: poolRoutingConflicts(pool, allPools)}
		applyRunnerRefusal(pool, refusals, &item.Health, &item.poolWarmStatus, now)
		if includeAdmission {
			listener := queueListenerEvidence(pool, statuses[pool.ID], now)
			item.Admission = admission.ForPool(pool, listener.ListenerState)
			s.autoWake.explain(item.Admission, pool.ID, hosts, now)
		}
		if historyByPool != nil {
			queue := summarizeRecentPoolQueue(pool.ID, historyByPool[pool.ID], now)
			item.RecentQueue = &queue
		}
		result = append(result, item)
	}
	writeJSON(w, http.StatusOK, result)
}

// poolRoutingConflicts reuses poolsHaveRoutingConflict to name repositories an
// enabled pool shares with a differently scoped pool on the same label.
func poolRoutingConflicts(pool core.RunnerPool, all []core.RunnerPool) []string {
	if pool.ScaleSetDisabled {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if key := strings.ToLower(name); !seen[key] {
			seen[key] = true
			out = append(out, name)
		}
	}
	for _, other := range all {
		if other.ID == pool.ID || other.ScaleSetDisabled {
			continue
		}
		switch {
		case pool.Scope.Kind == core.ScopeRepository && other.Scope.Kind == core.ScopeOrganization:
			if poolsHaveRoutingConflict(other, pool) {
				add(pool.Scope.Owner + "/" + pool.Scope.Repository)
			}
		case pool.Scope.Kind == core.ScopeOrganization && other.Scope.Kind == core.ScopeRepository:
			if poolsHaveRoutingConflict(pool, other) {
				add(other.Scope.Owner + "/" + other.Scope.Repository)
			}
		}
	}
	sort.Strings(out)
	return out
}
