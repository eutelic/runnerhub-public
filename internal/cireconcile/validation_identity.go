package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

const externalValidationTTL = 24 * time.Hour

const (
	validationExclusionMissingMetadata       = "missing-workflow-metadata"
	validationExclusionUnsupportedIsolation  = "unsupported-isolation"
	validationExclusionUnpinnedRunnerImage   = "unpinned-runner-image"
	validationExclusionMissingHostContext    = "missing-host-context"
	validationExclusionInvalidRepository     = "invalid-repository"
	validationExclusionWorkflowParse         = "workflow-parse"
	validationExclusionRuntimeEnvironment    = "runtime-environment"
	validationExclusionMutableAction         = "mutable-action"
	validationExclusionOpaqueAction          = "opaque-action"
	validationExclusionUnresolvedContext     = "unresolved-context"
	validationExclusionWorkflowUnclassified  = "workflow-not-classified"
	validationExclusionSideEffectingWorkflow = "side-effecting-workflow"
	validationExclusionUnverifiedCheckout    = "unverified-checkout-tree"
	validationExclusionMovableCheckout       = "movable-checkout-ref"
)

const validationExclusionMutableSnapshotPublication = "mutable-snapshot-publication"

var errValidationIdentityUnsupported = errors.New("validation identity is not safely derivable")

type validationIdentityUnsupportedError struct {
	reason string
	cause  error
}

func (e *validationIdentityUnsupportedError) Error() string {
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.reason, e.cause)
	}
	return e.reason
}

func (e *validationIdentityUnsupportedError) Unwrap() error {
	return errValidationIdentityUnsupported
}

func unsupportedValidation(reason string, cause error) error {
	return &validationIdentityUnsupportedError{reason: reason, cause: cause}
}

func validationExclusionReason(err error) (string, bool) {
	var unsupported *validationIdentityUnsupportedError
	if !errors.As(err, &unsupported) || strings.TrimSpace(unsupported.reason) == "" {
		return "", false
	}
	return unsupported.reason, true
}

func (r *Reconciler) persistValidationExclusion(ctx context.Context, worker core.Worker, reason string) error {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return nil
	}
	_, _, err := r.updateWorkerMetadata(ctx, worker, func(current *core.Worker) bool {
		// The API counts an identity before an exclusion, so drop any identity.
		if current.ValidationExclusionAnalysisVersion == ciaudit.AnalyzerVersion && current.ValidationExclusionReason == reason &&
			current.ValidationKey == "" {
			return false
		}
		current.ValidationAnalysisVersion = ""
		current.ValidationDefinitionHash = ""
		current.ValidationInputHash = ""
		current.ValidationContextHash = ""
		current.ValidationFreshness = ""
		current.ValidationKey = ""
		current.ValidationWorkflowBlobSHA = ""
		current.ValidationExclusionAnalysisVersion = ciaudit.AnalyzerVersion
		current.ValidationExclusionReason = reason
		return true
	})
	return err
}

func sortWorkersByCompletion(workers []core.Worker) {
	sort.SliceStable(workers, func(i, j int) bool {
		left := workers[i].CompletedAt
		if left.IsZero() {
			left = workers[i].FailedAt
		}
		right := workers[j].CompletedAt
		if right.IsZero() {
			right = workers[j].FailedAt
		}
		if left.Equal(right) {
			return workers[i].ID < workers[j].ID
		}
		return left.Before(right)
	})
}

