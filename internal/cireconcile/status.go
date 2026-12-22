package cireconcile

import (
	"errors"
	"sync"
	"time"
)

// DefaultAnalyticsLookback matches RunnerHub's default CI Efficiency dashboard
// window so deterministic findings are not silently drawn from a much shorter
// period than the execution totals they accompany.
const DefaultAnalyticsLookback = 30 * 24 * time.Hour

type StatusSnapshot struct {
	LastAttemptAt time.Time
	LastSuccessAt time.Time
	LastError     string
	Lookback      time.Duration
	// BlockedWorkers maps, per normalized owner/repository, each worker the
	// most recent pass skipped because its workflow run is quarantined, to
	// that run and the quarantine reason. A pass can succeed while every run
	// is blocked, so this is the signal that distinguishes "no waste proven"
	// from "nothing analyzed". Workers analyzed from stored metadata are not
	// listed even when another attempt of the same run is blocked.
	BlockedWorkers map[string]map[string]BlockedWorker
}

// BlockedWorker is a worker skipped because its run is quarantined.
type BlockedWorker struct {
	RunID  int64
	Reason string
}

type Status struct {
	mu       sync.RWMutex
	snapshot StatusSnapshot
}

func NewStatus(lookback time.Duration) *Status {
	if lookback <= 0 {
		lookback = DefaultAnalyticsLookback
	}
	return &Status{snapshot: StatusSnapshot{Lookback: lookback}}
}

func (s *Status) Snapshot() StatusSnapshot {
	if s == nil {
		return StatusSnapshot{}
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := s.snapshot
	out.BlockedWorkers = copyBlockedWorkers(s.snapshot.BlockedWorkers)
	return out
}

// BlockedRunsFor returns the number of distinct blocked runs per quarantine
// reason recorded for one repository by the most recent pass, or nil when
// none were blocked.
func (s StatusSnapshot) BlockedRunsFor(repository string) map[string]int {
	workers := s.BlockedWorkers[normalizeRepository(repository)]
	if len(workers) == 0 {
		return nil
	}
	runs := map[string]map[int64]bool{}
	for _, blocked := range workers {
		if runs[blocked.Reason] == nil {
			runs[blocked.Reason] = map[int64]bool{}
		}
		runs[blocked.Reason][blocked.RunID] = true
	}
	out := make(map[string]int, len(runs))
	for reason, ids := range runs {
		out[reason] = len(ids)
	}
	return out
}

// BlockedWorkersFor returns the workers of one repository the most recent
// pass skipped, keyed by worker ID, or nil when none were skipped.
func (s StatusSnapshot) BlockedWorkersFor(repository string) map[string]BlockedWorker {
	workers := s.BlockedWorkers[normalizeRepository(repository)]
	if len(workers) == 0 {
		return nil
	}
	out := make(map[string]BlockedWorker, len(workers))
	for id, blocked := range workers {
		out[id] = blocked
	}
	return out
}

func (s *Status) recordBlocked(blocked map[string]map[string]BlockedWorker) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.snapshot.BlockedWorkers = copyBlockedWorkers(blocked)
	s.mu.Unlock()
}

func copyBlockedWorkers(in map[string]map[string]BlockedWorker) map[string]map[string]BlockedWorker {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]map[string]BlockedWorker, len(in))
	for repository, workers := range in {
		copied := make(map[string]BlockedWorker, len(workers))
		for id, blocked := range workers {
			copied[id] = blocked
		}
		out[repository] = copied
	}
	return out
}

func (s *Status) begin(at time.Time, lookback time.Duration) {
	if s == nil {
		return
	}
	if lookback <= 0 {
		lookback = DefaultAnalyticsLookback
	}
	s.mu.Lock()
	s.snapshot.LastAttemptAt = at.UTC()
	s.snapshot.Lookback = lookback
	s.mu.Unlock()
}

func (s *Status) finish(at time.Time, err error) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		// Detailed reconciliation errors remain in the sanitized audit stream.
		// The dashboard only needs a safe health signal.
		s.snapshot.LastError = "CI metadata reconciliation failed; see audit log"
		if errors.Is(err, errWorkflowReadDenied) {
			s.snapshot.LastError = "GitHub denied workflow file access. Check the GitHub App’s Contents read permission and repository access. See the audit log for details."
		}
		return
	}
	s.snapshot.LastSuccessAt = at.UTC()
	s.snapshot.LastError = ""
}
