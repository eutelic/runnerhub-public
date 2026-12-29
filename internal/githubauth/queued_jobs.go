package githubauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/githubqueue"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

// QueueTokenSource provides a read-only Actions credential for one repository.
type QueueTokenSource interface {
	RepositoryActionsReadToken(ctx context.Context, installationID, repositoryID int64) (string, error)
}

// QueueInspectionError reports actionable, sanitized errors to the dashboard.
// Codes are stable enough for the UI to distinguish per-repo access failures
// from an OAuth/App permission problem and global API throttling.
type QueueInspectionError struct {
	Code                string
	Detail              string
	RequestID           string
	AcceptedPermissions string
	RetryAt             string
	InstallationID      int64
}

func (e *QueueInspectionError) Error() string { return e.Detail }

func queueInspectionRetryAt(upstream *githubAPIError, now time.Time) time.Time {
	return githubqueue.RetryAt(now, upstream.RetryAfter, upstream.RateRemaining, upstream.RateReset)
}

func classifyQueueInspectionError(err error, installationID int64) error {
	var upstream *githubAPIError
	if !errors.As(err, &upstream) {
		return err
	}
	message := strings.ToLower(upstream.Message)
	result := &QueueInspectionError{
		RequestID:           upstream.RequestID,
		AcceptedPermissions: upstream.AcceptedPermissions,
		InstallationID:      installationID,
	}
	switch {
	case upstream.StatusCode == http.StatusUnauthorized && installationID > 0:
		result.Code = "github-auth-unavailable"
		result.Detail = fmt.Sprintf("GitHub rejected the credential for installation %d. Verify RunnerHub's GitHub App configuration.", installationID)
	case upstream.StatusCode == http.StatusUnauthorized:
		result.Code = "github-auth-expired"
		result.Detail = "GitHub session is no longer authorized for Actions inspection. Sign out and sign in with GitHub again."
	case upstream.StatusCode == http.StatusTooManyRequests ||
		(upstream.StatusCode == http.StatusForbidden && (strings.TrimSpace(upstream.RateRemaining) == "0" ||
			upstream.RetryAfter != "" || strings.Contains(message, "rate limit") || strings.Contains(message, "abuse detection"))):
		result.Code = "github-rate-limited"
		result.Detail = "GitHub API rate limit reached. Queue inspection is paused; retry after the rate limit resets."
		result.RetryAt = queueInspectionRetryAt(upstream, time.Now()).UTC().Format(time.RFC3339)
	case upstream.StatusCode == http.StatusForbidden && strings.Contains(message, "resource not accessible by integration"):
		result.Code = "github-repository-inaccessible"
		result.Detail = "GitHub denied repository access. Verify that the GitHub App installation includes this repository."
		if installationID > 0 {
			result.Code = "github-actions-permission"
			result.Detail = fmt.Sprintf("Installation %d could not read Actions runs for this repository. Verify repository access and Actions: read in the GitHub App settings.", installationID)
		}
	case upstream.StatusCode == http.StatusForbidden:
		result.Code = "github-forbidden"
		result.Detail = "GitHub denied Actions inspection (403). Verify repository access and the GitHub App Actions: read permission."
	case upstream.StatusCode == http.StatusNotFound:
		result.Code = "github-repository-inaccessible"
		result.Detail = "GitHub Actions repository or workflow is inaccessible (404). Check installation repository access."
	default:
		result.Code = "github-api-failure"
		result.Detail = fmt.Sprintf("GitHub Actions inspection failed (HTTP %d). Try again or inspect GitHub service status.", upstream.StatusCode)
	}
	return result
}

type QueuedJob = githubqueue.QueuedJob
type QueuedJobsReport = githubqueue.QueuedJobsReport

func missingInstallationActionsRead(installationID int64) *QueueInspectionError {
	return &QueueInspectionError{
		Code: "github-installation-actions-permission", InstallationID: installationID,
		Detail: fmt.Sprintf("Installation %d lacks Actions: read. Grant Actions: read in the GitHub App settings and approve the installation update.", installationID),
	}
}

