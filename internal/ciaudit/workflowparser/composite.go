package workflowparser

import (
	"errors"
	"io/fs"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/rhysd/actionlint"
	"go.yaml.in/yaml/v4"
)

const (
	maxCompositeDepth = 4
	maxCompositeBytes = 64 << 10
	maxCompositeSteps = 256

	maxReusableWorkflowBytes = 512 << 10
)

// LocalActionReader reads at most limit bytes at a workspace-relative path
// from one verified checkout. Missing files return fs.ErrNotExist.
type LocalActionReader func(name string, limit int64) ([]byte, error)

// PinnedFileReader reads at most limit bytes of a file of repository
// (owner/name) at a full commit SHA. Missing files return fs.ErrNotExist.
type PinnedFileReader func(repository, name, sha string, limit int64) ([]byte, error)

// ActionSources resolves what a workflow file only references. A nil reader
// leaves those references unresolved.
type ActionSources struct {
	Local  LocalActionReader
	Pinned PinnedFileReader
	// CheckoutRef is the context that a job's checkout must name as its ref to
	// get the commit Local reads from. Empty means the default checkout.
	CheckoutRef string
}

var pinnedRepository = regexp.MustCompile("^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$")

// pinnedReference splits owner/repo/path@sha. The path can be empty.
func pinnedReference(uses string) (repository, name, sha string, ok bool) {
	target, sha, found := strings.Cut(uses, "@")
	if !found || !isFullGitSHA(sha) || !fs.ValidPath(target) || strings.ContainsAny(target, "\\${} \t") {
		return "", "", "", false
	}
	owner, rest, _ := strings.Cut(target, "/")
	repo, name, _ := strings.Cut(rest, "/")
	repository = owner + "/" + repo
	return repository, name, strings.ToLower(sha), pinnedRepository.MatchString(repository)
}

type compositeResolver struct {
	ActionSources
	steps     int
	files     int
	ancestors [maxCompositeDepth]string
}