func (r *Reconciler) reconcileValidationIdentity(
	ctx context.Context,
	worker core.Worker,
	run store.CIWorkflowRun,
	certificates store.CIValidationCertificateStore,
	findings store.CIFindingStore,
	fileCache map[string]githubrunner.RepositoryFile,
) error {
	job, ok := ciaudit.ExecutionFromWorker(worker)
	if !ok {
		return nil
	}
	identity, matched, err := r.validationIdentity(ctx, worker, run, fileCache)
	if errors.Is(err, errValidationIdentityUnsupported) {
		reason, ok := validationExclusionReason(err)
		if !ok {
			reason = validationExclusionMissingMetadata
		}
		return r.persistValidationExclusion(ctx, worker, reason)
	}
	if err != nil {
		return err
	}
	// A failure suggests that the job was not equal to the one that passed.
	if !matched || !core.ExplicitSuccess(worker.JobResult) {
		return nil
	}

	key, err := identity.Key()
	if err != nil {
		return err
	}
	repository := normalizeRepository(worker.Repository)
	if prior, err := certificates.GetCIValidationCertificate(ctx, repository, key); err == nil {
		// An estimated start would overstate the time that could be saved.
		if finding, ok := ciaudit.EquivalentValidationFinding(job, identity, prior, externalValidationTTL); ok && !worker.StartedAtEstimated {
			finding.Evidence = append(finding.Evidence,
				fmt.Sprintf("definition hash %s", identity.DefinitionHash),
				fmt.Sprintf("input tree hash %s", identity.InputHash),
				fmt.Sprintf("context hash %s", identity.ContextHash),
			)
			if err := findings.UpsertCIFinding(ctx, repository, finding); err != nil {
				return err
			}
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}

	certificate := ciaudit.ValidationCertificate{
		Key:            key,
		Result:         "success",
		CompletedAt:    job.CompletedAt,
		DefinitionHash: identity.DefinitionHash,
		InputHash:      identity.InputHash,
		ContextHash:    identity.ContextHash,
		Freshness:      identity.Freshness,
	}
	return certificates.UpsertCIValidationCertificate(ctx, repository, certificate)
}

func (r *Reconciler) workflowRepositoryFile(
	ctx context.Context,
	repository string,
	run store.CIWorkflowRun,
	fileCache map[string]githubrunner.RepositoryFile,
) (githubrunner.RepositoryFile, error) {
	if strings.TrimSpace(run.HeadSHA) == "" || strings.TrimSpace(run.Path) == "" {
		return githubrunner.RepositoryFile{}, unsupportedValidation(validationExclusionMissingMetadata, nil)
	}
	scope, ok := repositoryScope(repository)
	if !ok {
		return githubrunner.RepositoryFile{}, unsupportedValidation(validationExclusionInvalidRepository, nil)
	}
	cacheKey := normalizeRepository(repository) + ":" + run.HeadSHA + ":" + run.Path
	if file, ok := fileCache[cacheKey]; ok {
		return file, nil
	}
	file, err := r.GitHub.GetRepositoryFile(ctx, scope, run.Path, run.HeadSHA)
	if err != nil {
		return githubrunner.RepositoryFile{}, err
	}
	fileCache[cacheKey] = file
	return file, nil
}

func (r *Reconciler) validationIdentity(
	ctx context.Context,
	worker core.Worker,
	run store.CIWorkflowRun,
	fileCache map[string]githubrunner.RepositoryFile,
) (ciaudit.ValidationIdentity, bool, error) {
	// A stored identity never overrides the event rule below.
	if identity, ok := cachedWorkerIdentity(worker); ok && checksOutHeadTree(run.Event) {
		return identity, true, nil
	}
	if reason := settledValidationExclusion(worker); reason != "" && checksOutHeadTree(run.Event) {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(reason, nil)
	}
	if strings.TrimSpace(run.HeadTreeSHA) == "" ||
		strings.TrimSpace(run.HeadSHA) == "" ||
		strings.TrimSpace(run.Path) == "" ||
		strings.TrimSpace(worker.JobName) == "" ||
		strings.TrimSpace(worker.GitHubRunnerOS) == "" ||
		strings.TrimSpace(worker.HostID) == "" {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionMissingMetadata, nil)
	}
	if !checksOutHeadTree(run.Event) {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionUnverifiedCheckout, nil)
	}
	if worker.Isolation != core.IsolationContainerTrusted {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionUnsupportedIsolation, nil)
	}
	if err := images.ValidatePinned(worker.Image); err != nil {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionUnpinnedRunnerImage, nil)
	}

	host, err := r.Store.GetHost(ctx, worker.HostID)
	if err != nil || strings.TrimSpace(host.Architecture) == "" {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionMissingHostContext, nil)
	}
	file, err := r.workflowRepositoryFile(ctx, worker.Repository, run, fileCache)
	if err != nil {
		return ciaudit.ValidationIdentity{}, false, err
	}
	fingerprint, err := workflowparser.FingerprintJob(file.Content, worker.JobName)
	if err != nil {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionWorkflowParse, err)
	}
	if fingerprint.UsesRuntimeEnvironment {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionRuntimeEnvironment, nil)
	}
	if fingerprint.HasMutableAction {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionMutableAction, nil)
	}
	if fingerprint.HasOpaqueAction {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionOpaqueAction, nil)
	}
	if fingerprint.HasMovableCheckout {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionMovableCheckout, nil)
	}

	contextHash, err := workflowparser.ContextHash(
		fingerprint.ContextReferences,
		contextValues(run, worker.Repository),
		strings.TrimSpace(worker.JobName),
		strings.ToLower(strings.TrimSpace(worker.GitHubRunnerOS)),
		strings.ToLower(strings.TrimSpace(host.Architecture)),
		string(worker.Isolation),
		strings.TrimSpace(worker.Image),
	)
	if err != nil {
		return ciaudit.ValidationIdentity{}, false, unsupportedValidation(validationExclusionUnresolvedContext, err)
	}
	freshness := ciaudit.FreshnessContentAddressed
	if fingerprint.ExternalState {
		freshness = ciaudit.FreshnessExternal
	}
	identity := ciaudit.ValidationIdentity{
		AnalyzerVersion: ciaudit.AnalyzerVersion,
		DefinitionHash:  fingerprint.DefinitionHash,
		InputHash:       ciaudit.HashParts("git-tree", strings.TrimSpace(run.HeadTreeSHA)),
		ContextHash:     contextHash,
		Freshness:       freshness,
	}
	key, err := identity.Key()
	if err != nil {
		return ciaudit.ValidationIdentity{}, false, err
	}
	_, matched, err := r.updateWorkerMetadata(ctx, worker, func(current *core.Worker) bool {
		current.ValidationAnalysisVersion = ciaudit.AnalyzerVersion
		current.ValidationDefinitionHash = identity.DefinitionHash
		current.ValidationInputHash = identity.InputHash
		current.ValidationContextHash = identity.ContextHash
		current.ValidationFreshness = string(identity.Freshness)
		current.ValidationKey = key
		current.ValidationWorkflowBlobSHA = file.SHA
		current.ValidationExclusionAnalysisVersion = ""
		current.ValidationExclusionReason = ""
		return true
	})
	return identity, matched, err
}

