package workflowparser

import (
	"regexp"
	"strings"

	"github.com/rhysd/actionlint"
	"go.yaml.in/yaml/v4"
)

// Inspect decoded scalars so YAML escapes cannot hide a context reference.
// Never include expression text or input values in the evidence.
var secretContext = regexp.MustCompile("(?i)\\bsecrets\\b")

func sensitiveContext(source []byte) bool {
	var root yaml.Node
	if yaml.Unmarshal(source, &root) != nil {
		return true
	}
	var visit func(*yaml.Node) bool
	visit = func(n *yaml.Node) bool {
		if n.Kind == yaml.ScalarNode && secretContext.MatchString(n.Value) && (strings.Contains(n.Value, "${{") || strings.ContainsAny(n.Value, ".[")) {
			return true
		}
		for _, child := range n.Content {
			if visit(child) {
				return true
			}
		}
		return false
	}
	return visit(&root)
}

// Environment allowlist: CI evidence classification only certifies a workflow
// when all declared workflow, job, step, and composite-step environment
// variables come from this small explicitly-safe set with constrained literal
// values (free of expressions). Using an allowlist instead of a denylist fails
// closed on unmodeled runtime, linker, or toolchain hooks (such as GOFLAGS,
// DOTNET_STARTUP_HOOKS, CORECLR_*, PATH, NPM_CONFIG_*, GIT_*, CC/CXX/LD/
// GOCACHEPROG, JAVA_TOOL_OPTIONS/_JAVA_OPTIONS/JDK_JAVA_OPTIONS/MAVEN_OPTS/
// GRADLE_OPTS, RUBYOPT, PERL5OPT, and DYLD_*). Secret references in env values
// are also caught separately by sensitiveContext.
var allowedEnvValidators = map[string]func(string) bool{
	"CI":                      isBoolLikeEnv,
	"TZ":                      isTimezoneEnv,
	"LANG":                    isLocaleOrTermEnv,
	"LC_ALL":                  isLocaleOrTermEnv,
	"TERM":                    isLocaleOrTermEnv,
	"FORCE_COLOR":             isColorLevelEnv,
	"NO_COLOR":                isBoolLikeEnv,
	"NODE_ENV":                isNodeEnv,
	"GOMAXPROCS":              isPositiveIntEnv,
	"CGO_ENABLED":             isZeroOrOneEnv,
	"GOOS":                    isKnownGOOSEnv,
	"GOARCH":                  isKnownGOARCHEnv,
	"RUST_BACKTRACE":          isRustBacktraceEnv,
	"PYTHONUNBUFFERED":        isBoolLikeEnv,
	"PYTHONDONTWRITEBYTECODE": isBoolLikeEnv,
	"DEBUG":                   isDebugEnv,
}

func allowedEnvEntry(name, value string) bool {
	validate, ok := allowedEnvValidators[strings.ToUpper(strings.TrimSpace(name))]
	if !ok {
		return false
	}
	v := strings.TrimSpace(value)
	if v == "" || strings.Contains(v, "${{") || injectsCode(strings.ToLower(v)) {
		return false
	}
	return validate(v)
}

func isBoolLikeEnv(v string) bool {
	switch strings.ToLower(v) {
	case "true", "false", "1", "0":
		return true
	default:
		return false
	}
}

func isZeroOrOneEnv(v string) bool {
	return v == "0" || v == "1"
}

func isColorLevelEnv(v string) bool {
	switch strings.ToLower(v) {
	case "0", "1", "2", "3", "true", "false":
		return true
	default:
		return false
	}
}

func isNodeEnv(v string) bool {
	return v == "test" || v == "development" || v == "production"
}

func isPositiveIntEnv(v string) bool {
	if len(v) == 0 || len(v) > 6 {
		return false
	}
	nonZero := false
	for i := 0; i < len(v); i++ {
		if v[i] < '0' || v[i] > '9' {
			return false
		}
		if v[i] != '0' {
			nonZero = true
		}
	}
	return nonZero
}

func isKnownGOOSEnv(v string) bool {
	switch v {
	case "linux", "darwin", "windows", "freebsd", "openbsd", "netbsd",
		"dragonfly", "solaris", "illumos", "aix", "plan9", "js", "wasip1",
		"android", "ios":
		return true
	default:
		return false
	}
}

func isKnownGOARCHEnv(v string) bool {
	switch v {
	case "amd64", "arm64", "386", "arm", "ppc64", "ppc64le", "mips",
		"mipsle", "mips64", "mips64le", "s390x", "riscv64", "loong64", "wasm":
		return true
	default:
		return false
	}
}

func isRustBacktraceEnv(v string) bool {
	return v == "0" || v == "1" || v == "full"
}

func isLocaleOrTermEnv(v string) bool {
	if v[0] == '-' || v[0] == '.' {
		return false
	}
	for i := 0; i < len(v); i++ {
		if !isSafeTokenByte(v[i]) && v[i] != '.' && v[i] != '-' {
			return false
		}
	}
	return true
}

func isTimezoneEnv(v string) bool {
	if v[0] == ':' || v[0] == '/' || v[0] == '-' || v[0] == '+' || v[0] == '.' || strings.Contains(v, "..") {
		return false
	}
	for i := 0; i < len(v); i++ {
		if !isSafeTokenByte(v[i]) && v[i] != '/' && v[i] != '+' && v[i] != '-' {
			return false
		}
	}
	return true
}

func isDebugEnv(v string) bool {
	if v[0] == '-' || v[0] == '+' {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if !isSafeTokenByte(c) && c != '.' && c != ',' && c != ':' && c != '*' && c != '-' {
			return false
		}
	}
	return true
}

