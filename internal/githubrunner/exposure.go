package githubrunner

import (
	"context"
	"errors"
	"maps"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// ForkWorkflowsCatalog reads whether a private repository runs workflows from
// fork pull requests.
type ForkWorkflowsCatalog interface {
	ForkPullRequestWorkflows(ctx context.Context, owner, repo string) (bool, error)
}

// ForkPullRequestWorkflows needs the App's repository permission
// Administration: read.
func (c *HTTPCatalog) ForkPullRequestWorkflows(ctx context.Context, owner, repo string) (bool, error) {
	token, err := c.tokens.Token(ctx, core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo})
	if err != nil {
		return false, err
	}
	var settings struct {
		Run *bool `json:"run_workflows_from_fork_pull_requests"`
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/actions/permissions/fork-pr-workflows-private-repos"
	if err := c.get(ctx, path, token, &settings); err != nil {
		return false, err
	}
	if settings.Run == nil {
		return false, errors.New("GitHub returned incomplete fork pull request settings")
	}
	return *settings.Run, nil
}

// ForkWorkflows is what is known about a repository's fork pull requests.
type ForkWorkflows string

const (
	ForkWorkflowsAllowed    ForkWorkflows = "allowed"
	ForkWorkflowsBlocked    ForkWorkflows = "blocked"
	ForkWorkflowsNotChecked ForkWorkflows = "not_checked"
)

// CheckForkWorkflows never fails: without an answer, the setting is not checked.
func CheckForkWorkflows(ctx context.Context, c Catalog, owner, repo string) ForkWorkflows {
	forks, ok := c.(ForkWorkflowsCatalog)
	if !ok {
		return ForkWorkflowsNotChecked
	}
	run, err := forks.ForkPullRequestWorkflows(ctx, owner, repo)
	switch {
	case err != nil:
		return ForkWorkflowsNotChecked
	case run:
		return ForkWorkflowsAllowed
	default:
		return ForkWorkflowsBlocked
	}
}

// PoolExposure is what GitHub last said about who can use a pool's runners.
type PoolExposure struct {
	// Answered means that there was a clear answer. Until then, empty fields do
	// not mean that the pool's policy is met.
	Answered bool
	// Public are the ways in for code from public repositories.
	Public []string
	// PublicSources are the repositories behind Public, each named once.
	PublicSources []string
	// Wider is what GitHub allows among private repositories and workflows
	// beyond the pool, with the time it was first reported.
	Wider map[string]time.Time
	// Lasted is what remained in Wider for so long that idle runners go.
	Lasted []string
	// Missing are allowlisted repositories that the GitHub App cannot see.
	Missing []string
}

// Removing reports whether the pool's idle runners are being removed.
func (e PoolExposure) Removing() bool { return len(e.Public)+len(e.Lasted) > 0 }

// ExposureStatus holds the last answers for all pools. The reconciler writes
// it. It is empty after a restart.
type ExposureStatus struct {
	mu    sync.RWMutex
	pools map[string]PoolExposure
	forks map[string]ForkWorkflows
}

// SetPool records an answer. The caller must not change it afterwards.
func (s *ExposureStatus) SetPool(id string, exposure PoolExposure) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pools == nil {
		s.pools = map[string]PoolExposure{}
	}
	s.pools[id] = exposure
}

// Pools returns the answers by pool ID.
func (s *ExposureStatus) Pools() map[string]PoolExposure {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return maps.Clone(s.pools)
}

func (s *ExposureStatus) SetForkWorkflows(repository string, setting ForkWorkflows) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forks == nil {
		s.forks = map[string]ForkWorkflows{}
	}
	s.forks[strings.ToLower(repository)] = setting
}

func (s *ExposureStatus) ForkWorkflows(repository string) ForkWorkflows {
	if s == nil {
		return ForkWorkflowsNotChecked
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if setting, ok := s.forks[strings.ToLower(repository)]; ok {
		return setting
	}
	return ForkWorkflowsNotChecked
}
