package deployer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/publicerr"
)

var autoRepositoryPattern = regexp.MustCompile("^[A-Za-z0-9_.-]{1,100}/[A-Za-z0-9_.-]{1,100}$")

// AutoPublishRule is a server-side, opt-in mapping between a GitHub publisher
// and a TrueNAS app. lastRunID/lastAttempt are durable processing cursors:
// enabling the switch starts with the current latest run as baseline, rather
// than unexpectedly re-deploying an old release.
type AutoPublishRule struct {
	App             string `json:"app"`
	Repository      string `json:"repository"`
	Workflow        string `json:"workflow"`
	Image           string `json:"image"`
	Branch          string `json:"branch"`
	LastRunID       int64  `json:"lastRunId"`
	LastAttempt     int    `json:"lastAttempt"`
	LastImageDigest string `json:"lastImageDigest,omitempty"`
	LastResult      string `json:"lastResult,omitempty"`
	LastDetail      string `json:"lastDetail,omitempty"`
	// Waiting says why the latest poll could not act yet. LastResult keeps the
	// outcome of the last handled run.
	Waiting   string    `json:"waiting,omitempty"`
	UpdatedAt time.Time `json:"updatedAt,omitempty"`
}

type autoRulesFile struct {
	Rules []AutoPublishRule `json:"rules"`
}

func validateAutoRule(rule AutoPublishRule) error {
	if !appNamePattern.MatchString(rule.App) || len(rule.App) > 40 {
		return errors.New("invalid auto-deployment app")
	}
	if !autoRepositoryPattern.MatchString(rule.Repository) || strings.Contains(rule.Repository, "..") {
		return errors.New("repository must be owner/name")
	}
	if err := githubrunner.ValidatePublicationWorkflow(rule.Workflow); err != nil {
		return err
	}
	if rule.Branch != "main" {
		return errors.New("auto redeploy currently requires a main-branch publishing workflow")
	}
	if !ImageMatchesPublicationRepository(rule.Image, rule.Repository) {
		return errors.New("automatic publishing requires an app image matching ghcr.io/<publishing-repository>:latest")
	}
	if rule.LastImageDigest != "" && !ValidImageDigest(rule.LastImageDigest) {
		return errors.New("invalid saved GHCR image digest")
	}
	if rule.LastRunID < 0 || rule.LastAttempt < 0 {
		return errors.New("invalid publication cursor")
	}
	return nil
}

// The publishing run is only eligible to trigger a redeploy of the matching
// GHCR image. An unrelated repository cannot publish an update to another app.
func ImageMatchesPublicationRepository(image, repository string) bool {
	expected := "ghcr.io/" + strings.ToLower(strings.TrimSpace(repository)) + ":latest"
	return strings.EqualFold(strings.TrimSpace(image), expected)
}

func (m *BootstrapManager) autoRulesPath() string {
	root := strings.TrimSpace(m.Root)
	if root == "" {
		root = defaultBootstrapRoot
	}
	return filepath.Join(root, "config", "automatic-publishing.json")
}

func (m *BootstrapManager) readAutoRulesLocked() (autoRulesFile, error) {
	var file autoRulesFile
	data, err := os.ReadFile(m.autoRulesPath())
	if errors.Is(err, os.ErrNotExist) {
		return file, nil
	}
	if err != nil {
		return file, err
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return file, fmt.Errorf("parse automatic publishing settings: %w", err)
	}
	seen := map[string]bool{}
	for i, rule := range file.Rules {
		file.Rules[i].LastDetail = publicPublicationDetail(rule)
		if err := validateAutoRule(rule); err != nil {
			return autoRulesFile{}, fmt.Errorf("invalid saved auto rule for %s: %w", rule.App, err)
		}
		if seen[rule.App] {
			return autoRulesFile{}, errors.New("duplicate auto-deployment app")
		}
		seen[rule.App] = true
	}
	return file, nil
}

const resumeAutoPublish = "; review TrueNAS and use Redeploy now to resume automatic publishing"

