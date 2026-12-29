// Package githubqueue reads bounded GitHub Actions queue evidence.
package githubqueue

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// QueuedJob is a bounded, read-only snapshot of a GitHub Actions job.
// Only job IDs, names, states and requested labels are returned; workflow
// logs, secrets and environment variables are not fetched.
type QueuedJob struct {
	ID         int64    `json:"id"`
	CreatedAt  string   `json:"createdAt,omitempty"`
	RunID      int64    `json:"runId"`
	RunURL     string   `json:"runUrl"`
	URL        string   `json:"url"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Labels     []string `json:"labels"`
	RunnerName string   `json:"runnerName,omitempty"`
}

type DelayedRun struct {
	RunID  int64  `json:"runId"`
	Detail string `json:"detail"`
}

type QueuedJobsReport struct {
	DelayedRuns []DelayedRun `json:"delayedRuns,omitempty"`
	Repository  string       `json:"repository"`
	Jobs        []QueuedJob  `json:"jobs"`
	CheckedRuns int          `json:"checkedRuns"`
	Truncated   bool         `json:"truncated"`
}

func AllowsActionsRead(permission string) bool {
	return strings.EqualFold(permission, "read") || strings.EqualFold(permission, "write")
}

// runWithoutJobs says why a run that GitHub lists without any jobs waits.
// createdAt belongs to the original run, so it says nothing about a retry.
func runWithoutJobs(status, createdAt string, attempt int) string {
	switch status {
	case "waiting", "pending":
		return "GitHub reports this workflow as " + status + " with no jobs. The reason is unknown. Open the run to check approvals, environment rules and concurrency groups."
	case "queued":
		created, err := time.Parse(time.RFC3339, createdAt)
		if attempt == 1 && err == nil && !created.IsZero() && time.Since(created) >= 3*time.Minute {
			return "GitHub accepted this run but hasn’t created its jobs yet. RunnerHub has nothing to start. Wait a few minutes, then check again."
		}
	}
	return ""
}

func Read(repository string, runStatuses []string, get func(string, any) error) (QueuedJobsReport, error) {
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return QueuedJobsReport{}, errors.New("invalid repository identifier")
	}
	base := "/repos/" + url.PathEscape(parts[0]) + "/" + url.PathEscape(parts[1]) + "/actions"
	report := QueuedJobsReport{Repository: repository, Jobs: []QueuedJob{}}
	seen := map[int64]bool{}
	for _, runStatus := range runStatuses {
		var runs struct {
			TotalCount   int `json:"total_count"`
			WorkflowRuns []struct {
				ID        int64  `json:"id"`
				HTMLURL   string `json:"html_url"`
				CreatedAt string `json:"created_at"`
				Attempt   int    `json:"run_attempt"`
				Status    string `json:"status"`
			} `json:"workflow_runs"`
		}
		if err := get(base+"/runs?status="+runStatus+"&per_page=5", &runs); err != nil {
			return report, fmt.Errorf("read %s GitHub Actions runs: %w", runStatus, err)
		}
		if len(runs.WorkflowRuns) > 5 {
			runs.WorkflowRuns = runs.WorkflowRuns[:5]
			report.Truncated = true
		}
		if runs.TotalCount > len(runs.WorkflowRuns) {
			report.Truncated = true
		}
		for _, run := range runs.WorkflowRuns {
			if run.ID <= 0 || seen[run.ID] {
				continue
			}
			seen[run.ID] = true
			report.CheckedRuns++
			var jobs struct {
				TotalCount *int `json:"total_count"`
				Jobs       []struct {
					ID         int64    `json:"id"`
					CreatedAt  string   `json:"created_at"`
					Name       string   `json:"name"`
					HTMLURL    string   `json:"html_url"`
					Status     string   `json:"status"`
					Labels     []string `json:"labels"`
					RunnerName string   `json:"runner_name"`
				} `json:"jobs"`
			}
			if err := get(fmt.Sprintf("%s/runs/%d/jobs?per_page=100", base, run.ID), &jobs); err != nil {
				return report, fmt.Errorf("read GitHub Actions jobs for run %d: %w", run.ID, err)
			}
			// Require an explicit empty page, not just no queued jobs after filtering.
			if jobs.TotalCount != nil && *jobs.TotalCount == 0 && jobs.Jobs != nil && len(jobs.Jobs) == 0 && run.Status == runStatus {
				if detail := runWithoutJobs(run.Status, run.CreatedAt, run.Attempt); detail != "" {
					report.DelayedRuns = append(report.DelayedRuns, DelayedRun{RunID: run.ID, Detail: detail})
				}
			}
			if len(jobs.Jobs) > 100 {
				jobs.Jobs = jobs.Jobs[:100]
				report.Truncated = true
			}
			if jobs.TotalCount != nil && *jobs.TotalCount > len(jobs.Jobs) {
				report.Truncated = true
			}
			for _, job := range jobs.Jobs {
				if job.Status != "queued" && job.Status != "waiting" && job.Status != "pending" {
					continue
				}
				report.Jobs = append(report.Jobs, QueuedJob{
					ID: job.ID, RunID: run.ID, RunURL: run.HTMLURL, CreatedAt: job.CreatedAt,
					URL: job.HTMLURL, Name: job.Name, Status: job.Status,
					Labels: job.Labels, RunnerName: job.RunnerName,
				})
			}
		}
	}
	return report, nil
}
