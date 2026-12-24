package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/eutelic/runnerhub/internal/core"
)

// InstallationResolver asks GitHub which installation of the configured App
// currently covers a repository.
type InstallationResolver interface {
	ResolveInstallation(context.Context, core.GitHubScope) (int64, error)
}

func (c *HTTPCatalog) ResolveInstallation(ctx context.Context, scope core.GitHubScope) (int64, error) {
	app, ok := c.tokens.(*GitHubAppTokenSource)
	if !ok {
		return 0, errors.New("resolving an installation requires a configured GitHub App")
	}
	return app.ResolveInstallation(ctx, scope)
}

// ResolveInstallation bypasses the cached installation ID, which goes stale
// when the App is reinstalled, and drops tokens issued for the old one.
func (s *GitHubAppTokenSource) ResolveInstallation(ctx context.Context, scope core.GitHubScope) (int64, error) {
	if err := validateRepositoryScope(scope); err != nil {
		return 0, err
	}
	jwt, err := s.appJWT(ctx)
	if err != nil {
		return 0, err
	}
	var installation struct {
		ID          int64   `json:"id"`
		SuspendedAt *string `json:"suspended_at"`
	}
	if err := s.appRequest(ctx, http.MethodGet, installationPath(scope), jwt, nil, http.StatusOK, &installation); err != nil {
		return 0, fmt.Errorf("resolve github app installation: %w", err)
	}
	if installation.ID <= 0 {
		return 0, errors.New("github returned an invalid installation id")
	}
	if installation.SuspendedAt != nil {
		return 0, errors.New("the GitHub App installation is suspended")
	}
	key := scopeCacheKey(scope)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.installationIDs[key] != installation.ID {
		s.installationIDs[key] = installation.ID
		s.installationGen[key]++ // Requests already in flight must not publish.
		delete(s.tokens, key)
		delete(s.tokens, key+":actions-read")
		delete(s.tokens, key+":actions-write")
	}
	return installation.ID, nil
}
