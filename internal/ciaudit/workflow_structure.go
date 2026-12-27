package ciaudit

import "strings"

// WorkflowStructureVersion identifies the static workflow semantics captured in
// WorkflowStructure. Persisted structures from another version are recomputed.
const WorkflowStructureVersion = "workflow-structure-v1"

// Finding severities. Runtime findings derive severity from their evidence
// class; static workflow advisories carry their own conservative severity.
const (
	SeverityHigh   = "high"
	SeverityMedium = "medium"
	SeverityLow    = "low"
	SeverityInfo   = "info"
)

// Static workflow advisory detectors. They describe configuration that is
// associated with avoidable work but do not, on their own, prove any waste.
const (
	AdvisoryConcurrencyMissing      = "workflow-concurrency-missing"
	AdvisorySetupCacheDisabled      = "setup-cache-disabled"
	AdvisorySetupCacheNotConfigured = "setup-cache-not-configured"
)

// WorkflowConcurrency is the workflow- or job-level concurrency policy.
// CancelInProgress is "true", "false", or "expression" when computed at runtime.
type WorkflowConcurrency struct {
	Group            string `json:"group,omitempty"`
	CancelInProgress string `json:"cancelInProgress"`
}

// WorkflowJobStructure describes one job of a parsed workflow. MatrixExpansions
// is nil for non-matrix jobs and for matrices whose size is only known at
// runtime (MatrixDynamic).
type WorkflowJobStructure struct {
	ID               string               `json:"id"`
	Name             string               `json:"name"`
	Needs            []string             `json:"needs,omitempty"`
	MatrixExpansions *int                 `json:"matrixExpansions,omitempty"`
	MatrixDynamic    bool                 `json:"matrixDynamic,omitempty"`
	MaxParallel      int                  `json:"maxParallel,omitempty"`
	ReusableWorkflow string               `json:"reusableWorkflow,omitempty"`
	Concurrency      *WorkflowConcurrency `json:"concurrency,omitempty"`
}

// WorkflowAdvisory is a static configuration observation. Evidence lists the
// exact workflow facts that triggered it.
type WorkflowAdvisory struct {
	DetectorID string   `json:"detectorId"`
	Severity   string   `json:"severity"`
	JobID      string   `json:"jobId,omitempty"`
	Subject    string   `json:"subject,omitempty"`
	Evidence   []string `json:"evidence"`
	// Patch is set only when the change is certain. Otherwise PatchUnavailable
	// says why. Both are empty on structures stored before patches existed.
	Patch            *WorkflowPatch `json:"patch,omitempty"`
	PatchUnavailable string         `json:"patchUnavailable,omitempty"`
}

// WorkflowStructure is the deterministic static model of one workflow file at
// one commit: triggers, needs graph, matrix expansion, reusable workflow calls,
// concurrency, and setup-action caching.
type WorkflowStructure struct {
	Version     string                 `json:"version"`
	Triggers    []string               `json:"triggers,omitempty"`
	Concurrency *WorkflowConcurrency   `json:"concurrency,omitempty"`
	Jobs        []WorkflowJobStructure `json:"jobs"`
	// ExpandedJobs is the total number of job executions one run produces when
	// every matrix is static and no reusable workflow is called; otherwise nil.
	ExpandedJobs *int `json:"expandedJobs,omitempty"`
	// NeedsDepth is the number of jobs on the longest needs chain.
	NeedsDepth int                `json:"needsDepth"`
	Advisories []WorkflowAdvisory `json:"advisories,omitempty"`
}

// HasTrigger reports whether the workflow runs for the named event.
func (w WorkflowStructure) HasTrigger(event string) bool {
	for _, trigger := range w.Triggers {
		if strings.EqualFold(trigger, event) {
			return true
		}
	}
	return false
}

// SeverityForClass maps a runtime finding's evidence class to a severity.
// Proven waste is high, potential savings medium, and weaker classes low/info.
func SeverityForClass(class EvidenceClass) string {
	switch class {
	case EvidenceConfirmed, EvidenceInputEquivalent, EvidenceDependencyProven:
		return SeverityHigh
	case EvidenceHighConfidence:
		return SeverityMedium
	case EvidenceHeuristic:
		return SeverityLow
	default:
		return SeverityInfo
	}
}

// SavingsKind classifies how a finding's interval may be counted as savings.
// Heuristic and unknown findings return "" because their intervals are not
// evidence of avoidable work.
func SavingsKind(class EvidenceClass) string {
	switch {
	case isProvable(class):
		return "provable"
	case class == EvidenceHighConfidence:
		return "potential"
	default:
		return ""
	}
}

// FindingSavings measures the runner time and resources inside a finding's
// interval, clipped to the job's execution. It reports false whenever the
// evidence class does not support counting savings or the interval does not
// overlap the measured execution.
func FindingSavings(job JobExecution, finding Finding) (ResourceTotals, bool) {
	if SavingsKind(finding.Class) == "" || !validJob(job) || finding.JobID != job.ID {
		return ResourceTotals{}, false
	}
	clipped, ok := clip(finding.Interval, Interval{Start: job.StartedAt, End: job.CompletedAt})
	if !ok {
		return ResourceTotals{}, false
	}
	totals := measure(job, []Interval{clipped})
	return totals, totals.RunnerSeconds > 0
}

// FindingID is a stable identifier matching the durable finding key
// (repository, job, detector, analyzer version).
func FindingID(repository string, finding Finding) string {
	return "cie-" + HashParts("finding-v1", strings.ToLower(strings.TrimSpace(repository)),
		finding.JobID, finding.DetectorID, finding.AnalysisVersion)[:16]
}

// AdvisoryID is stable for the same advisory in the same workflow file across
// commits, so a recurring configuration issue keeps one identity.
func AdvisoryID(repository, workflowPath string, advisory WorkflowAdvisory) string {
	return "cia-" + HashParts("advisory-v1", strings.ToLower(strings.TrimSpace(repository)),
		strings.TrimSpace(workflowPath), advisory.DetectorID, advisory.JobID, advisory.Subject)[:16]
}
