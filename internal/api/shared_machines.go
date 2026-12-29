package api

import (
	"context"
	"errors"
	"net/http"
	"sort"
	"strings"

	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/fleet"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func normalizePlacementDomainID(raw string) (string, error) {
	domain := strings.TrimSpace(raw)
	if len(domain) > 128 {
		return "", errors.New("placement domain ID must be 128 characters or fewer")
	}
	return domain, nil
}

func sharedMachineGroupsByHost(hosts []core.Host) map[string]*fleet.SharedMachineGroup {
	out := map[string]*fleet.SharedMachineGroup{}
	for _, g := range fleet.SharedMachineGroups(hosts) {
		group := g
		for _, id := range g.HostIDs {
			out[id] = &group
		}
	}
	return out
}

// separateMachineHostIDs lists the hosts that look like host's twin but whose
// fingerprints prove another machine. Only equal CPU and memory under another
// provider count, because the Compute page suspects no other pairs.
func separateMachineHostIDs(host core.Host, hosts []core.Host) []string {
	var ids []string
	for _, other := range hosts {
		if other.State != core.HostArchived && !strings.EqualFold(other.Provider, host.Provider) &&
			other.Capacity.CPUMillis == host.Capacity.CPUMillis && other.Capacity.MemoryBytes == host.Capacity.MemoryBytes &&
			fleet.SeparateMachines(host, other) {
			ids = append(ids, other.ID)
		}
	}
	return ids
}

// detectSharedMachineAlerts warns when agent identities on one machine use
// different placement domains, which double-counts that machine's capacity.
// The alert names the explicit fix; nothing is applied automatically.
func detectSharedMachineAlerts(hosts []core.Host) []fleetAlertCandidate {
	var out []fleetAlertCandidate
	for _, g := range fleet.DetectSharedMachineMismatches(hosts) {
		out = append(out, fleetAlertCandidate{
			ID:    "shared-machine:" + g.ID,
			Title: "Hosts " + strings.Join(g.HostNames, ", ") + " may share one machine but not a machine group",
			Detail: "Agent-reported machine fingerprints (" + strings.Join(g.Sources, ", ") + ") match, but the hosts use separate machine groups (placement domains): " +
				strings.Join(g.PlacementDomainKeys, ", ") + ". If they are the same machine, the scheduler counts its CPU and memory more than once. " +
				"Fingerprints are reported by the agents and are not independently verified. After verifying, an admin can choose Group these agents in Compute, which suggests the group " + g.SuggestedPlacementDomainID +
				", or POST /api/v1/hosts/shared-machines/" + g.ID + "/placement-domain. If they are different machines, regenerate the cloned /etc/machine-id.",
			Href: "#compute-section", Severity: "warning", Cause: "shared_machine_placement_domain", Type: "host", EntityID: g.HostIDs[0],
		})
	}
	return out
}

func (s *Service) sharedMachines(w http.ResponseWriter, r *http.Request) {
	hosts, err := s.Store.ListHosts(r.Context())
	if err != nil {
		problem(w, http.StatusInternalServerError, err)
		return
	}
	groups := fleet.SharedMachineGroups(hosts)
	if groups == nil {
		groups = []fleet.SharedMachineGroup{}
	}
	writeJSON(w, http.StatusOK, groups)
}

type assignSharedMachineDomainRequest struct {
	// PlacementDomainID defaults to the group's suggestion when omitted.
	PlacementDomainID *string `json:"placementDomainId,omitempty"`
}

// sharedMachineRefusal is a plan outcome that rolls the transaction back and
// maps to an HTTP status.
type sharedMachineRefusal struct {
	status int
	msg    string
}

func (e sharedMachineRefusal) Error() string { return e.msg }

type sharedMachineDomainResult struct {
	GroupID           string   `json:"groupId"`
	PlacementDomainID string   `json:"placementDomainId"`
	UpdatedHostIDs    []string `json:"updatedHostIds"`
}

