package workflowparser

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/rhysd/actionlint"
)

// maxMatrixCombinations mirrors GitHub's per-workflow-run matrix limit. Larger
// static matrices are rejected by GitHub, so they are not modelled.
const maxMatrixCombinations = 256

// AnalyzeStructure derives the static semantics of a workflow: triggers, the
// needs graph, matrix expansion, reusable workflow calls, concurrency, and
// setup-action caching. Anything that is only known at runtime is reported as
// unknown (nil counts or MatrixDynamic) rather than estimated.
func AnalyzeStructure(source []byte) (ciaudit.WorkflowStructure, error) {
	workflow, parseErrors := actionlint.Parse(source)
	if len(parseErrors) > 0 || workflow == nil {
		if len(parseErrors) > 0 {
			return ciaudit.WorkflowStructure{}, fmt.Errorf("parse workflow structure: %s", parseErrors[0])
		}
		return ciaudit.WorkflowStructure{}, errors.New("parse workflow structure: no syntax tree")
	}
	if len(workflow.Jobs) == 0 {
		return ciaudit.WorkflowStructure{}, errors.New("analyze workflow structure: no jobs")
	}
	out := ciaudit.WorkflowStructure{
		Version:     ciaudit.WorkflowStructureVersion,
		Triggers:    workflowTriggers(workflow.On),
		Concurrency: concurrencyPolicy(workflow.Concurrency),
	}
	total, totalKnown := 0, true
	for _, job := range sortedJobs(workflow) {
		structure, executions, known := jobStructure(job)
		out.Jobs = append(out.Jobs, structure)
		total += executions
		totalKnown = totalKnown && known
	}
	if totalKnown {
		out.ExpandedJobs = &total
	}
	depth, err := needsDepth(out.Jobs)
	if err != nil {
		return ciaudit.WorkflowStructure{}, err
	}
	out.NeedsDepth = depth
	out.Advisories = append(concurrencyAdvisories(out), cacheAdvisories(workflow)...)
	return out, nil
}

func sortedJobs(workflow *actionlint.Workflow) []*actionlint.Job {
	jobs := make([]*actionlint.Job, 0, len(workflow.Jobs))
	for _, job := range workflow.Jobs {
		if job != nil && job.ID != nil && strings.TrimSpace(job.ID.Value) != "" {
			jobs = append(jobs, job)
		}
	}
	sort.Slice(jobs, func(i, j int) bool { return jobID(jobs[i]) < jobID(jobs[j]) })
	return jobs
}

func jobID(job *actionlint.Job) string {
	return strings.ToLower(strings.TrimSpace(job.ID.Value))
}

