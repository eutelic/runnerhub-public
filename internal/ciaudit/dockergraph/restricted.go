package dockergraph

import (
	"fmt"
	"io/fs"
	"regexp"
	"strings"
	"unicode"
)

var restrictedStageName = regexp.MustCompile("^[a-z][a-z0-9_.-]*$")

// ParseRestricted accepts Dockerfiles whose repository context reads are
// represented by Parse. Other inputs (including the Dockerfile and ignore
// rules) must be accounted for independently by the caller.
func ParseRestricted(source string) (Graph, error) {
	stages := map[string]bool{}
	for _, raw := range strings.Split(source, "\n") {
		line := strings.Trim(raw, " \t\r")
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") && !strings.Contains(line, "=") && !strings.HasSuffix(line, "\\") {
			continue
		}
		if !plainInstruction(line, stages) {
			return Graph{}, fmt.Errorf("dockerfile instruction has unmodeled inputs")
		}
	}
	return Parse(source)
}

func plainInstruction(line string, stages map[string]bool) bool {
	// Docker separates words only at ASCII blanks. Any other space is part of a
	// file name there and a separator for Parse.
	if strings.ContainsFunc(line, func(r rune) bool { return r != ' ' && (unicode.IsSpace(r) || unicode.IsControl(r)) }) ||
		strings.Contains(line, "\\") || strings.Contains(line, "<<") {
		return false
	}
	fields := strings.Fields(line)
	switch strings.ToUpper(fields[0]) {
	case "FROM":
		if len(fields) != 4 || !strings.EqualFold(fields[2], "AS") || strings.Contains(fields[1], "$") || !restrictedStageName.MatchString(fields[3]) ||
			(stages[strings.ToLower(fields[1])] && !stages[fields[1]]) {
			return false
		}
		stages[fields[3]] = true
		return true
	case "COPY":
		return plainCopy(fields, stages)
	case "RUN":
		// A RUN mount can read the context without a modeled COPY.
		return len(fields) > 1 && !strings.Contains(strings.ToLower(line), "--mount")
	case "ARG", "CMD", "ENTRYPOINT", "ENV", "EXPOSE", "HEALTHCHECK", "LABEL", "SHELL", "STOPSIGNAL", "USER", "VOLUME", "WORKDIR":
		return true
	default:
		return false
	}
}

func plainCopy(fields []string, stages map[string]bool) bool {
	if len(fields) < 3 {
		return false
	}
	fromStage := false
	for i, value := range fields[1 : len(fields)-1] {
		if stage, ok := strings.CutPrefix(value, "--from="); ok {
			if i != 0 || !stages[stage] {
				return false
			}
			fromStage = true
			continue
		}
		source := strings.TrimSuffix(strings.TrimPrefix(value, "./"), "/")
		if fromStage {
			// An absolute path here is inside the earlier stage.
			source = strings.TrimPrefix(source, "/")
		}
		if strings.HasPrefix(value, "-") || strings.ContainsAny(value, "*?[]$\"'") || !fs.ValidPath(source) {
			return false
		}
	}
	return true
}
