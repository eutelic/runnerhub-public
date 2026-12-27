package workflowparser

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/rhysd/actionlint"
)

type WorkflowPurpose string

// ErrUnclassifiable means that the workflow source itself is not usable, so the
// same source fails again.
var ErrUnclassifiable = errors.New("workflow source is not usable")

const (
	PurposeUnknown    WorkflowPurpose = "unknown"
	PurposeValidation WorkflowPurpose = "validation"
	PurposeBuild      WorkflowPurpose = "build"
	PurposeDeployment WorkflowPurpose = "side_effect"
)

type WorkflowClassification struct {
	Purpose    WorkflowPurpose `json:"purpose"`
	Confidence string          `json:"confidence"`
	// Tests distinguishes test execution from lint/static validation.
	Tests                  bool     `json:"tests,omitempty"`
	OrdinaryValidation     bool     `json:"ordinaryValidation,omitempty"`
	MutableSnapshotPublish bool     `json:"mutableSnapshotPublish,omitempty"`
	Evidence               []string `json:"evidence"`
}

// Classified reports positive evidence, including a known side effect.
// The zero value and incomplete persisted decisions are insufficient.
func (c WorkflowClassification) Classified() bool {
	if c.Confidence != "high" || len(c.Evidence) == 0 {
		return false
	}
	switch c.Purpose {
	case PurposeValidation:
		return c.OrdinaryValidation && !c.MutableSnapshotPublish
	case PurposeBuild:
		return !c.OrdinaryValidation && !c.MutableSnapshotPublish
	case PurposeDeployment:
		return !c.OrdinaryValidation
	default:
		return false
	}
}

func (c WorkflowClassification) EligibleForSavings() bool {
	return c.Classified() && (c.Purpose == PurposeValidation || c.Purpose == PurposeBuild)
}

// ClassifyWorkflow derives a conservative purpose from workflow job steps.
// Workflow and job names are deliberately ignored. Unknown actions or
// unrecognized workflows fail closed so the result cannot certify side effects.
func ClassifyWorkflow(source []byte) (WorkflowClassification, error) {
	return ClassifyWorkflowWithLocalActions(source, nil)
}

// ClassifyWorkflowWithLocalActions resolves composites from a verified snapshot
// of the default checkout used by the workflow.
func ClassifyWorkflowWithLocalActions(source []byte, read LocalActionReader) (WorkflowClassification, error) {
	return ClassifyWorkflowWithActions(source, ActionSources{Local: read})
}

// ClassifyWorkflowWithActions also resolves pinned composites and reusable
// workflows of other repositories. It keeps failing closed: anything that
// sources cannot resolve leaves the purpose unknown.
func ClassifyWorkflowWithActions(source []byte, sources ActionSources) (WorkflowClassification, error) {
	workflow, parseErrors := actionlint.Parse(source)
	if len(parseErrors) > 0 || workflow == nil {
		if len(parseErrors) > 0 {
			return WorkflowClassification{}, fmt.Errorf("parse workflow for purpose: %s: %w", parseErrors[0], ErrUnclassifiable)
		}
		return WorkflowClassification{}, fmt.Errorf("parse workflow for purpose: no syntax tree: %w", ErrUnclassifiable)
	}
	if len(workflow.Jobs) == 0 {
		return WorkflowClassification{}, fmt.Errorf("classify workflow purpose: no jobs: %w", ErrUnclassifiable)
	}

	resolver := compositeResolver{ActionSources: sources}
	observed, evidence := workflowContext(workflow, source)
	if observed.unknown {
		// The workflow cannot be certified, so do not spend reads on it.
		resolver.Pinned = nil
	}
	for _, job := range workflow.Jobs {
		part, facts := resolver.classifyJob(job)
		observed.merge(part)
		evidence = append(evidence, facts...)
	}
	if observed.unknown {
		evidence = append(evidence, "unmodeled or insufficient job evidence")
	}
	if observed.validation && observed.build {
		observed.unknown = true
		evidence = append(evidence, "mixed build and validation purposes")
	}
	classification := WorkflowClassification{Evidence: uniqueSorted(evidence), Tests: observed.tests, Confidence: "high"}
	switch {
	case observed.deployment:
		// Observed deployment is certain whatever else is opaque; it already
		// excludes the workflow from ordinary validation.
		classification.Purpose = PurposeDeployment
		classification.MutableSnapshotPublish = observed.mutableSnapshot
	case observed.compositeUnresolved:
		classification.Purpose = PurposeUnknown
	case observed.unknown:
		classification.Purpose = PurposeUnknown
	case observed.validation:
		classification.Purpose = PurposeValidation
		classification.OrdinaryValidation = true
	case observed.build:
		classification.Purpose = PurposeBuild
	default:
		classification.Purpose = PurposeUnknown
	}
	if classification.Purpose == PurposeUnknown {
		classification.Confidence = "insufficient"
	}
	return classification, nil
}

