package workflowparser

import (
	"path"
	"regexp"
	"strings"
)

// Tool invocations that can write files or load code through flags are
// certified only from an allowlist: every flag must be listed here and every
// value must validate. Anything else (unknown flag, -ldflags, -C, -exec,
// -p plugin, --rootdir, ...) leaves the line unknown. Matching is on the
// original-case line, so `-C` is never confused with `-c`.

// valueCheck validates a flag value; a nil check marks a boolean flag.
type valueCheck func(string) bool

type toolSpec struct {
	commands []string
	flags    map[string]valueCheck
	bare     *regexp.Regexp // zero-argument flag clusters such as -qx or -ra
	arg      valueCheck     // positional arguments
	dashes   bool           // accept --name for -name (Go flag package)
	// optional lists flags whose value is only accepted as --name=value
	// (argparse nargs="?"); a bare --name never consumes the next token.
	optional map[string]bool
}

var (
	wordRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.,:^*+?\[\]/-]*$`)
	exprRE   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.,:^*+?\[\] /-]*$`)
	pathRE   = regexp.MustCompile(`^[A-Za-z0-9_./+-]+$`)
	nodeRE   = regexp.MustCompile(`^[A-Za-z0-9_.,:\[\]/ -]*$`)
	intRE    = regexp.MustCompile(`^[0-9]+$`)
	durRE    = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h)$`)
	shortRE  = regexp.MustCompile(`^-([qvxsl]+|r[a-zA-Z]+)$`)
	goPatRE  = regexp.MustCompile(`^[A-Za-z0-9_.,@+/-]+$`)
	noDashRE = regexp.MustCompile(`^[^-]`)
)

func enum(values ...string) valueCheck {
	return func(v string) bool {
		for _, allowed := range values {
			if v == allowed {
				return true
			}
		}
		return false
	}
}

func matches(re *regexp.Regexp) valueCheck {
	return func(v string) bool { return re.MatchString(v) && noDashRE.MatchString(v) }
}

// workspacePath accepts relative paths that stay inside the workspace after
// cleaning: no absolute, home, drive, backslash or quoted forms, and no
// escaping `..` components.
func workspacePath(v string) bool {
	if !pathRE.MatchString(v) || strings.HasPrefix(v, "/") || strings.HasPrefix(v, "-") {
		return false
	}
	cleaned := path.Clean(v)
	return cleaned != ".." && !strings.HasPrefix(cleaned, "../")
}

// pytestNode accepts a workspace path optionally followed by ::node ids.
func pytestNode(v string) bool {
	file, node, hasNode := strings.Cut(v, "::")
	return workspacePath(file) && (!hasNode || nodeRE.MatchString(node))
}

var (
	isInt    = matches(intRE)
	isDur    = matches(durRE)
	isBool   = enum("true", "false")
	isWord   = matches(wordRE)
	isExpr   = matches(exprRE)
	isGoPath = func(v string) bool { return workspacePath(v) && goPatRE.MatchString(v) }
)

var goCommon = map[string]valueCheck{
	"-v": nil, "-race": nil, "-trimpath": nil, "-a": nil,
	"-p": isInt, "-tags": isWord, "-buildvcs": isBool,
	"-mod": enum("readonly", "vendor", "mod"),
}

func goFlags(extra map[string]valueCheck) map[string]valueCheck {
	flags := map[string]valueCheck{}
	for _, set := range []map[string]valueCheck{goCommon, extra} {
		for name, check := range set {
			flags[name] = check
		}
	}
	return flags
}

var toolSpecs = []toolSpec{
	{commands: []string{"go build"}, dashes: true, arg: isGoPath,
		flags: goFlags(map[string]valueCheck{"-o": workspacePath})},
	{commands: []string{"go vet"}, dashes: true, arg: isGoPath, flags: goFlags(nil)},
	{commands: []string{"go test"}, dashes: true, arg: isGoPath, flags: goFlags(map[string]valueCheck{
		"-c": nil, "-o": workspacePath, "-short": nil, "-cover": nil, "-json": nil, "-failfast": nil,
		"-benchmem": nil, "-count": isInt, "-run": isWord, "-skip": isWord, "-bench": isWord,
		"-timeout": isDur, "-benchtime": isWord, "-parallel": isInt, "-shuffle": isWord,
		"-covermode": enum("set", "count", "atomic"), "-coverpkg": isWord,
		"-coverprofile": workspacePath, "-cpuprofile": workspacePath, "-memprofile": workspacePath,
	})},
	{commands: []string{"pytest", "python -m pytest"}, optional: map[string]bool{"--cov": true}, bare: shortRE, arg: pytestNode, flags: map[string]valueCheck{
		"-k": isExpr, "-m": isExpr, "-n": matches(regexp.MustCompile(`^([0-9]+|auto|logical)$`)),
		"--collect-only": nil, "--co": nil, "--strict-markers": nil, "--strict-config": nil,
		"--no-header": nil, "--disable-warnings": nil, "--exitfirst": nil, "--verbose": nil, "--quiet": nil,
		"--color": enum("yes", "no", "auto"), "--maxfail": isInt, "--durations": isInt,
		"--tb":  enum("auto", "long", "short", "line", "native", "no"),
		"--cov": workspacePath, "--cov-report": enum("term", "term-missing"),
	}},
}

// allowedToolInvocation reports (matched, ok): matched when the line names a
// governed tool, ok when its quoting, flags, values and arguments all pass.
func allowedToolInvocation(raw string) (matched, ok bool) {
	line := strings.ToLower(raw)
	for _, spec := range toolSpecs {
		if !matchesSimpleCommand(line, spec.commands) {
			continue
		}
		tokens, balanced := shellTokens(strings.TrimSpace(raw))
		if !balanced {
			return true, false
		}
		for _, command := range spec.commands {
			if n := len(strings.Fields(command)); len(tokens) >= n && strings.Join(tokens[:n], " ") == command {
				return true, spec.allows(tokens[n:])
			}
		}
		return true, false
	}
	return false, false
}

func (s toolSpec) allows(tokens []string) bool {
	for i := 0; i < len(tokens); i++ {
		token := tokens[i]
		if !strings.HasPrefix(token, "-") {
			if !s.arg(token) {
				return false
			}
			continue
		}
		if s.bare != nil && s.bare.MatchString(token) {
			continue
		}
		name, value, hasValue := strings.Cut(token, "=")
		if s.dashes {
			name = "-" + strings.TrimLeft(name, "-")
		}
		check, listed := s.flags[name]
		switch {
		case !listed:
			return false
		case check == nil:
			if hasValue && !isBool(value) {
				return false
			}
		case hasValue:
			if !check(value) {
				return false
			}
		case s.optional[name]:
		case i+1 < len(tokens) && check(tokens[i+1]):
			i++
		default:
			return false
		}
	}
	return true
}

// shellTokens splits on whitespace. A quote may only wrap a whole token (at
// its start or directly after `=`), must close before the token ends, and may
// not contain the other quote kind; anything else reports unbalanced.
func shellTokens(line string) (tokens []string, balanced bool) {
	var current strings.Builder
	var quote rune
	started, closed := false, false
	var prev rune
	for _, r := range line {
		switch {
		case quote != 0:
			if r == quote {
				quote, closed = 0, true
			} else if r == '\'' || r == '"' {
				return nil, false
			} else {
				current.WriteRune(r)
			}
		case r == '\'' || r == '"':
			if closed || (started && prev != '=') {
				return nil, false
			}
			quote, started = r, true
		case r == ' ' || r == '\t':
			if started {
				tokens = append(tokens, current.String())
				current.Reset()
			}
			started, closed = false, false
		default:
			if closed {
				return nil, false
			}
			current.WriteRune(r)
			started = true
		}
		prev = r
	}
	if quote != 0 {
		return nil, false
	}
	if started {
		tokens = append(tokens, current.String())
	}
	return tokens, true
}
