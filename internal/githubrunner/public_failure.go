package githubrunner

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/eutelic/runnerhub/internal/publicerr"
)

// PublicFailure describes a failed GitHub lookup for the dashboard and the
// audit log. It returns only fixed text and an HTTP status: the error itself
// can hold a raw response body, a credential file's path or an address, and
// belongs in the server log.
func PublicFailure(err error) string {
	var fixed *publicerr.Error
	if errors.As(err, &fixed) {
		return fixed.Error()
	}
	status, limited, operation := 0, false, ""
	var upstream *appHTTPError
	var catalog *CatalogStatusError
	switch {
	case errors.As(err, &upstream):
		status, limited, operation = upstream.status, !RateLimitRetryAt(err).IsZero(), upstream.operation
	case errors.As(err, &catalog):
		status, limited = catalog.Status, catalog.RateLimited
	}
	var network *url.Error
	switch {
	case limited || status == http.StatusTooManyRequests:
		return fmt.Sprintf("GitHub is rate limiting RunnerHub (HTTP %d).", status)
	case status == http.StatusUnauthorized:
		return "GitHub rejected RunnerHub's credentials (HTTP 401). If the GitHub App was uninstalled, install it again; otherwise check the GitHub App's ID and private key on the server."
	case operation != "" && operationRefusal(upstream) != "":
		return operationRefusal(upstream)
	case status == http.StatusForbidden:
		return fmt.Sprintf("GitHub denied access (HTTP %d); check the GitHub App's installation and its Actions-read permission.", status)
	case status == http.StatusNotFound || errors.Is(err, ErrNotFound):
		return "GitHub cannot find the repository or workflow, or the GitHub App has no access to it (HTTP 404)."
	case status != 0:
		return fmt.Sprintf("GitHub returned HTTP %d.", status)
	case apiVersionFailure(err) != nil:
		return "The GitHub Enterprise Server supports none of the REST API versions RunnerHub uses; upgrade it to 3.19 or later, or update RunnerHub if the server is newer."
	case errors.As(err, &network):
		return "GitHub could not be reached; check RunnerHub's network connection."
	case errors.Is(err, errTokenUnavailable):
		return "RunnerHub could not get a GitHub App token; check the App's credentials on the server."
	}
	return "The GitHub lookup failed; see the RunnerHub server log."
}

// What a request was for, when a refusal of it needs its own advice.
const (
	operationCancel      = "cancel"
	operationRerun       = "rerun"
	operationActionToken = "token to cancel or re-run"
	operationContents    = "contents"
)

// withOperation marks GitHub's answer in err. A failed token request keeps its
// own meaning.
func withOperation(err error, operation string) error {
	var token *tokenError
	var upstream *appHTTPError
	if !errors.As(err, &token) && errors.As(err, &upstream) {
		upstream.operation = operation
	}
	return err
}

// operationRefusal explains a refusal of a marked request, or returns "".
func operationRefusal(e *appHTTPError) string {
	const writeAdvice = "give the GitHub App the Actions write permission and accept it for this account"
	switch e.operation {
	case operationContents:
		// GitHub also answers 403 for content too large to serve.
		if e.status == http.StatusForbidden && strings.Contains(e.message, `"too_large"`) {
			return "the workflow file is too large for GitHub to return (HTTP 403)."
		}
		if e.status == http.StatusForbidden {
			return "GitHub denied workflow file access (HTTP 403); check the GitHub App's Contents read permission and its repository access."
		}
	case operationActionToken:
		if e.status == http.StatusForbidden || e.status == http.StatusUnprocessableEntity {
			return fmt.Sprintf("GitHub gave RunnerHub no permission to cancel or re-run (HTTP %d); %s.", e.status, writeAdvice)
		}
	case operationCancel, operationRerun:
		switch {
		case PermissionDenied(e):
			return "the GitHub App lacks a permission (HTTP 403); " + writeAdvice + "."
		case e.status != http.StatusForbidden && e.status != http.StatusConflict:
		case e.operation == operationCancel:
			return fmt.Sprintf("the run may already have finished, or it cannot be cancelled yet (HTTP %d). If it is still active, check the GitHub App's Actions write permission.", e.status)
		default:
			return fmt.Sprintf("the run may be too old to re-run, or still active (HTTP %d). If it is neither, check the GitHub App's Actions write permission.", e.status)
		}
	}
	return ""
}

// PublicReason lets package publicerr describe these errors anywhere they
// surface.
func (e *appHTTPError) PublicReason() string       { return PublicFailure(e) }
func (e *CatalogStatusError) PublicReason() string { return PublicFailure(e) }

// tokenError is a failure to get a GitHub App token.
type tokenError struct{ err error }

func (e *tokenError) Error() string        { return errTokenUnavailable.Error() + ": " + e.err.Error() }
func (e *tokenError) Unwrap() []error      { return []error{errTokenUnavailable, e.err} }
func (e *tokenError) PublicReason() string { return PublicFailure(e) }
