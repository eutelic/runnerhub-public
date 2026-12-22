package api

import (
	"errors"
	"net/http"

	"github.com/eutelic/runnerhub/internal/store"
)

func (s *Service) workerLifecycleEvidence(w http.ResponseWriter, r *http.Request) {
	reader, ok := s.Store.(store.WorkerLifecycleReader)
	if !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("worker lifecycle evidence is unavailable"))
		return
	}
	worker, err := s.Store.GetWorker(r.Context(), r.PathValue("id"))
	if errors.Is(err, store.ErrNotFound) {
		problem(w, http.StatusNotFound, errors.New("worker not found"))
		return
	}
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot read worker lifecycle evidence"))
		return
	}
	evidence, err := reader.ReadWorkerLifecycle(r.Context(), worker.ID, worker.HostID)
	if err != nil {
		problem(w, http.StatusInternalServerError, errors.New("cannot read retained lifecycle evidence"))
		return
	}
	writeJSON(w, http.StatusOK, evidence)
}
