package infraretry

import "github.com/eutelic/runnerhub/internal/stuckjobs"

// Config is the operator's configuration of infrastructure retries.
type Config struct {
	Mode string // stuckjobs.ModeOff, ModeDryRun or ModeRetry
	// Repositories may have lost jobs re-run. Keys are lower-case "owner/repo".
	// Empty means no job is ever re-run.
	Repositories map[string]bool
}

// ParseConfig reads the environment variables. Unknown values are errors, so a
// typo cannot silently enable or widen automatic re-runs.
func ParseConfig(getenv func(string) string) (Config, error) {
	mode, err := stuckjobs.ParseMode("RUNNERHUB_INFRA_RETRY", getenv)
	if err != nil || mode == stuckjobs.ModeOff {
		return Config{Mode: mode}, err
	}
	repositories, err := stuckjobs.ParseRepositories("RUNNERHUB_INFRA_RETRY_REPOSITORIES", getenv)
	if err != nil {
		return Config{}, err
	}
	return Config{Mode: mode, Repositories: repositories}, nil
}