// classifyWorkflowExecution retains the fail-closed behavior for unrecognized
// step kinds while keeping shell and pinned-action semantics independent.
func classifyWorkflowExecution(execution any) (shellClassification, []string) {
	var facts []string
	var result shellClassification
	switch exec := execution.(type) {
	case *actionlint.ExecRun:
		if exec.Run == nil || unsupportedShell(exec.Shell) {
			result.unknown = true
			return result, nil
		}
		result = classifyShellScript(exec.Run.Value)
		if result.tests {
			facts = append(facts, "recognized test command")
		}
		if result.validation {
			facts = append(facts, "workflow contains a recognized test, lint, or static-analysis command")
		}
		if result.build {
			facts = append(facts, "workflow contains a recognized build command")
		}
		if result.deployment {
			facts = append(facts, "workflow contains a recognized publication or deployment command")
		}
		if result.mutableSnapshot {
			facts = append(facts, "publication targets a mutable latest or main tag")
		}
	case *actionlint.ExecAction:
		return classifyPinnedWorkflowAction(exec)
	default:
		result.unknown = true
	}
	return result, facts
}

// classifyPinnedWorkflowAction never certifies an unpinned/unknown action as
// ordinary validation. Mutating github-script and image pushes remain explicit.
func classifyPinnedWorkflowAction(exec *actionlint.ExecAction) (shellClassification, []string) {
	var result shellClassification
	var facts []string
	if exec == nil || exec.Uses == nil {
		result.unknown = true
		return result, nil
	}
	uses := strings.ToLower(actionUses(exec))
	at := strings.LastIndexByte(uses, '@')
	if at < 0 || !isFullGitSHA(uses[at+1:]) {
		result.unknown = true
		return result, nil
	}
	uses = uses[:at]
	switch uses {
	case "actions/checkout", "actions/setup-go", "actions/setup-node", "actions/setup-python", "actions/setup-java", "actions/setup-dotnet",
		"actions/cache",
		// upload-artifact only stores workflow output for the run; it does
		// not publish to an external destination, so it stays a preparation
		// action. Downstream workflow_run consumers are already classified
		// unknown by the privileged-trigger rule.
		"actions/upload-artifact",
		"actions/download-artifact", "docker/setup-buildx-action",
		"docker/setup-qemu-action", "docker/setup-compose-action",
		"docker/metadata-action":
		facts = append(facts, "pinned preparation action "+uses)
	case "actions/deploy-pages", "azure/webapps-deploy", "softprops/action-gh-release", "peaceiris/actions-gh-pages":
		result.deployment = true
		facts = append(facts, "pinned publication action "+uses)
	case "actions/github-script":
		lower := strings.ToLower(actionInput(exec, "script"))
		if containsCommand(lower, []string{
			".create(", ".update(", ".merge(", ".dispatch(", "createworkflowdispatch",
			"createworkflowrun", "delete", "updatebranch",
		}) {
			result.deployment = true
			facts = append(facts, "github-script contains a mutating API operation")
		} else {
			result.unknown = true
		}
	case "docker/build-push-action":
		push := strings.TrimSpace(actionInput(exec, "push"))
		if strings.EqualFold(push, "true") {
			result.deployment = true
			facts = append(facts, "docker/build-push-action has push=true")
			tags := strings.ToLower(actionInput(exec, "tags"))
			if strings.Contains(tags, "latest") || strings.Contains(tags, "value=main") ||
				strings.Contains(tags, ":main") {
				result.mutableSnapshot = true
				facts = append(facts, "published image tags include a mutable latest or main tag")
			}
		} else if (exec.Inputs["push"] != nil && !strings.EqualFold(push, "false")) || exec.Inputs["outputs"] != nil || exec.Inputs["cache-to"] != nil {
			result.unknown = true
			facts = append(facts, "unresolved image export or push")
		} else {
			result.build = true
			facts = append(facts, "workflow builds an image without publishing it")
		}
	default:
		// docker/login-action is intentionally absent: authenticating to a
		// registry grants publish credentials to every later step, so a
		// workflow using it stays unknown rather than ordinary validation.
		result.unknown = true
		result.unmodeled = true
	}
	return result, facts
}

type shellClassification struct {
	tests               bool
	validation          bool
	build               bool
	deployment          bool
	mutableSnapshot     bool
	unknown             bool
	compositeUnresolved bool
	// checkedOut means a checkout ran, so the workspace may hold another commit.
	checkedOut bool
	// unmodeled marks one pinned action whose metadata may still explain it.
	unmodeled bool
}

func (s *shellClassification) merge(other shellClassification) {
	s.tests = s.tests || other.tests
	s.validation = s.validation || other.validation
	s.build = s.build || other.build
	s.deployment = s.deployment || other.deployment
	s.mutableSnapshot = s.mutableSnapshot || other.mutableSnapshot
	s.unknown = s.unknown || other.unknown
	s.compositeUnresolved = s.compositeUnresolved || other.compositeUnresolved
	s.checkedOut = s.checkedOut || other.checkedOut
}