// publicPublicationDetail replaces the raw error that an older version saved
// with a failed or deferred redeploy. The result itself, and so any hold on
// newer releases, stays.
func publicPublicationDetail(rule AutoPublishRule) string {
	detail := rule.LastDetail
	switch {
	case detail == "":
	case rule.LastResult == "failed" && !isPublicManagedFailure(strings.TrimSuffix(detail, resumeAutoPublish)):
		return "the last automatic redeploy failed" + resumeAutoPublish
	case rule.LastResult == "deferred" && !isPublicManagedFailure(detail):
		return "the last automatic redeploy did not start; RunnerHub tries again at its next check"
	case publicerr.Reveals(detail):
		return "the saved detail is no longer shown; check the app in TrueNAS"
	}
	return detail
}

func (m *BootstrapManager) saveAutoRulesLocked(file autoRulesFile) error {
	sort.Slice(file.Rules, func(i, j int) bool { return file.Rules[i].App < file.Rules[j].App })
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return err
	}
	path := m.autoRulesPath()
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return err
	}
	return writePrivateFile(path, append(data, '\n'))
}

func (m *BootstrapManager) AutoPublishRules() ([]AutoPublishRule, error) {
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	return file.Rules, err
}

// ErrAutoPublishSettings marks a failure to read or save the automatic
// publishing settings file. The wrapped error can name server paths.
var ErrAutoPublishSettings = errors.New("automatic publishing settings could not be read or saved")

// SetAutoPublish stores the verified GitHub mapping. A newly enabled rule
// baselines the latest observed run even if it was successful, preventing a
// surprise redeployment of a historical image at the moment of opt-in.
func (m *BootstrapManager) SetAutoPublish(rule AutoPublishRule) error {
	if err := validateAutoRule(rule); err != nil {
		return err
	}
	if !strings.HasSuffix(strings.TrimSpace(rule.Image), ":latest") {
		return errors.New("automatic publishing requires the app image to use the exact :latest tag")
	}
	// Latest mode tracks publications by workflow-run cursor; no registry
	// baseline is needed (GHCR digests need a read token, see #407).
	rule.LastImageDigest = ""
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAutoPublishSettings, err)
	}
	rule.UpdatedAt = time.Now().UTC()
	rule.LastResult = "watching"
	rule.LastDetail = ""
	found := false
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App != rule.App {
			continue
		}
		found = true
		if sameAutoMapping(*saved, rule) {
			// Re-saving the same mapping must not rewind a cursor that a
			// poll advanced after this request read GitHub, or clear a
			// deployment hold: either could deploy the same run twice.
			// UpdatedAt is left alone: it dates a stranded claim's deadline.
			saved.LastImageDigest = ""
			break
		}
		if autoPublishHeld(saved.LastResult) {
			return errors.New("an automatic deployment for this app is unresolved; use Redeploy now to recover before changing its publishing settings")
		}
		*saved = rule
		break
	}
	if !found {
		if len(file.Rules) >= 50 {
			return errors.New("maximum automatic publisher rules reached")
		}
		file.Rules = append(file.Rules, rule)
	}
	if err := m.saveAutoRulesLocked(file); err != nil {
		return fmt.Errorf("%w: %w", ErrAutoPublishSettings, err)
	}
	return nil
}

func sameAutoMapping(a, b AutoPublishRule) bool {
	return a.Repository == b.Repository && a.Workflow == b.Workflow && a.Image == b.Image && a.Branch == b.Branch
}

// autoPublishHeld reports a state that blocks newer automatic deployments
// until an operator recovers with Redeploy now.
func autoPublishHeld(result string) bool {
	return result == "deploying" || result == "failed" || result == "recovery-required"
}

func (m *BootstrapManager) DisableAutoPublish(app string) error {
	if !appNamePattern.MatchString(app) {
		return errors.New("invalid app")
	}
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return fmt.Errorf("%w: %w", ErrAutoPublishSettings, err)
	}
	keep := file.Rules[:0]
	for _, rule := range file.Rules {
		if rule.App != app {
			keep = append(keep, rule)
		}
	}
	if len(keep) == len(file.Rules) {
		return nil
	}
	file.Rules = keep
	if err := m.saveAutoRulesLocked(file); err != nil {
		return fmt.Errorf("%w: %w", ErrAutoPublishSettings, err)
	}
	return nil
}

func publicationAfter(meta githubrunner.WorkflowRunMetadata, rule AutoPublishRule) bool {
	if meta.ID != rule.LastRunID {
		return meta.ID > rule.LastRunID
	}
	return meta.Attempt > rule.LastAttempt
}

