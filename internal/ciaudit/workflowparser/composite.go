package workflowparser

import (
	"errors"
	"io/fs"
	"path"
	"slices"
	"strings"

	"github.com/rhysd/actionlint"
	"go.yaml.in/yaml/v4"
)

const (
	maxCompositeDepth = 4
	maxCompositeBytes = 64 << 10
	maxCompositeSteps = 256
)

// LocalActionReader reads at most limit bytes at a workspace-relative path
// from one verified checkout. Missing files return fs.ErrNotExist.
type LocalActionReader func(name string, limit int64) ([]byte, error)

type compositeResolver struct {
	read      LocalActionReader
	steps     int
	files     int
	ancestors [maxCompositeDepth]string
}

func defaultCheckout(step *actionlint.Step) bool {
	if step == nil || step.If != nil || step.ContinueOnError != nil {
		return false
	}
	exec, ok := step.Exec.(*actionlint.ExecAction)
	if !ok || exec.Uses == nil || exec.Entrypoint != nil || exec.Args != nil {
		return false
	}
	action, sha, ok := strings.Cut(exec.Uses.Value, "@")
	if !ok || !strings.EqualFold(action, "actions/checkout") || !isFullGitSHA(sha) {
		return false
	}
	for key := range exec.Inputs {
		switch key {
		case "fetch-depth", "fetch-tags", "persist-credentials", "clean":
		default:
			return false
		}
	}
	return true
}

func isCheckoutAction(execution any) bool {
	exec, ok := execution.(*actionlint.ExecAction)
	return ok && exec.Uses != nil && strings.HasPrefix(strings.ToLower(exec.Uses.Value), "actions/checkout@")
}

func (r *compositeResolver) classify(execution any, checkout bool, depth int) (shellClassification, []string) {
	exec, ok := execution.(*actionlint.ExecAction)
	if !ok || exec.Uses == nil {
		return classifyWorkflowExecution(execution)
	}
	dir, local := strings.CutPrefix(exec.Uses.Value, "./")
	if !local {
		return classifyPinnedWorkflowAction(exec)
	}
	if !checkout || r.read == nil || depth >= maxCompositeDepth || r.files >= maxCompositeSteps ||
		slices.Contains(r.ancestors[:depth], dir) || dir != strings.TrimSpace(dir) || !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\${}@") {
		return shellClassification{unknown: true, compositeUnresolved: true}, nil
	}
	r.ancestors[depth] = dir
	r.files++
	raw, err := r.read(path.Join(dir, "action.yml"), maxCompositeBytes)
	if errors.Is(err, fs.ErrNotExist) {
		raw, err = r.read(path.Join(dir, "action.yaml"), maxCompositeBytes)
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
	facts := []string{"workflow expands verified local composite"}
	for _, step := range action.Runs.Steps {
		execution, dynamic := step.execution()
		part, evidence := r.classify(execution, checkout, depth+1)
		if unsafeEnvMap(step.Env) {
			part.unknown = true
		}
		// Expression inputs cannot certify a step, but literal inputs
		// can still establish publication (for example, push: true).
		if dynamic && !part.deployment {
			part, evidence = shellClassification{unknown: true}, nil
		}
		result.merge(part)
		facts = append(facts, evidence...)
		checkout = checkout && !dynamic && !part.unknown && !isCheckoutAction(execution)
	}
	result.compositeUnresolved = result.unknown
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
