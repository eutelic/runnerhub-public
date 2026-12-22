package stuckjobs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"

	"github.com/rhysd/actionlint"
	"go.yaml.in/yaml/v4"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

func repoScope(repo string) core.GitHubScope {
	owner, name, _ := strings.Cut(repo, "/")
	return core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: name}
}

// started reports whether a runner may have executed any part of a job.
// GitHub fills in started_at for jobs that never ran, so it is not used.
func started(j githubrunner.WorkflowJob) bool {
	if j.RunnerName != "" || len(j.Steps) > 0 {
		return true
	}
	switch j.Status {
	case "queued", "waiting", "pending", "requested":
		return false
	case "completed":
		return j.Conclusion != "skipped" && j.Conclusion != "cancelled"
	}
	return true
}

// freshRun reads the run and its jobs from GitHub. The reason is set when the
// finding is out of date.
func (w *Watchdog) freshRun(ctx context.Context, f Finding) (githubrunner.WorkflowRunMetadata, []githubrunner.WorkflowJob, string, error) {
	scope := repoScope(f.Repo)
	run, err := w.Retry.GitHub.GetWorkflowRun(ctx, scope, f.Job.RunID)
	if errors.Is(err, githubrunner.ErrNotFound) {
		return run, nil, "GitHub no longer shows the run", nil
	}
	if err != nil {
		return run, nil, "", err
	}
	if run.ID != f.Job.RunID || run.Attempt != f.Job.Attempt || run.Status == "completed" {
		return run, nil, "the run has changed since the scan", nil
	}
	jobs, err := w.Retry.GitHub.ListWorkflowJobsAttempt(ctx, scope, f.Job.RunID, f.Job.Attempt)
	if errors.Is(err, githubrunner.ErrNotFound) {
		return run, nil, "GitHub no longer shows the run", nil
	}
	return run, jobs, "", err
}

func queuedJob(f Finding, jobs []githubrunner.WorkflowJob) (Job, string) {
	i := slices.IndexFunc(jobs, func(j githubrunner.WorkflowJob) bool { return j.ID == f.Job.JobID })
	if i < 0 || jobs[i].Status != "queued" || started(jobs[i]) {
		return Job{}, "the job is no longer queued"
	}
	return toJob(f, jobs[i]), ""
}

func toJob(f Finding, j githubrunner.WorkflowJob) Job {
	return Job{RunID: f.Job.RunID, Attempt: f.Job.Attempt, JobID: j.ID, Name: j.Name, Labels: j.Labels, QueuedAt: j.CreatedAt}
}

// unstartedJobs returns the run's queued jobs, or the reason why cancelling
// the run could lose or repeat work.
func unstartedJobs(f Finding, jobs []githubrunner.WorkflowJob) ([]Job, string) {
	if _, reason := queuedJob(f, jobs); reason != "" {
		return nil, reason
	}
	var out []Job
	for _, j := range jobs {
		switch {
		case started(j):
			return nil, "a job in the run has already started or finished"
		case j.Status == "queued":
			out = append(out, toJob(f, j))
		case j.Status == "completed" && j.Conclusion == "skipped":
		default:
			return nil, "a job in the run is waiting for an approval, a concurrency group or something else"
		}
	}
	return out, ""
}

// workflowBlock returns why the run's workflow must not be cancelled and
// re-run. GitHub's jobs API shows neither environments, concurrency groups nor
// runner groups, so this reads the workflow file the run was created from.
func (w *Watchdog) workflowBlock(ctx context.Context, scope core.GitHubScope, run githubrunner.WorkflowRunMetadata) (block, error) {
	switch run.Event {
	case "push", "workflow_dispatch", "schedule":
	default:
		// Other events, such as pull_request, can use a workflow file that is
		// not the one at the run's head commit.
		return attemptBlock("RunnerHub cannot verify the workflow of a run started by " + run.Event), nil
	}
	path, _, _ := strings.Cut(run.Path, "@")
	if !strings.HasPrefix(path, ".github/workflows/") || run.HeadSHA == "" {
		return attemptBlock("the run's workflow file is unknown"), nil
	}
	file, err := w.Retry.GitHub.GetRepositoryFile(ctx, scope, path, run.HeadSHA)
	switch {
	case err == nil:
		return attemptBlock(workflowRisk(file.Content)), nil
	case !githubrunner.RateLimitRetryAt(err).IsZero():
		return block{}, err
	case githubrunner.PermissionDenied(err):
		return repositoryBlock("the GitHub App does not have the optional Contents: read permission, so RunnerHub cannot check the workflow file"), nil
	case errors.Is(err, githubrunner.ErrNotFound):
		return changingBlock("GitHub has no workflow file at the run's commit that the App can see"), nil
	default:
		return changingBlock("GitHub did not return the workflow file; checking again later"), nil
	}
}

// Jobs with these conditions can start when the run is cancelled, or behave
// differently in a second attempt.
var riskyCondition = regexp.MustCompile(`(?i)always|cancelled|failure|run_attempt`)

// workflowRisk accepts only a workflow it fully understands. actionlint reports
// unknown, duplicate and malformed keys as errors.
func workflowRisk(source []byte) string {
	workflow, parseErrors := actionlint.Parse(source)
	if len(parseErrors) > 0 || workflow == nil || len(workflow.Jobs) == 0 || !singleDocument(source) {
		return "RunnerHub could not parse the workflow file"
	}
	if workflow.Concurrency != nil {
		return "the workflow uses a concurrency group"
	}
	for _, job := range workflow.Jobs {
		switch {
		case job == nil:
			return "RunnerHub could not parse the workflow file"
		case job.Environment != nil:
			return "the workflow deploys to an environment"
		case job.Concurrency != nil:
			return "the workflow uses a concurrency group"
		case job.WorkflowCall != nil:
			return "the workflow calls another workflow, which RunnerHub does not check"
		case !literalLabels(job.RunsOn):
			return "the workflow selects its runner by group or expression"
		case job.If != nil && riskyCondition.MatchString(job.If.Value):
			return "a job's if: condition depends on cancellation, failure or the attempt number"
		}
	}
	return ""
}

// literalLabels reports whether runs-on is nothing but plain labels. actionlint
// sets LabelsExpr only when the whole value is one expression, so each label is
// checked for an embedded one.
func literalLabels(r *actionlint.Runner) bool {
	return r != nil && r.Group == nil && r.LabelsExpr == nil && len(r.Labels) > 0 &&
		!slices.ContainsFunc(r.Labels, func(l *actionlint.String) bool {
			return l == nil || l.Value == "" || strings.Contains(l.Value, "${{")
		})
}

// singleDocument rejects further YAML documents, which actionlint ignores.
func singleDocument(source []byte) bool {
	decoder := yaml.NewDecoder(bytes.NewReader(source))
	var document yaml.Node
	return decoder.Decode(&document) == nil && errors.Is(decoder.Decode(&document), io.EOF)
}
