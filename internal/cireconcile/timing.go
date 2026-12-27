package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowpatch"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// persistWorkflowAnalysis records static workflow structure before execution
// paths so the execution-path upsert carries the structure as well.
func (r *Reconciler) persistWorkflowAnalysis(ctx context.Context, metadata store.CIMetadataStore, workers []core.Worker,
	runs map[string]store.CIWorkflowRun, files map[string]githubrunner.RepositoryFile) error {
	structureErr := persistWorkflowStructures(ctx, metadata, runs, files)
	return errors.Join(structureErr, r.persistExecutionPaths(ctx, metadata, workers, runs, files))
}

// persistWorkflowStructures analyzes workflow sources already fetched in this
// pass. Runs whose source was not fetched, or does not parse, stay without a
// structure so the API reports that coverage as unavailable.
func persistWorkflowStructures(ctx context.Context, metadata store.CIMetadataStore,
	runs map[string]store.CIWorkflowRun, files map[string]githubrunner.RepositoryFile) error {
	var errs []error
	for key, run := range runs {
		if run.WorkflowStructure != nil && run.WorkflowStructure.Version == ciaudit.WorkflowStructureVersion {
			continue
		}
		file, ok := files[normalizeRepository(run.Repository)+":"+run.HeadSHA+":"+run.Path]
		if !ok {
			continue
		}
		structure, err := workflowparser.AnalyzeStructure(file.Content)
		if err != nil {
			continue
		}
		workflowpatch.Attach(&structure, run.Path, file.Content, file.SHA)
		run.WorkflowStructure = &structure
		if err := metadata.UpsertCIWorkflowRun(ctx, run); err != nil {
			errs = append(errs, fmt.Errorf("persist workflow structure for %s: %w", key, err))
			continue
		}
		runs[key] = run
	}
	return errors.Join(errs...)
}

func (r *Reconciler) persistExecutionPaths(ctx context.Context, metadata store.CIMetadataStore, workers []core.Worker,
	runs map[string]store.CIWorkflowRun, files map[string]githubrunner.RepositoryFile) error {
	byAttempt := make(map[string][]core.Worker)
	retryJobs := make(map[string]map[int64]bool)
	for _, worker := range workers {
		// A REST job ID identifies one execution. Check retry claims even
		// when only the first attempt's metadata was fetched this pass.
		if worker.WorkflowRunAttempt > 1 {
			key := runIdentityKey(worker.Repository, worker.WorkflowRunID, 1)
			if id, err := strconv.ParseInt(strings.TrimSpace(worker.RESTJobID()), 10, 64); err == nil && id > 0 {
				if retryJobs[key] == nil {
					retryJobs[key] = make(map[int64]bool)
				}
				retryJobs[key][id] = true
			}
			continue
		}
		key := runIdentityKey(worker.Repository, worker.WorkflowRunID, worker.WorkflowRunAttempt)
		if run := runs[key]; run.Attempt == 1 && run.Event == "push" {
			byAttempt[key] = append(byAttempt[key], worker)
		}
	}
	var errs []error
	for key, workers := range byAttempt {
		run := runs[key]
		newGraph := len(run.ExecutionGraph) == 0
		if newGraph {
			// Reuse source already fetched for CI classification.
			file, ok := files[normalizeRepository(run.Repository)+":"+run.HeadSHA+":"+run.Path]
			if !ok {
				continue
			}
			graph, err := workflowparser.ExecutionGraph(file.Content)
			if err != nil {
				continue
			}
			run.ExecutionGraph = graph
		}
		if !hasRetryJobConflict(workers, retryJobs[key]) {
			// Only a complete, changed measurement can replace a stored path.
			if next := executionPath(run.ExecutionGraph, workers); next != nil {
				old := run.ExecutionPath
				if old == nil || old.Seconds != next.Seconds || old.JobCount != next.JobCount || !slices.Equal(old.JobIDs, next.JobIDs) {
					run.ExecutionPath = next
				}
			}
		}
		if !newGraph && run.ExecutionPath == runs[key].ExecutionPath {
			continue
		}
		if err := metadata.UpsertCIWorkflowRun(ctx, run); err != nil {
			errs = append(errs, fmt.Errorf("persist workflow execution path for %s: %w", key, err))
			continue
		}
		// Later steps in the same pass upsert this run again; keep the map
		// current so they do not overwrite the stored graph and path.
		runs[key] = run
	}
	return errors.Join(errs...)
}

func hasRetryJobConflict(workers []core.Worker, retryJobs map[int64]bool) bool {
	if len(retryJobs) == 0 {
		return false
	}
	for _, worker := range workers {
		id, err := strconv.ParseInt(strings.TrimSpace(worker.RESTJobID()), 10, 64)
		if err == nil && retryJobs[id] {
			return true
		}
	}
	return false
}

func executionPath(graph []ciaudit.WorkflowTimingJob, workers []core.Worker) *store.CIExecutionPath {
	durations, ok := ciaudit.AttemptJobDurations(workers)
	if !ok {
		return nil
	}
	jobs, _, ok := ciaudit.MatchExecutionGraph(graph, durations)
	if !ok {
		return nil
	}
	path, err := ciaudit.AnalyzeCriticalPath(jobs, nil)
	if err != nil {
		return nil
	}
	return &store.CIExecutionPath{JobCount: len(jobs), JobIDs: path.Path, Seconds: path.TotalSeconds}
}
