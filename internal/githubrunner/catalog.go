package githubrunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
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
	return &HTTPCatalog{client: client, tokens: tokens, base: u, apiVersion: defaultAPIVersion}, nil
}
func (c *HTTPCatalog) ListRepositories(ctx context.Context, scope core.GitHubScope) ([]Repository, error) {
	token, err := c.tokens.Token(ctx, scope)
	if err != nil {
		return nil, err
	}
	var out []Repository
	total := -1
	for page := 1; ; page++ {
		var response struct {
			Total        *int                `json:"total_count"`
			Repositories []catalogRepository `json:"repositories"`
		}
		path := "/installation/repositories?per_page=100&page=" + strconv.Itoa(page)
		if err := c.get(ctx, path, token, &response); err != nil {
			return nil, err
		}
		if response.Total == nil || response.Repositories == nil || (page > 1 && total != *response.Total) {
			return nil, errors.New("incomplete or changing installation repository list")
		}
		total = *response.Total
		for _, r := range response.Repositories {
			repo, err := r.verified()
			if err != nil {
				return nil, err
			}
			out = append(out, repo)
		}
		if len(out) == total {
			return out, nil
		}
		if len(out) > total || len(response.Repositories) < 100 {
			return nil, errors.New("incomplete installation repository list")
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
	}
	if err := c.get(ctx, "/orgs/"+url.PathEscape(org)+"/actions/runner-groups/"+strconv.FormatInt(id, 10), token, &g); err != nil {
		return RunnerGroup{}, err
	}
	if g.PublicAccess == nil || g.IsDefault == nil || g.IsInherited == nil {
		return RunnerGroup{}, errors.New("GitHub returned incomplete runner group policy")
	}
	g.AllowsPublicRepositories = *g.PublicAccess
	g.Default, g.Inherited = *g.IsDefault, *g.IsInherited
	return g.RunnerGroup, nil
}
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
	total := -1
	for page := 1; ; page++ {
		var response struct {
			Total        *int                `json:"total_count"`
			Repositories []catalogRepository `json:"repositories"`
		}
		path := "/orgs/" + url.PathEscape(org) + "/actions/runner-groups/" + strconv.FormatInt(id, 10) + "/repositories?per_page=100&page=" + strconv.Itoa(page)
		if err := c.get(ctx, path, token, &response); err != nil {
			return nil, err
		}
		if response.Total == nil || response.Repositories == nil || (page > 1 && total != *response.Total) {
			return nil, errors.New("incomplete or changing runner group repository list")
		}
		total = *response.Total
		for _, r := range response.Repositories {
			repo, err := r.verified()
			if err != nil {
				return nil, err
			}
			out = append(out, repo)
		}
		if len(out) == total {
			return out, nil
		}
		if len(out) > total || len(response.Repositories) < 100 {
			return nil, errors.New("incomplete runner group repository list")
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
		return &CatalogStatusError{Status: resp.StatusCode, RateLimited: catalogRateLimited(resp)}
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
