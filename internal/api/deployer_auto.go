package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/deployer"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

const autoSettingsReason = "automatic publishing settings could not be read or saved; see the RunnerHub server log"

// deployerFailure logs err and returns the fixed reason for the response and
// the audit log, which viewers can read.
func deployerFailure(action, app string, err error) string {
	publicerr.Log(fmt.Sprintf("%s for %q", action, app), err)
	if errors.Is(err, deployer.ErrAutoPublishSettings) {
		return autoSettingsReason
	}
	return deployer.PublicManagedFailure(err)
}

// autoPublishAllowed reports whether app is an enabled, unprotected custom app
// that runs image.
func autoPublishAllowed(apps []deployer.ManagedApp, app, image string) bool {
	for _, candidate := range apps {
		if candidate.Name == app && candidate.Enabled && !candidate.Protected && candidate.CustomApp {
			return slices.ContainsFunc(candidate.Images, func(candidateImage string) bool {
				return deployer.SameLatestImage(candidateImage, image)
			})
		}
	}
	return false
}

func (s *Service) configureAutoPublishing(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("automatic deployment configuration requires admin access"))
		return
	}
	if s.DeployerBootstrap == nil {
		problem(w, http.StatusServiceUnavailable, errors.New("deployer is not configured"))
		return
	}
	app := r.PathValue("app")
	var input struct {
		Enabled    *bool  `json:"enabled"`
		Repository string `json:"repository"`
		Workflow   string `json:"workflow"`
		Image      string `json:"image"`
	}
	if !decode(w, r, &input) {
		return
	}
	if input.Enabled == nil {
		problem(w, http.StatusBadRequest, errors.New("enabled boolean is required"))
		return
	}
	action := "disable_auto_publish"
	if *input.Enabled {
		action = "enable_auto_publish"
	}
	reject := func(status int, err error) {
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
			Actor: actor(r.Context()), Action: action,
			ResourceType: "deployment", ResourceID: app, Result: "error", SafeDetail: truncate(err.Error()),
		})
		problem(w, status, err)
	}
	// Viewers can read the audit log, so an internal error goes only to the
	// server log; the response and the audit get a fixed reason.
	fail := func(status int, reason string, err error) {
		publicerr.Log(fmt.Sprintf("%s for %q", action, app), err)
		reject(status, errors.New(reason))
	}
	if !*input.Enabled {
		if err := s.DeployerBootstrap.DisableAutoPublish(app); errors.Is(err, deployer.ErrAutoPublishSettings) {
			fail(http.StatusInternalServerError, autoSettingsReason, err)
			return
		} else if err != nil {
			reject(http.StatusBadRequest, err)
			return
		}
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
			Actor: actor(r.Context()), Action: action,
			ResourceType: "deployment", ResourceID: app, Result: "ok",
		})
		writeJSON(w, http.StatusOK, map[string]any{"app": app, "enabled": false})
		return
	}
	apps, err := s.DeployerBootstrap.ManagedApps(r.Context())
	if err != nil {
		fail(http.StatusBadGateway, deployer.PublicManagedFailure(err), err)
		return
	}
	image := strings.TrimSpace(input.Image)
	if !autoPublishAllowed(apps, app, image) {
		reject(http.StatusForbidden, errors.New("automatic redeployment requires an enabled, unprotected custom TrueNAS Compose app running the selected GHCR :latest image"))
		return
	}
	repository := strings.TrimSpace(input.Repository)
	if !deployer.ImageMatchesPublicationRepository(image, repository) {
		reject(http.StatusBadRequest, errors.New("automatic redeploy requires a matching ghcr.io/<repository>:latest image installed in this TrueNAS app"))
		return
	}
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		reject(http.StatusBadRequest, errors.New("GitHub repository must be owner/name"))
		return
	}
	if s.Catalog == nil {
		reject(http.StatusServiceUnavailable, errors.New("GitHub App repository lookup unavailable"))
		return
	}
	repo, err := s.Catalog.GetRepository(r.Context(), parts[0], parts[1])
	if err != nil {
		fail(http.StatusBadGateway, githubrunner.PublicFailure(err), err)
		return
	}
	if !repo.Private || !strings.EqualFold(repo.FullName, repository) || repo.DefaultBranch != "main" {
		reject(http.StatusForbidden, errors.New("automatic deployment requires a connected private GitHub repository with default branch main"))
		return
	}
	backend, ok := s.GitHub.(githubrunner.PublicationRunsBackend)
	if !ok {
		reject(http.StatusServiceUnavailable, errors.New("GitHub workflow status lookup unavailable"))
		return
	}
	scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: parts[0], Repository: parts[1]}
	lister, _ := s.GitHub.(githubrunner.PublicationWorkflowLister)
	workflow, latest, found, status, err := resolvePublicationWorkflow(r.Context(), backend, lister, scope,
		strings.TrimSpace(input.Workflow), repo.FullName, image)
	if status == http.StatusBadGateway {
		fail(status, githubrunner.PublicFailure(err), err)
		return
	}
	if err != nil {
		reject(status, err)
		return
	}
	rule := deployer.AutoPublishRule{
		App: app, Repository: repo.FullName, Workflow: workflow, Image: image, Branch: "main",
	}
	rule.LastRunID, rule.LastAttempt = initialPublicationCursor(latest, found)
	if err := s.DeployerBootstrap.SetAutoPublish(rule); errors.Is(err, deployer.ErrAutoPublishSettings) {
		fail(http.StatusInternalServerError, autoSettingsReason, err)
		return
	} else if err != nil {
		reject(http.StatusBadRequest, err)
		return
	}
	_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
		Actor: actor(r.Context()), Action: action,
		ResourceType: "deployment", ResourceID: app, Result: "ok",
		SafeDetail: rule.Repository + " " + rule.Workflow + " " + rule.Image,
	})
	writeJSON(w, http.StatusOK, map[string]any{"app": app, "enabled": true, "automatic": rule})
}

