package stuckjobs

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// Watchdog modes.
const (
	ModeOff    = "off"
	ModeDryRun = "dry-run"
	ModeRetry  = "retry"
)

const (
	defaultRetriesPerRun = 1
	maxRetriesPerRun     = 3
)

// Config is the operator's watchdog configuration.
type Config struct {
	Mode string
	// Repositories may have stuck workflow runs cancelled and re-run. Keys are
	// lower-case "owner/repo". Empty means no run is ever touched.
	Repositories  map[string]bool
	RetriesPerRun int
}

var repositoryName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*/[a-z0-9._-]+$`)

// ParseConfig reads the watchdog's environment variables. Unknown values are
// errors, so a typo cannot silently enable or widen automatic retries.
func ParseConfig(getenv func(string) string) (Config, error) {
	mode, err := ParseMode("RUNNERHUB_STUCK_JOB_WATCHDOG", getenv)
	if err != nil {
		return Config{}, err
	}
	c := Config{Mode: mode, RetriesPerRun: defaultRetriesPerRun}
	if c.Mode != ModeRetry {
		return c, nil
	}
	if c.Repositories, err = ParseRepositories("RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES", getenv); err != nil {
		return Config{}, err
	}
	if raw := strings.TrimSpace(getenv("RUNNERHUB_STUCK_JOB_RETRIES_PER_RUN")); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxRetriesPerRun {
			return Config{}, fmt.Errorf("RUNNERHUB_STUCK_JOB_RETRIES_PER_RUN must be from 1 to %d, got %q", maxRetriesPerRun, raw)
		}
		c.RetriesPerRun = n
	}
	return c, nil
}

// ParseMode reads a watchdog mode. An empty variable means off.
func ParseMode(variable string, getenv func(string) string) (string, error) {
	switch mode := strings.ToLower(strings.TrimSpace(getenv(variable))); mode {
	case "":
		return ModeOff, nil
	case ModeOff, ModeDryRun, ModeRetry:
		return mode, nil
	default:
		return "", fmt.Errorf("%s must be off, dry-run or retry, got %q", variable, mode)
	}
}

// ParseRepositories reads a comma-separated allowlist of repositories. Keys are
// lower-case "owner/repo". Wildcards are errors.
func ParseRepositories(variable string, getenv func(string) string) (map[string]bool, error) {
	out := map[string]bool{}
	for _, name := range strings.Split(getenv(variable), ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if !repositoryName.MatchString(name) {
			return nil, fmt.Errorf("%s must list owner/repo names separated by commas, got %q", variable, name)
		}
		out[name] = true
	}
	return out, nil
}
