package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
)

// OrganizationCatalog verifies the configured installation with the App's
// identity and pins subsequent reads to that installation.
type OrganizationCatalog interface {
	ForOrganizationInstallation(context.Context, core.GitHubScope, int64) (Catalog, error)
}

var ErrOrganizationRunnerPermission = errors.New("grant the GitHub App organization Self-hosted runners: read & write (organization_self_hosted_runners) and approve the installation update")

func (c *HTTPCatalog) ForOrganizationInstallation(ctx context.Context, scope core.GitHubScope, id int64) (Catalog, error) {
	app, ok := c.tokens.(*GitHubAppTokenSource)
	if !ok || scope.Kind != core.ScopeOrganization || id <= 0 {
		return nil, errors.New("organization pools require a configured GitHub App installation")
	}
	if err := core.ValidateGitHubScope(scope); err != nil {
		return nil, err
	}
	if err := app.checkOrganizationInstallation(ctx, scope, id); err != nil {
		return nil, err
	}
	bound := *c
	bound.tokens = organizationTokens{app, scope, id}
	return &bound, nil
}

// Never infer write permission from a successful group read or from a cached
// installation ID. The App-authenticated endpoint reports approved permissions.
func (s *GitHubAppTokenSource) checkOrganizationInstallation(ctx context.Context, scope core.GitHubScope, id int64) error {
	jwt, err := s.appJWT(ctx)
	if err != nil {
		if failure := apiVersionFailure(err); failure != nil {
			return failure
		}
		return errors.New("cannot authenticate the configured GitHub App to verify the organization installation")
	}
	var installation struct {
		ID         int64  `json:"id"`
		TargetType string `json:"target_type"`
		Account    struct {
			Login string `json:"login"`
		} `json:"account"`
		SuspendedAt *string           `json:"suspended_at"`
		Permissions map[string]string `json:"permissions"`
	}
	if err := s.appRequest(ctx, http.MethodGet, installationPath(scope), jwt, nil, http.StatusOK, &installation); err != nil {
		var upstream *appHTTPError
		if errors.As(err, &upstream) {
			if retryAt := RateLimitRetryAt(err); !retryAt.IsZero() {
				return &CatalogStatusError{Status: upstream.status, RateLimited: true, RetryAt: retryAt}
			}
			return fmt.Errorf("cannot verify organization installation (GitHub returned %d); confirm the configured App is installed on this organization", upstream.status)
		}
		if failure := apiVersionFailure(err); failure != nil {
			return failure
		}
		return errors.New("cannot verify organization installation with GitHub; retry before enabling the pool")
	}
	if installation.ID != id || installation.TargetType != "Organization" || !strings.EqualFold(installation.Account.Login, scope.Owner) {
		return errors.New("GitHub App installation does not match the configured organization; reconnect the organization")
	}
	if installation.SuspendedAt != nil {
		return errors.New("unsuspend the GitHub App installation on the organization before enabling the pool")
	}
	if installation.Permissions["organization_self_hosted_runners"] != "write" {
		return ErrOrganizationRunnerPermission
	}
	return nil
}

type organizationTokens struct {
	app   *GitHubAppTokenSource
	scope core.GitHubScope
	id    int64
}

func (t organizationTokens) Token(ctx context.Context, scope core.GitHubScope) (string, error) {
	if scope != t.scope {
		return "", errors.New("organization installation scope mismatch")
	}
	key := scopeCacheKey(scope) + ":installation:" + strconv.FormatInt(t.id, 10)
	token, err := t.app.cachedToken(ctx, scope, key, t.id, "")
	if retryAt := RateLimitRetryAt(err); !retryAt.IsZero() {
		return "", &CatalogStatusError{Status: http.StatusTooManyRequests, RateLimited: true, RetryAt: retryAt}
	}
	if err != nil {
		return "", errors.New("cannot obtain organization installation access; confirm the App installation is active")
	}
	return token, nil
}
