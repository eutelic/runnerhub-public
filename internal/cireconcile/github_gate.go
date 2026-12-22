package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

// errGitHubDeferred marks a metadata read skipped because GitHub already
// rate-limited the same account earlier in the pass. It is retryable: it is
// never classified as a permanent failure or a validation exclusion.
var errGitHubDeferred = errors.New("GitHub metadata read deferred: rate limit reached earlier in this pass")

var errWorkflowReadDenied = errors.New("workflow file access denied")

// rateLimitGate wraps the metadata backend for one reconciliation pass. Once
// GitHub rate-limits an account, every later read for that account in the
// same pass fails fast with errGitHubDeferred instead of spending more of the
// installation quota that scale-set listeners share. Rate limits apply per
// GitHub App installation, which is per account, so other accounts continue.
type rateLimitGate struct {
	inner   githubrunner.CIMetadataBackend
	limited map[string]bool
	// first keeps the upstream rate-limit error per account so the pass
	// reports it even when the read that hit it skipped its own error path.
	first map[string]error
	order []string
	// Contents access can differ between repositories on the same account.
	// Retry on the next pass without affecting Actions or pull request reads.
	deniedFiles map[string]error
}

func newRateLimitGate(inner githubrunner.CIMetadataBackend) *rateLimitGate {
	return &rateLimitGate{inner: inner, limited: map[string]bool{}, first: map[string]error{}, deniedFiles: map[string]error{}}
}

// rateLimitErrors returns the first upstream rate-limit error of each
// limited account, in the order the limits were hit.
func (g *rateLimitGate) rateLimitErrors() []error {
	out := make([]error, 0, len(g.order))
	for _, account := range g.order {
		out = append(out, g.first[account])
	}
	return out
}

func gateAccount(scope core.GitHubScope) string {
	return strings.ToLower(strings.TrimSpace(scope.Owner))
}

// limitedRepository reports whether reads for owner/repository are deferred.
func (g *rateLimitGate) limitedRepository(repository string) bool {
	owner, _, _ := strings.Cut(normalizeRepository(repository), "/")
	return g.limited[owner]
}

func (g *rateLimitGate) blocked(scope core.GitHubScope) bool {
	return g.limited[gateAccount(scope)]
}

func (g *rateLimitGate) observe(scope core.GitHubScope, err error) {
	if !githubRateLimited(err) {
		return
	}
	account := gateAccount(scope)
	if !g.limited[account] {
		g.limited[account] = true
		g.first[account] = fmt.Errorf("GitHub rate limit exceeded for %s: %w", account, err)
		g.order = append(g.order, account)
	}
}

func (g *rateLimitGate) GetWorkflowRun(ctx context.Context, scope core.GitHubScope, runID int64) (githubrunner.WorkflowRunMetadata, error) {
	if g.blocked(scope) {
		return githubrunner.WorkflowRunMetadata{}, errGitHubDeferred
	}
	run, err := g.inner.GetWorkflowRun(ctx, scope, runID)
	g.observe(scope, err)
	return run, err
}

func (g *rateLimitGate) GetWorkflowRunAttempt(ctx context.Context, scope core.GitHubScope, runID int64, attempt int) (githubrunner.WorkflowRunMetadata, error) {
	if g.blocked(scope) {
		return githubrunner.WorkflowRunMetadata{}, errGitHubDeferred
	}
	run, err := g.inner.GetWorkflowRunAttempt(ctx, scope, runID, attempt)
	g.observe(scope, err)
	return run, err
}

func (g *rateLimitGate) ListWorkflowJobsAttempt(ctx context.Context, scope core.GitHubScope, runID int64, attempt int) ([]githubrunner.WorkflowJob, error) {
	if g.blocked(scope) {
		return nil, errGitHubDeferred
	}
	jobs, err := g.inner.ListWorkflowJobsAttempt(ctx, scope, runID, attempt)
	g.observe(scope, err)
	return jobs, err
}

func (g *rateLimitGate) GetPullRequest(ctx context.Context, scope core.GitHubScope, number int) (githubrunner.PullRequestMetadata, error) {
	if g.blocked(scope) {
		return githubrunner.PullRequestMetadata{}, errGitHubDeferred
	}
	pr, err := g.inner.GetPullRequest(ctx, scope, number)
	g.observe(scope, err)
	return pr, err
}

func (g *rateLimitGate) GetRepositoryFile(ctx context.Context, scope core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	if g.blocked(scope) {
		return githubrunner.RepositoryFile{}, errGitHubDeferred
	}
	repo := normalizeRepository(scope.Owner + "/" + scope.Repository)
	if g.deniedFiles[repo] != nil {
		return githubrunner.RepositoryFile{}, errWorkflowReadDenied
	}
	file, err := g.inner.GetRepositoryFile(ctx, scope, path, ref)
	g.observe(scope, err)
	// A missing file or a generic 403 may apply to just this path or ref.
	if workflowAccessDenied(err) {
		g.deniedFiles[repo] = fmt.Errorf("%w for %s: %w", errWorkflowReadDenied, repo, err)
		return githubrunner.RepositoryFile{}, errWorkflowReadDenied
	}
	return file, err
}

func workflowAccessDenied(err error) bool {
	if err == nil || githubRateLimited(err) {
		return false
	}
	_, body, forbidden := strings.Cut(strings.ToLower(err.Error()), "returned 403:")
	return forbidden && strings.Contains(body, "resource not accessible by integration")
}

// githubRateLimited reports a primary or secondary GitHub rate limit, as
// opposed to a permission denial, which is also a 403.
func githubRateLimited(err error) bool {
	if err == nil || errors.Is(err, errGitHubDeferred) {
		return false
	}
	if !githubrunner.RateLimitRetryAt(err).IsZero() {
		return true
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "rate limit") || strings.Contains(message, "returned 429")
}

// dropDeferred also drops per-worker copies of workflow read denials.
// It removes errGitHubDeferred entries from a (possibly joined)
// error so one rate limit does not produce an error per skipped read. It
// returns the remaining error and how many reads were deferred.
func dropDeferred(err error) (error, int) {
	if err == nil {
		return nil, 0
	}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		var kept []error
		deferred := 0
		for _, inner := range joined.Unwrap() {
			rest, n := dropDeferred(inner)
			deferred += n
			if rest != nil {
				kept = append(kept, rest)
			}
		}
		return errors.Join(kept...), deferred
	}
	if errors.Is(err, errWorkflowReadDenied) {
		return nil, 0
	}
	if errors.Is(err, errGitHubDeferred) {
		return nil, 1
	}
	return err, 0
}
