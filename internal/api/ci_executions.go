package api

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/cievidence"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// ciExecutions returns the job ledger that runnerhub-ci-evidence reads. The
// values are RunnerHub's worker records and GitHub's run metadata. A job cannot
// add or change them.
func (s *Service) ciExecutions(w http.ResponseWriter, r *http.Request) {
	_, window, err := parseCIEfficiencyWindow(r.URL.Query().Get("window"))
	if err != nil {
		problem(w, http.StatusBadRequest, err)
		return
	}
	metadata, ok := s.Store.(store.CIMetadataStore)
	if !ok {
		problem(w, http.StatusNotImplemented, errors.New("this store does not keep workflow run metadata"))
		return
	}
	repository := strings.ToLower(strings.TrimSpace(r.PathValue("owner")) + "/" + strings.TrimSpace(r.PathValue("repo")))
	now := time.Now().UTC()
	start := now.Add(-window)
	workers, err := s.listWorkersForReport(r.Context(), start.Add(-workerWindowSkewMargin))
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	// A job in the window can belong to an older run that was run again.
	runs, err := metadata.ListCIWorkflowRuns(r.Context(), repository, start.Add(-store.CIWorkflowRunRerunWindow), now)
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, cievidence.Ledger{
		Repository: repository, WindowStart: start, WindowEnd: now,
		Executions: successfulExecutions(repositoryJobsInWindow(repository, start, now, workers), runs, hosts),
	})
}

func successfulExecutions(jobs []ciRepoJob, runs []store.CIWorkflowRun, hosts []core.Host) []cievidence.Execution {
	architecture := make(map[string]string, len(hosts))
	for _, host := range hosts {
		architecture[host.ID] = strings.ToLower(strings.TrimSpace(host.Architecture))
	}
	byAttempt := make(map[ciRunAttempt]store.CIWorkflowRun, len(runs))
	for _, run := range runs {
		byAttempt[ciRunAttempt{run.RunID, run.Attempt}] = run
	}
	out := []cievidence.Execution{}
	for _, item := range jobs {
		worker := item.worker
		run, ok := byAttempt[ciRunAttempt{worker.WorkflowRunID, worker.WorkflowRunAttempt}]
		jobID, err := strconv.ParseInt(worker.RESTJobID(), 10, 64)
		// Evidence needs GitHub's own result and a start that was reported.
		if !ok || err != nil || !core.ExplicitSuccess(worker.JobResult) || worker.StartedAtEstimated {
			continue
		}
		out = append(out, cievidence.Execution{
			RunID: run.RunID, Attempt: run.Attempt, JobID: jobID, JobName: strings.TrimSpace(worker.JobName),
			Event: run.Event, WorkflowPath: run.Path, HeadSHA: run.HeadSHA, HeadTreeSHA: run.HeadTreeSHA,
			// The window clips item.job, so take the recorded times.
			StartedAt: worker.StartedAt, CompletedAt: worker.CompletedAt,
			Image: strings.TrimSpace(worker.Image), Isolation: worker.Isolation,
			RunnerOS: strings.ToLower(strings.TrimSpace(worker.GitHubRunnerOS)), Architecture: architecture[worker.HostID],
		})
	}
	return out
}