// headCheckout reports a pinned checkout of the commit that Local reads from.
func (r *compositeResolver) headCheckout(step *actionlint.Step) bool {
	if step == nil || step.If != nil || step.ContinueOnError != nil {
		return false
	}
	exec, ok := step.Exec.(*actionlint.ExecAction)
	if !ok || exec.Uses == nil || exec.Entrypoint != nil || exec.Args != nil {
		return false
	}
	action, sha, ok := strings.Cut(actionUses(exec), "@")
	if !ok || !strings.EqualFold(action, "actions/checkout") || !isFullGitSHA(sha) {
		return false
	}
	if r.CheckoutRef != "" && !isContextExpression(actionInput(exec, "ref"), r.CheckoutRef) {
		return false
	}
	for key := range exec.Inputs {
		switch key {
		case "fetch-depth", "fetch-tags", "persist-credentials", "clean":
		case "ref":
			if r.CheckoutRef == "" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func isCheckoutAction(execution any) bool {
	exec, ok := execution.(*actionlint.ExecAction)
	return ok && strings.HasPrefix(strings.ToLower(actionUses(exec)), "actions/checkout@")
}

// actionUses returns the reference every check of an action step must use, so
// that they agree on which action it is.
func actionUses(exec *actionlint.ExecAction) string {
	if exec == nil || exec.Uses == nil {
		return ""
	}
	return strings.TrimSpace(exec.Uses.Value)
}

func (r *compositeResolver) classify(execution any, checkout bool, depth int) (shellClassification, []string) {
	exec, ok := execution.(*actionlint.ExecAction)
	if !ok || exec.Uses == nil {
		return classifyWorkflowExecution(execution)
	}
	// A padded reference may not name the file that would be read here.
	padded := exec.Uses.Value != actionUses(exec)
	dir, local := strings.CutPrefix(actionUses(exec), "./")
	if !local {
		result, facts := classifyPinnedWorkflowAction(exec)
		result.checkedOut = isCheckoutAction(exec)
		repository, name, sha, pinned := pinnedReference(actionUses(exec))
		if !result.unmodeled || !pinned || padded || r.Pinned == nil {
			return result, facts
		}
		identity := strings.ToLower(repository) + "/" + name + "@" + sha
		if depth >= maxCompositeDepth || r.files >= maxCompositeSteps || slices.Contains(r.ancestors[:depth], identity) {
			return shellClassification{unknown: true, compositeUnresolved: true}, nil
		}
		r.ancestors[depth] = identity
		// Its own ./ references still name the caller's workspace.
		return r.expand(func(file string, limit int64) ([]byte, error) {
			return r.Pinned(repository, path.Join(name, file), sha, limit)
		}, "workflow expands pinned remote composite", checkout, depth)
	}
	if !checkout || padded || r.Local == nil || depth >= maxCompositeDepth || r.files >= maxCompositeSteps ||
		slices.Contains(r.ancestors[:depth], dir) || dir != strings.TrimSpace(dir) || !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\${}@") {
		return shellClassification{unknown: true, compositeUnresolved: true}, nil
	}
	r.ancestors[depth] = dir
	return r.expand(func(file string, limit int64) ([]byte, error) {
		return r.Local(path.Join(dir, file), limit)
	}, "workflow expands verified local composite", checkout, depth)
}

// expand classifies the steps of one composite action.
func (r *compositeResolver) expand(read LocalActionReader, fact string, checkout bool, depth int) (shellClassification, []string) {
	r.files++
	raw, err := read("action.yml", maxCompositeBytes)
	if errors.Is(err, fs.ErrNotExist) {
		raw, err = read("action.yaml", maxCompositeBytes)
	}
	if err != nil || len(raw) > maxCompositeBytes {
		return shellClassification{unknown: true, compositeUnresolved: true}, nil
	}
	var action struct {
		Runs struct {
			Using string
			Steps []compositeStep
		}
	}
	if err := yaml.Unmarshal(raw, &action); err != nil || action.Runs.Using != "composite" ||
		len(action.Runs.Steps) == 0 || r.steps+len(action.Runs.Steps) > maxCompositeSteps {
		return shellClassification{unknown: true, compositeUnresolved: true}, nil
	}
	r.steps += len(action.Runs.Steps)
	result := shellClassification{unknown: sensitiveContext(raw)}
	facts := []string{fact}
	for _, step := range action.Runs.Steps {
		execution, dynamic := step.execution()
		part, evidence := r.classify(execution, checkout, depth+1)
		if unsafeEnvMap(step.Env) {
			part.unknown = true
		}
		// Expression inputs cannot certify a step, but literal inputs
		// can still establish publication (for example, push: true).
		if dynamic && !part.deployment {
			part, evidence = shellClassification{unknown: true, checkedOut: part.checkedOut}, nil
		}
		result.merge(part)
		facts = append(facts, evidence...)
		checkout = checkout && !dynamic && !part.unknown && !part.checkedOut
	}
	result.compositeUnresolved = result.unknown
	return result, facts
}

// classifyCall classifies the jobs of a reusable workflow pinned to a commit. A
// checkout in them gets the caller's repository, as in the caller's own jobs.
func (r *compositeResolver) classifyCall(call *actionlint.WorkflowCall) (shellClassification, []string) {
	unresolved := shellClassification{unknown: true}
	if call.Uses == nil || r.Pinned == nil || call.InheritSecrets || len(call.Secrets) > 0 {
		return unresolved, []string{"reusable workflow is not resolved"}
	}
	repository, name, sha, ok := pinnedReference(call.Uses.Value)
	if !ok || path.Dir(name) != ".github/workflows" {
		return unresolved, []string{"reusable workflow is not pinned to a commit"}
	}
	raw, err := r.Pinned(repository, name, sha, maxReusableWorkflowBytes)
	if err != nil || len(raw) > maxReusableWorkflowBytes {
		return unresolved, []string{"reusable workflow is not resolved"}
	}
	workflow, parseErrors := actionlint.Parse(raw)
	if len(parseErrors) > 0 || workflow == nil || len(workflow.Jobs) == 0 || !slices.ContainsFunc(workflow.On, func(event actionlint.Event) bool {
		return event.EventName() == "workflow_call"
	}) {
		return unresolved, []string{"reusable workflow is not resolved"}
	}
	result, _ := workflowContext(workflow, raw)
	facts := []string{"workflow expands pinned reusable workflow"}
	for _, job := range workflow.Jobs {
		// A nested call is not followed.
		if job.WorkflowCall != nil {
			return unresolved, []string{"nested reusable workflow is not resolved"}
		}
		part, evidence := r.classifyJob(job)
		result.merge(part)
		facts = append(facts, evidence...)
	}
	return result, facts
}

type compositeStep struct {
	Uses  string
	Run   string
	Shell string
	With  map[string]string
	Env   map[string]string
}

func (s compositeStep) execution() (any, bool) {
	switch {
	case s.Run != "" && s.Uses == "" && (s.Shell == "bash" || s.Shell == "sh"):
		return &actionlint.ExecRun{Run: &actionlint.String{Value: s.Run}}, false
	case s.Uses != "" && s.Run == "" && s.Shell == "":
		inputs := make(map[string]*actionlint.Input, len(s.With))
		dynamic := false
		for key, value := range s.With {
			if strings.Contains(value, "${{") {
				dynamic = true
				continue
			}
			inputs[strings.ToLower(key)] = &actionlint.Input{Value: &actionlint.String{Value: value}}
		}
		return &actionlint.ExecAction{Uses: &actionlint.String{Value: s.Uses}, Inputs: inputs}, dynamic
	default:
		return nil, false
	}
}