// GitHub run.path commonly includes an @branch suffix. A reusable workflow
// or a run from another repository must not be mistaken for the chosen
// publisher. Compare both the complete path and the branch suffix.
func matchingPublicationPath(path string, rule AutoPublishRule) bool {
	expected := ".github/workflows/" + rule.Workflow
	if path == expected || path == expected+"@"+rule.Branch {
		return true
	}
	// GitHub can return a repo-qualified path for referenced workflows.
	return path == rule.Repository+"/"+expected+"@"+rule.Branch
}

// publicationProblem says why a completed run may not deploy, or returns ""
// for a verified publication.
func publicationProblem(meta githubrunner.WorkflowRunMetadata, rule AutoPublishRule) string {
	switch {
	case meta.ID <= 0 || meta.Attempt <= 0:
		return "has no run ID or attempt"
	case !strings.EqualFold(meta.Status, "completed"):
		return "has not completed"
	case !strings.EqualFold(meta.Conclusion, "success"):
		return fmt.Sprintf("ended with %q, not success", meta.Conclusion)
	case !strings.EqualFold(meta.HeadBranch, rule.Branch):
		return fmt.Sprintf("ran on branch %q, not %s", shortName(meta.HeadBranch), rule.Branch)
	case meta.Event != "push" && meta.Event != "workflow_dispatch":
		return fmt.Sprintf("was started by %q, not push or workflow_dispatch", meta.Event)
	case !matchingPublicationPath(meta.Path, rule):
		return fmt.Sprintf("belongs to %q, not %s in %s", shortName(meta.Path), shortName(rule.Workflow), shortName(rule.Repository))
	case !commitSHAPattern.MatchString(meta.HeadSHA):
		return "has no full commit SHA"
	}
	return ""
}

// claimPublication records the in-flight release before sending a deployment.
// The persisted "deploying" state is NOT a successful acknowledgement: an
// interrupted operation must be reviewed, never blindly replayed or skipped.
func (m *BootstrapManager) claimPublication(rule AutoPublishRule, meta githubrunner.WorkflowRunMetadata, result, detail string) (bool, error) {
	claimed, _, err := m.claimPublicationPrior(rule, meta, result, detail)
	return claimed, err
}

// publicationCursor is a rule's run cursor as it was just before a claim.
type publicationCursor struct {
	RunID   int64
	Attempt int
	Result  string
}

// claimPublicationPrior claims like claimPublication and also returns the
// cursor it replaced, read under autoMu, so a refused deploy can restore
// exactly that state.
func (m *BootstrapManager) claimPublicationPrior(rule AutoPublishRule, meta githubrunner.WorkflowRunMetadata, result, detail string) (bool, publicationCursor, error) {
	var prior publicationCursor
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return false, prior, err
	}
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App != rule.App {
			continue
		}
		if !sameAutoMapping(*saved, rule) || !publicationAfter(meta, *saved) || autoPublishHeld(saved.LastResult) {
			return false, prior, nil
		}
		prior = publicationCursor{RunID: saved.LastRunID, Attempt: saved.LastAttempt, Result: saved.LastResult}
		saved.LastRunID, saved.LastAttempt = meta.ID, meta.Attempt
		saved.LastResult = result
		saved.LastDetail = safeManagedDeploymentDetail(detail)
		saved.Waiting = ""
		saved.UpdatedAt = time.Now().UTC()
		return true, prior, m.saveAutoRulesLocked(file)
	}
	return false, prior, nil
}

func (m *BootstrapManager) publicationResult(rule AutoPublishRule, meta githubrunner.WorkflowRunMetadata, result string, cause error) error {
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return err
	}
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App != rule.App || saved.Repository != rule.Repository || saved.Workflow != rule.Workflow || saved.Image != rule.Image ||
			saved.Branch != rule.Branch || saved.LastRunID != meta.ID || saved.LastAttempt != meta.Attempt {
			continue
		}
		saved.LastResult = result
		if cause != nil {
			saved.LastDetail = safeDetail(cause)
		} else {
			saved.LastDetail = ""
		}
		saved.UpdatedAt = time.Now().UTC()
		return m.saveAutoRulesLocked(file)
	}
	return nil
}

