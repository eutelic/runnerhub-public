package api

import (
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

type ciOptimizerCoverage struct {
	ObservedJobs             int    `json:"observedJobs"`
	CoveredJobs              int    `json:"coveredJobs"`
	InsufficientEvidenceJobs int    `json:"insufficientEvidenceJobs"`
	InsufficientReason       string `json:"insufficientReason,omitempty"`
}

var optimizerAnalyzers = [...]struct {
	name   string
	flag   core.CIOptimizerCoverage
	reason string
}{
	{"job-classification", core.CIOptimizerClassification, "Missing workflow source or ambiguous job evidence."},
	{"go-dependencies", core.CIOptimizerGo, "Missing verified exact-commit changed paths and complete Go job input graphs."},
	{"nx-dependencies", core.CIOptimizerNx, "Missing verified exact-commit changed paths with known ownership and complete Nx job input graphs."},
	{"docker-dependencies", core.CIOptimizerDocker, "Missing verified exact-commit changed paths and supported Docker target input graphs."},
	{"duplicate-artifact-build", core.CIOptimizerArtifact, "Missing verified build identity and reusable OCI digest."},
}

func emptyOptimizerCoverage(jobs int) map[string]ciOptimizerCoverage {
	result := make(map[string]ciOptimizerCoverage, len(optimizerAnalyzers))
	for _, analyzer := range optimizerAnalyzers {
		coverage := ciOptimizerCoverage{ObservedJobs: jobs, InsufficientEvidenceJobs: jobs}
		if jobs > 0 {
			coverage.InsufficientReason = analyzer.reason
		}
		result[analyzer.name] = coverage
	}
	return result
}

func summarizeOptimizerCoverage(runs []store.CIWorkflowRun, workers []core.Worker, start, end time.Time) map[string]ciOptimizerCoverage {
	type observation struct {
		runID   int64
		attempt int
		flags   core.CIOptimizerCoverage
	}
	observed := make(map[string]observation)
	for _, worker := range workers {
		if job, ok := ciaudit.ExecutionFromWorker(worker); ok && job.CompletedAt.After(start) && job.StartedAt.Before(end) {
			current := observation{runID: job.WorkflowRunID, attempt: job.RunAttempt}
			if previous, seen := observed[job.ID]; seen && previous != current {
				// Conflicting observations still count once in the denominator.
				current = observation{}
			}
			observed[job.ID] = current
		}
	}
	classified := map[[2]int64]bool{}
	for _, run := range runs {
		if run.RunID <= 0 || run.Attempt <= 0 {
			continue
		}
		current := run.ClassificationVersion == ciaudit.AnalyzerVersion && run.Classification != nil
		if current && run.Classification.Classified() {
			classified[[2]int64{run.RunID, int64(run.Attempt)}] = true
		}
		// Coverage bits persisted by earlier analyzer versions are never
		// cleared. Count them only while the current classification still
		// permits savings; a run that is now a side effect or unknown cannot
		// produce findings, so it must not read as covered by a detector.
		if !current || !run.Classification.EligibleForSavings() {
			continue
		}
		for jobID, coverage := range run.OptimizerCoverage {
			if job, ok := observed[jobID]; ok && job.runID == run.RunID && job.attempt == run.Attempt {
				job.flags |= coverage &^ core.CIOptimizerClassification
				observed[jobID] = job
			}
		}
	}
	for id, job := range observed {
		if classified[[2]int64{job.runID, int64(job.attempt)}] {
			job.flags |= core.CIOptimizerClassification
			observed[id] = job
		}
	}
	result := emptyOptimizerCoverage(len(observed))
	for _, analyzer := range optimizerAnalyzers {
		coverage := result[analyzer.name]
		for _, job := range observed {
			if job.flags&analyzer.flag != 0 {
				coverage.CoveredJobs++
			}
		}
		coverage.InsufficientEvidenceJobs -= coverage.CoveredJobs
		if coverage.InsufficientEvidenceJobs == 0 {
			coverage.InsufficientReason = ""
		}
		result[analyzer.name] = coverage
	}
	return result
}
