package workflowparser

import (
	"errors"
	"fmt"
	"io/fs"
	"path"
	"reflect"
	"regexp"
	"strings"

	"github.com/rhysd/actionlint"
)

var (
	buildArgumentName = regexp.MustCompile("^[A-Za-z_][A-Za-z0-9_]*$")
	quotedText        = regexp.MustCompile(`'[^']*'|"[^"]*"`)
)

// JobPlan is the complete list of repository work done by one job whose whole
// execution could be skipped. PlanJob refuses every job with a step, setting
// or expression that this type cannot describe.
type JobPlan struct {
	JobID string
	// ExternalState reports that the result also depends on content outside
	// the commit, such as a toolchain download, so it ages.
	ExternalState bool
	// InputFiles are repository files read by setup actions.
	InputFiles []string
	// Outputs are the top-level names below which Go commands write files. The
	// commands fail when the repository has something else in that place.
	Outputs []string
	Go      []GoCommand
	Docker  *DockerBuild
}

// GoCommand is one "go build", "go vet" or "go test" in the repository root.
type GoCommand struct {
	Verb     string
	Patterns []string
	// Output reports that the command names the file it writes.
	Output bool
}

// DockerBuild is one image build with the repository root as its context.
// An empty Target means the last stage.
type DockerBuild struct {
	Dockerfile string
	Target     string
}

// PlanJob describes the job with the given GitHub display name. The error is
// the reason why the job cannot be described exactly.
func PlanJob(source []byte, githubJobName string) (JobPlan, error) {
	classification, err := ClassifyWorkflow(source)
	if err != nil {
		return JobPlan{}, err
	}
	if !classification.EligibleForSavings() {
		return JobPlan{}, errors.New("the workflow is not classified as validation or build")
	}
	workflow, _ := actionlint.Parse(source)
	job, err := findJob(workflow, githubJobName)
	if err != nil {
		return JobPlan{}, err
	}
	fingerprint, err := FingerprintJob(source, githubJobName)
	if err != nil {
		return JobPlan{}, err
	}
	if err := plainJob(workflow, job); err != nil {
		return JobPlan{}, err
	}
	plan := JobPlan{JobID: jobID(job), ExternalState: fingerprint.ExternalState}
	for i, step := range job.Steps {
		if i == 0 {
			if !(&compositeResolver{}).headCheckout(step) {
				return JobPlan{}, errors.New("the first step is not a pinned default checkout")
			}
			continue
		}
		if err := plan.addStep(step); err != nil {
			return JobPlan{}, fmt.Errorf("step %d: %w", i+1, err)
		}
	}
	switch {
	case len(plan.Go) > 0 && plan.Docker != nil:
		return JobPlan{}, errors.New("the job mixes Go commands and an image build")
	case plan.Docker != nil:
		// Base images are pinned, but RUN instructions can download anything.
		plan.ExternalState = true
	case len(plan.Go) == 0:
		return JobPlan{}, errors.New("the job has no Go command or image build")
	}
	return plan, nil
}

// plainJob rejects job settings that give an execution an effect, an output or
// an input of its own.
func plainJob(workflow *actionlint.Workflow, job *actionlint.Job) error {
	switch {
	case job.If != nil || job.ContinueOnError != nil:
		return errors.New("the job is conditional or may fail without failing the run")
	case len(job.Outputs) > 0 || job.Snapshot != nil:
		return errors.New("the job has outputs")
	case job.Strategy != nil:
		return errors.New("the job uses a matrix")
	}
	for _, defaults := range []*actionlint.Defaults{workflow.Defaults, job.Defaults} {
		if defaults != nil && defaults.Run != nil && !repositoryRoot(defaults.Run.WorkingDirectory) {
			return errors.New("commands run outside the repository root")
		}
	}
	if hasExpression(workflow.Env, workflow.Defaults, job.Env, job.Defaults, job.RunsOn, job.Name) {
		return errors.New("the job settings contain an expression")
	}
	return nil
}

func hasExpression(nodes ...any) bool {
	for _, node := range nodes {
		for _, value := range collectStrings(reflect.ValueOf(node)) {
			if strings.Contains(value, "${{") {
				return true
			}
		}
	}
	return false
}

func repositoryRoot(directory *actionlint.String) bool {
	return directory == nil || directory.Value == "." || directory.Value == "./"
}

func (p *JobPlan) addStep(step *actionlint.Step) error {
	if step == nil || step.If != nil || step.ContinueOnError != nil {
		return errors.New("the step is conditional or may fail without failing the job")
	}
	if hasExpression(step.Env) {
		return errors.New("the step environment contains an expression")
	}
	switch exec := step.Exec.(type) {
	case *actionlint.ExecRun:
		return p.addScript(exec)
	case *actionlint.ExecAction:
		return p.addAction(exec)
	}
	return errors.New("the step is not modelled")
}

