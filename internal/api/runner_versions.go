package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	// runnerCheckInterval is the least time between two requests for the same
	// thing, also after a restart. After a failure RunnerHub asks again sooner,
	// but only runnerCheckRetries times until it has an answer.
	runnerCheckInterval = 24 * time.Hour
	runnerCheckRetry    = 55 * time.Minute // the next hourly tick
	runnerCheckRetries  = 3
	runnerCheckTick     = time.Hour
	runnerCheckTimeout  = 30 * time.Second
	// maxRunnerSchedules versions, asked in at most maxScheduleScopes scopes
	// each, bound the requests of one pass.
	maxRunnerSchedules = 10
	maxScheduleScopes  = 3

	causeRunnerRefused = "runner_version_refused"
	causeRunnerSupport = "runner_version_support"
)

// RunnerVersionWatch asks GitHub once a day which runner versions exist and how
// long it supports the ones in use. Failures are silent: the last answer stays.
type RunnerVersionWatch struct {
	Client      *http.Client                       // nil uses a default client
	ReleasesURL string                             // empty uses githubrunner.RunnerReleasesURL
	Schedules   githubrunner.RunnerScheduleBackend // nil leaves only estimates
	// EnterpriseServer turns the estimates off; see fleet.RunnerSupportWindow.
	EnterpriseServer bool
	// StatePath keeps the answers across restarts. Empty keeps them in memory.
	StatePath string

	mu    sync.Mutex
	known fleet.RunnerReleases
}

