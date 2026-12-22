package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const admissionAbandonedReason = "unconfirmed scale-set admission abandoned before dispatch"

func (s *Service) scaleEventWorkers(ctx context.Context, poolID, runnerName string) ([]core.Worker, error) {
	if indexed, ok := s.Store.(store.ScaleWorkerEventReader); ok {
		return indexed.ListScaleWorkers(ctx, poolID, runnerName)
	}
	return s.Store.ListWorkers(ctx)
}

// findScaleWorker consults the durable ledger, including deleted workers. The
// lookup must run under Service.workerScheduleMu along with host selection,
// otherwise a redelivered scale-set request could reserve a second slot.
func (s *Service) findScaleWorker(ctx context.Context, poolID, runnerName string) (core.Worker, error) {
	if indexed, ok := s.Store.(store.ScaleWorkerReader); ok {
		return indexed.GetScaleWorker(ctx, poolID, runnerName)
	}
	workers, err := s.Store.ListWorkers(ctx)
	if err != nil {
		return core.Worker{}, err
	}
	var found core.Worker
	matches := 0
	for _, worker := range workers {
		if worker.PoolID == poolID && worker.RunnerName == runnerName {
			found = worker
			matches++
		}
	}
	if matches > 1 {
		return core.Worker{}, fmt.Errorf("ambiguous scale worker identity for pool %q runner %q", poolID, runnerName)
	}
	if matches == 0 {
		return core.Worker{}, store.ErrNotFound
	}
	return found, nil
}

// A runner name alone is not sufficient for retry authentication. The new
// registration must match the same immutable GitHub runner ID, repository,
// and workflow. Legacy requests without an ID fail closed on name collision.
func sameScaleWorkerIdentity(worker core.Worker, poolID, runnerName string, githubRunnerID int64, repository, workflow string) bool {
	return githubRunnerID > 0 &&
		worker.PoolID == poolID &&
		worker.RunnerName == runnerName &&
		worker.GitHubRunnerID == githubRunnerID &&
		worker.Repository == repository &&
		(workflow == "" || worker.WorkflowRef == workflow)
}

// A snapshot alone cannot prove a lost create request will never commit.
// Record the abandoned runner in the existing admission ledger under the
// same lock as enqueueWorker. A delayed request then hits the terminal
// replay check, even after a controller restart. Never change a live worker.
func (s *Service) abandonScaleAdmission(w http.ResponseWriter, r *http.Request, pool core.RunnerPool, in createScaleWorkerRequest) {
	if in.GitHubRunnerID <= 0 || strings.TrimSpace(in.RunnerName) == "" || in.JITConfig != "" ||
		in.RequireDemand || in.Warm || in.Repository != "" || in.Workflow != "" {
		problem(w, http.StatusBadRequest, errors.New("registration recovery requires only a runner name and positive GitHub runner ID"))
		return
	}
	if err := s.fenceScaleAdmission(r.Context(), pool, in.RunnerName, in.GitHubRunnerID); err != nil {
		problem(w, http.StatusConflict, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"poolId": pool.ID, "runnerName": in.RunnerName, "githubRunnerId": in.GitHubRunnerID, "abandoned": true})
}

func (s *Service) fenceScaleAdmission(ctx context.Context, pool core.RunnerPool, name string, id int64) error {
	s.workerScheduleMu.Lock()
	defer s.workerScheduleMu.Unlock()
	worker, err := s.findScaleWorker(ctx, pool.ID, name)
	if err == nil {
		if worker.GitHubRunnerID != id {
			return errors.New("scale worker identity conflict")
		}
		switch worker.State {
		case core.WorkerFailed, core.WorkerCompleted, core.WorkerCleanupPending, core.WorkerDeleting, core.WorkerDeleted:
			return nil
		default:
			return errors.New("scale worker admission already committed")
		}
	}
	if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	var repository string
	if pool.Scope.Kind == core.ScopeRepository {
		repository = pool.Scope.Owner + "/" + pool.Scope.Repository
	}
	now := time.Now().UTC()
	return s.Store.UpsertWorker(ctx, core.Worker{
		ID: "worker-" + randomID(), PoolID: pool.ID, Scope: pool.Scope, Repository: repository, RunnerName: name, GitHubRunnerID: id,
		State: core.WorkerDeleted, CreatedAt: now, UpdatedAt: now, FailureReason: admissionAbandonedReason,
	})
}