// releaseUnstartedClaim restores prior, the cursor the claim replaced,
// provided that claim is still the current state, and records why the run
// was deferred.
func (m *BootstrapManager) releaseUnstartedClaim(rule AutoPublishRule, meta githubrunner.WorkflowRunMetadata, prior publicationCursor, cause error) error {
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return err
	}
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App != rule.App || !sameAutoMapping(*saved, rule) || saved.LastRunID != meta.ID ||
			saved.LastAttempt != meta.Attempt || saved.LastResult != "deploying" {
			continue
		}
		saved.LastRunID, saved.LastAttempt = prior.RunID, prior.Attempt
		saved.LastResult = "deferred"
		saved.LastDetail = safeDetail(cause)
		saved.UpdatedAt = time.Now().UTC()
		return m.saveAutoRulesLocked(file)
	}
	return nil
}

// noteAutoWaiting records why a poll could not act on rule yet; "" clears it.
// It never moves the cursor or UpdatedAt, which dates a claim's deadline.
func (m *BootstrapManager) noteAutoWaiting(rule AutoPublishRule, waiting string) error {
	waiting = safeManagedDeploymentDetail(waiting)
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return err
	}
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App == rule.App && sameAutoMapping(*saved, rule) && saved.Waiting != waiting {
			saved.Waiting = waiting
			return m.saveAutoRulesLocked(file)
		}
	}
	return nil
}

// publicationLookupDetail explains a failed publishing-run lookup. GitHub
// answers 404 both for a missing workflow and for a missing permission.
func publicationLookupDetail(err error, rule AutoPublishRule) string {
	if errors.Is(err, githubrunner.ErrNotFound) {
		return "Blocked: GitHub cannot find " + shortName(rule.Workflow) + " in " + shortName(rule.Repository) +
			"; check that it exists and that the GitHub App has Actions-read access. Checking again automatically."
	}
	return "Blocked: " + githubrunner.PublicFailure(err) + " Checking again automatically."
}

// shortName keeps both ends of a long name, so that it cannot push the advice
// after it past the detail limit.
func shortName(name string) string {
	const limit = 52
	if r := []rune(name); len(r) > limit {
		return string(r[:limit/2]) + "…" + string(r[len(r)-limit/2+1:])
	}
	return name
}

// An automatic redeployment may continue within TrueNAS after an HTTP
// disconnect. Do not replay it, or start a newer release, until an operator
// has reconciled the ambiguous result. The standalone deployer has a ten
// minute deadline, so allow a further five minutes before flagging a stale
// claim. This status survives control-plane restarts.
const autoPublishRecoveryDeadline = 15 * time.Minute

func (m *BootstrapManager) autoPublicationNeedsReview(rule AutoPublishRule, now time.Time) (bool, error) {
	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return false, err
	}
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App != rule.App {
			continue
		}
		// A replaced or disabled rule must never be changed by a stale poll.
		if saved.Repository != rule.Repository || saved.Workflow != rule.Workflow ||
			saved.Branch != rule.Branch || saved.Image != rule.Image {
			return true, nil
		}
		switch saved.LastResult {
		case "failed", "recovery-required":
			return true, nil
		case "deploying":
			if now.Sub(saved.UpdatedAt) < autoPublishRecoveryDeadline {
				return true, nil
			}
			saved.LastResult = "recovery-required"
			saved.LastDetail = "Automatic deployment outcome is unknown. Inspect TrueNAS deployment history, then use Redeploy now to recover; newer automatic releases are paused."
			saved.UpdatedAt = now
			return true, m.saveAutoRulesLocked(file)
		}
		return false, nil
	}
	return true, nil
}

// AutoPublishHold is a snapshot of an automatic-publishing recovery hold,
// taken before an operator's manual redeploy starts.
type AutoPublishHold struct {
	Rule AutoPublishRule
	OK   bool
}

// AutoPublishHoldFor returns the app's current failed or recovery-required
// hold, if any. Take it before starting a manual redeploy: only a hold that
// existed when the manual pull began may be cleared by it, since a pull that
// started earlier may predate a newer publication.
func (m *BootstrapManager) AutoPublishHoldFor(app string) (AutoPublishHold, error) {
	rules, err := m.AutoPublishRules()
	if err != nil {
		return AutoPublishHold{}, err
	}
	for _, rule := range rules {
		if rule.App == app && (rule.LastResult == "failed" || rule.LastResult == "recovery-required") {
			return AutoPublishHold{Rule: rule, OK: true}, nil
		}
	}
	return AutoPublishHold{}, nil
}

