package githubrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubqueue"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type Repository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"fullName"`
	Private       bool   `json:"private"`
	DefaultBranch string `json:"defaultBranch"`
}
type RunnerGroup struct {
	ID                           int64    `json:"id"`
	Name                         string   `json:"name"`
	Visibility                   string   `json:"visibility"`
	Default                      bool     `json:"default,omitempty"`
	Inherited                    bool     `json:"inherited,omitempty"`
	AllowsPublicRepositories     bool     `json:"allows_public_repositories"`
	RestrictedToWorkflows        bool     `json:"restricted_to_workflows"`
	SelectedWorkflows            []string `json:"selected_workflows,omitempty"`
	WorkflowRestrictionsReadOnly bool     `json:"workflow_restrictions_read_only,omitempty"`
}
type Catalog interface {
	ListRepositories(context.Context, core.GitHubScope) ([]Repository, error)
	GetRepository(context.Context, string, string) (Repository, error)
	ListRunnerGroups(context.Context, string) ([]RunnerGroup, error)
	GetRunnerGroup(context.Context, string, int64) (RunnerGroup, error)
	ListRunnerGroupRepositories(context.Context, string, int64) ([]Repository, error)
}
type HTTPCatalog struct {
	client     *http.Client
	tokens     TokenSource
	base       *url.URL
	apiVersion string
}

func NewHTTPCatalog(client *http.Client, tokens TokenSource, base string) (*HTTPCatalog, error) {
	if tokens == nil {
		return nil, errors.New("token source required")
	}
	if client == nil {
		client = &http.Client{Timeout: 30 * time.Second}
	}
	u, err := parseAPIBase(base)
	if err != nil {
		return nil, err
	}
	return &HTTPCatalog{client: withAPIVersions(client, u), tokens: tokens, base: u, apiVersion: defaultAPIVersion}, nil
}

// ListRepositories returns with an error those repositories that GitHub did
// describe completely.
func (c *HTTPCatalog) ListRepositories(ctx context.Context, scope core.GitHubScope) ([]Repository, error) {
	token, err := c.tokens.Token(ctx, scope)
	if err != nil {
		return nil, err
	}
	var out []Repository
	var unverified error
	total, seen := -1, 0
	for page := 1; ; page++ {
		var response struct {
			Total        *int                `json:"total_count"`
			Repositories []catalogRepository `json:"repositories"`
		}
		path := "/installation/repositories?per_page=100&page=" + strconv.Itoa(page)
		if err := c.get(ctx, path, token, &response); err != nil {
			return out, err
		}
		if response.Total == nil || response.Repositories == nil || (page > 1 && total != *response.Total) {
			return out, errors.New("incomplete or changing installation repository list")
		}
		total = *response.Total
		for _, r := range response.Repositories {
			if repo, err := r.verified(); err != nil {
				unverified = err
			} else {
				out = append(out, repo)
			}
		}
		seen += len(response.Repositories)
		if seen == total {
			return out, unverified
		}
		if seen > total || len(response.Repositories) < 100 {
			return out, errors.New("incomplete installation repository list")
		}
	}
}

// GitHub omitting a boolean is not evidence of either visibility.
type catalogRepository struct {
	ID            int64  `json:"id"`
	FullName      string `json:"full_name"`
	Private       *bool  `json:"private"`
	Visibility    string `json:"visibility"`
	DefaultBranch string `json:"default_branch"`
}

func (r catalogRepository) verified() (Repository, error) {
	if r.ID <= 0 || r.FullName == "" || r.Private == nil {
		return Repository{}, errors.New("GitHub returned incomplete repository identity or visibility")
	}
	if !((*r.Private && r.Visibility == "private") || (!*r.Private && r.Visibility == "public")) {
		return Repository{}, errors.New("GitHub returned unknown or inconsistent repository visibility")
	}
	return Repository{ID: r.ID, FullName: r.FullName, Private: *r.Private, DefaultBranch: r.DefaultBranch}, nil
}

func (c *HTTPCatalog) GetRepository(ctx context.Context, owner, repo string) (Repository, error) {
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo}
	token, err := c.tokens.Token(ctx, scope)
	if err != nil {
		return Repository{}, err
	}
	var r catalogRepository
	if err := c.get(ctx, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo), token, &r); err != nil {
		return Repository{}, err
	}
	if !strings.EqualFold(r.FullName, owner+"/"+repo) {
		return Repository{}, errors.New("GitHub returned a different repository")
	}
	return r.verified()
}