// initialPublicationCursor prevents completed historical releases from replaying
// at opt-in, but deliberately leaves an in-flight publishing run eligible when
// it completes. Marking an in-progress run as handled would silently miss its
// first successfully published image.
func initialPublicationCursor(latest githubrunner.WorkflowRunMetadata, found bool) (int64, int) {
	if !found || !strings.EqualFold(latest.Status, "completed") {
		return 0, 0
	}
	return latest.ID, latest.Attempt
}

// publicationLookupProblem turns a failed publishing-run lookup into an
// operator-facing error. GitHub answers 404 for a workflow file that does not
// exist, which the backend reports as the generic "github runner not found".
func publicationLookupProblem(err error, repository, workflow, image string) (int, error) {
	if errors.Is(err, githubrunner.ErrNotFound) {
		return http.StatusBadRequest, errors.New("publishing workflow .github/workflows/" + workflow +
			" was not found in " + repository + " (or the GitHub App lacks Actions-read access to it); enter the filename of the workflow that publishes " + image)
	}
	return http.StatusBadGateway, err
}

// resolvePublicationWorkflow finds the workflow whose runs gate automatic
// redeploys. A blank filename uses the repository's single image-publishing
// workflow (a name mentioning both "publish" and "image"/"images"). A typed
// filename that does not exist is only swapped for its image/images
// counterpart (publish-images.yml <-> publish-image.yml); any other typo is
// reported with the candidates instead of silently binding another workflow.
func resolvePublicationWorkflow(ctx context.Context, backend githubrunner.PublicationRunsBackend,
	lister githubrunner.PublicationWorkflowLister, scope core.GitHubScope, requested, repository, image string,
) (string, githubrunner.WorkflowRunMetadata, bool, int, error) {
	if requested != "" {
		if err := githubrunner.ValidatePublicationWorkflow(requested); err != nil {
			return "", githubrunner.WorkflowRunMetadata{}, false, http.StatusBadRequest, err
		}
		latest, found, err := backend.LatestPublicationRun(ctx, scope, requested, "main")
		if err == nil {
			return requested, latest, found, 0, nil
		}
		if !errors.Is(err, githubrunner.ErrNotFound) || lister == nil {
			status, lookupErr := publicationLookupProblem(err, repository, requested, image)
			return "", githubrunner.WorkflowRunMetadata{}, false, status, lookupErr
		}
	} else if lister == nil {
		return "", githubrunner.WorkflowRunMetadata{}, false, http.StatusBadRequest,
			errors.New("enter the filename of the workflow that publishes " + image)
	}
	names, err := lister.ListPublicationWorkflows(ctx, scope)
	if err != nil {
		status, listErr := workflowListProblem(err, repository)
		return "", githubrunner.WorkflowRunMetadata{}, false, status, listErr
	}
	candidates := githubrunner.ImagePublishingWorkflows(names)
	chosen := ""
	if requested == "" && len(candidates) == 1 {
		chosen = candidates[0]
	} else if swapped, ok := githubrunner.SwapImagePlural(requested); ok && requested != "" && slices.Contains(names, swapped) {
		chosen = swapped
	}
	if chosen == "" {
		return "", githubrunner.WorkflowRunMetadata{}, false, http.StatusBadRequest,
			workflowDetectionProblem(requested, repository, image, candidates)
	}
	latest, found, err := backend.LatestPublicationRun(ctx, scope, chosen, "main")
	if err != nil {
		status, lookupErr := publicationLookupProblem(err, repository, chosen, image)
		return "", githubrunner.WorkflowRunMetadata{}, false, status, lookupErr
	}
	return chosen, latest, found, 0, nil
}

// workflowListProblem separates "cannot read this repository's Actions" from
// a missing workflow file; other upstream errors (including 403 rate limits)
// keep their GitHub text.
func workflowListProblem(err error, repository string) (int, error) {
	if errors.Is(err, githubrunner.ErrNotFound) {
		return http.StatusBadRequest, errors.New("could not list the Actions workflows of " + repository +
			"; grant the GitHub App Actions-read access to it, or enter the publishing workflow filename")
	}
	return http.StatusBadGateway, fmt.Errorf("listing Actions workflows of %s: %w", repository, err)
}

func workflowDetectionProblem(requested, repository, image string, candidates []string) error {
	prefix := "no publishing workflow was given"
	if requested != "" {
		prefix = "publishing workflow .github/workflows/" + requested + " was not found in " + repository
	}
	switch {
	case len(candidates) == 0:
		return errors.New(prefix + ", and no workflow in " + repository +
			" has both \"publish\" and \"image\" in its filename; enter the filename of the workflow that publishes " + image)
	case len(candidates) == 1:
		return errors.New(prefix + "; did you mean " + candidates[0] + "? Enter it to use it for " + image)
	default:
		return errors.New(prefix + ", and " + repository + " has several image-publishing workflows (" +
			strings.Join(candidates, ", ") + "); enter the one that publishes " + image)
	}
}
