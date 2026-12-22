package store

import (
	"context"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
)

type CIExecutionPath struct {
	JobCount int      `json:"jobCount"`
	JobIDs   []string `json:"jobIds"`
	Seconds  float64  `json:"seconds"`
}

type CIWorkflowRun struct {
	Repository     string                      `json:"repository"`
	RunID          int64                       `json:"runId"`
	Attempt        int                         `json:"attempt"`
	Name           string                      `json:"name"`
	Path           string                      `json:"path,omitempty"`
	Event          string                      `json:"event,omitempty"`
	Status         string                      `json:"status,omitempty"`
	Conclusion     string                      `json:"conclusion,omitempty"`
	HeadBranch     string                      `json:"headBranch,omitempty"`
	HeadSHA        string                      `json:"headSha,omitempty"`
	HeadTreeSHA    string                      `json:"headTreeSha,omitempty"`
	CreatedAt      time.Time                   `json:"createdAt,omitempty"`
	RunStartedAt   time.Time                   `json:"runStartedAt,omitempty"`
	UpdatedAt      time.Time                   `json:"updatedAt,omitempty"`
	ExecutionGraph []ciaudit.WorkflowTimingJob `json:"executionGraph,omitempty"`
	ExecutionPath  *CIExecutionPath            `json:"executionPath,omitempty"`
	// WorkflowStructure is the static model of the workflow file at HeadSHA.
	WorkflowStructure     *ciaudit.WorkflowStructure             `json:"workflowStructure,omitempty"`
	Classification        *workflowparser.WorkflowClassification `json:"classification,omitempty"`
	ClassificationVersion string                                 `json:"classificationVersion,omitempty"`
	OptimizerCoverage     map[string]core.CIOptimizerCoverage    `json:"optimizerCoverage,omitempty"`
	PullRequestNumbers    []int                                  `json:"pullRequestNumbers,omitempty"`
}

// CIWorkflowRunRerunWindow bounds how long after a workflow run's creation it
// can still execute jobs: GitHub allows re-running a run for 30 days. Lookups
// that join recently completed jobs to stored runs extend their creation
// window by this margin; stored runs are keyed, so it never inflates counts.
const CIWorkflowRunRerunWindow = 31 * 24 * time.Hour

type CIWorkflowRunQuarantine struct {
	Repository    string    `json:"repository"`
	RunID         int64     `json:"runId"`
	FailureCount  int       `json:"failureCount"`
	Reason        string    `json:"reason"`
	LastFailureAt time.Time `json:"lastFailureAt"`
	RetryAfter    time.Time `json:"retryAfter"`
}

type CIPullRequest struct {
	Repository string    `json:"repository"`
	Number     int       `json:"number"`
	State      string    `json:"state,omitempty"`
	MergedAt   time.Time `json:"mergedAt,omitempty"`
	HeadRef    string    `json:"headRef,omitempty"`
	HeadSHA    string    `json:"headSha,omitempty"`
	BaseRef    string    `json:"baseRef,omitempty"`
}

type CIMetadataStore interface {
	UpsertCIWorkflowRun(context.Context, CIWorkflowRun) error
	ListCIWorkflowRuns(context.Context, string, time.Time, time.Time) ([]CIWorkflowRun, error)
	GetCIWorkflowRunQuarantine(context.Context, string, int64) (CIWorkflowRunQuarantine, error)
	UpsertCIWorkflowRunQuarantine(context.Context, CIWorkflowRunQuarantine) error
	DeleteCIWorkflowRunQuarantine(context.Context, string, int64) error
	UpsertCIPullRequest(context.Context, CIPullRequest) error
	GetCIPullRequest(context.Context, string, int) (CIPullRequest, error)
}