// RepositoryResolver finds the repository that a possibly outdated name leads to.
type RepositoryResolver interface {
	// ResolveRepository returns GitHub's ID of the repository, also when GitHub
	// redirects the name because the repository was renamed or transferred. It
	// asks as the App's installation, or as the one on scope if that is 0, and
	// returns 0 if the installation sees no such repository.
	ResolveRepository(ctx context.Context, scope core.GitHubScope, installationID int64, name string) (int64, error)
}

// RenamedRepositoryCatalog describes the repository that a possibly outdated name
// leads to. The API's catalog for admission does not offer it, because a failed
// lookup by name already refuses new runners.
type RenamedRepositoryCatalog interface {
	// FollowRepository asks like RepositoryResolver, and fails if GitHub does not
	// clearly say what the repository is and who can see it.
	FollowRepository(ctx context.Context, scope core.GitHubScope, installationID int64, name string) (Repository, error)
}

func (c *HTTPCatalog) FollowRepository(ctx context.Context, scope core.GitHubScope, installationID int64, name string) (Repository, error) {
	r, err := c.follow(ctx, scope, installationID, name)
	if err != nil {
		return Repository{}, err
	}
	return r.verified()
}

func (c *HTTPCatalog) follow(ctx context.Context, scope core.GitHubScope, installationID int64, name string) (catalogRepository, error) {
	var r catalogRepository
	owner, repo, ok := strings.Cut(name, "/")
	if !ok || core.ValidateGitHubScope(core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo}) != nil {
		return r, errors.New("repository must be owner/name")
	}
	token, err := c.resolveToken(ctx, scope, installationID)
	if err != nil {
		return r, err
	}
	return r, c.get(ctx, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo), token, &r)
}

