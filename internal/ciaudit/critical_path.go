package ciaudit

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
)

type WorkflowTimingJob struct {
	ID    string   `json:"id"`
	Name  string   `json:"name"`
	Needs []string `json:"needs,omitempty"`
	// Expansions is the static matrix size. Zero means a single, non-matrix
	// execution named exactly Name; otherwise GitHub names each execution
	// "Name (values...)" and the node completes when every expansion has.
	Expansions int `json:"expansions,omitempty"`
}

// CriticalJob is the normalized workflow dependency/duration input used for
// pipeline-latency analysis. DurationSeconds is execution time, not queue time.
type CriticalJob struct {
	ID              string
	Needs           []string
	DurationSeconds float64
}

type CriticalPathReport struct {
	TotalSeconds            float64  `json:"totalSeconds"`
	Path                    []string `json:"path,omitempty"`
	OptimizedSeconds        float64  `json:"optimizedSeconds,omitempty"`
	PotentialSavingsSeconds float64  `json:"potentialSavingsSeconds,omitempty"`
}

// AnalyzeCriticalPath computes the longest needs-path before and after removing
// jobs that a separate evidence layer has classified as safely avoidable.
// Queue latency intentionally remains outside this calculation.
func AnalyzeCriticalPath(jobs []CriticalJob, removable map[string]bool) (CriticalPathReport, error) {
	byID := map[string]CriticalJob{}
	for _, job := range jobs {
		if job.ID == "" || job.DurationSeconds < 0 {
			return CriticalPathReport{}, fmt.Errorf("invalid critical-path job")
		}
		if _, exists := byID[job.ID]; exists {
			return CriticalPathReport{}, fmt.Errorf("duplicate critical-path job %q", job.ID)
		}
		byID[job.ID] = job
	}
	total, path, err := longestPath(byID, nil)
	if err != nil {
		return CriticalPathReport{}, err
	}
	optimized, _, err := longestPath(byID, removable)
	if err != nil {
		return CriticalPathReport{}, err
	}
	savings := total - optimized
	if savings < 0 {
		savings = 0
	}
	return CriticalPathReport{TotalSeconds: total, Path: path, OptimizedSeconds: optimized, PotentialSavingsSeconds: savings}, nil
}

func longestPath(jobs map[string]CriticalJob, removed map[string]bool) (float64, []string, error) {
	memo := map[string]float64{}
	paths := map[string][]string{}
	visiting := map[string]bool{}
	var visit func(string) (float64, []string, error)
	visit = func(id string) (float64, []string, error) {
		if value, ok := memo[id]; ok {
			return value, append([]string(nil), paths[id]...), nil
		}
		job, ok := jobs[id]
		if !ok {
			return 0, nil, fmt.Errorf("unknown job %q", id)
		}
		if visiting[id] {
			return 0, nil, fmt.Errorf("workflow needs cycle at %q", id)
		}
		visiting[id] = true
		defer delete(visiting, id)
		var best float64
		var bestPath []string
		deps := append([]string(nil), job.Needs...)
		sort.Strings(deps)
		for i, dep := range deps {
			value, path, err := visit(dep)
			if err != nil {
				return 0, nil, err
			}
			if i == 0 || value > best {
				best, bestPath = value, path
			}
		}
		// Removed jobs still pass their prerequisites through to dependents.
		value, path := best, bestPath
		if !removed[id] {
			value += job.DurationSeconds
			path = append(path, id)
		}
		memo[id], paths[id] = value, path
		return value, append([]string(nil), path...), nil
	}
	var best float64
	var bestPath []string
	ids := make([]string, 0, len(jobs))
	hasDependent := make(map[string]bool, len(jobs))
	for id, job := range jobs {
		ids = append(ids, id)
		for _, dep := range job.Needs {
			hasDependent[dep] = true
		}
	}
	sort.Strings(ids)
	found := false
	for _, id := range ids {
		value, path, err := visit(id)
		if err != nil {
			return 0, nil, err
		}
		// Visit every job to detect disconnected cycles, but only finish
		// at a terminal job so zero-duration gates stay on the path.
		if !hasDependent[id] && (!found || value > best) {
			best, bestPath, found = value, path, true
		}
	}
	return best, bestPath, nil
}

// AttemptJobDurations returns execution seconds keyed by GitHub job name for
// one workflow attempt. It fails closed when any job is incomplete, lacks a
// unique GitHub job identity, has only an estimated start, or ended in a state other than success/failure.
func AttemptJobDurations(workers []core.Worker) (map[string]float64, bool) {
	names := make(map[string]float64, len(workers))
	ids := make(map[int64]bool, len(workers))
	for _, worker := range workers {
		name := strings.TrimSpace(worker.JobName)
		id, err := strconv.ParseInt(worker.RESTJobID(), 10, 64)
		if err != nil || id <= 0 || ids[id] || name == "" {
			return nil, false
		}
		if _, duplicate := names[name]; duplicate {
			return nil, false
		}
		switch strings.ToLower(strings.TrimSpace(worker.JobResult)) {
		case "success", "failure", "succeeded", "failed":
		default:
			return nil, false
		}
		if worker.StartedAtEstimated || worker.StartedAt.IsZero() || worker.CompletedAt.IsZero() || worker.CompletedAt.Before(worker.StartedAt) {
			return nil, false
		}
		ids[id] = true
		names[name] = worker.CompletedAt.Sub(worker.StartedAt).Seconds()
	}
	return names, len(names) > 0
}

// MatchExecutionGraph joins a static workflow graph to measured job durations.
// Every measured job must map to exactly one node, and every node must have
// exactly its expected number of executions; otherwise the join fails closed.
// A matrix node's duration is its slowest expansion because dependents wait
// for all of them. It returns the critical-path input and, for each measured
// job name, the graph node it was assigned to.
func MatchExecutionGraph(graph []WorkflowTimingJob, durations map[string]float64) ([]CriticalJob, map[string]string, bool) {
	if len(graph) == 0 || len(durations) == 0 {
		return nil, nil, false
	}
	nodeByName := make(map[string]string, len(durations))
	matched := make(map[string]int, len(graph))
	longest := make(map[string]float64, len(graph))
	for name, seconds := range durations {
		if seconds < 0 {
			return nil, nil, false
		}
		owner := ""
		for _, node := range graph {
			if !graphNodeMatches(node, name) {
				continue
			}
			if owner != "" {
				return nil, nil, false
			}
			owner = node.ID
		}
		if owner == "" {
			return nil, nil, false
		}
		nodeByName[name] = owner
		matched[owner]++
		longest[owner] = max(longest[owner], seconds)
	}
	jobs := make([]CriticalJob, 0, len(graph))
	for _, node := range graph {
		if matched[node.ID] != max(1, node.Expansions) {
			return nil, nil, false
		}
		jobs = append(jobs, CriticalJob{ID: node.ID, Needs: node.Needs, DurationSeconds: longest[node.ID]})
	}
	return jobs, nodeByName, true
}

func graphNodeMatches(node WorkflowTimingJob, name string) bool {
	if node.Expansions > 0 {
		return strings.HasPrefix(name, node.Name+" (") && strings.HasSuffix(name, ")")
	}
	return name == node.Name
}