// MarkManualAutoPublishRecovery is called only after an authenticated manual
// TrueNAS redeploy succeeds. It clears hold, the snapshot taken before that
// redeploy began, once the app is confirmed running on its :latest image. A
// hold that appeared or changed during the manual pull is left in place.
func (m *BootstrapManager) MarkManualAutoPublishRecovery(ctx context.Context, app string, hold AutoPublishHold) error {
	if !hold.OK || hold.Rule.App != app {
		return nil
	}
	rule := hold.Rule
	apps, err := m.ManagedApps(ctx)
	if err != nil {
		return fmt.Errorf("verify TrueNAS app after manual recovery: %w", err)
	}
	tracking := false
	for _, candidate := range apps {
		if candidate.Name != app {
			continue
		}
		if !candidate.Enabled || candidate.Protected || !candidate.CustomApp || candidate.State != "RUNNING" {
			return errors.New("manual recovery did not confirm a running, enabled custom TrueNAS app")
		}
		for _, installed := range candidate.Images {
			if SameLatestImage(installed, rule.Image) {
				tracking = true
			}
		}
	}
	if !tracking {
		return errors.New("manual recovery cannot confirm the app runs " + rule.Image)
	}

	m.autoMu.Lock()
	defer m.autoMu.Unlock()
	file, err := m.readAutoRulesLocked()
	if err != nil {
		return err
	}
	for i := range file.Rules {
		saved := &file.Rules[i]
		if saved.App != app {
			continue
		}
		if !sameAutoMapping(*saved, rule) || saved.LastRunID != rule.LastRunID ||
			saved.LastAttempt != rule.LastAttempt || saved.LastResult != rule.LastResult {
			return errors.New("automatic publishing hold changed during manual recovery; review it and use Redeploy now again")
		}
		saved.LastResult = "recovered-manually"
		saved.LastDetail = ""
		saved.UpdatedAt = time.Now().UTC()
		return m.saveAutoRulesLocked(file)
	}
	return errors.New("automatic publishing rule disappeared during manual recovery")
}