func (c *HTTPCatalog) ResolveRepository(ctx context.Context, scope core.GitHubScope, installationID int64, name string) (int64, error) {
	r, err := c.follow(ctx, scope, installationID, name)
	var status *CatalogStatusError
	if errors.As(err, &status) && status.Status == http.StatusNotFound {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if r.ID <= 0 {
		return 0, errors.New("GitHub returned no repository ID")
	}
	return r.ID, nil
}

// resolveToken avoids a token for one repository: GitHub refuses to create that
// one for a name that the repository no longer has.
func (c *HTTPCatalog) resolveToken(ctx context.Context, scope core.GitHubScope, installationID int64) (string, error) {
	if app, ok := c.tokens.(*GitHubAppTokenSource); ok && scope.Kind == core.ScopeRepository {
		return app.metadataToken(ctx, scope, installationID)
	}
	return c.tokens.Token(ctx, scope)
}

func (c *HTTPCatalog) ListRunnerGroups(ctx context.Context, org string) ([]RunnerGroup, error) {
	scope := core.GitHubScope{Kind: core.ScopeOrganization, Owner: org}
	token, err := c.tokens.Token(ctx, scope)
	if err != nil {
		return nil, err
	}
	var out []RunnerGroup
	for page := 1; ; page++ {
		var response struct {
			RunnerGroups []RunnerGroup `json:"runner_groups"`
		}
		path := "/orgs/" + url.PathEscape(org) + "/actions/runner-groups?per_page=100&page=" + strconv.Itoa(page)
		if err := c.get(ctx, path, token, &response); err != nil {
			return nil, err
		}
		out = append(out, response.RunnerGroups...)
		if len(response.RunnerGroups) < 100 {
			break
		}
	}
	return out, nil
}
func (c *HTTPCatalog) GetRunnerGroup(ctx context.Context, org string, id int64) (RunnerGroup, error) {
	if strings.TrimSpace(org) == "" || id <= 0 {
		return RunnerGroup{}, errors.New("organization and runner group id required")
	}
	scope := core.GitHubScope{Kind: core.ScopeOrganization, Owner: org}
	token, err := c.tokens.Token(ctx, scope)
	if err != nil {
		return RunnerGroup{}, err
	}
	var g struct {
		RunnerGroup
		PublicAccess *bool `json:"allows_public_repositories"`
		IsDefault    *bool `json:"default"`
		IsInherited  *bool `json:"inherited"`
		IsRestricted *bool `json:"restricted_to_workflows"`
	}
	if err := c.get(ctx, "/orgs/"+url.PathEscape(org)+"/actions/runner-groups/"+strconv.FormatInt(id, 10), token, &g); err != nil {
		return RunnerGroup{}, err
	}
	if g.PublicAccess == nil || g.IsDefault == nil || g.IsInherited == nil || g.IsRestricted == nil {
		return RunnerGroup{}, errors.New("GitHub returned incomplete runner group policy")
	}
	g.AllowsPublicRepositories = *g.PublicAccess
	g.Default, g.Inherited = *g.IsDefault, *g.IsInherited
	g.RestrictedToWorkflows = *g.IsRestricted
	// An empty list is an answer: the group runs no workflow. A missing one is not.
	if g.RestrictedToWorkflows && g.SelectedWorkflows == nil {
		return RunnerGroup{}, errors.New("GitHub returned a workflow-restricted runner group without its workflows")
	}
	return g.RunnerGroup, nil
}

// ListRunnerGroupRepositories returns with an error those repositories that
// GitHub did describe completely.
func (c *HTTPCatalog) ListRunnerGroupRepositories(ctx context.Context, org string, id int64) ([]Repository, error) {
	if strings.TrimSpace(org) == "" || id <= 0 {
		return nil, errors.New("organization and runner group id required")
	}
	scope := core.GitHubScope{Kind: core.ScopeOrganization, Owner: org}
	token, err := c.tokens.Token(ctx, scope)
	if err != nil {
		return nil, err
	}
	var out []Repository
	var unverified error
	total, seen := -1, 0
	for page := 1; ; page++ {
		var response struct {
			Total        *int                `json:"total_count"`
			Repositories []catalogRepository `json:"repositories"`
		}
		path := "/orgs/" + url.PathEscape(org) + "/actions/runner-groups/" + strconv.FormatInt(id, 10) + "/repositories?per_page=100&page=" + strconv.Itoa(page)
		if err := c.get(ctx, path, token, &response); err != nil {
			return out, err
		}
		if response.Total == nil || response.Repositories == nil || (page > 1 && total != *response.Total) {
			return out, errors.New("incomplete or changing runner group repository list")
		}
		total = *response.Total
		for _, r := range response.Repositories {
			if repo, err := r.verified(); err != nil {
				unverified = err
			} else {
				out = append(out, repo)
			}
		}
		seen += len(response.Repositories)
		if seen == total {
			return out, unverified
		}
		if seen > total || len(response.Repositories) < 100 {
			return out, errors.New("incomplete runner group repository list")
		}
	}
}

// CatalogStatusError reports a non-2xx GitHub catalog response without
// carrying any response body, headers or token material. RateLimited is set
// when GitHub's rate-limit headers show the request was throttled, so a 403
// or 429 is not mistaken for a missing permission.
type CatalogStatusError struct {
	Status      int
	RateLimited bool
	RetryAt     time.Time // when to ask again after a rate limit; see RateLimitRetryAt
}

func (e *CatalogStatusError) Error() string {
	if e.RateLimited {
		return fmt.Sprintf("github catalog request was rate limited (%d); retry later", e.Status)
	}
	return fmt.Sprintf("github catalog request returned %d", e.Status)
}

func (c *HTTPCatalog) get(ctx context.Context, path, token string, out any) error {
	endpoint, err := apiEndpoint(c.base, path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", c.apiVersion)
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		failure := &CatalogStatusError{Status: resp.StatusCode, RateLimited: catalogRateLimited(resp)}
		if failure.RateLimited {
			h := resp.Header
			failure.RetryAt = githubqueue.RetryAt(time.Now().UTC(), h.Get("Retry-After"), h.Get("X-RateLimit-Remaining"), h.Get("X-RateLimit-Reset"))
		}
		return failure
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// catalogRateLimited reports GitHub primary or secondary rate limiting.
// Secondary limits can return 403 without rate-limit headers, so the JSON
// message of a 403 is also checked. Only a bounded prefix of the body is read
// and nothing from it is retained.
func catalogRateLimited(resp *http.Response) bool {
	if resp.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if resp.StatusCode != http.StatusForbidden {
		return false
	}
	if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
		return true
	}
	var body struct {
		Message string `json:"message"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&body); err != nil {
		return false
	}
	return strings.Contains(strings.ToLower(body.Message), "rate limit")
}

// RunnerGroupEmpty is required for staging a new untrusted group. No worker
// can be owned by this lane until a provider can enforce the entire profile.
func (c *HTTPCatalog) RunnerGroupEmpty(ctx context.Context, org string, id int64) (bool, error) {
	token, err := c.tokens.Token(ctx, core.GitHubScope{Kind: core.ScopeOrganization, Owner: org})
	if err != nil {
		return false, err
	}
	var result struct {
		Total   *int              `json:"total_count"`
		Runners []json.RawMessage `json:"runners"`
	}
	path := "/orgs/" + url.PathEscape(org) + "/actions/runner-groups/" + strconv.FormatInt(id, 10) + "/runners?per_page=1"
	if err := c.get(ctx, path, token, &result); err != nil {
		return false, err
	}
	return result.Total != nil && *result.Total == 0 && result.Runners != nil && len(result.Runners) == 0, nil
}
