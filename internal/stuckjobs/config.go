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
	c := Config{Mode: strings.ToLower(strings.TrimSpace(getenv("RUNNERHUB_STUCK_JOB_WATCHDOG"))), RetriesPerRun: defaultRetriesPerRun}
	switch c.Mode {
	case "", ModeOff:
		c.Mode = ModeOff
		return c, nil
	case ModeDryRun:
		return c, nil
	case ModeRetry:
	default:
		return Config{}, fmt.Errorf("RUNNERHUB_STUCK_JOB_WATCHDOG must be off, dry-run or retry, got %q", c.Mode)
	}
	c.Repositories = map[string]bool{}
	for _, name := range strings.Split(getenv("RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES"), ",") {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" {
			continue
		}
		if !repositoryName.MatchString(name) {
			return Config{}, fmt.Errorf("RUNNERHUB_STUCK_JOB_RETRY_REPOSITORIES must list owner/repo names separated by commas, got %q", name)
		}
		c.Repositories[name] = true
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
