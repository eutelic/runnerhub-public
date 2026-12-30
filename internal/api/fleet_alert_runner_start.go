package api

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
)

// A pause can end between two samples while the host tries again. Count only
// other hosts when describing where jobs can go during that retry.
func detectRunnerStartAlerts(hosts []core.Host, pools []core.RunnerPool, workers []core.Worker, now time.Time) []fleetAlertCandidate {
	loops := core.RunnerStartLoops(workers, now)
	if len(loops) == 0 {
		return nil
	}
	hosts = slices.Clone(hosts)
	core.HoldFailedStarts(hosts, workers, now)
	core.HoldRefusedRunners(hosts, workers, now)
	refused := core.RunnerRefusals(workers, now)
	names := make(map[string]string)
	for i := range hosts {
		h := &hosts[i]
		if h.Unavailable == nil {
			h.Unavailable = h.UnavailableAt(now)
		}
		if h.State == core.HostOnline && !h.SchedulingDisabled && h.Unavailable == nil {
			names[h.ID] = firstNonBlank(h.Name, h.ID)
		}
	}
	byRunner := make(map[core.RunnerStartKey]map[string]core.RunnerStartLoop)
	for _, loop := range loops {
		w := loop.Latest
		// Older agents can report a refused version as a normal exit.
		r, known := refused[core.RunnerSource(*w)]
		if names[w.HostID] == "" || (known && now.Sub(r.LastAt) < 24*time.Hour && !w.CreateFailed) {
			continue
		}
		key := core.NewRunnerStartKey(w.PoolID, w.Isolation, w.Image)
		if byRunner[key] == nil {
			byRunner[key] = make(map[string]core.RunnerStartLoop)
		}
		byRunner[key][w.HostID] = loop
	}
	var out []fleetAlertCandidate
	for _, pool := range pools {
		affected := byRunner[core.NewRunnerStartKey(pool.ID, pool.Isolation, pool.Image)]
		if pool.ScaleSetDisabled || len(affected) == 0 {
			continue
		}
		others := slices.Clone(hosts)
		for i := range others {
			if _, ok := affected[others[i].ID]; ok {
				others[i].SchedulingDisabled = true
			}
		}
		alternate := fleet.PoolHealth(pool, others, workers, now).Healthy
		for hostID, loop := range affected {
			out = append(out, fleetAlertCandidate{
				ID: "start-loop:" + stableAlertID(hostID, pool.ID), Cause: "runner_startup_failures",
				Title:  fmt.Sprintf("Runners keep failing to start on %s for pool %s", names[hostID], firstNonBlank(pool.Name, pool.ID)),
				Detail: runnerStartDetail(*loop.Latest, alternate), Href: "/#activity", Severity: "warning",
				Type: "pool", EntityID: pool.ID, Repo: fleetPoolRepository(pool), Since: loop.Since, Sustained: true,
			})
		}
	}
	return out
}

func runnerStartDetail(w core.Worker, alternate bool) string {
	impact := "Jobs that need a new runner wait for a host to become available."
	if alternate {
		impact = "Jobs can go to another host."
	}
	detail := "RunnerHub keeps retrying. " + impact
	reason := startupFailureReason(w)
	if reason != "" && reason != agentFailureUnknown {
		cause, _, _ := strings.Cut(reason, ";")
		detail += " The last attempt failed because " + strings.TrimSuffix(cause, ".") + "."
	}
	return detail + " Check the Failure column under Activity."
}
