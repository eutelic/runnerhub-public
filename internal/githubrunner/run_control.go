package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// RunActionStopGrace is how long a cancel or re-run request already sent may
// still take once its context ends.
const RunActionStopGrace = 4 * time.Second

type actionsWriteTokenSource interface {
	ActionsWriteToken(context.Context, core.GitHubScope) (string, error)
}

// RunActionRejected means GitHub definitely did not perform a cancel or re-run:
// either the request was never sent or GitHub answered with a refusal. Any
// other error leaves the outcome unknown, and the action may have happened.
type RunActionRejected struct{ Err error }

func (e *RunActionRejected) Error() string { return e.Err.Error() }
func (e *RunActionRejected) Unwrap() error { return e.Err }

// PermissionDenied reports GitHub's explicit answer that the App installation
// lacks a permission, as opposed to any other refusal or failure.
func PermissionDenied(err error) bool {
	var upstream *appHTTPError
	return errors.As(err, &upstream) && upstream.status == http.StatusForbidden && RateLimitRetryAt(err).IsZero() &&
		strings.Contains(strings.ToLower(upstream.message), "resource not accessible by integration")
}

// ActionsWriteDenied reports that the App installation lacks Actions: write.
func ActionsWriteDenied(err error) bool {
	// GitHub answers 422 to a token request for a permission it did not grant.
	var upstream *appHTTPError
	return PermissionDenied(err) || errors.As(err, &upstream) && upstream.status == http.StatusUnprocessableEntity
}

// StatusClass returns the class of GitHub's error status, such as " (4xx)", or
// "" when there was no answer.
func StatusClass(err error) string {
	var upstream *appHTTPError
	if errors.As(err, &upstream) && upstream.status >= 100 {
		return fmt.Sprintf(" (%dxx)", upstream.status/100)
	}
	return ""
}

// CheckActionsWrite verifies that RunnerHub may cancel and re-run workflow runs
// in a repository, without changing anything there.
func (b *HTTPBackend) CheckActionsWrite(ctx context.Context, scope core.GitHubScope) error {
	_, err := b.actionsWriteToken(ctx, scope)
	return err
}

func (b *HTTPBackend) actionsWriteToken(ctx context.Context, scope core.GitHubScope) (string, error) {
	tokens, ok := b.tokens.(actionsWriteTokenSource)
	if !ok {
		return "", errors.New("workflow run actions require GitHub App authentication")
	}
	token, err := tokens.ActionsWriteToken(ctx, scope)
	if err == nil && strings.TrimSpace(token) == "" {
		err = errors.New("github token source returned an empty token")
	}
	return token, err
}

// CancelWorkflowRun asks GitHub to cancel a whole workflow run. GitHub accepts
// the request (202) before the run has stopped.
// https://docs.github.com/en/rest/actions/workflow-runs#cancel-a-workflow-run
func (b *HTTPBackend) CancelWorkflowRun(ctx context.Context, scope core.GitHubScope, runID int64) error {
	return b.postRunAction(ctx, scope, "runs", runID, "cancel", http.StatusAccepted)
}

// RerunWorkflowRun re-runs every job of a completed workflow run.
// https://docs.github.com/en/rest/actions/workflow-runs#re-run-a-workflow
func (b *HTTPBackend) RerunWorkflowRun(ctx context.Context, scope core.GitHubScope, runID int64) error {
	return b.postRunAction(ctx, scope, "runs", runID, "rerun", http.StatusCreated)
}

// RerunWorkflowJob re-runs one job of a completed workflow run, and the jobs
// that depend on it, in a new attempt of the run.
// https://docs.github.com/en/rest/actions/workflow-runs#re-run-a-job-from-a-workflow-run
func (b *HTTPBackend) RerunWorkflowJob(ctx context.Context, scope core.GitHubScope, jobID int64) error {
	return b.postRunAction(ctx, scope, "jobs", jobID, "rerun", http.StatusCreated)
}

// postRunAction sends one request about a run or a job ("runs" or "jobs") and
// never repeats it, except in another API version after an Enterprise Server
// refused the first (see apiVersionTransport). A caller that stops
// before sending gets a refusal; a request already sent gets RunActionStopGrace
// to finish, and after that its outcome is unknown.
func (b *HTTPBackend) postRunAction(ctx context.Context, scope core.GitHubScope, resource string, id int64, action string, want int) error {
	if err := validateRepositoryScope(scope); err != nil {
		return &RunActionRejected{err}
	}
	if id <= 0 {
		return &RunActionRejected{errors.New("workflow run or job id must be positive")}
	}
	token, err := b.actionsWriteToken(ctx, scope)
	if err != nil {
		return &RunActionRejected{&tokenError{withOperation(err, operationActionToken)}}
	}
	path := b.scopeBasePath(scope) + "/actions/" + resource + "/" + strconv.FormatInt(id, 10) + "/" + action
	endpoint, err := apiEndpoint(b.baseURL, path)
	if err != nil {
		return &RunActionRejected{err}
	}
	if err := ctx.Err(); err != nil {
		return &RunActionRejected{err}
	}
	sendCtx, stopSend := context.WithCancel(context.WithoutCancel(ctx))
	defer stopSend()
	defer context.AfterFunc(ctx, func() { time.AfterFunc(RunActionStopGrace, stopSend) })()
	req, err := http.NewRequestWithContext(sendCtx, http.MethodPost, endpoint, nil)
	if err != nil {
		return &RunActionRejected{err}
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", b.apiVersion)
	client := *b.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		var refused *APIVersionError
		if errors.As(err, &refused) {
			return &RunActionRejected{refused}
		}
		return fmt.Errorf("github %s request failed: %w", action, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == want {
		return nil
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	failure := &appHTTPError{
		status: resp.StatusCode, headers: resp.Header, operation: action,
		message: fmt.Sprintf("github api POST %s returned %d: %s", path, resp.StatusCode, sanitizeErrorBody(raw, token)),
	}
	if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != http.StatusRequestTimeout {
		return &RunActionRejected{failure}
	}
	return failure
}