func isSafeTokenByte(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_'
}

// unsafeEnv reports an environment mapping that is not proven safe: an
// uninspectable expression, a nil entry, or any key/value outside the allowlist.
func unsafeEnv(env *actionlint.Env) bool {
	if env == nil {
		return false
	}
	if env.Expression != nil {
		return true
	}
	for key, variable := range env.Vars {
		if variable == nil || variable.Name == nil || variable.Value == nil {
			return true
		}
		if !allowedEnvEntry(key, variable.Value.Value) || !allowedEnvEntry(variable.Name.Value, variable.Value.Value) {
			return true
		}
	}
	return false
}

func unsafeEnvMap(env map[string]string) bool {
	for key, value := range env {
		if !allowedEnvEntry(key, value) {
			return true
		}
	}
	return false
}

// injectsCode detects flags that make a test or build tool run another
// program or load code. Scope ambiguous flags to their tools so ordinary
// arguments such as go test -p 4 and go build -o bin/app stay eligible.
func injectsCode(line string) bool {
	if containsCommand(line, []string{"-exec", "-toolexec", "-vettool", "-overlay",
		"--script-shell", "--require", "--import", "--loader", "--experimental-loader",
		"--test-reporter", "--test-global-setup", "--env-file",
		"-shellcheck", "-pyflakes", "-extld"}) {
		return true
	}
	fields := strings.Fields(line)
	cargo := strings.HasPrefix(line, "cargo ")
	for _, field := range fields {
		if field == "-r" || strings.HasPrefix(field, "-r=") {
			return true
		}
		if cargo && (field == "--config" || strings.HasPrefix(field, "--config=")) {
			return true
		}
	}
	return false
}

func elevated(p *actionlint.Permissions) bool {
	if p == nil {
		return false
	}
	if p.All != nil {
		return p.All.Value != "read-all"
	}
	for _, scope := range p.Scopes {
		if scope == nil || scope.Value == nil || (scope.Value.Value != "read" && scope.Value.Value != "none") {
			return true
		}
	}
	return false
}

func customShell(d *actionlint.Defaults) bool {
	return d != nil && d.Run != nil && unsupportedShell(d.Run.Shell)
}

func unsupportedShell(shell *actionlint.String) bool {
	return shell != nil && shell.Value != "bash" && shell.Value != "sh"
}

func workflowContext(w *actionlint.Workflow, source []byte) (shellClassification, []string) {
	var result shellClassification
	var facts []string
	for _, event := range w.On {
		switch event.EventName() {
		case "pull_request":
			facts = append(facts, "pull request trigger")
		case "push":
			facts = append(facts, "push trigger")
			if hook, ok := event.(*actionlint.WebhookEvent); ok && !hook.Branches.IsEmpty() {
				facts = append(facts, "push restricted by branch filter")
			}
		case "pull_request_target", "workflow_run", "release":
			result.unknown = true
			facts = append(facts, "privileged or release trigger")
		}
	}
	if sensitiveContext(source) {
		result.unknown = true
		facts = append(facts, "secret context reference")
	}
	if elevated(w.Permissions) {
		result.unknown = true
		facts = append(facts, "workflow requests elevated permissions")
	}
	if customShell(w.Defaults) {
		result.unknown = true
		facts = append(facts, "unmodeled default shell")
	}
	if unsafeEnv(w.Env) {
		result.unknown = true
		facts = append(facts, "workflow environment can alter command execution")
	}
	return result, facts
}

// Reconciliation shares one classification across all executions of an
// attempt. Every job must independently establish its purpose, including
// setup-only jobs that would otherwise borrow evidence from another job.
func (r *compositeResolver) classifyJob(job *actionlint.Job) (shellClassification, []string) {
	if job == nil || (job.WorkflowCall == nil && len(job.Steps) == 0) {
		return shellClassification{unknown: true}, []string{"missing job steps"}
	}
	var result shellClassification
	var facts []string
	if job.WorkflowCall != nil {
		result, facts = r.classifyCall(job.WorkflowCall)
	}
	if elevated(job.Permissions) {
		result.unknown = true
		facts = append(facts, "job requests elevated permissions")
	}
	if job.Environment != nil {
		result.unknown = true
		facts = append(facts, "job targets an environment")
	}
	if customShell(job.Defaults) {
		result.unknown = true
		facts = append(facts, "unmodeled job shell")
	}
	if job.Container != nil {
		result.unknown = true
		facts = append(facts, "job runs in an unmodeled container")
	}
	if job.Services != nil && (job.Services.Expression != nil || len(job.Services.Value) > 0) {
		result.unknown = true
		facts = append(facts, "job defines unmodeled services")
	}
	if unsafeEnv(job.Env) {
		result.unknown = true
		facts = append(facts, "job environment can alter command execution")
	}
	checkout := len(job.Steps) > 0 && r.headCheckout(job.Steps[0])
	for i, step := range job.Steps {
		if step == nil {
			result.unknown = true
			checkout = false
			continue
		}
		part, evidence := r.classify(step.Exec, checkout, 0)
		if unsafeEnv(step.Env) {
			part.unknown = true
			evidence = append(evidence, "step environment can alter command execution")
		}
		result.merge(part)
		facts = append(facts, evidence...)
		checkout = checkout && !part.unknown && (i == 0 || !part.checkedOut)
	}
	if !result.validation && !result.build && !result.deployment {
		result.unknown = true
	}
	return result, facts
}
