package main

import (
	"context"
	"errors"
	"net/http"
)

var errScaleAdmissionUnconfirmed = errors.New("RunnerHub admission unconfirmed; GitHub registration retained")
var errScaleAdmissionTerminal = errors.New("RunnerHub returned an inactive or mismatched scale worker response: admission is terminal")

func (c runnerHubClient) matchesWorker(w workerResponse, name string, runnerID int64) bool {
	return w.ID != "" && w.PoolID == c.poolID && w.RunnerName == name &&
		w.GitHubRunnerID == runnerID
}

func rejectedScaleAdmission(err error) bool {
	if errors.Is(err, errScaleAdmissionTerminal) {
		return true
	}
	var response *runnerHubHTTPError
	if !errors.As(err, &response) {
		return false
	}
	switch response.StatusCode {
	case http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusConflict:
		return true
	default:
		return false
	}
}

func (c runnerHubClient) createWithRecovery(ctx context.Context, name, jit string, runnerID int64, requireDemand, warm bool) (workerResponse, error) {
	submit := func() (workerResponse, error) {
		worker, err := c.create(ctx, name, jit, runnerID, requireDemand, warm)
		if err != nil {
			return workerResponse{}, err
		}
		if c.matchesWorker(worker, name, runnerID) {
			if activeState(worker.State) {
				return worker, nil
			}
			switch worker.State {
			case "completed", "failed", "cleanup_pending", "deleting", "deleted":
				return workerResponse{}, errScaleAdmissionTerminal
			}
		}
		return workerResponse{}, errors.New("RunnerHub returned an inactive or mismatched scale worker response")
	}
	worker, err := submit()
	if err == nil || rejectedScaleAdmission(err) {
		return worker, err
	}

	// A lost response can hide a committed admission. Verify the exact GitHub
	// runner identity before counting a worker or replaying the admission.
	workers, lookupErr := c.nonDeletedWorkers(ctx)
	if lookupErr == nil {
		for _, existing := range workers {
			if c.matchesWorker(existing, name, runnerID) && activeState(existing.State) {
				return existing, nil
			}
		}
	}
	if ctx.Err() != nil {
		return workerResponse{}, errors.Join(errScaleAdmissionUnconfirmed, err, lookupErr, ctx.Err())
	}
	// The controller deduplicates on pool, runner name and GitHub runner ID.
	// Replay those exact values once, without generating a second registration.
	worker, retryErr := submit()
	if retryErr == nil {
		return worker, nil
	}
	// Even a rejected replay does not establish that the first request failed.
	return workerResponse{}, errors.Join(errScaleAdmissionUnconfirmed, err, lookupErr, retryErr)
}

type scaleAdmissionResponse struct {
	Verified bool     `json:"verified"`
	Enabled  bool     `json:"enabled"`
	Healthy  bool     `json:"healthy"`
	Reasons  []string `json:"reasons"`
}

func (c runnerHubClient) reportAdmissionDemand(ctx context.Context, target int, warm bool) (scaleAdmissionResponse, error) {
	var out scaleAdmissionResponse
	err := c.do(ctx, http.MethodPost, "/api/v1/pools/"+c.poolID+"/scale-admission", map[string]any{
		"target": target, "warm": warm,
		"listenerScope": c.listenerScope, "runnerGroupId": c.runnerGroupID,
	}, &out)
	return out, err
}

func (s *scaler) checkAdmission(ctx context.Context, health poolHealthResponse, target int, warm bool) (poolHealthResponse, error) {
	if !warm {
		// Report even if the pool is full so the controller can age the demand.
		s.reportedAdmissionDemand = true
	}
	admission, err := s.hub.reportAdmissionDemand(ctx, target, warm)
	if err != nil {
		return poolHealthResponse{}, err
	}
	// Never infer assignment security from capacity or a legacy response.
	if !admission.Verified {
		health.Healthy, health.Reasons = false, admission.Reasons
		if len(health.Reasons) == 0 {
			return poolHealthResponse{}, errors.New("controller did not verify runner assignment")
		}
		return health, nil
	}
	health.AdmissionFairness = admission.Enabled
	if (warm || admission.Enabled) && !admission.Healthy {
		health.Healthy, health.Reasons = false, admission.Reasons
	}
	return health, nil
}

func (s *scaler) clearAdmissionDemand(ctx context.Context) {
	if !s.reportedAdmissionDemand {
		return
	}
	s.reportedAdmissionDemand = false
	if _, err := s.hub.reportAdmissionDemand(ctx, 0, false); err != nil && ctx.Err() == nil {
		s.logger.Warn("clear RunnerHub admission demand", "pool", s.hub.poolID, "error", err)
	}
}