// AutoPublishOnce polls only explicitly configured publishing workflows.
// The GitHub App must have Actions-read access for each repository. No
// repository-supplied webhook or untrusted workflow payload can trigger it.
func (m *BootstrapManager) AutoPublishOnce(ctx context.Context, github githubrunner.PublicationRunsBackend) error {
	if github == nil {
		return nil
	}
	rules, err := m.AutoPublishRules()
	if err != nil || len(rules) == 0 {
		return err
	}
	apps, err := m.ManagedApps(ctx)
	if err != nil {
		return err
	}
	enabled := map[string]bool{}
	running := map[string]bool{}
	states := map[string]string{}
	imagesByApp := map[string][]string{}
	for _, app := range apps {
		enabled[app.Name] = app.Enabled && !app.Protected && app.CustomApp
		running[app.Name] = app.State == "RUNNING" && len(app.Images) > 0
		states[app.Name] = app.State
		imagesByApp[app.Name] = app.Images
	}
	var errs []error
	wait := func(rule AutoPublishRule, reason string) {
		if err := m.noteAutoWaiting(rule, reason); err != nil {
			errs = append(errs, fmt.Errorf("record %s automatic publishing status: %w", rule.App, err))
		}
	}
	for _, rule := range rules {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !enabled[rule.App] {
			wait(rule, "Blocked: the app is not an enabled, unprotected custom Compose app in TrueNAS.")
			continue
		}
		// Never skip a crashed or failed release by processing a later run.
		// A successful manual redeploy is the explicit recovery action.
		needsReview, reviewErr := m.autoPublicationNeedsReview(rule, time.Now().UTC())
		if reviewErr != nil {
			errs = append(errs, fmt.Errorf("reconcile %s automatic publication: %w", rule.App, reviewErr))
			continue
		}
		if needsReview {
			wait(rule, "")
			continue
		}
		parts := strings.SplitN(rule.Repository, "/", 2)
		scope := core.GitHubScope{Kind: core.ScopeRepository, Owner: parts[0], Repository: parts[1]}
		meta, found, lookupErr := github.LatestPublicationRun(ctx, scope, rule.Workflow, rule.Branch)
		if ctx.Err() != nil {
			// Shutting down says nothing about GitHub; keep the saved status.
			return errors.Join(append(errs, ctx.Err())...)
		}
		if lookupErr != nil {
			wait(rule, publicationLookupDetail(lookupErr, rule))
			errs = append(errs, fmt.Errorf("check %s publication: %w", rule.App, lookupErr))
			continue
		}
		if !found || meta.ID <= 0 || meta.Attempt <= 0 || !publicationAfter(meta, rule) {
			wait(rule, "")
			continue
		}
		if !strings.EqualFold(meta.Status, "completed") {
			wait(rule, fmt.Sprintf("Publishing run %d has not finished.", meta.ID))
			continue
		}
		// A run that can never deploy is recorded even while the app is stopped.
		if problem := publicationProblem(meta, rule); problem != "" {
			detail := fmt.Sprintf("Run %d %s. Nothing was redeployed.", meta.ID, problem)
			if _, claimErr := m.claimPublication(rule, meta, "skipped-unverified", detail); claimErr != nil {
				errs = append(errs, fmt.Errorf("skip unverified %s publication: %w", rule.App, claimErr))
			}
			continue
		}
		// TrueNAS reports images only for running workloads. A stopped or
		// starting app is deferred without consuming the publication.
		if !running[rule.App] {
			wait(rule, fmt.Sprintf("Publishing run %d succeeded, but the app is %s in TrueNAS. It redeploys once the app is running and reports its images.", meta.ID, states[rule.App]))
			continue
		}
		// Latest mode: the app must run the moving :latest tag itself, so a
		// TrueNAS pull+redeploy picks up the publication.
		imagePresent := false
		for _, image := range imagesByApp[rule.App] {
			if SameLatestImage(image, rule.Image) {
				imagePresent = true
				break
			}
		}
		if !imagePresent {
			detail := fmt.Sprintf("Run %d published %s, but the app does not run that image. Set it in the app's Compose file, then use Redeploy now.", meta.ID, shortName(rule.Image))
			_, claimErr := m.claimPublication(rule, meta, "skipped-image-mismatch", detail)
			if claimErr != nil {
				errs = append(errs, fmt.Errorf("record %s image mismatch: %w", rule.App, claimErr))
			}
			continue
		}
		claimed, prior, claimErr := m.claimPublicationPrior(rule, meta, "deploying", "")
		if claimErr != nil {
			errs = append(errs, fmt.Errorf("claim %s publication: %w", rule.App, claimErr))
			continue
		}
		if !claimed {
			continue
		}
		// TrueNAS pulls :latest and recreates the app (app.pull_images with
		// redeploy), which needs only APPS_WRITE. The deployer rechecks the
		// app and image under its per-app lock before pulling. The publishing workflow
		// moves :latest only from main, so this is the publication or a newer
		// one. Registry digest verification needs a GHCR read token (#407).
		err := m.RedeployManagedAppLatest(ctx, rule, meta)
		if errors.Is(err, ErrAutoRedeployNotStarted) {
			// TrueNAS never received a pull: hand the run back so a later
			// poll retries it instead of holding newer releases.
			if releaseErr := m.releaseUnstartedClaim(rule, meta, prior, errors.New(PublicManagedFailure(err))); releaseErr != nil {
				errs = append(errs, fmt.Errorf("release %s unstarted publication: %w", rule.App, releaseErr))
			}
			errs = append(errs, fmt.Errorf("auto-redeploy %s deferred: %w", rule.App, err))
			continue
		}
		if err != nil {
			// Do not silently lose the release after a failed deployment.
			// The durable failed state blocks future automatic runs until a
			// confirmed manual redeploy resolves the ambiguity.
			if recordErr := m.publicationResult(rule, meta, "failed", errors.New(PublicManagedFailure(err)+resumeAutoPublish)); recordErr != nil {
				errs = append(errs, fmt.Errorf("record %s failure: %w", rule.App, recordErr))
			}
			errs = append(errs, fmt.Errorf("auto-redeploy %s: %w", rule.App, err))
			continue
		}
		if err := m.publicationResult(rule, meta, "deployed", nil); err != nil {
			errs = append(errs, fmt.Errorf("record %s auto-redeploy: %w", rule.App, err))
		}
	}
	return errors.Join(errs...)
}
