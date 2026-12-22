package githubrunner

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// QueuedWorkflowJob is a job GitHub reports as queued, with the run attempt it
// belongs to. WorkflowJob.CreatedAt is its queue clock: GitHub creates a job
// record only once its `needs:` dependencies finish.
type QueuedWorkflowJob struct {
	WorkflowJob
	RunID      int64
	RunAttempt int
}

// maxQueuedRunsPerScan bounds the per-run job requests of one scan. Callers
// advance offset between scans to cover repositories with more active runs.
const maxQueuedRunsPerScan = 10

// ListQueuedWorkflowJobs returns queued jobs from up to maxQueuedRunsPerScan
// active runs created before createdBefore, starting at offset in run ID order
// and wrapping around. The second result is the offset for the next scan.
//
// In-progress runs are included because one job can stay queued while others in
// the same run execute. Only the newest 100 runs per status are considered.
func (b *HTTPBackend) ListQueuedWorkflowJobs(ctx context.Context, scope core.GitHubScope, createdBefore time.Time, offset int) ([]QueuedWorkflowJob, int, error) {
	if err := core.ValidateGitHubScope(scope); err != nil {
		return nil, 0, err
	}
	if scope.Kind != core.ScopeRepository {
		return nil, 0, errors.New("queued job scan requires a repository scope")
	}
	attempts := map[int64]int{}
	for _, status := range []string{"queued", "in_progress"} {
		var response struct {
			WorkflowRuns []struct {
				ID         int64     `json:"id"`
				RunAttempt int       `json:"run_attempt"`
				CreatedAt  time.Time `json:"created_at"`
			} `json:"workflow_runs"`
		}
		path := b.scopeBasePath(scope) + "/actions/runs?status=" + status + "&per_page=100"
		if err := b.doJSON(ctx, scope, http.MethodGet, path, nil, http.StatusOK, &response); err != nil {
			return nil, 0, err
		}
		for _, run := range response.WorkflowRuns {
			// A job is never older than its run, so newer runs cannot
			// contain a job past the threshold.
			if run.ID > 0 && run.RunAttempt > 0 && run.CreatedAt.Before(createdBefore) {
				attempts[run.ID] = run.RunAttempt
			}
		}
	}
	if len(attempts) == 0 {
		return nil, 0, nil
	}
	ids := make([]int64, 0, len(attempts))
	for id := range attempts {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

	count := min(len(ids), maxQueuedRunsPerScan)
	var out []QueuedWorkflowJob
	for i := range count {
		id := ids[(offset+i)%len(ids)]
		jobs, err := b.ListWorkflowJobsAttempt(ctx, scope, id, attempts[id])
		if errors.Is(err, ErrNotFound) {
			continue // The run was deleted after it was listed.
		}
		if err != nil {
			return nil, 0, err
		}
		for _, job := range jobs {
			if job.Status == "queued" {
				out = append(out, QueuedWorkflowJob{WorkflowJob: job, RunID: id, RunAttempt: attempts[id]})
			}
		}
	}
	return out, (offset + count) % len(ids), nil
}
