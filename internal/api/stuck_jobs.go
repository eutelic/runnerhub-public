package api

import (
	"context"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/stuckjobs"
)

const stuckJobEventLimit = 50

// StuckJobListener implements stuckjobs.Listeners.
func (s *Service) StuckJobListener(poolID string) stuckjobs.ListenerStatus {
	v := s.scaleSetStatusSnapshot()[poolID]
	return stuckjobs.ListenerStatus{State: v.State, UpdatedAt: v.UpdatedAt, ReadySince: v.readySince}
}

// StuckJobWaitReason implements stuckjobs.Listeners.
func (s *Service) StuckJobWaitReason(pool core.RunnerPool, pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, now time.Time) string {
	diagnostics := scheduler.NewAdmissionDiagnostics(pools, hosts, workers, s.warmDemandSnapshot(now), s.AdmissionFairness, now)
	listener := queueListenerEvidence(pool, s.scaleSetStatusSnapshot()[pool.ID], now)
	row := diagnostics.ForPool(pool, listener.ListenerState)
	if row == nil {
		return "pool_disabled"
	}
	return row.WaitReason
}

// sessionRefreshes returns the latest session refresh requested for each pool.
func (s *Service) sessionRefreshes(ctx context.Context) (map[string]string, error) {
	st, ok := s.Store.(store.StuckJobStore)
	if !ok {
		return nil, nil
	}
	actions, err := st.ListStuckJobActions(ctx)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, a := range actions { // in the order they were requested
		if a.Kind == store.StuckJobRefresh {
			out[a.PoolID] = a.ID
		}
	}
	return out, nil
}

// stuckJobs is the stuck-job watchdog's read-only history for the Diagnostics
// page.
func (s *Service) stuckJobs(w http.ResponseWriter, r *http.Request) {
	st, ok := s.Store.(store.StuckJobStore)
	if !ok {
		writeWatchdogHistory(w, r, s.StuckJobMode, nil)
		return
	}
	writeWatchdogHistory(w, r, s.StuckJobMode, st.ListStuckJobEvents)
}

// infraRetries is the same for jobs lost with their host or worker.
func (s *Service) infraRetries(w http.ResponseWriter, r *http.Request) {
	st, ok := s.Store.(store.InfraRetryStore)
	if !ok {
		writeWatchdogHistory(w, r, s.InfraRetryMode, nil)
		return
	}
	writeWatchdogHistory(w, r, s.InfraRetryMode, st.ListInfraRetryEvents)
}

func writeWatchdogHistory(w http.ResponseWriter, r *http.Request, mode string, list func(context.Context, int) ([]core.AuditEvent, error)) {
	out := struct {
		Mode   string            `json:"mode"`
		Events []core.AuditEvent `json:"events"`
	}{Mode: mode, Events: []core.AuditEvent{}}
	if out.Mode == "" {
		out.Mode = stuckjobs.ModeOff
	}
	if list != nil {
		events, err := list(r.Context(), stuckJobEventLimit)
		if err != nil {
			problem(w, http.StatusInternalServerError, err)
			return
		}
		out.Events = events
	}
	writeJSON(w, http.StatusOK, out)
}