// settledValidationExclusion returns the worker's stored exclusion when it
// follows only from the workflow file at the run's commit and the stored run, so
// that reading the file again cannot change it. Other reasons, such as missing
// host context, are checked again on every pass, before the file is read.
func settledValidationExclusion(worker core.Worker) string {
	if worker.ValidationExclusionAnalysisVersion != ciaudit.AnalyzerVersion {
		return ""
	}
	switch worker.ValidationExclusionReason {
	case validationExclusionWorkflowParse, validationExclusionRuntimeEnvironment, validationExclusionMutableAction,
		validationExclusionOpaqueAction, validationExclusionMovableCheckout, validationExclusionUnresolvedContext:
		return worker.ValidationExclusionReason
	}
	return ""
}

// checksOutHeadTree reports whether a default checkout in a run of this event
// gets the run's head commit, so that HeadTreeSHA is the tree the job tested.
// pull_request and pull_request_review runs check out a merge with the base
// branch and pull_request_target checks out the base branch. RunnerHub records
// neither tree, so these and any event not listed here get no identity.
func checksOutHeadTree(event string) bool {
	switch strings.ToLower(strings.TrimSpace(event)) {
	case "push", "merge_group", "workflow_dispatch", "schedule":
		return true
	}
	return false
}

func cachedWorkerIdentity(worker core.Worker) (ciaudit.ValidationIdentity, bool) {
	if worker.ValidationAnalysisVersion != ciaudit.AnalyzerVersion ||
		strings.TrimSpace(worker.ValidationDefinitionHash) == "" ||
		strings.TrimSpace(worker.ValidationInputHash) == "" ||
		strings.TrimSpace(worker.ValidationContextHash) == "" ||
		strings.TrimSpace(worker.ValidationFreshness) == "" ||
		strings.TrimSpace(worker.ValidationKey) == "" {
		return ciaudit.ValidationIdentity{}, false
	}
	identity := ciaudit.ValidationIdentity{
		AnalyzerVersion: worker.ValidationAnalysisVersion,
		DefinitionHash:  worker.ValidationDefinitionHash,
		InputHash:       worker.ValidationInputHash,
		ContextHash:     worker.ValidationContextHash,
		Freshness:       ciaudit.FreshnessClass(worker.ValidationFreshness),
	}
	key, err := identity.Key()
	return identity, err == nil && key == worker.ValidationKey
}

func contextValues(run store.CIWorkflowRun, repository string) map[string]string {
	values := map[string]string{
		"github.event_name": strings.TrimSpace(run.Event),
		"github.sha":        strings.TrimSpace(run.HeadSHA),
		"github.repository": normalizeRepository(repository),
		"github.workflow":   strings.TrimSpace(run.Name),
	}
	event := strings.ToLower(strings.TrimSpace(run.Event))
	switch event {
	case "push":
		if branch := strings.TrimSpace(run.HeadBranch); branch != "" {
			values["github.ref"] = "refs/heads/" + branch
			values["github.ref_name"] = branch
			values["github.head_ref"] = ""
			values["github.base_ref"] = ""
		}
	case "pull_request":
		if len(run.PullRequestNumbers) == 1 && run.PullRequestNumbers[0] > 0 {
			number := strconv.Itoa(run.PullRequestNumbers[0])
			values["github.ref"] = "refs/pull/" + number + "/merge"
			values["github.ref_name"] = number + "/merge"
			values["github.event.pull_request.number"] = number
		}
		values["github.head_ref"] = strings.TrimSpace(run.HeadBranch)
	}
	return values
}