// QueuedJobs is called on explicit diagnostics refresh only, never on the
// dashboard's periodic polling loop. Limit GitHub calls to five runs per state and
// 100 jobs per run to avoid amplifying existing rate-limit incidents.
func (m *Manager) QueuedJobs(r *http.Request, fullName string) (QueuedJobsReport, error) {
	s, ok := m.sessionFor(r, false)
	if !ok {
		return QueuedJobsReport{}, &QueueInspectionError{Code: "github-auth-expired", Detail: "Sign in with GitHub to inspect connected private repositories."}
	}
	repos, err := m.cachedRepositories(r.Context(), s)
	if err != nil {
		return QueuedJobsReport{}, classifyQueueInspectionError(err, 0)
	}
	var matched *ConnectedRepository
	for i := range repos {
		if strings.EqualFold(repos[i].FullName, strings.TrimSpace(fullName)) {
			matched = &repos[i]
			break
		}
	}
	if matched == nil {
		return QueuedJobsReport{}, errors.New("repository is not exposed by the selected GitHub App installation")
	}
	if !matched.Private {
		return QueuedJobsReport{}, errors.New("public repositories require separate untrusted runner isolation")
	}
	if matched.PermissionsKnown && !githubqueue.AllowsActionsRead(matched.ActionsPermission) {
		return QueuedJobsReport{}, missingInstallationActionsRead(matched.InstallationID)
	}
	if m.queueTokens == nil {
		return QueuedJobsReport{}, &QueueInspectionError{
			Code: "github-app-unavailable", Detail: "Configure RunnerHub's GitHub App credentials to inspect Actions queues.",
		}
	}
	// Discovery may be cached. Recheck the user's current access before using
	// credentials that can outlive a change in the user's repository access.
	var visible struct {
		ID      int64 `json:"id"`
		Private bool  `json:"private"`
	}
	if err := m.apiGET(r, s.Token, "/repos/"+matched.FullName, &visible); err != nil {
		return QueuedJobsReport{}, classifyQueueInspectionError(err, 0)
	}
	if visible.ID <= 0 || visible.ID != matched.ID || !visible.Private {
		return QueuedJobsReport{}, &QueueInspectionError{
			Code: "github-repository-inaccessible", Detail: "Repository access changed. Refresh connected repositories and try again.",
		}
	}
	token, err := m.queueTokens.RepositoryActionsReadToken(r.Context(), matched.InstallationID, visible.ID)
	if err != nil {
		return QueuedJobsReport{}, queueTokenFailure(matched.InstallationID, err)
	}

	statuses := []string{"queued", "in_progress"}
	// Only the single-repository inspection includes workflow holds.
	if r.URL.Query().Get("includeWaiting") == "true" {
		statuses = append(statuses, "waiting", "pending")
	}
	report, err := githubqueue.Read(matched.FullName, statuses, func(path string, out any) error {
		return m.apiGET(r, token, path, out)
	})
	if err != nil {
		return QueuedJobsReport{}, classifyQueueInspectionError(err, matched.InstallationID)
	}
	return report, nil
}

func queueTokenFailure(installationID int64, err error) *QueueInspectionError {
	var failure *githubrunner.QueueFailure
	if !errors.As(err, &failure) {
		return &QueueInspectionError{
			Code: "github-auth-unavailable", InstallationID: installationID,
			Detail: fmt.Sprintf("RunnerHub could not authenticate GitHub App installation %d. Verify the App credentials and installation.", installationID),
		}
	}
	if failure.Code == "github-installation-actions-permission" {
		return missingInstallationActionsRead(installationID)
	}
	result := &QueueInspectionError{Code: failure.Code, Detail: failure.Message, InstallationID: installationID}
	switch failure.Code {
	case "github-actions-permission", "github-repository-inaccessible":
		result.Detail = fmt.Sprintf("Installation %d could not obtain Actions access for this repository. Verify repository access and approve Actions: read in the GitHub App settings.", installationID)
	case "github-rate-limited":
		now := time.Now()
		retryAt := failure.RetryAt
		if !retryAt.After(now) || retryAt.After(now.Add(24*time.Hour)) {
			retryAt = now.Add(time.Minute)
		}
		result.RetryAt = retryAt.UTC().Format(time.RFC3339)
	}
	return result
}