func workflowTriggers(events []actionlint.Event) []string {
	seen := map[string]bool{}
	var out []string
	for _, event := range events {
		if event == nil {
			continue
		}
		name := strings.ToLower(strings.TrimSpace(event.EventName()))
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func concurrencyPolicy(concurrency *actionlint.Concurrency) *ciaudit.WorkflowConcurrency {
	if concurrency == nil {
		return nil
	}
	out := &ciaudit.WorkflowConcurrency{CancelInProgress: "false"}
	if concurrency.Group != nil {
		out.Group = strings.TrimSpace(concurrency.Group.Value)
	}
	if cancel := concurrency.CancelInProgress; cancel != nil {
		switch {
		case cancel.Expression != nil:
			out.CancelInProgress = "expression"
		case cancel.Value:
			out.CancelInProgress = "true"
		}
	}
	return out
}

// jobStructure returns the job model, the number of job executions it creates,
// and whether that number is statically known.
func jobStructure(job *actionlint.Job) (ciaudit.WorkflowJobStructure, int, bool) {
	out := ciaudit.WorkflowJobStructure{
		ID:          jobID(job),
		Name:        baseDisplayName(job),
		Concurrency: concurrencyPolicy(job.Concurrency),
	}
	for _, need := range job.Needs {
		if need != nil && strings.TrimSpace(need.Value) != "" {
			out.Needs = append(out.Needs, strings.ToLower(strings.TrimSpace(need.Value)))
		}
	}
	sort.Strings(out.Needs)
	if job.WorkflowCall != nil {
		if job.WorkflowCall.Uses != nil {
			out.ReusableWorkflow = strings.TrimSpace(job.WorkflowCall.Uses.Value)
		}
		// The callee's jobs are not visible in this file.
		return out, 0, false
	}
	if job.Strategy == nil || job.Strategy.Matrix == nil {
		return out, 1, true
	}
	if maxParallel := job.Strategy.MaxParallel; maxParallel != nil && maxParallel.Expression == nil && maxParallel.Value > 0 {
		out.MaxParallel = maxParallel.Value
	}
	expansions, ok := MatrixExpansions(job.Strategy.Matrix)
	if !ok {
		out.MatrixDynamic = true
		return out, 0, false
	}
	out.MatrixExpansions = &expansions
	return out, expansions, true
}

type matrixCombination map[string]actionlint.RawYAMLValue

// MatrixExpansions computes how many jobs a static strategy.matrix produces,
// following GitHub's documented include/exclude semantics: excludes remove
// partially matching original combinations; an include is merged into every
// original combination whose original values it does not overwrite, and adds
// one new combination only when it cannot be merged into any of them. Any
// expression in the matrix makes the size a runtime value and returns false.
func MatrixExpansions(matrix *actionlint.Matrix) (int, bool) {
	if matrix == nil || matrix.Expression != nil {
		return 0, false
	}
	combos, ok := matrixProduct(matrix.Rows)
	if !ok {
		return 0, false
	}
	if combos, ok = applyMatrixExcludes(combos, matrix.Exclude); !ok {
		return 0, false
	}
	added, ok := unmergedMatrixIncludes(combos, matrix.Rows, matrix.Include)
	total := len(combos) + added
	if !ok || total == 0 || total > maxMatrixCombinations {
		return 0, false
	}
	return total, true
}

func matrixProduct(rows map[string]*actionlint.MatrixRow) ([]matrixCombination, bool) {
	if len(rows) == 0 {
		return nil, true
	}
	keys := make([]string, 0, len(rows))
	for key := range rows {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	combos := []matrixCombination{{}}
	for _, key := range keys {
		row := rows[key]
		if row == nil || row.Expression != nil {
			return nil, false
		}
		next := make([]matrixCombination, 0, len(combos)*len(row.Values))
		for _, combo := range combos {
			for _, value := range row.Values {
				if dynamicYAML(value) {
					return nil, false
				}
				extended := make(matrixCombination, len(combo)+1)
				for k, v := range combo {
					extended[k] = v
				}
				extended[key] = value
				next = append(next, extended)
			}
		}
		if len(next) > maxMatrixCombinations {
			return nil, false
		}
		combos = next
	}
	return combos, true
}

func applyMatrixExcludes(combos []matrixCombination, exclude *actionlint.MatrixCombinations) ([]matrixCombination, bool) {
	if exclude == nil {
		return combos, true
	}
	if exclude.Expression != nil {
		return nil, false
	}
	kept := combos[:0:0]
	for _, combo := range combos {
		excluded := false
		for _, rule := range exclude.Combinations {
			matches, ok := matrixRuleMatches(combo, rule)
			if !ok {
				return nil, false
			}
			excluded = excluded || matches
		}
		if !excluded {
			kept = append(kept, combo)
		}
	}
	return kept, true
}

// matrixRuleMatches reports whether every assignment in an exclude rule
// matches the combination.
func matrixRuleMatches(combo matrixCombination, rule *actionlint.MatrixCombination) (bool, bool) {
	if rule == nil || rule.Expression != nil || len(rule.Assigns) == 0 {
		return false, false
	}
	for key, assign := range rule.Assigns {
		if assign == nil || dynamicYAML(assign.Value) {
			return false, false
		}
		value, ok := combo[key]
		if !ok || !value.Equals(assign.Value) {
			return false, true
		}
	}
	return true, true
}

func unmergedMatrixIncludes(combos []matrixCombination, rows map[string]*actionlint.MatrixRow, include *actionlint.MatrixCombinations) (int, bool) {
	if include == nil {
		return 0, true
	}
	if include.Expression != nil {
		return 0, false
	}
	added := 0
	for _, entry := range include.Combinations {
		if entry == nil || entry.Expression != nil {
			return 0, false
		}
		merged, ok := includeMerges(combos, rows, entry)
		if !ok {
			return 0, false
		}
		if !merged {
			added++
		}
	}
	return added, true
}

func includeMerges(combos []matrixCombination, rows map[string]*actionlint.MatrixRow, entry *actionlint.MatrixCombination) (bool, bool) {
	for _, assign := range entry.Assigns {
		if assign == nil || dynamicYAML(assign.Value) {
			return false, false
		}
	}
	for _, combo := range combos {
		compatible := true
		for key, assign := range entry.Assigns {
			if _, original := rows[key]; original && !combo[key].Equals(assign.Value) {
				compatible = false
				break
			}
		}
		if compatible {
			return true, true
		}
	}
	return false, true
}

func dynamicYAML(value actionlint.RawYAMLValue) bool {
	return value == nil || strings.Contains(value.String(), "${{")
}

func needsDepth(jobs []ciaudit.WorkflowJobStructure) (int, error) {
	byID := make(map[string]ciaudit.WorkflowJobStructure, len(jobs))
	for _, job := range jobs {
		byID[job.ID] = job
	}
	depth := map[string]int{}
	visiting := map[string]bool{}
	var visit func(string) (int, error)
	visit = func(id string) (int, error) {
		if value, ok := depth[id]; ok {
			return value, nil
		}
		job, ok := byID[id]
		if !ok {
			return 0, fmt.Errorf("workflow needs unknown job %q", id)
		}
		if visiting[id] {
			return 0, fmt.Errorf("workflow needs cycle at %q", id)
		}
		visiting[id] = true
		best := 0
		for _, need := range job.Needs {
			value, err := visit(need)
			if err != nil {
				return 0, err
			}
			best = max(best, value)
		}
		delete(visiting, id)
		depth[id] = best + 1
		return best + 1, nil
	}
	longest := 0
	for _, job := range jobs {
		value, err := visit(job.ID)
		if err != nil {
			return 0, err
		}
		longest = max(longest, value)
	}
	return longest, nil
}

func cancelsInProgress(policy *ciaudit.WorkflowConcurrency) bool {
	return policy != nil && policy.Group != "" && policy.CancelInProgress != "false"
}

// concurrencyAdvisories flags pull-request workflows where a newer push to the
// same pull request cannot cancel the older run. It never estimates savings:
// the superseded-validation detector measures what actually overlapped.
func concurrencyAdvisories(structure ciaudit.WorkflowStructure) []ciaudit.WorkflowAdvisory {
	if !structure.HasTrigger("pull_request") || cancelsInProgress(structure.Concurrency) {
		return nil
	}
	for _, job := range structure.Jobs {
		if !cancelsInProgress(job.Concurrency) {
			return []ciaudit.WorkflowAdvisory{{
				DetectorID: ciaudit.AdvisoryConcurrencyMissing,
				Severity:   ciaudit.SeverityLow,
				Evidence:   []string{"workflow is triggered by pull_request", concurrencyEvidence(structure.Concurrency), fmt.Sprintf("job %q has no cancelling concurrency group", job.ID)},
			}}
		}
	}
	return nil
}

func concurrencyEvidence(policy *ciaudit.WorkflowConcurrency) string {
	if policy == nil || policy.Group == "" {
		return "workflow declares no concurrency group"
	}
	return fmt.Sprintf("workflow concurrency group %q sets cancel-in-progress=%s", policy.Group, policy.CancelInProgress)
}

// setupActionsWithoutDefaultCache cache dependencies only when the cache input
// is set. setup-go and setup-node can cache by default, so they are only
// reported when caching is explicitly disabled.
var setupActionsWithoutDefaultCache = map[string]bool{
	"actions/setup-python": true,
	"actions/setup-java":   true,
	"actions/setup-dotnet": true,
}

var setupCacheDisableInputs = map[string]string{
	"actions/setup-go":   "cache",
	"actions/setup-node": "package-manager-cache",
}

func cacheAdvisories(workflow *actionlint.Workflow) []ciaudit.WorkflowAdvisory {
	var out []ciaudit.WorkflowAdvisory
	for _, job := range sortedJobs(workflow) {
		manualCache := jobUsesAction(job, "actions/cache") || jobUsesAction(job, "actions/cache/restore")
		seen := map[string]bool{}
		for index, step := range job.Steps {
			advisory, ok := setupCacheAdvisory(step, manualCache)
			if !ok || seen[advisory.Subject] {
				continue
			}
			seen[advisory.Subject] = true
			advisory.JobID = jobID(job)
			advisory.Evidence = append(advisory.Evidence, "job "+strconv.Quote(jobID(job))+" step "+strconv.Itoa(index+1))
			out = append(out, advisory)
		}
	}
	return out
}

func setupCacheAdvisory(step *actionlint.Step, manualCache bool) (ciaudit.WorkflowAdvisory, bool) {
	action, repository := stepAction(step)
	if action == nil {
		return ciaudit.WorkflowAdvisory{}, false
	}
	if input, ok := setupCacheDisableInputs[repository]; ok {
		if strings.EqualFold(strings.TrimSpace(actionInput(action, input)), "false") {
			return ciaudit.WorkflowAdvisory{
				DetectorID: ciaudit.AdvisorySetupCacheDisabled, Severity: ciaudit.SeverityInfo, Subject: repository,
				Evidence: []string{fmt.Sprintf("%s sets %s: false", repository, input)},
			}, true
		}
		return ciaudit.WorkflowAdvisory{}, false
	}
	if !setupActionsWithoutDefaultCache[repository] || manualCache || strings.TrimSpace(actionInput(action, "cache")) != "" {
		return ciaudit.WorkflowAdvisory{}, false
	}
	return ciaudit.WorkflowAdvisory{
		DetectorID: ciaudit.AdvisorySetupCacheNotConfigured, Severity: ciaudit.SeverityInfo, Subject: repository,
		Evidence: []string{
			fmt.Sprintf("%s has no cache input and does not cache dependencies by default", repository),
			"the job has no actions/cache step",
		},
	}, true
}

func stepAction(step *actionlint.Step) (*actionlint.ExecAction, string) {
	if step == nil {
		return nil, ""
	}
	action, ok := step.Exec.(*actionlint.ExecAction)
	if !ok || action.Uses == nil {
		return nil, ""
	}
	uses := strings.ToLower(strings.TrimSpace(action.Uses.Value))
	if at := strings.LastIndexByte(uses, '@'); at >= 0 {
		uses = uses[:at]
	}
	return action, uses
}

func jobUsesAction(job *actionlint.Job, repository string) bool {
	for _, step := range job.Steps {
		if _, uses := stepAction(step); uses == repository {
			return true
		}
	}
	return false
}
