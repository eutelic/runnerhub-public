package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

const (
	// maxContentsReadsPerPass bounds the repository file requests one pass
	// (one per minute) may send per account, so a first pass over the whole
	// lookback is spread out. It must exceed what one classification needs.
	maxContentsReadsPerPass = 60
	// quotaReserveDivisor keeps 1/5 of an account's hourly request quota for
	// scale-set listeners and runner registration.
	quotaReserveDivisor = 5
	// missingFileTTL is how long a 404 is remembered. A file at a commit does
	// not appear later, but GitHub also answers 404 without repository access.
	missingFileTTL  = 6 * time.Hour
	maxMissingFiles = 4096
)

// errGitHubDeferred marks a metadata read skipped because of a rate limit, the
// quota reserve or missing credentials earlier in the pass. It is retryable: it
// is never classified as a permanent failure or a validation exclusion.
var errGitHubDeferred = errors.New("GitHub metadata read deferred to a later pass")

// errContentsReadLimit marks a file read left for a later pass by
// maxContentsReadsPerPass. This is normal pacing, not a failure.
var errContentsReadLimit = errors.New("GitHub file read limit for this pass reached")

var errWorkflowReadDenied = errors.New("workflow file access denied")

var errSharedFilesUnsupported = errors.New("the GitHub backend cannot read files of other repositories")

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
	// tokenless marks repositories without an installation token this pass.
	tokenless     map[string]bool
	contentsReads map[string]int
	// missing holds the expiry of each remembered 404. The Reconciler shares
	// it between passes.
	missing map[string]time.Time
	now     time.Time
}

func newRateLimitGate(inner githubrunner.CIMetadataBackend) *rateLimitGate {
	return &rateLimitGate{
		inner: inner, limited: map[string]bool{}, first: map[string]error{}, deniedFiles: map[string]error{},
		tokenless: map[string]bool{}, contentsReads: map[string]int{}, missing: map[string]time.Time{}, now: time.Now(),
	}
}

// rateLimitErrors returns the first rate-limit or quota-reserve error of each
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
	account := gateAccount(scope)
	if g.limited[account] {
		return true
	}
	backend, ok := g.inner.(githubrunner.RateLimitBackend)
	if !ok {
		return false
	}
	quota, known := backend.RateLimit(scope)
	if !known || quota.Remaining > quota.Limit/quotaReserveDivisor {
		return false
	}
	// "rate-limit" makes Run back off as it does for an upstream limit.
	g.limit(account, fmt.Errorf("GitHub rate-limit reserve reached for %s", account),
		fmt.Sprintf("%d of %d requests left until %s", quota.Remaining, quota.Limit, quota.ResetAt.Format(time.RFC3339)))
	return true
}

func (g *rateLimitGate) limit(account string, err error, detail string) {
	if !g.limited[account] {
		g.limited[account] = true
		g.first[account] = fmt.Errorf("%s: %w", detail, err)
		g.order = append(g.order, account)
	}
}

func (g *rateLimitGate) observe(scope core.GitHubScope, err error) {
	if !githubRateLimited(err) {
		return
	}
	account := gateAccount(scope)
	g.limit(account, err, "GitHub rate limit exceeded for "+account)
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
	file, err := g.readFile(scope, repo+":"+ref+":"+path, func() (githubrunner.RepositoryFile, error) {
		return g.inner.GetRepositoryFile(ctx, scope, path, ref)
	})
	// A missing file or a generic 403 may apply to just this path or ref.
	if workflowAccessDenied(err) {
		g.deniedFiles[repo] = fmt.Errorf("%w for %s: %w", errWorkflowReadDenied, repo, err)
		return githubrunner.RepositoryFile{}, errWorkflowReadDenied
	}
	return file, err
}

// GetSharedRepositoryFile implements githubrunner.SharedFileBackend. The request
// counts against the caller's account, whose token it uses.
func (g *rateLimitGate) GetSharedRepositoryFile(ctx context.Context, caller, target core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	backend, ok := g.inner.(githubrunner.SharedFileBackend)
	if !ok {
		return githubrunner.RepositoryFile{}, errSharedFilesUnsupported
	}
	if g.blocked(caller) {
		return githubrunner.RepositoryFile{}, errGitHubDeferred
	}
	return g.readFile(caller, sharedFileKey(caller, target, path, ref), func() (githubrunner.RepositoryFile, error) {
		return backend.GetSharedRepositoryFile(ctx, caller, target, path, ref)
	})
}

// sharedFileKey includes the caller because its token decides what is visible.
func sharedFileKey(caller, target core.GitHubScope, path, ref string) string {
	return normalizeRepository(caller.Owner+"/"+caller.Repository) + ">" +
		normalizeRepository(target.Owner+"/"+target.Repository) + ":" + ref + ":" + path
}

// readFile applies the limits shared by all repository file requests that use
// the credentials of scope.
func (g *rateLimitGate) readFile(scope core.GitHubScope, key string, read func() (githubrunner.RepositoryFile, error)) (githubrunner.RepositoryFile, error) {
	if g.now.Before(g.missing[key]) {
		return githubrunner.RepositoryFile{}, githubrunner.ErrNotFound
	}
	repo, account := normalizeRepository(scope.Owner+"/"+scope.Repository), gateAccount(scope)
	if g.tokenless[repo] {
		return githubrunner.RepositoryFile{}, errGitHubDeferred
	}
	if g.contentsReads[account] >= maxContentsReadsPerPass {
		return githubrunner.RepositoryFile{}, errContentsReadLimit
	}
	g.contentsReads[account]++
	file, err := read()
	g.observe(scope, err)
	switch {
	case githubrunner.TokenUnavailable(err):
		g.tokenless[repo] = true
	case errors.Is(err, githubrunner.ErrNotFound):
		g.rememberMissing(key)
	}
	return file, err
}

func (g *rateLimitGate) rememberMissing(key string) {
	if len(g.missing) >= maxMissingFiles {
		maps.DeleteFunc(g.missing, func(_ string, until time.Time) bool { return !g.now.Before(until) })
	}
	if len(g.missing) < maxMissingFiles {
		g.missing[key] = g.now.Add(missingFileTTL)
	}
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

// dropDeferred also drops per-worker copies of workflow read denials and reads
// left for a later pass by the per-pass limit.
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
	if errors.Is(err, errWorkflowReadDenied) || errors.Is(err, errContentsReadLimit) {
		return nil, 0
	}
	if errors.Is(err, errGitHubDeferred) {
		return nil, 1
	}
	return err, 0
}
