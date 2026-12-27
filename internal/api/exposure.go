package api

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

// exposureNamesShown bounds the busy runners named in an incident.
const exposureNamesShown = 5

// detectExposedPools reports pools whose runners GitHub makes available to more
// than the pool allows. GitHub said so, which needs no further observation. The
// reconciler removes the idle runners, at once or after a wait; the incident
// lasts until GitHub reports that nothing more than the pool is allowed. Public
// access is an incident of its own, so that what was said or acknowledged about
// a smaller mismatch does not hide it. It covers the mismatch too.
func detectExposedPools(pools []core.RunnerPool, workers []core.Worker, exposures map[string]githubrunner.PoolExposure) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	for _, pool := range pools {
		exposure, name := exposures[pool.ID], firstNonBlank(pool.Name, pool.ID)
		alert := fleetAlertCandidate{Href: "/diagnostics.html", Severity: "critical", Cause: "runners_exposed", Type: "pool", EntityID: pool.ID, Repo: fleetPoolRepository(pool), Sustained: true}
		switch {
		case len(exposure.Public) > 0:
			alert.ID, alert.Title = "exposed:"+pool.ID, "Runners of pool "+name+" are open to untrusted code"
			alert.Sources = exposure.PublicSources
		case len(exposure.Wider) > 0:
			alert.ID, alert.Title = "wider:"+pool.ID, "GitHub allows more than pool "+name
			if !exposure.Removing() {
				alert.Severity = "warning"
			}
		}
		if alert.ID != "" {
			alert.Detail = exposureDetail(pool, workers, exposure)
			out = append(out, alert)
		}
		if len(exposure.Missing) > 0 {
			out = append(out, fleetAlertCandidate{
				ID: "unseen:" + pool.ID, Title: "Pool " + name + " lists a repository that RunnerHub cannot see",
				Detail: "The GitHub App has no access to " + truncate(strings.Join(exposure.Missing, ", ")) + ", which may be deleted, renamed or public. New runners are refused, and RunnerHub cannot tell who can use the idle ones. Remove the repository from pool " + name + ", correct its name, or give the GitHub App access to it.",
				Href:   "/diagnostics.html", Severity: "warning", Cause: "pool_repository_not_found", Type: "pool", EntityID: pool.ID,
			})
		}
	}
	return out
}

// addAlertSources records what an incident is about. The operator acknowledged
// only the sources known by then, so a further one is announced again. An
// incident from an older version has none recorded, which says nothing.
func addAlertSources(alert *store.FleetAlert, sources []string) {
	known := alert.Sources
	for _, source := range sources {
		if !slices.Contains(alert.Sources, source) {
			alert.Sources = append(slices.Clip(alert.Sources), source)
		}
	}
	if len(known) > 0 && len(alert.Sources) > len(known) && !alert.AcknowledgedAt.IsZero() {
		alert.AcknowledgedAt, alert.AcknowledgedSeverity = time.Time{}, ""
	}
}

func exposureDetail(pool core.RunnerPool, workers []core.Worker, exposure githubrunner.PoolExposure) string {
	reasons := slices.Concat(exposure.Public, slices.Sorted(maps.Keys(exposure.Wider)))
	detail := "GitHub reports: " + truncate(strings.Join(reasons, "; ")) + ". New runners are refused"
	if len(exposure.Public) == 0 {
		detail += " until the two match: update the pool in RunnerHub, or correct the runner group on GitHub"
	}
	if !exposure.Removing() {
		return detail + ". Idle runners are removed if this lasts 15 minutes."
	}
	detail += ". Idle runners are removed from GitHub and stopped."
	var busy []string
	idle := 0
	for _, w := range workers {
		if w.PoolID != pool.ID || !w.NeedsGitHubDeregistration() || !w.HostLostAt.IsZero() {
			continue
		}
		switch w.State {
		case core.WorkerBusy:
			busy = append(busy, w.RunnerName)
		case core.WorkerProvisioning, core.WorkerStarting, core.WorkerRegistering, core.WorkerReady:
			idle++
		}
	}
	if idle > 0 {
		detail += fmt.Sprintf(" Idle runners still to remove: %d.", idle)
	}
	if len(busy) > 0 {
		slices.Sort(busy)
		names := strings.Join(busy[:min(len(busy), exposureNamesShown)], ", ")
		if more := len(busy) - exposureNamesShown; more > 0 {
			names += fmt.Sprintf(" and %d more", more)
		}
		detail += fmt.Sprintf(" Runners with a job, left running (%d): %s. Cancel their workflow runs on GitHub if you do not trust them.", len(busy), names)
	}
	return detail
}

// exposureSignalUnknown keeps an incident open until GitHub has given a clear
// answer, for example after a restart.
func exposureSignalUnknown(previous store.FleetAlert, pools []core.RunnerPool, exposures map[string]githubrunner.PoolExposure) bool {
	if previous.Cause != "runners_exposed" && previous.Cause != "pool_repository_not_found" {
		return false
	}
	return !exposures[previous.AffectedID].Answered && slices.ContainsFunc(pools, func(p core.RunnerPool) bool { return p.ID == previous.AffectedID })
}

// poolForkWorkflows lists a connected pool's repositories that run workflows
// from fork pull requests, and those for which GitHub did not say.
func (s *Service) poolForkWorkflows(p core.RunnerPool) map[githubrunner.ForkWorkflows][]string {
	if s.Exposure == nil || p.ScaleSetDisabled || p.GitHubInstallationID <= 0 || p.EffectiveTrust() != core.TrustTrusted {
		return nil
	}
	out := map[githubrunner.ForkWorkflows][]string{}
	for _, repository := range p.ServedRepositories() {
		if setting := s.Exposure.ForkWorkflows(repository); setting != githubrunner.ForkWorkflowsBlocked {
			out[setting] = append(out[setting], repository)
		}
	}
	return out
}

func (s *Service) forkWorkflowWarnings(ctx context.Context, owner, repo string) []string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	switch githubrunner.CheckForkWorkflows(ctx, s.Catalog, owner, repo) {
	case githubrunner.ForkWorkflowsAllowed:
		return []string{"This repository runs workflows from fork pull requests, so anyone who can fork it can run code on your machines. Turn this off in the repository settings on GitHub under Actions, General, unless you trust all of them."}
	case githubrunner.ForkWorkflowsNotChecked:
		return []string{"Not checked: whether this repository runs workflows from fork pull requests. The GitHub App needs Administration: read for this. Look in the repository settings on GitHub under Actions, General."}
	}
	return nil
}