// assignSharedMachinePlacementDomain is the one explicit operator action that
// applies a common placement domain to a fingerprint-linked group. Everything
// happens in one store write transaction: the group is re-derived from the
// request's group ID and the fingerprints stored at that moment, the domain
// collision and stranded-reservation guards run against hosts and workers as
// committed, and all members move together or none do. Enrollments,
// heartbeats and reservations are ordered entirely before or after it.
func (s *Service) assignSharedMachinePlacementDomain(w http.ResponseWriter, r *http.Request) {
	if !auth.PrincipalFrom(r.Context()).IsAdmin() {
		problem(w, http.StatusForbidden, errors.New("admin access required to assign a machine group"))
		return
	}
	var in assignSharedMachineDomainRequest
	if !decode(w, r, &in) {
		return
	}
	explicit := ""
	if in.PlacementDomainID != nil {
		var err error
		if explicit, err = normalizePlacementDomainID(*in.PlacementDomainID); err != nil || explicit == "" {
			if err == nil {
				err = errors.New("placement domain ID must not be empty; omit it to use the suggestion")
			}
			problem(w, http.StatusBadRequest, err)
			return
		}
	}
	tx, ok := s.Store.(store.PlacementDomainTxUpdater)
	if !ok {
		problem(w, http.StatusServiceUnavailable, errors.New("transactional placement-domain updates are unavailable"))
		return
	}
	result := sharedMachineDomainResult{GroupID: strings.TrimSpace(r.PathValue("group")), UpdatedHostIDs: []string{}}
	// Admission selects a host and writes its reservation under
	// workerScheduleMu without rechecking domain capacity, so the domain move
	// must not commit between those two steps.
	s.workerScheduleMu.Lock()
	err := tx.UpdatePlacementDomainsTx(r.Context(), func(hosts []core.Host, workers []core.Worker) (map[string]string, error) {
		moves, domain, members, err := planSharedMachineDomain(hosts, workers, result.GroupID, explicit)
		result.PlacementDomainID, result.UpdatedHostIDs = domain, members
		return moves, err
	})
	s.workerScheduleMu.Unlock()
	var refusal sharedMachineRefusal
	switch {
	case errors.As(err, &refusal):
		problem(w, refusal.status, refusal)
		return
	case errors.Is(err, store.ErrHostArchived):
		problem(w, http.StatusConflict, errors.New("a group member was archived; refresh and retry"))
		return
	case err != nil:
		problem(w, http.StatusInternalServerError, err)
		return
	}
	for _, id := range result.UpdatedHostIDs {
		_ = s.Store.AppendAudit(r.Context(), core.AuditEvent{
			Actor: actor(r.Context()), Action: "assign_shared_machine_domain", ResourceType: "host", ResourceID: id,
			Result: "ok", SafeDetail: "group " + result.GroupID + " placement domain " + result.PlacementDomainID,
		})
	}
	writeJSON(w, http.StatusOK, result)
}

// planSharedMachineDomain runs inside the store transaction. It returns the
// member moves, the chosen domain and the (sorted) group members, or a
// sharedMachineRefusal.
func planSharedMachineDomain(hosts []core.Host, workers []core.Worker, groupID, explicit string) (map[string]string, string, []string, error) {
	group, ok := findSharedMachineGroup(hosts, groupID)
	if !ok {
		return nil, "", nil, sharedMachineRefusal{http.StatusNotFound, "shared-machine group not found; host evidence may have changed, refresh and retry"}
	}
	domain := explicit
	if domain == "" {
		domain = group.SuggestedPlacementDomainID
	}
	if domain == "" || fleet.DomainUsedOutsideGroup(hosts, group, domain) {
		return nil, domain, nil, sharedMachineRefusal{http.StatusConflict, "machine group " + domain +
			" is already used by a host outside this group; choose another name, or use host PATCH to merge deliberately"}
	}
	if stranded := strandedDomainHosts(hosts, workers, group, domain); len(stranded) > 0 {
		return nil, domain, nil, sharedMachineRefusal{http.StatusConflict, "refusing to move group members out of a machine group still shared with hosts holding active workers or reservations: " +
			strings.Join(stranded, ", ") + "; drain those hosts or move them to the new group with PATCH first"}
	}
	moves := map[string]string{}
	for _, h := range hosts {
		if containsString(group.HostIDs, h.ID) && h.PlacementDomainID != domain {
			moves[h.ID] = domain
		}
	}
	return moves, domain, group.HostIDs, nil
}

// strandedDomainHosts lists hosts outside the group that share a member's
// current explicit domain and still hold workers or reservations. Moving the
// members away would split that domain's reservations from its capacity.
func strandedDomainHosts(hosts []core.Host, workers []core.Worker, group fleet.SharedMachineGroup, domain string) []string {
	leaving := map[string]bool{}
	for _, h := range hosts {
		if d := strings.TrimSpace(h.PlacementDomainID); containsString(group.HostIDs, h.ID) && d != "" && d != domain {
			leaving[d] = true
		}
	}
	outside := map[string]bool{}
	for _, h := range hosts {
		if !containsString(group.HostIDs, h.ID) && h.State != core.HostArchived && leaving[strings.TrimSpace(h.PlacementDomainID)] {
			outside[h.ID] = true
		}
	}
	busy := map[string]bool{}
	for _, wk := range workers {
		if outside[wk.HostID] && (scheduler.OccupiesHostResources(wk) || scheduler.CountsTowardPoolConcurrency(wk.State)) {
			busy[wk.HostID] = true
		}
	}
	out := make([]string, 0, len(busy))
	for id := range busy {
		out = append(out, id)
	}
	sort.Strings(out)
	return out
}

func findSharedMachineGroup(hosts []core.Host, id string) (fleet.SharedMachineGroup, bool) {
	id = strings.TrimSpace(id)
	for _, g := range fleet.SharedMachineGroups(hosts) {
		if g.ID == id {
			return g, true
		}
	}
	return fleet.SharedMachineGroup{}, false
}

func containsString(values []string, v string) bool {
	for _, x := range values {
		if x == v {
			return true
		}
	}
	return false
}

// upsertHostEdit writes an operator edit. UpsertHost preserves the stored
// placement domain, so edits that change it use the atomic variant.
func (s *Service) upsertHostEdit(ctx context.Context, h core.Host, setDomain bool) error {
	if setter, ok := s.Store.(store.HostPlacementDomainSetter); ok && setDomain {
		return setter.UpsertHostWithPlacementDomain(ctx, h)
	}
	return s.Store.UpsertHost(ctx, h)
}
