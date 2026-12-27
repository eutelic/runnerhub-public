package githubrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubqueue"
)

type LiveQueueBackend interface {
	LiveQueue(context.Context, core.GitHubScope) (githubqueue.QueuedJobsReport, error)
}

type installationActionsReadTokenSource interface {
	ActionsReadTokenForInstallation(context.Context, core.GitHubScope, int64) (string, error)
}

// InstallationActionsReadBackend verifies that a pool's configured GitHub
// App installation can read Actions data for one repository.
type InstallationActionsReadBackend interface {
	CheckInstallationActionsRead(context.Context, core.GitHubScope, int64) error
}

type actionsReadTokenSource interface {
	ActionsReadToken(context.Context, core.GitHubScope) (string, error)
}

// QueueFailure exposes bounded diagnostic data instead of upstream response bodies.
type QueueFailure struct {
	Code    string    `json:"code"`
	Message string    `json:"message"`
	RetryAt time.Time `json:"retryAt,omitzero"`
}

func (e *QueueFailure) Error() string { return e.Message }

type appHTTPError struct {
	status  int
	headers http.Header
	message string
	// operation picks the advice for a refusal; see operationRefusal.
	operation string
}

func (e *appHTTPError) Error() string { return e.message }

// ActionsReadDenied reports an explicit installation permission denial on
// an Actions read. A throttled request must follow the rate-limit policy.
func ActionsReadDenied(err error) bool {
	var failure *QueueFailure
	if errors.As(err, &failure) {
		return failure.Code == "github-actions-permission" && RateLimitRetryAt(err).IsZero()
	}
	var upstream *appHTTPError
	return errors.As(err, &upstream) && upstream.status == http.StatusForbidden &&
		strings.Contains(strings.ToLower(upstream.message), "resource not accessible by integration") &&
		RateLimitRetryAt(err).IsZero()
}

// RateLimitRetryAt returns the retry time for a GitHub API rate-limit error.
func RateLimitRetryAt(err error) time.Time {
	var classified *QueueFailure
	if errors.As(err, &classified) && classified.Code == "github-rate-limited" {
		if !classified.RetryAt.IsZero() {
			return classified.RetryAt
		}
		// Prefer an upstream Retry-After or reset time over the fallback.
		var upstream *appHTTPError
		if errors.As(err, &upstream) {
			if failure := classifyQueueFailure(upstream.status, upstream.headers, upstream.message); failure.Code == "github-rate-limited" {
				return failure.RetryAt
			}
		}
		// A classified throttle without a timestamp must still stop backfill.
		return time.Now().UTC().Add(time.Minute)
	}
	var upstream *appHTTPError
	if errors.As(err, &upstream) {
		if failure := classifyQueueFailure(upstream.status, upstream.headers, upstream.message); failure.Code == "github-rate-limited" {
			return failure.RetryAt
		}
	}
	var catalog *CatalogStatusError
	if errors.As(err, &catalog) && catalog.RateLimited {
		if !catalog.RetryAt.IsZero() {
			return catalog.RetryAt
		}
		return time.Now().UTC().Add(time.Minute)
	}
	return time.Time{}
}

func (b *HTTPBackend) LiveQueue(ctx context.Context, scope core.GitHubScope) (githubqueue.QueuedJobsReport, error) {
	tokens, ok := b.tokens.(actionsReadTokenSource)
	if !ok {
		return githubqueue.QueuedJobsReport{}, &QueueFailure{Code: "github-app-unavailable", Message: "RunnerHub GitHub App authentication is unavailable."}
	}
	token, err := tokens.ActionsReadToken(ctx, scope)
	if err != nil {
		if failure := apiVersionFailure(err); failure != nil {
			return githubqueue.QueuedJobsReport{}, failure
		}
		var upstream *appHTTPError
		if errors.As(err, &upstream) {
			return githubqueue.QueuedJobsReport{}, classifyQueueFailure(upstream.status, upstream.headers, upstream.message)
		}
		return githubqueue.QueuedJobsReport{}, err
	}
	return githubqueue.Read(scope.Owner+"/"+scope.Repository, []string{"queued", "in_progress", "waiting", "pending"}, func(path string, out any) error {
		return b.liveQueueGET(ctx, token, path, out)
	})
}

func (b *HTTPBackend) CheckInstallationActionsRead(ctx context.Context, scope core.GitHubScope, installationID int64) error {
	if err := validateRepositoryScope(scope); err != nil {
		return &QueueFailure{Code: "github-repository-inaccessible", Message: "GitHub Actions access could not be checked for this repository."}
	}
	if installationID <= 0 {
		return &QueueFailure{Code: "github-installation-missing", Message: "This RunnerHub pool has no GitHub App installation configured."}
	}
	tokens, ok := b.tokens.(installationActionsReadTokenSource)
	if !ok {
		return &QueueFailure{Code: "github-installation-check-unavailable", Message: "This GitHub backend cannot verify a pool's configured installation directly."}
	}
	token, err := tokens.ActionsReadTokenForInstallation(ctx, scope, installationID)
	if err != nil {
		var failure *QueueFailure
		if errors.As(err, &failure) {
			return failure
		}
		return &QueueFailure{Code: "github-installation-check-unavailable", Message: "GitHub declined the configured RunnerHub App installation."}
	}
	var response struct {
		TotalCount int `json:"total_count"`
	}
	path := b.scopeBasePath(scope) + "/actions/runs?per_page=1"
	if err := b.liveQueueGET(ctx, token, path, &response); err != nil {
		return err
	}
	return nil
}

func (b *HTTPBackend) liveQueueGET(ctx context.Context, token, path string, out any) error {
	endpoint, err := apiEndpoint(b.baseURL, path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", b.apiVersion)
	client := *b.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		if failure := apiVersionFailure(err); failure != nil {
			return failure
		}
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return classifyQueueFailure(resp.StatusCode, resp.Header, "")
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out)
}

func classifyQueueFailure(status int, headers http.Header, message string) *QueueFailure {
	message = strings.ToLower(message)
	switch {
	case status == http.StatusTooManyRequests || (status == http.StatusForbidden &&
		(headers.Get("X-RateLimit-Remaining") == "0" || headers.Get("Retry-After") != "" ||
			strings.Contains(message, "rate limit") || strings.Contains(message, "abuse detection"))):
		return &QueueFailure{
			Code: "github-rate-limited", Message: "GitHub API rate limited queue inspection.",
			RetryAt: githubqueue.RetryAt(time.Now().UTC(), headers.Get("Retry-After"), headers.Get("X-RateLimit-Remaining"), headers.Get("X-RateLimit-Reset")),
		}
	case status == http.StatusForbidden || status == http.StatusUnprocessableEntity:
		return &QueueFailure{Code: "github-actions-permission", Message: "Verify repository access and approve Actions: read on the RunnerHub GitHub App installation."}
	case status == http.StatusNotFound:
		return &QueueFailure{Code: "github-repository-inaccessible", Message: "GitHub could not find or expose this repository or workflow run to the RunnerHub GitHub App."}
	case status == http.StatusUnauthorized:
		return &QueueFailure{Code: "github-auth-unavailable", Message: "GitHub declined the RunnerHub App credentials."}
	default:
		return &QueueFailure{Code: "github-api-failure", Message: fmt.Sprintf("GitHub Actions inspection failed (HTTP %d).", status)}
	}
}
