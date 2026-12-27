package githubrunner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

type TokenSource interface {
	Token(context.Context, core.GitHubScope) (string, error)
}
type HTTPBackend struct {
	baseURL    *url.URL
	httpClient *http.Client
	tokens     TokenSource
	apiVersion string
	quotas     quotaTracker
}

func NewHTTPBackend(c *http.Client, t TokenSource) (*HTTPBackend, error) {
	return NewHTTPBackendWithBaseURL(c, t, "https://api.github.com")
}
func NewHTTPBackendWithBaseURL(c *http.Client, t TokenSource, raw string) (*HTTPBackend, error) {
	if c == nil {
		c = &http.Client{Timeout: 30 * time.Second}
	}
	if t == nil {
		return nil, errors.New("token source is required")
	}
	u, err := parseAPIBase(raw)
	if err != nil {
		return nil, err
	}
	return &HTTPBackend{baseURL: u, httpClient: withAPIVersions(c, u), tokens: t, apiVersion: defaultAPIVersion}, nil
}
func (b *HTTPBackend) GenerateJITConfig(ctx context.Context, r JITConfigRequest) (JITConfig, error) {
	if err := ValidateJITConfigRequest(r); err != nil {
		return JITConfig{}, err
	}
	work := r.WorkFolder
	if work == "" {
		work = "_work"
	}
	payload := struct {
		Name          string   `json:"name"`
		RunnerGroupID int64    `json:"runner_group_id"`
		Labels        []string `json:"labels"`
		WorkFolder    string   `json:"work_folder"`
	}{r.RunnerName, r.RunnerGroupID, r.Labels, work}
	var out struct {
		Runner struct {
			ID   int64  `json:"id"`
			Name string `json:"name"`
		} `json:"runner"`
		Encoded string `json:"encoded_jit_config"`
	}
	if err := b.doJSON(ctx, r.Scope, http.MethodPost, b.jitPath(r.Scope), payload, http.StatusCreated, &out); err != nil {
		return JITConfig{}, err
	}
	if out.Runner.ID <= 0 || out.Runner.Name == "" || out.Encoded == "" {
		return JITConfig{}, errors.New("github returned incomplete jit configuration")
	}
	return JITConfig{RunnerID: out.Runner.ID, RunnerName: out.Runner.Name, EncodedConfig: out.Encoded}, nil
}
func (b *HTTPBackend) GetRunner(ctx context.Context, scope core.GitHubScope, id int64) (Runner, error) {
	if err := core.ValidateGitHubScope(scope); err != nil {
		return Runner{}, err
	}
	if id <= 0 {
		return Runner{}, errors.New("runner id must be positive")
	}
	var out struct {
		ID        int64  `json:"id"`
		Name      string `json:"name"`
		OS        string `json:"os"`
		Status    string `json:"status"`
		Busy      bool   `json:"busy"`
		Ephemeral bool   `json:"ephemeral"`
		Version   string `json:"version"`
		Labels    []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := b.doJSON(ctx, scope, http.MethodGet, b.runnerPath(scope, id), nil, http.StatusOK, &out); err != nil {
		return Runner{}, err
	}
	labels := make([]string, 0, len(out.Labels))
	for _, l := range out.Labels {
		labels = append(labels, l.Name)
	}
	return Runner{ID: out.ID, Name: out.Name, OS: out.OS, Status: out.Status, Busy: out.Busy, Ephemeral: out.Ephemeral, Version: out.Version, Labels: labels}, nil
}
func (b *HTTPBackend) DeleteRunner(ctx context.Context, scope core.GitHubScope, id int64) error {
	if err := core.ValidateGitHubScope(scope); err != nil {
		return err
	}
	if id <= 0 {
		return errors.New("runner id must be positive")
	}
	err := b.doJSON(ctx, scope, http.MethodDelete, b.runnerPath(scope, id), nil, http.StatusNoContent, nil)
	var upstream *appHTTPError
	if errors.As(err, &upstream) {
		switch upstream.status {
		case http.StatusBadRequest, http.StatusConflict, http.StatusUnprocessableEntity:
			return fmt.Errorf("%w: %w", ErrRemovalRefused, err)
		}
	}
	return err
}
func (b *HTTPBackend) ListWorkflowJobs(ctx context.Context, scope core.GitHubScope, runID int64) ([]WorkflowJob, error) {
	return b.listWorkflowJobs(ctx, scope, runID, "latest")
}

// ListAllWorkflowJobs includes prior attempts of rerun workflows.
func (b *HTTPBackend) ListAllWorkflowJobs(ctx context.Context, scope core.GitHubScope, runID int64) ([]WorkflowJob, error) {
	return b.listWorkflowJobs(ctx, scope, runID, "all")
}

func (b *HTTPBackend) listWorkflowJobs(ctx context.Context, scope core.GitHubScope, runID int64, filter string) ([]WorkflowJob, error) {
	if err := core.ValidateGitHubScope(scope); err != nil {
		return nil, err
	}
	if scope.Kind != core.ScopeRepository {
		return nil, errors.New("workflow jobs require a repository scope")
	}
	if runID <= 0 {
		return nil, errors.New("workflow run id must be positive")
	}
	out := []WorkflowJob{}
	for page := 1; ; page++ {
		var response struct {
			TotalCount int `json:"total_count"`
			Jobs       []struct {
				ID              int64     `json:"id"`
				Name            string    `json:"name"`
				Status          string    `json:"status"`
				Conclusion      string    `json:"conclusion"`
				RunnerName      string    `json:"runner_name"`
				RunnerGroupName string    `json:"runner_group_name"`
				Labels          []string  `json:"labels"`
				CreatedAt       time.Time `json:"created_at"`
				StartedAt       time.Time `json:"started_at"`
				CompletedAt     time.Time `json:"completed_at"`
				Steps           []struct {
					Name       string `json:"name"`
					Status     string `json:"status"`
					Conclusion string `json:"conclusion"`
					Number     int    `json:"number"`
				} `json:"steps"`
			} `json:"jobs"`
		}
		path := b.scopeBasePath(scope) + "/actions/runs/" + strconv.FormatInt(runID, 10) + "/jobs?filter=" + filter + "&per_page=100&page=" + strconv.Itoa(page)
		if err := b.doJSON(ctx, scope, http.MethodGet, path, nil, http.StatusOK, &response); err != nil {
			return nil, err
		}
		for _, job := range response.Jobs {
			steps := make([]JobStep, 0, len(job.Steps))
			for _, step := range job.Steps {
				steps = append(steps, JobStep{Name: step.Name, Status: step.Status, Conclusion: step.Conclusion, Number: step.Number})
			}
			out = append(out, WorkflowJob{ID: job.ID, Name: job.Name, Status: job.Status, Conclusion: job.Conclusion, RunnerName: job.RunnerName, RunnerGroupName: job.RunnerGroupName, Labels: append([]string(nil), job.Labels...), CreatedAt: job.CreatedAt, StartedAt: job.StartedAt, CompletedAt: job.CompletedAt, Steps: steps})
		}
		if len(response.Jobs) < 100 || len(out) >= response.TotalCount {
			break
		}
	}
	return out, nil
}

var errTokenUnavailable = errors.New("get github token")

// TokenUnavailable reports a read that never reached its endpoint because no
// installation token could be obtained.
func TokenUnavailable(err error) bool { return errors.Is(err, errTokenUnavailable) }

// TransientReadError reports a failed GitHub read that may succeed later: no
// usable credentials or access, a rate limit, a request timeout, a server,
// network or context error, or a truncated response. Anything else, such as a
// path that is not a file, will fail the same way again.
func TransientReadError(err error) bool {
	// The status of a failed token request, such as 404 or 422 while an
	// installation changes, says nothing about the requested resource.
	if TokenUnavailable(err) {
		return true
	}
	var status *appHTTPError
	if errors.As(err, &status) {
		switch {
		case status.status == http.StatusUnauthorized, status.status == http.StatusTooManyRequests,
			status.status == http.StatusRequestTimeout, status.status >= http.StatusInternalServerError:
			return true
		case status.status == http.StatusForbidden:
			// GitHub also answers 403 for content too large to serve.
			return !strings.Contains(status.message, `"too_large"`)
		}
		return false
	}
	var network net.Error
	return errors.As(err, &network) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (b *HTTPBackend) doJSON(ctx context.Context, scope core.GitHubScope, method, path string, body any, want int, out any) error {
	token, err := b.tokens.Token(ctx, scope)
	if err != nil {
		return &tokenError{err}
	}
	if strings.TrimSpace(token) == "" {
		return fmt.Errorf("%w: github token source returned an empty token", errTokenUnavailable)
	}
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	endpoint, err := apiEndpoint(b.baseURL, path)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-GitHub-Api-Version", b.apiVersion)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := b.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("github request failed: %w", err)
	}
	defer resp.Body.Close()
	b.quotas.observe(scope, resp.Header, time.Now())
	if resp.StatusCode == http.StatusNotFound {
		return ErrNotFound
	}
	if resp.StatusCode != want {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		return &appHTTPError{
			status: resp.StatusCode, headers: resp.Header,
			message: fmt.Sprintf("github api %s %s returned %d: %s", method, path, resp.StatusCode, errorBody(resp.StatusCode, raw, token)),
		}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("decode github response: %w", err)
	}
	return nil
}
func (b *HTTPBackend) scopeBasePath(s core.GitHubScope) string {
	o := url.PathEscape(s.Owner)
	if s.Kind == core.ScopeOrganization {
		return "/orgs/" + o
	}
	return "/repos/" + o + "/" + url.PathEscape(s.Repository)
}
func (b *HTTPBackend) jitPath(s core.GitHubScope) string {
	return b.scopeBasePath(s) + "/actions/runners/generate-jitconfig"
}
func (b *HTTPBackend) runnerPath(s core.GitHubScope, id int64) string {
	return b.scopeBasePath(s) + "/actions/runners/" + strconv.FormatInt(id, 10)
}

// errorBody is the part of an unexpected response that may go into an error.
// A success body is the resource itself, which can be a token or a JIT
// configuration, so only the status of an unexpected one is reported.
func errorBody(status int, raw []byte, secrets ...string) string {
	if status >= 200 && status < 300 {
		return "unexpected success status, response body omitted"
	}
	return sanitizeErrorBody(raw, secrets...)
}
func sanitizeErrorBody(raw []byte, secrets ...string) string {
	text := strings.TrimSpace(string(raw))
	for _, secret := range secrets {
		if secret != "" {
			text = strings.ReplaceAll(text, secret, "[REDACTED]")
		}
	}
	if text == "" {
		text = "github api error"
	}
	if len(text) > 512 {
		text = text[:512]
	}
	return text
}