func (p *JobPlan) addAction(action *actionlint.ExecAction) error {
	_, repository := stepAction(&actionlint.Step{Exec: action})
	allowed := map[string][]string{
		"actions/setup-go":           {"go-version", "go-version-file", "check-latest", "cache", "cache-dependency-path", "architecture"},
		"docker/setup-buildx-action": {},
		"docker/build-push-action":   {"context", "file", "target", "push", "load", "tags", "labels", "platforms", "build-args", "pull", "no-cache"},
	}
	inputs, ok := allowed[repository]
	if !ok || action.Entrypoint != nil || action.Args != nil {
		return fmt.Errorf("action %s is not modelled", repository)
	}
	for name, input := range action.Inputs {
		if !enum(inputs...)(name) {
			return fmt.Errorf("%s input %s is not modelled", repository, name)
		}
		// Tags and labels name the result. They do not change what is built.
		if name != "tags" && name != "labels" && hasExpression(input) {
			return fmt.Errorf("%s input %s contains an expression", repository, name)
		}
	}
	switch repository {
	case "actions/setup-go":
		if file := strings.TrimSpace(actionInput(action, "go-version-file")); file != "" {
			if file = strings.TrimPrefix(file, "./"); !fs.ValidPath(file) {
				return errors.New("go-version-file is not a plain path in the repository")
			}
			p.InputFiles = append(p.InputFiles, file)
		}
	case "docker/build-push-action":
		for line := range strings.SplitSeq(actionInput(action, "build-args"), "\n") {
			if line = strings.TrimSpace(line); line == "" {
				continue
			}
			// The action reads the list as CSV, where a quote can join lines.
			if strings.Contains(line, `"`) {
				return errors.New("a build argument is quoted")
			}
			if err := buildArgument(line); err != nil {
				return err
			}
		}
		return p.setDocker(actionInput(action, "context"), actionInput(action, "file"), actionInput(action, "target"))
	}
	return nil
}

// buildArgument accepts NAME=value. A bare name takes its value from the
// environment, and BUILDKIT_SYNTAX replaces the program that reads the
// Dockerfile.
func buildArgument(argument string) error {
	name, _, ok := strings.Cut(argument, "=")
	if !ok || !buildArgumentName.MatchString(name) {
		return errors.New("a build argument comes from the environment")
	}
	if strings.HasPrefix(strings.ToUpper(name), "BUILDKIT_") {
		return errors.New("a build argument changes the builder")
	}
	return nil
}

func (p *JobPlan) setDocker(context, file, target string) error {
	if p.Docker != nil {
		return errors.New("the job builds more than one image")
	}
	if context = strings.TrimSpace(context); context != "." && context != "./" {
		return errors.New("the build context is not the repository root")
	}
	if file = strings.TrimPrefix(strings.TrimSpace(file), "./"); file == "" {
		file = "Dockerfile"
	}
	p.Docker = &DockerBuild{Dockerfile: file, Target: strings.TrimSpace(target)}
	return nil
}

func (p *JobPlan) addScript(run *actionlint.ExecRun) error {
	if !repositoryRoot(run.WorkingDirectory) {
		return errors.New("the command runs outside the repository root")
	}
	for _, line := range strings.Split(run.Run.Value, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		tokens, balanced := shellTokens(line)
		var err error
		switch {
		case strings.ContainsAny(quotedText.ReplaceAllString(line, ""), "*?["):
			err = errors.New("the shell can replace a pattern with file names")
		case !balanced || len(tokens) < 2:
			err = errors.New("a command is not modelled")
		case tokens[0] == "go":
			err = p.addGo(line, tokens)
		case tokens[0] == "docker" && tokens[1] == "build":
			err = p.addDocker(tokens[2:])
		case tokens[0] == "docker" && tokens[1] == "buildx" && len(tokens) > 2 && tokens[2] == "build":
			err = p.addDocker(tokens[3:])
		default:
			err = fmt.Errorf("command %q is not modelled", tokens[0])
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *JobPlan) addGo(line string, tokens []string) error {
	verb := tokens[1]
	if !enum("build", "vet", "test")(verb) {
		return errors.New("only go build, go vet and go test are modelled")
	}
	if _, allowed := allowedToolInvocation(line); !allowed {
		return errors.New("a go command has an unmodelled flag")
	}
	var spec toolSpec
	for _, candidate := range toolSpecs {
		if candidate.commands[0] == "go "+verb {
			spec = candidate
		}
	}
	if len(p.Go) > 0 && p.Go[len(p.Go)-1].Output {
		return errors.New("a go command could read the file that an earlier one wrote")
	}
	command := GoCommand{Verb: verb}
	args := tokens[2:]
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			command.Patterns = append(command.Patterns, args[i])
			continue
		}
		name, value, hasValue := strings.Cut("-"+strings.TrimLeft(args[i], "-"), "=")
		if enum("-c", "-cpuprofile", "-memprofile")(name) {
			return errors.New("a go command keeps its test program")
		}
		if spec.flags[name] == nil {
			continue
		}
		if !hasValue {
			// allowedToolInvocation has checked that the value is there.
			i++
			value = args[i]
		}
		if name == "-o" || name == "-coverprofile" {
			top, _, _ := strings.Cut(path.Clean(value), "/")
			if top == "." {
				return errors.New("a go command writes into the repository root")
			}
			command.Output = true
			p.Outputs = append(p.Outputs, top)
		}
		if name == "-mod" && value != "readonly" {
			return errors.New("a go command can change or replace its modules")
		}
	}
	if len(command.Patterns) == 0 {
		command.Patterns = []string{"."}
	}
	p.Go = append(p.Go, command)
	return nil
}

func (p *JobPlan) addDocker(args []string) error {
	var context, file, target string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			if context != "" {
				return errors.New("docker build has more than one context")
			}
			context = args[i]
			continue
		}
		name, value, hasValue := strings.Cut(args[i], "=")
		if name == "--no-cache" || name == "--pull" || name == "--load" {
			if hasValue {
				return fmt.Errorf("docker build flag %s has a value", name)
			}
			continue
		}
		if !enum("-f", "--file", "--target", "-t", "--tag", "--build-arg", "--platform")(name) {
			return errors.New("docker build has an unmodelled flag")
		}
		if !hasValue {
			if i++; i >= len(args) {
				return fmt.Errorf("docker build flag %s has no value", name)
			}
			value = args[i]
		}
		switch name {
		case "-f", "--file":
			file = value
		case "--target":
			target = value
		case "--build-arg":
			if err := buildArgument(value); err != nil {
				return err
			}
		}
	}
	return p.setDocker(context, file, target)
}
