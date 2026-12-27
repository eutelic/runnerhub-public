package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

type Reconciler struct {
	// EvidenceDir contains operator-verified receipts and commit snapshots.
	EvidenceDir string
	Store       store.Store
	GitHub      githubrunner.CIMetadataBackend
	Interval    time.Duration
	Lookback    time.Duration
	Now         func() time.Time
	Status      *Status

	// lastPermissionRelease records, per repository, when permission
	// quarantines were last released (see releasePermissionQuarantines). It
	// is unsynchronized: Once must not run concurrently with itself, which
	// Run guarantees.
	lastPermissionRelease map[string]time.Time
	// missingFiles remembers 404 file reads between passes, with their
	// expiry. It is unsynchronized for the same reason.
	missingFiles map[string]time.Time
	// unparsedWorkflows remembers, per file and commit, workflows that do not
	// parse, so they are not read again on every pass. Entries of runs that
	// left the lookback are dropped. Also unsynchronized.
	unparsedWorkflows map[string]error
}

func (r *Reconciler) Run(ctx context.Context) error {
	interval := r.Interval
	if interval <= 0 {
		interval = time.Minute
	}
	// GitHub App REST requests and scale-set listeners share an installation
	// quota. Retry a rejected metadata request conservatively rather than
	// exhausting the quota once per minute on the same historical run.
	consecutiveGitHubFailures := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := r.Once(ctx)
		wait := interval
		if err != nil {
			if r.Store != nil {
				_ = r.Store.AppendAudit(ctx, core.AuditEvent{
					Actor: "ci-reconciler", Action: "reconcile", ResourceType: "ci",
					Result: "error", SafeDetail: truncate(publicerr.Reason("CI metadata reconciliation", err)),
				})
			}
			if retryGitHubAPIError(err) {
				consecutiveGitHubFailures++
				wait = githubMetadataRetryDelay(err, consecutiveGitHubFailures, interval)
			} else {
				consecutiveGitHubFailures = 0
			}
		} else {
			consecutiveGitHubFailures = 0
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// Back off the entire analytics-only reconciliation on installation API
// failures. Runner registration, GitHub webhook handling, scheduling and
// existing workflow execution remain unaffected.
func retryGitHubAPIError(err error) bool {
	if err == nil {
		return false
	}
	detail := strings.ToLower(err.Error())
	return strings.Contains(detail, "rate limit exceeded") ||
		strings.Contains(detail, "rate-limit") ||
		strings.Contains(detail, "secondary rate limit") ||
		strings.Contains(detail, "resource not accessible by integration") ||
		strings.Contains(detail, "returned 403") ||
		strings.Contains(detail, "returned 429")
}

func githubMetadataRetryDelay(err error, failures int, interval time.Duration) time.Duration {
	if !retryGitHubAPIError(err) {
		return interval
	}
	wait := 5 * time.Minute
	message := strings.ToLower(err.Error())
	if strings.Contains(message, "resource not accessible by integration") &&
		!strings.Contains(message, "rate limit") {
		wait = 30 * time.Minute
	}
	for i := 1; i < failures && wait < time.Hour; i++ {
		wait *= 2
	}
	if wait > time.Hour {
		wait = time.Hour
	}
	if wait < interval {
		return interval
	}
	return wait
}

// newPassGate returns the gate for one pass. It shares the missing files that
// earlier passes remembered.
func (r *Reconciler) newPassGate(now time.Time) *rateLimitGate {
	if r.missingFiles == nil {
		r.missingFiles = map[string]time.Time{}
	}
	gate := newRateLimitGate(r.GitHub)
	gate.missing, gate.now = r.missingFiles, now
	return gate
}

func (r *Reconciler) Once(ctx context.Context) (resultErr error) {
	now := time.Now().UTC()
	if r.Now != nil {
		now = r.Now().UTC()
	}
	lookback := r.Lookback
	if lookback <= 0 {
		lookback = DefaultAnalyticsLookback
	}
	if r.Status != nil {
		r.Status.begin(now, lookback)
		defer func() {
			finished := time.Now().UTC()
			if r.Now != nil {
				finished = r.Now().UTC()
			}
			r.Status.finish(finished, resultErr)
		}()
	}
	if r.Store == nil || r.GitHub == nil {
		return nil
	}
	metadataStore, metadataOK := r.Store.(store.CIMetadataStore)
	findingStore, findingsOK := r.Store.(store.CIFindingStore)
	if !metadataOK || !findingsOK {
		return errors.New("CI reconciliation requires metadata and finding persistence")
	}
	cutoff := now.Add(-lookback)
	// Every GitHub read in this pass, including workflow-source reads during
	// findings reconciliation, goes through the rate-limit gate.
	gate := r.newPassGate(now)
	backend := r.GitHub
	r.GitHub = gate
	defer func() { r.GitHub = backend }()

	candidates, err := listCICandidates(ctx, r.Store, cutoff, now)
	if err != nil {
		return err
	}
	persistedRuns, err := listRecentWorkflowRuns(ctx, metadataStore, candidates, cutoff.Add(-store.CIWorkflowRunRerunWindow), now)
	if err != nil {
		return err
	}

	type runKey struct {
		repository string
		runID      int64
	}
	latestRuns := map[runKey]githubrunner.WorkflowRunMetadata{}
	attemptRuns := map[string]store.CIWorkflowRun{}
	jobsByAttempt := map[string][]githubrunner.WorkflowJob{}
	prs := map[string]store.CIPullRequest{}
	checkedQuarantines := map[runKey]bool{}
	// quarantinedRuns maps each run skipped this pass to its quarantine reason.
	quarantinedRuns := map[runKey]string{}
	recovery := newPermissionRecovery()
	// recoveredRuns are runs whose latest metadata was read this pass. Their
	// quarantines are cleared after the loop unless any read for the run was
	// denied again, so the outcome is per run rather than per worker.
	recoveredRuns := map[runKey]bool{}
	// unsettledRuns had a read that neither succeeded nor was classified
	// (rate limit, deferral, transient error or a failed quarantine write).
	// Their quarantines are kept until a later pass settles them.
	unsettledRuns := map[runKey]bool{}
	// blockedWorkers are the workers skipped because their run is
	// quarantined; workers analyzed from stored metadata are not included.
	blockedWorkers := map[string]map[string]BlockedWorker{}
	block := func(worker *core.Worker, key runKey, reason string) {
		quarantinedRuns[key] = reason
		if blockedWorkers[key.repository] == nil {
			blockedWorkers[key.repository] = map[string]BlockedWorker{}
		}
		blockedWorkers[key.repository][worker.ID] = BlockedWorker{RunID: key.runID, Reason: reason}
	}
	failedPRs := map[string]bool{}
	var errs []error
	defer func() { r.Status.recordBlocked(blockedWorkers) }()

	for i := range candidates {
		worker := &candidates[i]
		repository := normalizeRepository(worker.Repository)
		scope, ok := repositoryScope(repository)
		if !ok {
			errs = append(errs, fmt.Errorf("worker %s has invalid repository %q", worker.ID, worker.Repository))
			continue
		}
		attempt := worker.WorkflowRunAttempt
		attemptKey := ""
		storedRun := store.CIWorkflowRun{}
		if attempt > 0 {
			attemptKey = runIdentityKey(repository, worker.WorkflowRunID, attempt)
			storedRun = persistedRuns[attemptKey]
		}

		var matchedJob *githubrunner.WorkflowJob
		if storedRun.RunID == 0 || strings.TrimSpace(storedRun.HeadTreeSHA) == "" {
			key := runKey{repository: repository, runID: worker.WorkflowRunID}
			if reason := quarantinedRuns[key]; reason != "" {
				block(worker, key, reason)
				continue
			}
			if !checkedQuarantines[key] {
				quarantine, quarantineErr := metadataStore.GetCIWorkflowRunQuarantine(ctx, repository, worker.WorkflowRunID)
				if quarantineErr != nil && !errors.Is(quarantineErr, store.ErrNotFound) {
					// Fail closed: the quarantine state is unknown, so do not
					// mark the run checked and do not call GitHub for it.
					unsettledRuns[key] = true
					errs = append(errs, quarantineErr)
					continue
				}
				checkedQuarantines[key] = true
				if quarantineErr == nil && now.Before(quarantine.RetryAfter) {
					block(worker, key, quarantineReason(quarantine.Reason))
					recovery.park(repository, quarantine)
					continue
				}
			}
			latest, ok := latestRuns[key]
			if !ok {
				latest, err = r.GitHub.GetWorkflowRun(ctx, scope, worker.WorkflowRunID)
				if err != nil {
					reason, quarantineErr := r.quarantineWorkflowRun(ctx, metadataStore, repository, worker.WorkflowRunID, err, now)
					if quarantineErr != nil {
						unsettledRuns[key] = true
						errs = append(errs, quarantineErr)
						continue
					}
					if reason != "" {
						block(worker, key, reason)
						recovery.quarantined(repository, reason)
						continue
					}
					unsettledRuns[key] = true
					errs = append(errs, fmt.Errorf("%s run %d: %w", repository, worker.WorkflowRunID, err))
					continue
				}
				recovery.readable[repository] = true
				recoveredRuns[key] = true
				latestRuns[key] = latest
			}
			if attempt <= 0 {
				attempt, matchedJob, err = r.findWorkerAttempt(ctx, scope, *worker, latest, jobsByAttempt)
				if err != nil {
					reason, quarantineErr := r.quarantineWorkflowRun(ctx, metadataStore, repository, worker.WorkflowRunID, err, now)
					if quarantineErr != nil {
						unsettledRuns[key] = true
						errs = append(errs, quarantineErr)
						continue
					}
					if reason != "" {
						block(worker, key, reason)
						recovery.quarantined(repository, reason)
						continue
					}
					unsettledRuns[key] = true
					errs = append(errs, fmt.Errorf("%s worker %s attempt: %w", repository, worker.ID, err))
					continue
				}
			}
			if attempt <= 0 {
				continue
			}
			attemptKey = runIdentityKey(repository, worker.WorkflowRunID, attempt)
			if cached := persistedRuns[attemptKey]; cached.RunID != 0 && strings.TrimSpace(cached.HeadTreeSHA) != "" {
				storedRun = cached
			} else {
				run := latest
				if latest.Attempt != attempt {
					run, err = r.GitHub.GetWorkflowRunAttempt(ctx, scope, worker.WorkflowRunID, attempt)
					if err != nil {
						reason, quarantineErr := r.quarantineWorkflowRun(ctx, metadataStore, repository, worker.WorkflowRunID, err, now)
						if quarantineErr != nil {
							unsettledRuns[key] = true
							errs = append(errs, quarantineErr)
							continue
						}
						if reason != "" {
							block(worker, key, reason)
							recovery.quarantined(repository, reason)
							continue
						}
						unsettledRuns[key] = true
						errs = append(errs, fmt.Errorf("%s run %d attempt %d: %w", repository, worker.WorkflowRunID, attempt, err))
						continue
					}
				}
				storedRun = store.CIWorkflowRun{
					Repository: repository, RunID: run.ID, Attempt: attempt, Name: run.Name, Path: run.Path,
					Event: run.Event, Status: run.Status, Conclusion: run.Conclusion, HeadBranch: run.HeadBranch,
					HeadSHA: run.HeadSHA, HeadTreeSHA: run.HeadTreeSHA, CreatedAt: run.CreatedAt, RunStartedAt: run.RunStartedAt,
					UpdatedAt: run.UpdatedAt, PullRequestNumbers: append([]int(nil), run.PullRequestNumbers...),
				}
				if storedRun.RunID == 0 {
					storedRun.RunID = worker.WorkflowRunID
				}
				if storedRun.Attempt == 0 {
					storedRun.Attempt = attempt
				}
				if err := metadataStore.UpsertCIWorkflowRun(ctx, storedRun); err != nil {
					errs = append(errs, err)
					continue
				}
				persistedRuns[attemptKey] = storedRun
			}
		}
		attemptRuns[attemptKey] = storedRun

		if err := r.persistWorkerAttempt(ctx, worker, attempt, matchedJob); err != nil {
			errs = append(errs, err)
			continue
		}

		errs = append(errs, r.loadPullRequests(ctx, metadataStore, scope, repository, storedRun.PullRequestNumbers, prs, failedPRs)...)
	}

	// A run that was read successfully and not denied again by any later
	// read in this pass is no longer quarantined. Clearing after the loop
	// keeps the failure count whenever any worker of the run was denied, or
	// when a read for the run could not be completed this pass.
	for key := range recoveredRuns {
		if quarantinedRuns[key] != "" || unsettledRuns[key] {
			continue
		}
		if err := metadataStore.DeleteCIWorkflowRunQuarantine(ctx, key.repository, key.runID); err != nil {
			errs = append(errs, err)
		}
	}

	findingsErr := r.reconcileWorkflowFindings(ctx, candidates, attemptRuns, prs, metadataStore, findingStore)
	if err := r.releasePermissionQuarantines(ctx, metadataStore, now, recovery, gate); err != nil {
		errs = append(errs, err)
	}
	// Reads skipped after a rate limit are not separate failures; the rate
	// limit error itself stays in errs so Run backs off.
	result, deferred := dropDeferred(errors.Join(errors.Join(errs...), findingsErr))
	// Report each upstream rate limit even when the read that hit it took a
	// path that does not return errors (for example a skipped finding), so
	// Run always sees it and backs off.
	for _, limit := range gate.rateLimitErrors() {
		if !errors.Is(result, errors.Unwrap(limit)) {
			result = errors.Join(result, limit)
		}
	}
	// Keep the original denial once per repository, even if a source read
	// was skipped by a detector that does not propagate its error.
	for _, denial := range gate.deniedFiles {
		result = errors.Join(result, denial)
	}
	if deferred > 0 {
		result = errors.Join(result, fmt.Errorf("%d GitHub metadata read(s) deferred to a later pass", deferred))
	}
	return result
}

func listCICandidates(ctx context.Context, source store.Store, cutoff, now time.Time) ([]core.Worker, error) {
	var candidates []core.Worker
	var err error
	if candidateReader, ok := source.(store.CIWorkerCandidateReader); ok {
		candidates, err = candidateReader.ListCIWorkerCandidates(ctx, cutoff, now)
	} else {
		// Keep compatibility with stores that do not offer a filtered snapshot.
		var workers []core.Worker
		workers, err = source.ListWorkers(ctx)
		if err == nil {
			candidates = make([]core.Worker, 0, len(workers))
			for _, worker := range workers {
				if strings.TrimSpace(worker.Repository) == "" || worker.WorkflowRunID <= 0 {
					continue
				}
				if worker.StartedAt.IsZero() {
					continue
				}
				terminalAt := worker.CompletedAt
				if terminalAt.IsZero() {
					terminalAt = worker.FailedAt
				}
				if terminalAt.IsZero() || !worker.StartedAt.Before(terminalAt) {
					continue
				}
				if !terminalAt.After(cutoff) || worker.StartedAt.After(now) {
					continue
				}
				candidates = append(candidates, worker)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	sortWorkersByCompletion(candidates)

	return candidates, nil
}

func listRecentWorkflowRuns(ctx context.Context, metadata store.CIMetadataStore, candidates []core.Worker, cutoff, now time.Time) (map[string]store.CIWorkflowRun, error) {
	persistedRuns := map[string]store.CIWorkflowRun{}
	repositories := map[string]struct{}{}
	for _, worker := range candidates {
		repository := normalizeRepository(worker.Repository)
		if repository != "" {
			repositories[repository] = struct{}{}
		}
	}
	for repository := range repositories {
		runs, listErr := metadata.ListCIWorkflowRuns(ctx, repository, cutoff, now)
		if listErr != nil {
			return nil, listErr
		}
		for _, run := range runs {
			persistedRuns[runIdentityKey(run.Repository, run.RunID, run.Attempt)] = run
		}
	}
	return persistedRuns, nil
}

// Reconcile findings after workflow metadata is available for the whole pass.
func (r *Reconciler) reconcileWorkflowFindings(ctx context.Context, candidates []core.Worker,
	attemptRuns map[string]store.CIWorkflowRun, prs map[string]store.CIPullRequest, metadataStore store.CIMetadataStore,
	findingStore store.CIFindingStore) error {
	certificateStore, certificatesOK := r.Store.(store.CIValidationCertificateStore)
	runByWorker := make(map[string]store.CIWorkflowRun, len(candidates))
	uniqueRuns := make(map[string]store.CIWorkflowRun)
	for _, worker := range candidates {
		if worker.WorkflowRunAttempt <= 0 {
			continue
		}
		repository := normalizeRepository(worker.Repository)
		key := fmt.Sprintf("%s:%d:%d", repository, worker.WorkflowRunID, worker.WorkflowRunAttempt)
		run, ok := attemptRuns[key]
		if !ok {
			continue
		}
		runByWorker[worker.ID] = run
		uniqueRuns[key] = run
	}

	var errs []error
	workflowFileCache := map[string]githubrunner.RepositoryFile{}
	var evidenceRoot *os.Root
	if r.EvidenceDir != "" {
		root, openErr := os.OpenRoot(r.EvidenceDir)
		if openErr != nil {
			errs = append(errs, fmt.Errorf("open CI optimizer evidence directory: %w", openErr))
		} else {
			evidenceRoot = root
			defer evidenceRoot.Close()
		}
	}
	workflowClassifications, workflowClassificationErrors := r.classifyWorkflowRuns(ctx, uniqueRuns, workflowFileCache, evidenceRoot)
	if err := r.persistWorkflowAnalysis(ctx, metadataStore, candidates, uniqueRuns, workflowFileCache); err != nil {
		errs = append(errs, err)
	}
	if err := persistOptimizerFindings(ctx, evidenceRoot, metadataStore, findingStore, candidates, uniqueRuns, workflowClassifications); err != nil {
		errs = append(errs, err)
	}
	for _, worker := range candidates {
		run, ok := runByWorker[worker.ID]
		if !ok {
			continue
		}
		job, ok := ciaudit.ExecutionFromWorker(worker)
		if !ok {
			continue
		}

		runKey := runIdentityKey(run.Repository, run.RunID, run.Attempt)
		classification, classified := workflowClassifications[runKey]
		if classificationErr := workflowClassificationErrors[runKey]; classificationErr != nil {
			errs = append(errs, r.workflowClassificationExclusionErrors(ctx, worker, classificationErr)...)
			continue
		}
		if !classified {
			if err := r.persistValidationExclusion(ctx, worker, validationExclusionWorkflowUnclassified); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if !classification.Classified() || !classification.OrdinaryValidation {
			reason := validationExclusionWorkflowUnclassified
			if classification.MutableSnapshotPublish {
				reason = validationExclusionMutableSnapshotPublication
			} else if classification.Purpose == workflowparser.PurposeDeployment {
				reason = validationExclusionSideEffectingWorkflow
			}
			if err := r.persistValidationExclusion(ctx, worker, reason); err != nil {
				errs = append(errs, fmt.Errorf("%s worker %s validation exclusion: %w", normalizeRepository(worker.Repository), worker.ID, err))
			}
			continue
		}

		if strings.EqualFold(run.Event, "pull_request") {
			for _, number := range run.PullRequestNumbers {
				pr := prs[fmt.Sprintf("%s#%d", normalizeRepository(worker.Repository), number)]
				if pr.MergedAt.IsZero() {
					continue
				}
				if finding, ok := ciaudit.PostMergeFinding(job, pr.MergedAt, true); ok {
					finding.Evidence = []string{
						fmt.Sprintf("workflow purpose %q was derived from pinned step/action evidence", classification.Purpose),
						strings.Join(classification.Evidence, "; "),
						fmt.Sprintf("pull request #%d merged at %s", number, pr.MergedAt.UTC().Format(time.RFC3339)),
						fmt.Sprintf("workflow run %d attempt %d continued after merge", run.RunID, run.Attempt),
					}
					if err := findingStore.UpsertCIFinding(ctx, normalizeRepository(worker.Repository), finding); err != nil {
						errs = append(errs, err)
					}
				}
			}
		}

		if supersededAt, newer, ok := supersedingRun(run, uniqueRuns, workflowClassifications, worker.CompletedAt); ok {
			if finding, ok := ciaudit.SupersededFinding(job, supersededAt, true); ok {
				finding.Evidence = []string{
					fmt.Sprintf("workflow purpose %q was derived from pinned step/action evidence", classification.Purpose),
					strings.Join(classification.Evidence, "; "),
					fmt.Sprintf("run %d (%s) was superseded by run %d (%s)", run.RunID, run.HeadSHA, newer.RunID, newer.HeadSHA),
					fmt.Sprintf("newer run was created at %s on branch %s", supersededAt.UTC().Format(time.RFC3339), run.HeadBranch),
				}
				if err := findingStore.UpsertCIFinding(ctx, normalizeRepository(worker.Repository), finding); err != nil {
					errs = append(errs, err)
				}
			}
		}

		if certificatesOK {
			if err := r.reconcileValidationIdentity(ctx, worker, run, certificateStore, findingStore, workflowFileCache); err != nil {
				errs = append(errs, fmt.Errorf("%s worker %s validation identity: %w", normalizeRepository(worker.Repository), worker.ID, err))
			}
		}
	}

	return errors.Join(errs...)
}

// classifyWorkflowRuns caches one conservative interpretation per workflow
// attempt. Transient source failures remain retryable rather than being
// certified as ordinary validation.
func (r *Reconciler) classifyWorkflowRuns(
	ctx context.Context, uniqueRuns map[string]store.CIWorkflowRun,
	workflowFileCache map[string]githubrunner.RepositoryFile, evidenceRoot *os.Root,
) (map[string]workflowparser.WorkflowClassification, map[string]error) {
	classifications := map[string]workflowparser.WorkflowClassification{}
	classificationErrors := map[string]error{}
	for key, run := range uniqueRuns {
		classification, classifyErr := r.classifyWorkflowRun(ctx, run, workflowFileCache, evidenceRoot)
		if classifyErr != nil {
			classificationErrors[key] = classifyErr
			continue
		}
		classifications[key] = classification
	}
	if len(r.unparsedWorkflows) > 0 {
		current := make(map[string]bool, len(uniqueRuns))
		for _, run := range uniqueRuns {
			current[workflowFileKey(run)] = true
		}
		maps.DeleteFunc(r.unparsedWorkflows, func(key string, _ error) bool { return !current[key] })
	}
	return classifications, classificationErrors
}

// Recheck previously unknown workflow purposes from an available local
// snapshot. This can recognize newly available composites without refetching
// already classified workflows from GitHub.
func (r *Reconciler) classifyWorkflowRun(ctx context.Context, run store.CIWorkflowRun,
	files map[string]githubrunner.RepositoryFile, evidenceRoot *os.Root) (workflowparser.WorkflowClassification, error) {
	snapshot, snapshotErr := localSnapshot(evidenceRoot, run)
	if snapshotErr == nil {
		defer snapshot.Close()
	}
	if cached := run.Classification; cached != nil && run.ClassificationVersion == ciaudit.AnalyzerVersion {
		if cached.Purpose == workflowparser.PurposeUnknown {
			if source, err := readEvidenceFile(snapshot, run.Path, 1<<20); err == nil {
				files[normalizeRepository(run.Repository)+":"+run.HeadSHA+":"+run.Path] = snapshotWorkflowFile(source)
				return workflowparser.ClassifyWorkflowWithLocalActions(source, snapshotActionReader(snapshot))
			}
		}
		return *cached, nil
	}
	if err := r.unparsedWorkflows[workflowFileKey(run)]; err != nil {
		return workflowparser.WorkflowClassification{}, err
	}
	file, err := r.workflowRepositoryFile(ctx, run.Repository, run, files)
	if err != nil {
		return workflowparser.WorkflowClassification{}, err
	}
	var local workflowparser.LocalActionReader
	if snapshotMatches(snapshot, run, file.Content) {
		local = snapshotActionReader(snapshot)
	}
	classification, err := r.classifyWithRepository(ctx, run, file.Content, files, local)
	if errors.Is(err, workflowparser.ErrUnclassifiable) {
		err = shortParseError(err)
		if r.unparsedWorkflows == nil {
			r.unparsedWorkflows = map[string]error{}
		}
		r.unparsedWorkflows[workflowFileKey(run)] = err
	}
	return classification, err
}

// maxParseErrorBytes bounds a remembered error, which can quote the workflow.
const maxParseErrorBytes = 512

// shortParseError keeps the start of the message, which exclusions go by, and
// the ErrUnclassifiable that it wraps.
func shortParseError(err error) error {
	text := err.Error()
	if len(text) <= maxParseErrorBytes {
		return err
	}
	const cut = "...: "
	kept := text[:maxParseErrorBytes-len(cut)-len(workflowparser.ErrUnclassifiable.Error())]
	return fmt.Errorf("%s"+cut+"%w", strings.ToValidUTF8(kept, ""), workflowparser.ErrUnclassifiable)
}

func workflowFileKey(run store.CIWorkflowRun) string {
	return normalizeRepository(run.Repository) + ":" + run.HeadSHA + ":" + run.Path
}

// workflowClassificationExclusionErrors retains the existing distinction
// between retryable GitHub failures and fail-closed parse/source exclusions.
func (r *Reconciler) workflowClassificationExclusionErrors(ctx context.Context, worker core.Worker, classificationErr error) []error {
	detail := fmt.Errorf("%s worker %s workflow classification: %w", normalizeRepository(worker.Repository), worker.ID, classificationErr)
	reason := ""
	var unsupported *validationIdentityUnsupportedError
	if errors.As(classificationErr, &unsupported) {
		reason = unsupported.reason
	} else if strings.Contains(strings.ToLower(classificationErr.Error()), "parse workflow") {
		reason = validationExclusionWorkflowParse
	} else {
		return []error{detail}
	}
	var errs []error
	if reason == validationExclusionWorkflowParse {
		errs = append(errs, detail)
	}
	if err := r.persistValidationExclusion(ctx, worker, reason); err != nil {
		errs = append(errs, err)
	}
	return errs
}

func quarantineReason(reason string) string {
	if reason = strings.TrimSpace(reason); reason != "" {
		return reason
	}
	return "unknown"
}

func (r *Reconciler) findWorkerAttempt(ctx context.Context, scope core.GitHubScope, worker core.Worker, latest githubrunner.WorkflowRunMetadata, cache map[string][]githubrunner.WorkflowJob) (int, *githubrunner.WorkflowJob, error) {
	if latest.Attempt <= 0 {
		return 0, nil, errors.New("GitHub returned a workflow run without a positive attempt")
	}
	jobID := worker.RESTJobID()
	wantedID, parseErr := strconv.ParseInt(jobID, 10, 64)
	runnerName := strings.TrimSpace(worker.RunnerName)
	var runnerAttempt int
	var runnerJob *githubrunner.WorkflowJob
	for attempt := 1; attempt <= latest.Attempt; attempt++ {
		key := fmt.Sprintf("%s/%s:%d:%d", scope.Owner, scope.Repository, worker.WorkflowRunID, attempt)
		jobs, ok := cache[key]
		if !ok {
			var err error
			jobs, err = r.GitHub.ListWorkflowJobsAttempt(ctx, scope, worker.WorkflowRunID, attempt)
			if err != nil {
				return 0, nil, err
			}
			cache[key] = jobs
		}
		for _, job := range jobs {
			if parseErr == nil && wantedID > 0 && job.ID == wantedID {
				if core.IsBrokerJobID(worker.JobID) && (runnerName == "" || job.RunnerName != runnerName || (worker.JobName != "" && job.Name != worker.JobName)) {
					return 0, nil, nil
				}
				return attempt, &job, nil
			}
			if jobID != "" || runnerName == "" || job.RunnerName != runnerName {
				continue
			}
			if runnerJob != nil {
				return 0, nil, nil
			}
			runnerAttempt, runnerJob = attempt, &job
		}
	}
	if runnerJob != nil {
		if core.IsBrokerJobID(worker.JobID) && (runnerJob.ID <= 0 || (worker.JobName != "" && worker.JobName != runnerJob.Name)) {
			return 0, nil, nil
		}
		return runnerAttempt, runnerJob, nil
	}
	if latest.Attempt == 1 {
		return 1, nil, nil
	}
	return 0, nil, nil
}

func supersedingRun(current store.CIWorkflowRun, runs map[string]store.CIWorkflowRun, classifications map[string]workflowparser.WorkflowClassification, completedAt time.Time) (time.Time, store.CIWorkflowRun, bool) {
	event := strings.ToLower(strings.TrimSpace(current.Event))
	if event != "push" && event != "pull_request" {
		return time.Time{}, store.CIWorkflowRun{}, false
	}
	if strings.TrimSpace(current.HeadBranch) == "" || strings.TrimSpace(current.Path) == "" || current.CreatedAt.IsZero() {
		return time.Time{}, store.CIWorkflowRun{}, false
	}
	var best store.CIWorkflowRun
	for _, candidate := range runs {
		if candidate.Repository != current.Repository || candidate.RunID == current.RunID {
			continue
		}
		if c := classifications[runIdentityKey(candidate.Repository, candidate.RunID, candidate.Attempt)]; !c.Classified() || !c.OrdinaryValidation {
			continue
		}
		if strings.TrimSpace(candidate.Path) != strings.TrimSpace(current.Path) ||
			!strings.EqualFold(candidate.Event, current.Event) ||
			candidate.HeadBranch != current.HeadBranch ||
			candidate.HeadSHA == "" || candidate.HeadSHA == current.HeadSHA ||
			!candidate.CreatedAt.After(current.CreatedAt) ||
			!candidate.CreatedAt.Before(completedAt) {
			continue
		}
		if event == "pull_request" && !samePullRequest(current.PullRequestNumbers, candidate.PullRequestNumbers) {
			continue
		}
		if best.RunID == 0 || candidate.CreatedAt.Before(best.CreatedAt) {
			best = candidate
		}
	}
	if best.RunID == 0 {
		return time.Time{}, store.CIWorkflowRun{}, false
	}
	return best.CreatedAt, best, true
}

func samePullRequest(a, b []int) bool {
	for _, x := range a {
		if x <= 0 {
			continue
		}
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func normalizeRepository(repository string) string {
	return strings.ToLower(strings.TrimSpace(repository))
}

func repositoryScope(repository string) (core.GitHubScope, bool) {
	owner, repo, ok := strings.Cut(normalizeRepository(repository), "/")
	if !ok || owner == "" || repo == "" || strings.Contains(repo, "/") {
		return core.GitHubScope{}, false
	}
	return core.GitHubScope{Kind: core.ScopeRepository, Owner: owner, Repository: repo}, true
}

func truncate(value string) string {
	if len(value) > 512 {
		return value[:512]
	}
	return value
}

func runIdentityKey(repository string, runID int64, attempt int) string {
	return fmt.Sprintf("%s:%d:%d", normalizeRepository(repository), runID, attempt)
}

func (r *Reconciler) persistWorkerAttempt(ctx context.Context, worker *core.Worker, attempt int, job *githubrunner.WorkflowJob) error {
	next := *worker
	if !applyWorkerAttempt(&next, attempt, job) {
		return nil
	}
	current, matched, err := r.updateWorkerMetadata(ctx, *worker, func(current *core.Worker) bool {
		return applyWorkerAttempt(current, attempt, job)
	})
	if !matched {
		// The attempt result does not belong to a current worker. Exclude
		// this snapshot from findings for the rest of the pass.
		worker.WorkflowRunAttempt = 0
		return err
	}
	*worker = current
	return nil
}

// applyWorkerAttempt copies the resolved attempt and matched job onto the
// worker and reports whether anything changed.
func applyWorkerAttempt(worker *core.Worker, attempt int, matchedJob *githubrunner.WorkflowJob) bool {
	changed := false
	if worker.WorkflowRunAttempt != attempt {
		worker.WorkflowRunAttempt = attempt
		changed = true
	}
	if matchedJob != nil {
		jobID := strconv.FormatInt(matchedJob.ID, 10)
		if core.IsBrokerJobID(worker.JobID) && worker.GitHubJobID == "" && matchedJob.ID > 0 {
			worker.GitHubJobID = jobID
			changed = true
		}
		if strings.TrimSpace(worker.JobID) == "" {
			worker.JobID = jobID
			changed = true
		}
		if strings.TrimSpace(worker.JobName) == "" && strings.TrimSpace(matchedJob.Name) != "" {
			worker.JobName = matchedJob.Name
			changed = true
		}
		if strings.TrimSpace(worker.JobResult) == "" && strings.TrimSpace(matchedJob.Conclusion) != "" {
			worker.JobResult = matchedJob.Conclusion
			changed = true
		}
		if worker.StartedAt.IsZero() && !matchedJob.StartedAt.IsZero() {
			worker.StartedAt = matchedJob.StartedAt
			changed = true
		}
		if worker.CompletedAt.IsZero() && !matchedJob.CompletedAt.IsZero() {
			worker.CompletedAt = matchedJob.CompletedAt
			changed = true
		}
		if worker.StartedAtEstimated {
			worker.SettleJobStart(matchedJob.StartedAt)
			changed = changed || !worker.StartedAtEstimated
		}
	}
	return changed
}

// loadPullRequests caches each pull request of a run, fetching it from GitHub
// when it is unknown or not yet merged. A failed fetch is not repeated in
// the same pass.
func (r *Reconciler) loadPullRequests(ctx context.Context, metadataStore store.CIMetadataStore, scope core.GitHubScope, repository string, numbers []int, prs map[string]store.CIPullRequest, failedPRs map[string]bool) []error {
	var errs []error
	for _, number := range numbers {
		if number <= 0 {
			continue
		}
		prKey := fmt.Sprintf("%s#%d", repository, number)
		if _, ok := prs[prKey]; ok || failedPRs[prKey] {
			continue
		}
		pr, getErr := metadataStore.GetCIPullRequest(ctx, repository, number)
		if getErr != nil && !errors.Is(getErr, store.ErrNotFound) {
			errs = append(errs, getErr)
			continue
		}
		if errors.Is(getErr, store.ErrNotFound) || pr.MergedAt.IsZero() {
			live, fetchErr := r.GitHub.GetPullRequest(ctx, scope, number)
			if fetchErr != nil {
				// One failed lookup per pass; other workers of the same
				// pull request must not repeat it.
				failedPRs[prKey] = true
				errs = append(errs, fmt.Errorf("%s PR #%d: %w", repository, number, fetchErr))
				continue
			}
			pr = store.CIPullRequest{
				Repository: repository, Number: live.Number, State: live.State, MergedAt: live.MergedAt,
				HeadRef: live.HeadRef, HeadSHA: live.HeadSHA, BaseRef: live.BaseRef,
			}
			if err := metadataStore.UpsertCIPullRequest(ctx, pr); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		prs[prKey] = pr
	}
	return errs
}