// classifyShellScript only trusts simple, single shell commands from a small
// allowlist. Compound commands and shell syntax can hide side effects, so they
// fail closed instead of letting a test command certify the whole workflow.
func classifyShellScript(script string) shellClassification {
	var result shellClassification
	seenCommand := false
	testCommands := []string{"go test", "node --test", "npm test", "pnpm test", "yarn test",
		"pytest", "python -m pytest", "cargo test"}
	validationCommands := []string{"go vet", "gofmt -d", "actionlint", "staticcheck",
		"gosec", "govulncheck", "shellcheck",
	}
	buildCommands := []string{
		"go build", "npm run build", "pnpm build", "docker build", "docker buildx build", "cargo build",
		"dotnet build", "make build",
	}
	deploymentCommands := []string{
		"docker push", "crane tag", "gh release", "vercel deploy", "npm publish", "git push",
		"terraform apply", "kubectl apply", "/api/v1/deployments/",
	}
	for _, rawLine := range strings.Split(script, "\n") {
		line := strings.TrimSpace(strings.ToLower(rawLine))
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		seenCommand = true
		if strings.ContainsAny(line, ";|&$()<>\x60\\") {
			result.unknown = true
			continue
		}
		// Quote boundaries are ignored when screening generic code-loading
		// flags; governed tools (go build/test/vet, pytest) additionally need
		// an exact flag allowlist match on the original-case line.
		screened := strings.ReplaceAll(strings.ReplaceAll(line, "'", ""), "\"", "")
		_, balanced := shellTokens(strings.TrimSpace(rawLine))
		if matched, allowed := allowedToolInvocation(strings.TrimSpace(rawLine)); injectsCode(screened) || (matched && !allowed) {
			result.unknown = true
			continue
		}
		if balanced && matchesSimpleCommand(line, testCommands) {
			result.validation = true
			result.tests = true
			continue
		}
		if balanced && (isShellSyntaxCheck(line) || matchesSimpleCommand(line, validationCommands)) {
			result.validation = true
			continue
		}
		if balanced && matchesSimpleCommand(line, buildCommands) {
			if strings.HasPrefix(line, "docker ") && containsCommand(" "+line+" ", []string{" --push ", " --push=true "}) {
				result.deployment = true
			} else if ambiguousBuild(line) {
				result.unknown = true
			} else {
				result.build = true
			}
			continue
		}
		if matchesSimpleCommand(line, deploymentCommands) {
			result.deployment = true
			if strings.HasPrefix(line, "crane tag ") &&
				(strings.Contains(line, "latest") || strings.Contains(line, ":main")) {
				result.mutableSnapshot = true
			}
			continue
		}
		if strings.HasPrefix(line, "curl ") && strings.Contains(line, " -x post ") {
			result.deployment = true
			continue
		}
		result.unknown = true
	}
	if !seenCommand {
		result.unknown = true
	}
	return result
}

func matchesSimpleCommand(line string, patterns []string) bool {
	for _, pattern := range patterns {
		if line == pattern || strings.HasPrefix(line, pattern+" ") {
			return true
		}
	}
	return false
}

// isShellSyntaxCheck permits `sh -n` and `bash -n` only with plain file-path
// arguments. Any token starting with `-` or `+` (such as `+n`, `-c`, or `--`)
// can re-enable execution or alter parsing and fails closed.
func isShellSyntaxCheck(line string) bool {
	fields := strings.Fields(line)
	if len(fields) < 3 || (fields[0] != "sh" && fields[0] != "bash") || fields[1] != "-n" {
		return false
	}
	for _, arg := range fields[2:] {
		if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+") || !isPlainFilePathArg(arg) {
			return false
		}
	}
	return true
}

func isPlainFilePathArg(arg string) bool {
	if arg == "" {
		return false
	}
	for i := 0; i < len(arg); i++ {
		c := arg[i]
		isLower := c >= 'a' && c <= 'z'
		isDigit := c >= '0' && c <= '9'
		if !isLower && !isDigit && c != '.' && c != '_' && c != '/' && c != '-' {
			return false
		}
	}
	return true
}

func actionInput(action *actionlint.ExecAction, name string) string {
	if action == nil {
		return ""
	}
	input := action.Inputs[strings.ToLower(name)]
	if input == nil || input.Value == nil {
		return ""
	}
	return input.Value.Value
}

func containsCommand(source string, patterns []string) bool {
	for _, pattern := range patterns {
		if strings.Contains(source, pattern) {
			return true
		}
	}
	return false
}

func uniqueSorted(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value != "" && !seen[value] {
			seen[value] = true
			out = append(out, value)
		}
	}
	sort.Strings(out)
	return out
}

func ambiguousBuild(line string) bool {
	if strings.HasPrefix(line, "make build") {
		return line != "make build"
	}
	return strings.HasPrefix(line, "docker ") && (strings.ContainsAny(line, "'\"\t") ||
		containsCommand(line, []string{"--push", "--output", "--cache-to"}) || slices.ContainsFunc(strings.Fields(line), shortOutputOption))
}

// shortOutputOption finds -o, also behind other short options, as in -qo. The
// options -f and -t take the rest of the word as their value.
func shortOutputOption(word string) bool {
	options, ok := strings.CutPrefix(word, "-")
	if !ok || strings.HasPrefix(options, "-") {
		return false
	}
	if value := strings.IndexAny(options, "ft"); value >= 0 {
		options = options[:value]
	}
	return strings.Contains(options, "o")
}
