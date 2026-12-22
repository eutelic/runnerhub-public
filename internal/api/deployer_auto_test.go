package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
)

func TestInitialPublicationCursor(t *testing.T) {
	for _, tc := range []struct {
		name        string
		found       bool
		status      string
		id          int64
		attempt     int
		wantID      int64
		wantAttempt int
	}{
		{name: "no runs", found: false, wantID: 0, wantAttempt: 0},
		{name: "historical completed success", found: true, status: "completed", id: 42, attempt: 1, wantID: 42, wantAttempt: 1},
		{name: "historical completed failure", found: true, status: "completed", id: 43, attempt: 2, wantID: 43, wantAttempt: 2},
		{name: "publishing currently queued", found: true, status: "queued", id: 44, attempt: 1, wantID: 0, wantAttempt: 0},
		{name: "publishing in progress", found: true, status: "in_progress", id: 45, attempt: 2, wantID: 0, wantAttempt: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			id, attempt := initialPublicationCursor(githubrunner.WorkflowRunMetadata{
				ID: tc.id, Attempt: tc.attempt, Status: tc.status,
			}, tc.found)
			if id != tc.wantID || attempt != tc.wantAttempt {
				t.Fatalf("cursor=(%d,%d), want (%d,%d)", id, attempt, tc.wantID, tc.wantAttempt)
			}
		})
	}
}

func TestPublicationLookupProblemNamesMissingWorkflow(t *testing.T) {
	status, err := publicationLookupProblem(githubrunner.ErrNotFound, "eutelic/sample-app", "publish-images.yml", "ghcr.io/eutelic/sample-app:latest")
	if status != http.StatusBadRequest || !strings.Contains(err.Error(), ".github/workflows/publish-images.yml was not found in eutelic/sample-app") ||
		strings.Contains(err.Error(), "runner") {
		t.Fatalf("status=%d err=%v", status, err)
	}
	other := errors.New("GitHub API unavailable")
	if status, err := publicationLookupProblem(other, "o/r", "w.yml", "i"); status != http.StatusBadGateway || err != other {
		t.Fatalf("other errors must pass through: %d %v", status, err)
	}
}

type fakeWorkflowRuns struct {
	workflows []string
	listErr   error
	runs      map[string]githubrunner.WorkflowRunMetadata
	asked     []string
}

func (f *fakeWorkflowRuns) LatestPublicationRun(_ context.Context, _ core.GitHubScope, workflow, _ string) (githubrunner.WorkflowRunMetadata, bool, error) {
	f.asked = append(f.asked, workflow)
	run, ok := f.runs[workflow]
	if !ok {
		return githubrunner.WorkflowRunMetadata{}, false, githubrunner.ErrNotFound
	}
	return run, true, nil
}

func (f *fakeWorkflowRuns) ListPublicationWorkflows(context.Context, core.GitHubScope) ([]string, error) {
	return f.workflows, f.listErr
}

func TestResolvePublicationWorkflowDetectsImagePublisher(t *testing.T) {
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: "eutelic", Repository: "sample-app"}
	const repo, image = "eutelic/sample-app", "ghcr.io/eutelic/sample-app:latest"
	runs := &fakeWorkflowRuns{
		workflows: []string{"ci.yml", "publish-image.yml", "android-release.yml"},
		runs:      map[string]githubrunner.WorkflowRunMetadata{"publish-image.yml": {ID: 7, Status: "completed"}},
	}
	for _, requested := range []string{"", "publish-images.yml", "publish-image.yml"} {
		got, latest, found, status, err := resolvePublicationWorkflow(context.Background(), runs, runs, scope, requested, repo, image)
		if err != nil || got != "publish-image.yml" || !found || latest.ID != 7 || status != 0 {
			t.Fatalf("requested %q: got=%q latest=%+v found=%t status=%d err=%v", requested, got, latest, found, status, err)
		}
	}

	runs.workflows = []string{"publish-image.yml", "publish-images.yml"}
	if _, _, _, status, err := resolvePublicationWorkflow(context.Background(), runs, runs, scope, "", repo, image); status != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "several image-publishing workflows (publish-image.yml, publish-images.yml)") {
		t.Fatalf("ambiguous: status=%d err=%v", status, err)
	}
	runs.workflows = []string{"ci.yml", "publish-image.yml"}
	if _, _, _, status, err := resolvePublicationWorkflow(context.Background(), runs, runs, scope, "release-contaner.yml", repo, image); status != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "did you mean publish-image.yml") {
		t.Fatalf("a typo must not silently bind another workflow: status=%d err=%v", status, err)
	}
	runs.workflows = []string{"ci.yml"}
	if _, _, _, status, err := resolvePublicationWorkflow(context.Background(), runs, runs, scope, "", repo, image); status != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "no workflow") {
		t.Fatalf("none: status=%d err=%v", status, err)
	}
	runs.listErr = githubrunner.ErrNotFound
	if _, _, _, status, err := resolvePublicationWorkflow(context.Background(), runs, runs, scope, "", repo, image); status != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "could not list the Actions workflows of eutelic/sample-app") {
		t.Fatalf("list 404: status=%d err=%v", status, err)
	}
	runs.listErr = errors.New("API rate limit exceeded")
	if _, _, _, status, err := resolvePublicationWorkflow(context.Background(), runs, runs, scope, "", repo, image); status != http.StatusBadGateway ||
		!strings.Contains(err.Error(), "rate limit") {
		t.Fatalf("list upstream error: status=%d err=%v", status, err)
	}
	runs.listErr = nil
	if _, _, _, status, err := resolvePublicationWorkflow(context.Background(), runs, nil, scope, "release.yml", repo, image); status != http.StatusBadRequest ||
		!strings.Contains(err.Error(), "release.yml was not found") {
		t.Fatalf("no lister: status=%d err=%v", status, err)
	}
}
