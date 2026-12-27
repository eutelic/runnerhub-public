package githubrunner

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

var publisherWorkflowName = regexp.MustCompile("^[A-Za-z0-9][A-Za-z0-9._-]{0,99}\\.ya?ml$")

// PublicationRunsBackend reads Actions runs using the existing GitHub App's
// Actions-read permission. No new webhook endpoint or workflow secret is needed.
type PublicationRunsBackend interface {
	LatestPublicationRun(context.Context, core.GitHubScope, string, string) (WorkflowRunMetadata, bool, error)
}

func ValidatePublicationWorkflow(name string) error {
	if !publisherWorkflowName.MatchString(name) || strings.Contains(name, "..") {
		return errors.New("publication workflow must be a .github/workflows/*.yml or *.yaml filename")
	}
	return nil
}

// LatestPublicationRun returns the latest run on the exact configured branch,
// including running/failed runs, so a failed newer run never falls back to an
// earlier successful publication.
func (b *HTTPBackend) LatestPublicationRun(ctx context.Context, scope core.GitHubScope, workflow, branch string) (WorkflowRunMetadata, bool, error) {
	if err := validateRepositoryScope(scope); err != nil {
		return WorkflowRunMetadata{}, false, err
	}
	if err := ValidatePublicationWorkflow(workflow); err != nil {
		return WorkflowRunMetadata{}, false, err
	}
	if strings.TrimSpace(branch) != "main" {
		return WorkflowRunMetadata{}, false, errors.New("automatic publication requires the main branch")
	}
	var payload struct {
		WorkflowRuns []workflowRunPayload `json:"workflow_runs"`
	}
	path := b.scopeBasePath(scope) + "/actions/workflows/" + url.PathEscape(workflow) + "/runs?per_page=1&branch=main"
	if err := b.doJSON(ctx, scope, http.MethodGet, path, nil, http.StatusOK, &payload); err != nil {
		return WorkflowRunMetadata{}, false, err
	}
	if len(payload.WorkflowRuns) == 0 {
		return WorkflowRunMetadata{}, false, nil
	}
	return workflowRunMetadata(payload.WorkflowRuns[0]), true, nil
}

// PublicationWorkflowLister lists a repository's Actions workflow filenames so
// automatic publishing can find the image-publishing workflow without the
// operator typing its exact filename.
type PublicationWorkflowLister interface {
	ListPublicationWorkflows(context.Context, core.GitHubScope) ([]string, error)
}

// ListPublicationWorkflows returns the filenames of active workflows that live
// directly under .github/workflows and pass ValidatePublicationWorkflow.
func (b *HTTPBackend) ListPublicationWorkflows(ctx context.Context, scope core.GitHubScope) ([]string, error) {
	if err := validateRepositoryScope(scope); err != nil {
		return nil, err
	}
	var names []string
	// Read every page: deciding that exactly one workflow matches is only
	// sound against the complete list.
	for page := 1; ; page++ {
		if page > maxWorkflowListPages {
			return nil, publicerr.New(fmt.Sprintf("The repository has more than %d workflows; enter the publishing workflow's file name.", maxWorkflowListPages*workflowListPageSize), nil)
		}
		var payload struct {
			TotalCount int `json:"total_count"`
			Workflows  []struct {
				Path  string `json:"path"`
				State string `json:"state"`
			} `json:"workflows"`
		}
		path := b.scopeBasePath(scope) + "/actions/workflows?per_page=" + strconv.Itoa(workflowListPageSize) + "&page=" + strconv.Itoa(page)
		if err := b.doJSON(ctx, scope, http.MethodGet, path, nil, http.StatusOK, &payload); err != nil {
			return nil, err
		}
		for _, workflow := range payload.Workflows {
			name, ok := strings.CutPrefix(workflow.Path, ".github/workflows/")
			if !ok || workflow.State != "active" || ValidatePublicationWorkflow(name) != nil {
				continue
			}
			names = append(names, name)
		}
		if len(payload.Workflows) < workflowListPageSize || (payload.TotalCount > 0 && page*workflowListPageSize >= payload.TotalCount) {
			return names, nil
		}
	}
}

const (
	workflowListPageSize = 100
	maxWorkflowListPages = 10
)

// SwapImagePlural returns the filename with a standalone "image" or "images"
// token (delimited by -, _, . or the ends) exchanged for the other
// (publish-images.yml <-> publish-image.yml), the one substitution automatic
// publishing makes for a typed filename that does not exist. Longer words such
// as "imageset" are never rewritten.
func SwapImagePlural(name string) (string, bool) {
	start, end := -1, -1
	for _, span := range filenameToken.FindAllStringIndex(name, -1) {
		if word := strings.ToLower(name[span[0]:span[1]]); word == "image" || word == "images" {
			start, end = span[0], span[1]
		}
	}
	if start < 0 {
		return "", false
	}
	token := name[start:end]
	switch {
	case len(token) == len("images"):
		token = token[:len("image")]
	case token == strings.ToUpper(token):
		token += "S"
	default:
		token += "s"
	}
	return name[:start] + token + name[end:], true
}

var filenameToken = regexp.MustCompile(`[^-_.]+`)

var imagePublishingWorkflow = regexp.MustCompile(`(?i)publish.*image|image.*publish`)

// ImagePublishingWorkflows keeps the workflow filenames that look like image
// publishers: the name mentions both "publish" and "image" (or "images"), so
// publish-image.yml, publish-images.yml and publish_container_image.yaml all
// qualify.
func ImagePublishingWorkflows(names []string) []string {
	var matches []string
	for _, name := range names {
		if imagePublishingWorkflow.MatchString(name) {
			matches = append(matches, name)
		}
	}
	return matches
}