func (w *RunnerVersionWatch) snapshot() fleet.RunnerReleases {
	if w == nil {
		return fleet.RunnerReleases{}
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	known := w.known
	known.NoEstimates = w.EnterpriseServer
	return known
}

func (w *RunnerVersionWatch) load() {
	if w.StatePath == "" {
		return
	}
	raw, err := os.ReadFile(w.StatePath) // #nosec G304 -- a fixed name in the control plane's own data folder.
	var known fleet.RunnerReleases
	if err != nil || json.Unmarshal(raw, &known) != nil {
		return // Only a cache: ask GitHub again.
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.known = known
}

func (w *RunnerVersionWatch) save(known fleet.RunnerReleases) {
	w.mu.Lock()
	w.known = known
	w.mu.Unlock()
	if w.StatePath == "" {
		return
	}
	raw, err := json.Marshal(known)
	if err == nil {
		err = os.WriteFile(w.StatePath+".tmp", raw, 0o600)
	}
	if err == nil {
		err = os.Rename(w.StatePath+".tmp", w.StatePath)
	}
	if err != nil {
		log.Printf("runner version check: cannot save %s: %v", filepath.Base(w.StatePath), err)
	}
}

func runnerCheckDue(tried time.Time, failures int, now time.Time) bool {
	wait := runnerCheckInterval
	if failures > 0 && failures <= runnerCheckRetries {
		wait = runnerCheckRetry
	}
	return tried.IsZero() || now.Sub(tried) >= wait || tried.After(now)
}

// refresh asks GitHub for what is due. scopes maps each version in use to the
// GitHub scopes of its pools.
func (w *RunnerVersionWatch) refresh(ctx context.Context, scopes map[string][]core.GitHubScope, now time.Time) {
	known := w.snapshot()
	changed := false
	if runnerCheckDue(known.TriedAt, known.Failures, now) {
		known.TriedAt, changed = now, true
		known.Failures++
		if releases := w.fetchReleases(ctx); len(releases) > 0 {
			known.Releases, known.KnownAt, known.Failures = releases, now, 0
		}
	}
	schedules := map[string]fleet.RunnerSchedule{}
	asked := 0
	for _, version := range slices.Sorted(maps.Keys(scopes)) {
		schedule, seen := known.Schedules[version]
		if w.Schedules != nil && runnerCheckDue(schedule.TriedAt, schedule.Failures, now) && asked < maxRunnerSchedules {
			asked++
			schedule.TriedAt, seen = now, true
			schedule.Failures++
			if ends, ok := w.fetchSchedule(ctx, scopes[version], version); ok {
				schedule.EndsAt, schedule.KnownAt, schedule.Failures = ends, now, 0
			}
		}
		if seen {
			schedules[version] = schedule
		}
	}
	if ctx.Err() != nil {
		return // A shutdown is not an attempt.
	}
	if changed || asked > 0 || len(schedules) != len(known.Schedules) {
		known.Schedules = schedules
		w.save(known)
	}
}

func (w *RunnerVersionWatch) fetchReleases(ctx context.Context) []fleet.RunnerRelease {
	ctx, cancel := context.WithTimeout(ctx, runnerCheckTimeout)
	defer cancel()
	client, endpoint := w.Client, w.ReleasesURL
	if client == nil {
		client = &http.Client{Timeout: runnerCheckTimeout}
	}
	if endpoint == "" {
		endpoint = githubrunner.RunnerReleasesURL
	}
	releases, err := githubrunner.ListRunnerReleases(ctx, client, endpoint)
	if err != nil {
		return nil
	}
	var out []fleet.RunnerRelease
	for _, r := range releases {
		if version := fleet.ParseRunnerVersion(r.Version); version != "" {
			out = append(out, fleet.RunnerRelease{Version: version, PublishedAt: r.PublishedAt})
		}
	}
	return out
}

func (w *RunnerVersionWatch) fetchSchedule(ctx context.Context, scopes []core.GitHubScope, version string) (time.Time, bool) {
	for _, scope := range scopes[:min(len(scopes), maxScheduleScopes)] {
		request, cancel := context.WithTimeout(ctx, runnerCheckTimeout)
		ends, err := w.Schedules.RunnerEndOfLife(request, scope, version)
		cancel()
		if err == nil {
			return ends, true
		}
	}
	return time.Time{}, false
}

// RunRunnerVersionWatch returns at once if the watch is off.
func (s *Service) RunRunnerVersionWatch(ctx context.Context) {
	if s.RunnerVersionWatch == nil {
		return
	}
	s.RunnerVersionWatch.load()
	ticker := time.NewTicker(runnerCheckTick)
	defer ticker.Stop()
	for {
		if err := s.checkRunnerVersions(ctx, time.Now().UTC()); err != nil && ctx.Err() == nil {
			log.Printf("runner version check: %v", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// listRunnerWorkers returns the workers of listPoolHistory for the last 24
// hours, and the latest one of every host that supplies its own runner. A busy
// host would otherwise push a quiet one out of the pool's latest workers.
func (s *Service) listRunnerWorkers(ctx context.Context, pools []core.RunnerPool) ([]core.Worker, error) {
	workers, err := s.listPoolHistory(ctx, pools, 24*time.Hour)
	history, ok := s.Store.(store.PoolHistoryReader)
	if err != nil || !ok {
		return workers, err
	}
	seen := make(map[string]struct{}, len(workers))
	for i := range workers {
		seen[workers[i].ID] = struct{}{}
	}
	for _, pool := range pools {
		if core.RunnerImage(pool.Isolation, "image") != "" {
			continue
		}
		latest, err := history.ListLatestHostRunners(ctx, pool.ID)
		if err != nil {
			return nil, err
		}
		for _, worker := range latest {
			if _, dup := seen[worker.ID]; !dup {
				workers = append(workers, worker)
			}
		}
	}
	return workers, nil
}

func (s *Service) checkRunnerVersions(ctx context.Context, now time.Time) error {
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return err
	}
	workers, err := s.listRunnerWorkers(ctx, pools)
	if err != nil {
		return err
	}
	hosts, err := s.Store.ListHosts(ctx)
	if err != nil {
		return err
	}
	byID := make(map[string]core.RunnerPool, len(pools))
	for _, p := range pools {
		byID[p.ID] = p
	}
	scopes := map[string][]core.GitHubScope{}
	for _, v := range fleet.RunnerVersions(pools, hosts, workers, fleet.RunnerReleases{}, now) {
		if v.Version == "" {
			continue
		}
		for _, id := range v.PoolIDs {
			if scope := byID[id].Scope; !slices.Contains(scopes[v.Version], scope) {
				scopes[v.Version] = append(scopes[v.Version], scope)
			}
		}
	}
	s.RunnerVersionWatch.refresh(ctx, scopes, now)
	return nil
}

// runnerRefusals finds the images whose runner GitHub refuses, for admission.
func (s *Service) runnerRefusals(ctx context.Context, now time.Time) (map[string]core.RunnerRefusal, error) {
	workers, err := s.listWorkersForWindow(ctx, now.Add(-core.RunnerRefusalWindow))
	if err != nil {
		return nil, err
	}
	return core.RunnerRefusals(workers, now), nil
}

// requireAcceptedRunner refuses a worker whose runner GitHub would refuse. Call
// it with workerScheduleMu held, so that only one worker tests an image.
func (s *Service) requireAcceptedRunner(ctx context.Context, pool core.RunnerPool, now time.Time) error {
	refusals, err := s.runnerRefusals(ctx, now)
	if err != nil {
		return err
	}
	if refusal, ok := fleet.PoolRunnerRefusal(refusals, pool); ok {
		if reason := refusal.Blocked(now); reason != "" {
			return errors.New(reason)
		}
	}
	return nil
}

// applyRunnerRefusal keeps the warm reserve's target, so the listener does not
// retire the idle runner that is testing the image.
func applyRunnerRefusal(pool core.RunnerPool, refusals map[string]core.RunnerRefusal, health *fleet.Health, warm *poolWarmStatus, now time.Time) {
	refusal, ok := fleet.PoolRunnerRefusal(refusals, pool)
	if !ok {
		return
	}
	health.ApplyRunnerRefusal(refusal, now)
	if reason := refusal.Blocked(now); warm != nil && reason != "" {
		warm.WarmSlots = 0
		if warm.Adaptive != nil {
			warm.Adaptive.Reason = "No new warm runner starts. " + reason
		}
	}
}

type runnerVersionsView struct {
	// CheckEnabled is false if RUNNERHUB_RUNNER_VERSION_CHECK turned it off.
	CheckEnabled bool `json:"checkEnabled"`
	// CheckedAt is when GitHub last answered with its releases.
	CheckedAt time.Time             `json:"checkedAt,omitzero"`
	Pools     []fleet.RunnerVersion `json:"pools"`
}

func (s *Service) runnerVersions(ctx context.Context, pools []core.RunnerPool, hosts []core.Host, now time.Time) (runnerVersionsView, error) {
	workers, err := s.listRunnerWorkers(ctx, pools)
	if err != nil {
		return runnerVersionsView{}, err
	}
	known := s.RunnerVersionWatch.snapshot()
	return runnerVersionsView{
		CheckEnabled: s.RunnerVersionWatch != nil, CheckedAt: known.KnownAt,
		Pools: fleet.RunnerVersions(pools, hosts, workers, known, now),
	}, nil
}

// runnerVersionAlerts reports each runner that GitHub refuses or soon will.
func runnerVersionAlerts(pools []core.RunnerPool, hosts []core.Host, workers []core.Worker, known fleet.RunnerReleases, now time.Time) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	for _, v := range fleet.RunnerVersions(pools, hosts, workers, known, now) {
		if alert, ok := runnerVersionAlert(v); ok {
			out = append(out, alert)
		}
	}
	return out
}

// withoutRefusals hides the failures of refused workers from the general
// alerts. They have an alert of their own, which ends when the image changes.
func withoutRefusals(workers []core.Worker) []core.Worker {
	workers = slices.Clone(workers)
	for i := range workers {
		if w := &workers[i]; w.RefusedRunnerVersion != "" {
			w.FailureReason, w.FailedAt = "", time.Time{}
		}
	}
	return workers
}

func runnerAlertEntity(v fleet.RunnerVersion) string {
	sum := sha256.Sum256([]byte(v.Source))
	return hex.EncodeToString(sum[:8])
}

func runnerVersionAlert(v fleet.RunnerVersion) (fleetAlertCandidate, bool) {
	id := runnerAlertEntity(v)
	alert := fleetAlertCandidate{
		// One ID for the warning and the outage, so the incident escalates.
		ID: "runner-version:" + id, Href: "/diagnostics.html", Severity: "critical", Cause: causeRunnerSupport,
		Type: "runner_image", EntityID: id, Sustained: true,
	}
	for i, pool := range v.PoolIDs {
		alert.Pools = append(alert.Pools, store.FleetAlertPool{ID: pool, Name: v.Pools[i]})
	}
	version, where := v.Version, "these pools"
	if v.Host != "" {
		version, where = version+" on host "+v.Host, "host "+v.Host
	}
	ends := v.SupportEndsAt.UTC().Format("2 January 2006")
	switch v.Status {
	case fleet.RunnerSupportRefused:
		alert.Cause = causeRunnerRefused
		alert.Title = "GitHub refuses runner version " + version
		alert.Detail = fmt.Sprintf("This version is too old, so workers of %s exit before they take a job. After repeated refusals RunnerHub creates only one test worker every %d minutes there. Jobs stay queued on GitHub until a runner that it accepts is free.",
			where, int(core.RunnerRefusalRetry/time.Minute))
	case fleet.RunnerSupportEnded:
		alert.Title = "GitHub support for runner version " + version + " has ended"
		alert.Detail = "Support ended on " + ends + ". GitHub gives no jobs to runners of this version."
	case fleet.RunnerSupportEnding:
		alert.Severity = "warning"
		alert.Title = "GitHub support for runner version " + version + " ends soon"
		alert.Detail = "Support ends on " + ends + ". After that, GitHub gives no jobs to runners of this version."
		if v.SupportEndsEstimated {
			// Only GitHub's own date or a refusal is certain enough to be critical.
			alert.Title = "GitHub support for runner version " + version + " may end soon"
			alert.Detail = "GitHub gave RunnerHub no end date. Release dates suggest " + ends + " or up to a few weeks later. After that, GitHub gives no jobs to runners of this version."
		}
	default:
		return fleetAlertCandidate{}, false
	}
	alert.Detail += " " + runnerUpdateAdvice(v)
	return alert, true
}

func runnerUpdateAdvice(v fleet.RunnerVersion) string {
	target := "the latest runner version"
	if v.LatestVersion != "" && fleet.CompareRunnerVersions(v.LatestVersion, v.Version) > 0 {
		target = "runner version " + v.LatestVersion
	}
	advice := ""
	switch {
	case v.Host != "":
		return "What to do: install " + target + " where host " + v.Host + " gets its runner: the runner folder, the VM template or the microVM root filesystem."
	case v.Image == "":
		return "What to do: install " + target + " where these hosts get their runner: the runner folder, the VM template or the microVM root filesystem."
	case v.Image == images.DefaultRunnerImage || strings.HasPrefix(v.Image, "ghcr.io/actions/actions-runner:"):
		advice = "What to do: upgrade RunnerHub (control plane and agents) if these pools use its built-in runner image. Otherwise choose an image with " + target
	default:
		advice = "What to do: rebuild the image with " + target
	}
	return advice + ", allow it in RUNNERHUB_ALLOWED_IMAGES and RUNNERHUB_RUNNER_IMAGE, and set it on the pools. See \"Updating the runner image\" in docs/SELF_HOSTING.md. Image: " + v.Image
}
