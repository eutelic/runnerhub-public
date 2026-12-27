package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

// A healthy SDK long poll can take two minutes. A missing listener loses its
// turn after this interval. After a controller restart, listeners re-report
// demand and the existing durable workers still account for host capacity.
const admissionDemandTTL = 3 * time.Minute

type admissionIntent struct {
	scheduler.AdmissionDemand
	expires time.Time
	// admitted counts the workers started in the current turn.
	admitted int
}

type scaleAdmissionResponse struct {
	Verified bool     `json:"verified"`
	Enabled  bool     `json:"enabled"`
	Healthy  bool     `json:"healthy"`
	Reasons  []string `json:"reasons,omitempty"`
}

func (s *Service) scaleAdmission(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Target        *int   `json:"target"`
		Warm          bool   `json:"warm,omitempty"`
		ListenerScope string `json:"listenerScope,omitempty"`
		RunnerGroupID int64  `json:"runnerGroupId,omitempty"`
	}
	if !decode(w, r, &in) {
		return
	}
	if in.Target == nil || *in.Target < 0 {
		problem(w, 400, errors.New("target must be a nonnegative worker count"))
		return
	}

	ctx, poolID := r.Context(), r.PathValue("id")
	if *in.Target == 0 && !in.Warm {
		s.workerScheduleMu.Lock()
		delete(s.admissionIntents, poolID)
		s.workerScheduleMu.Unlock()
		writeJSON(w, 200, scaleAdmissionResponse{Enabled: s.AdmissionFairness})
		return
	}

	pool, err := s.Store.GetPool(ctx, poolID)
	if err != nil {
		problem(w, 404, err)
		return
	}
	// Legacy demand reports can still age their turn. A new listener needs
	// positive verification of the exact GitHub scope and group it will use.
	bound := in.ListenerScope != "" || in.RunnerGroupID != 0
	if bound && !listenerMatchesPool(pool, in.ListenerScope, in.RunnerGroupID) {
		refuseScaleAdmission(w, pool, errors.New("listener scope or runner group differs from the current pool"))
		return
	}
	if err := s.requireSafeSecurity(ctx, pool, ""); err != nil {
		refuseScaleAdmission(w, pool, err)
		return
	}
	if err := s.Policy.ValidatePool(pool); err != nil {
		refuseScaleAdmission(w, pool, err)
		return
	}

	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	if err := s.confirmOrganizationPool(ctx, pool); err != nil {
		problem(w, http.StatusConflict, err)
		return
	}
	out := scaleAdmissionResponse{Enabled: s.AdmissionFairness}
	if err := s.requireAdmissionOpen(ctx); err != nil {
		out.Reasons = []string{truncate(publicerr.Reason("scale admission for pool "+poolID, err))}
		writeJSON(w, 200, out)
		return
	}
	if pool.ScaleSetDisabled {
		delete(s.admissionIntents, poolID)
		out.Reasons = []string{"scale set is disabled"}
		writeJSON(w, 200, out)
		return
	}
	now := time.Now()
	if err := s.requireAcceptedRunner(ctx, pool, now); err != nil {
		// It must not hold a turn that a pool with a working image could use.
		delete(s.admissionIntents, poolID)
		out.Reasons = []string{truncate(err.Error())}
		writeJSON(w, 200, out)
		return
	}
	if in.Warm {
		if _, err := s.selectWarmHost(ctx, pool, now); err != nil {
			out.Reasons = []string{truncate(publicerr.Reason("scale admission for pool "+poolID, err))}
		} else {
			out.Verified, out.Healthy = bound, true
		}
		writeJSON(w, 200, out)
		return
	}
	out.Verified = bound
	s.recordAdmissionIntent(poolID, *in.Target, now)
	if !s.AdmissionFairness {
		writeJSON(w, 200, out)
		return
	}
	if _, err := s.selectAdmissionHost(ctx, pool, true, now); err != nil {
		if !errors.Is(err, scheduler.ErrNoCapacity) {
			problem(w, 500, err)
			return
		}
		out.Reasons = []string{truncate(err.Error())}
	} else {
		out.Healthy = true
	}
	writeJSON(w, 200, out)
}

// The listener reports only that it was refused, so the reason has to be
// visible here. Listeners retry with backoff, which bounds the log volume.
func refuseScaleAdmission(w http.ResponseWriter, pool core.RunnerPool, err error) {
	log.Printf("scale admission refused for pool %s: %q", pool.ID, truncate(err.Error()))
	problem(w, http.StatusForbidden, err)
}

func listenerMatchesPool(pool core.RunnerPool, scope string, groupID int64) bool {
	want := pool.Scope.Owner
	if pool.Scope.Kind == core.ScopeRepository {
		want += "/" + pool.Scope.Repository
	}
	if !strings.EqualFold(want, scope) {
		return false
	}
	// Repository scale sets have no selectable runner group: the listener
	// always resolves GitHub's default group, whatever RunnerGroupID a
	// legacy repository pool stored. Organization pools (including every
	// untrusted pool) must match the configured group exactly.
	if pool.Scope.Kind == core.ScopeRepository {
		return true
	}
	return groupID > 0 && groupID == pool.RunnerGroupID
}

// The admission intent map is guarded by workerScheduleMu, as are preflight,
// host selection and the real worker reservation.
func (s *Service) recordAdmissionIntent(poolID string, target int, now time.Time) {
	if s.admissionIntents == nil {
		s.admissionIntents = make(map[string]admissionIntent)
	}
	intent := s.admissionIntents[poolID]
	if !now.Before(intent.expires) {
		intent.WaitingSince, intent.admitted = now, 0
	}
	intent.Target = target
	intent.expires = now.Add(admissionDemandTTL)
	s.admissionIntents[poolID] = intent
}

func (s *Service) selectAdmissionHost(ctx context.Context, pool core.RunnerPool, requireDemand bool, now time.Time) (scheduler.Decision, error) {
	if !s.AdmissionFairness {
		return s.Scheduler.SelectFreshHost(ctx, pool, now)
	}
	return s.Scheduler.SelectAdmissionHost(ctx, pool, s.liveAdmissionDemand(now), requireDemand, now)
}

func (s *Service) liveAdmissionDemand(now time.Time) map[string]scheduler.AdmissionDemand {
	live := make(map[string]scheduler.AdmissionDemand, len(s.admissionIntents))
	for id, intent := range s.admissionIntents {
		if now.Before(intent.expires) {
			live[id] = intent.AdmissionDemand
		} else {
			delete(s.admissionIntents, id)
		}
	}
	return live
}

// advanceAdmissionTurn counts a committed worker. The pool keeps its place
// until its turn is used up, then moves to the back. Every turn is finite, so
// a weight cannot starve another pool.
func (s *Service) advanceAdmissionTurn(pool core.RunnerPool, now time.Time) {
	intent, ok := s.admissionIntents[pool.ID]
	if !ok {
		return
	}
	intent.admitted++
	if !s.AdmissionFairness || intent.admitted >= pool.AdmissionTurnSize() {
		intent.WaitingSince, intent.admitted = now, 0
	}
	s.admissionIntents[pool.ID] = intent
}
