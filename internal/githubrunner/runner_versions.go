package githubrunner

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// RunnerReleasesURL lists the newest actions/runner releases. It is public and
// is requested without credentials.
const RunnerReleasesURL = "https://api.github.com/repos/actions/runner/releases?per_page=30"

// The list is under 1 MiB for 30 releases, mostly asset descriptions.
const maxRunnerReleasesBytes = 8 << 20

type RunnerRelease struct {
	Version     string
	PublishedAt time.Time
}

// ListRunnerReleases returns the published releases, without prereleases.
func ListRunnerReleases(ctx context.Context, client *http.Client, endpoint string) ([]RunnerRelease, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", defaultAPIVersion)
	req.Header.Set("User-Agent", "runnerhub")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list runner releases: GitHub returned %d", resp.StatusCode)
	}
	var releases []struct {
		TagName     string    `json:"tag_name"`
		PublishedAt time.Time `json:"published_at"`
		Draft       bool      `json:"draft"`
		Prerelease  bool      `json:"prerelease"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRunnerReleasesBytes)).Decode(&releases); err != nil {
		return nil, fmt.Errorf("list runner releases: %w", err)
	}
	var out []RunnerRelease
	for _, r := range releases {
		if !r.Draft && !r.Prerelease && !r.PublishedAt.IsZero() {
			out = append(out, RunnerRelease{Version: r.TagName, PublishedAt: r.PublishedAt})
		}
	}
	return out, nil
}

// RunnerScheduleBackend reads GitHub's end-of-life schedule for a version.
type RunnerScheduleBackend interface {
	// RunnerEndOfLife returns when runners of the version stop working in the
	// scope, or zero if GitHub has not set a date.
	RunnerEndOfLife(ctx context.Context, scope core.GitHubScope, version string) (time.Time, error)
}

func (b *HTTPBackend) RunnerEndOfLife(ctx context.Context, scope core.GitHubScope, version string) (time.Time, error) {
	if err := core.ValidateGitHubScope(scope); err != nil {
		return time.Time{}, err
	}
	var out struct {
		Version      string     `json:"runner_version"`
		Registration *time.Time `json:"registration_deprecates_at"`
		Runtime      *time.Time `json:"runtime_deprecates_at"`
	}
	path := b.scopeBasePath(scope) + "/actions/runners/deprecations/" + url.PathEscape(version)
	if err := b.doJSON(ctx, scope, http.MethodGet, path, nil, http.StatusOK, &out); err != nil {
		return time.Time{}, err
	}
	if out.Version != version {
		return time.Time{}, fmt.Errorf("GitHub returned the schedule of another runner version")
	}
	// RunnerHub registers a new runner for each job, so the earlier date counts.
	var ends time.Time
	for _, at := range []*time.Time{out.Registration, out.Runtime} {
		if at != nil && !at.IsZero() && (ends.IsZero() || at.Before(ends)) {
			ends = *at
		}
	}
	return ends, nil
}
