package workflowparser

import (
	"fmt"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/rhysd/actionlint"
)

// ExecutionGraph extracts an unambiguous static DAG for a later join to worker timings.
// Static matrices are expanded to their exact execution count. Dynamic matrices,
// throttled matrices (max-parallel below the matrix size), and reusable
// workflow calls fail closed because their timing cannot be modelled as one
// node from this file alone.
func ExecutionGraph(source []byte) ([]ciaudit.WorkflowTimingJob, error) {
	workflow, diagnostics := actionlint.Parse(source)
	if len(diagnostics) != 0 || workflow == nil {
		return nil, fmt.Errorf("workflow syntax is unavailable")
	}
	if len(workflow.Jobs) == 0 {
		return nil, fmt.Errorf("workflow job timing coverage is incomplete")
	}
	usedNames := make(map[string]bool, len(workflow.Jobs))
	graph := make([]ciaudit.WorkflowTimingJob, 0, len(workflow.Jobs))
	for _, job := range workflow.Jobs {
		name := baseDisplayName(job)
		if name == "" || usedNames[name] || strings.Contains(name, "${{") || job.WorkflowCall != nil {
			return nil, fmt.Errorf("workflow job %q cannot be matched to one execution", name)
		}
		expansions, err := timingExpansions(job)
		if err != nil {
			return nil, fmt.Errorf("workflow job %q: %w", name, err)
		}
		usedNames[name] = true
		node := ciaudit.WorkflowTimingJob{ID: strings.ToLower(job.ID.Value), Name: name, Expansions: expansions}
		for _, required := range job.Needs {
			node.Needs = append(node.Needs, strings.ToLower(required.Value))
		}
		graph = append(graph, node)
	}
	return graph, nil
}

func timingExpansions(job *actionlint.Job) (int, error) {
	if job.Strategy == nil || job.Strategy.Matrix == nil {
		return 0, nil
	}
	expansions, ok := MatrixExpansions(job.Strategy.Matrix)
	if !ok {
		return 0, fmt.Errorf("matrix size is only known at runtime")
	}
	if limit := job.Strategy.MaxParallel; limit != nil && (limit.Expression != nil || (limit.Value > 0 && limit.Value < expansions)) {
		return 0, fmt.Errorf("matrix max-parallel serializes expansions")
	}
	return expansions, nil
}
