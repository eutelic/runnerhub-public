package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

// SharedMachineGroup is a set of live agent identities whose reported machine
// fingerprints indicate one underlying machine (#209). Detection is advisory:
// RunnerHub never changes placement domains on its own.
type SharedMachineGroup struct {
	ID                         string   `json:"id"`
	HostIDs                    []string `json:"hostIds"`
	HostNames                  []string `json:"hostNames"`
	PlacementDomainKeys        []string `json:"placementDomainKeys"`
	Sources                    []string `json:"sources"`
	SuggestedPlacementDomainID string   `json:"suggestedPlacementDomainId"`
	// SuggestionWarnings describe measurements to verify before applying the
	// suggested domain. They do not affect membership or domain selection.
	SuggestionWarnings []string `json:"suggestionWarnings,omitempty"`
	// Mismatched is true when members use different placement domain keys,
	// so the scheduler counts the machine's capacity more than once.
	Mismatched bool `json:"mismatched"`
}

func liveForSharedMachine(h core.Host) bool {
	return (h.State == core.HostOnline || h.State == core.HostDraining) && len(h.MachineFingerprints) > 0
}

// sameMachineEvidence links two hosts only when they share at least one
// fingerprint and no source they both report disagrees. A cloned OS image can
// share /etc/machine-id across VMs whose DMI UUIDs differ; that contradiction
// vetoes the link.
func sameMachineEvidence(a, b core.Host) bool {
	bySource := map[string]string{}
	for _, f := range a.MachineFingerprints {
		bySource[f.Source] = f.Hash
	}
	shared := false
	for _, f := range b.MachineFingerprints {
		hash, ok := bySource[f.Source]
		if !ok {
			continue
		}
		if hash != f.Hash {
			return false
		}
		shared = true
	}
	return shared
}

// groupEvidence checks a linked component as a whole. Pairwise checks alone
// let a bridge host (A {machine-id X}) join B {X, dmi P} and C {X, dmi Q},
// although B and C contradict each other. Any source with more than one hash
// across the group makes the whole group ambiguous, so it is not reported.
// It returns the sources that at least two members share.
func groupEvidence(group []core.Host) ([]string, bool) {
	hashes := map[string]map[string]int{}
	for _, h := range group {
		seen := map[core.MachineFingerprint]bool{}
		for _, f := range h.MachineFingerprints {
			// Repeated measurements by one member do not corroborate a
			// source. Keep distinct hashes so contradictions still veto it.
			if seen[f] {
				continue
			}
			seen[f] = true
			if hashes[f.Source] == nil {
				hashes[f.Source] = map[string]int{}
			}
			hashes[f.Source][f.Hash]++
		}
	}
	var shared []string
	for source, byHash := range hashes {
		if len(byHash) > 1 {
			return nil, false
		}
		for _, n := range byHash {
			if n > 1 {
				shared = append(shared, source)
			}
		}
	}
	sort.Strings(shared)
	return shared, true
}

type sharedMachineUnion struct{ parent []int }

func (u *sharedMachineUnion) find(i int) int {
	for u.parent[i] != i {
		u.parent[i] = u.parent[u.parent[i]]
		i = u.parent[i]
	}
	return i
}

// SharedMachineGroups returns every consistent fingerprint-linked group of two
// or more live (online or draining) hosts, sorted by ID. Offline and archived
// hosts are excluded because they do not contribute schedulable capacity.
func SharedMachineGroups(hosts []core.Host) []SharedMachineGroup {
	live := make([]core.Host, 0, len(hosts))
	for _, h := range hosts {
		if liveForSharedMachine(h) {
			live = append(live, h)
		}
	}
	sort.Slice(live, func(i, j int) bool { return live[i].ID < live[j].ID })
	u := sharedMachineUnion{parent: make([]int, len(live))}
	for i := range u.parent {
		u.parent[i] = i
	}
	for i := range live {
		for j := i + 1; j < len(live); j++ {
			if sameMachineEvidence(live[i], live[j]) {
				u.parent[u.find(j)] = u.find(i)
			}
		}
	}
	members := map[int][]core.Host{}
	for i, h := range live {
		root := u.find(i)
		members[root] = append(members[root], h)
	}
	users := explicitDomainUsers(hosts)
	var out []SharedMachineGroup
	for _, group := range members {
		if len(group) < 2 {
			continue
		}
		if sources, ok := groupEvidence(group); ok {
			g := buildSharedMachineGroup(group, sources)
			g.SuggestedPlacementDomainID = suggestedSharedMachineDomain(group, g.HostIDs, users)
			out = append(out, g)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// DetectSharedMachineMismatches returns only the groups whose members are
// split across placement domains.
func DetectSharedMachineMismatches(hosts []core.Host) []SharedMachineGroup {
	var out []SharedMachineGroup
	for _, g := range SharedMachineGroups(hosts) {
		if g.Mismatched {
			out = append(out, g)
		}
	}
	return out
}

func buildSharedMachineGroup(group []core.Host, sources []string) SharedMachineGroup {
	g := SharedMachineGroup{Sources: sources}
	keys := map[string]bool{}
	for _, h := range group {
		g.HostIDs = append(g.HostIDs, h.ID)
		g.HostNames = append(g.HostNames, firstNonEmpty(h.Name, h.ID))
		keys[scheduler.PlacementDomainKey(h)] = true
	}
	for k := range keys {
		g.PlacementDomainKeys = append(g.PlacementDomainKeys, k)
	}
	sort.Strings(g.PlacementDomainKeys)
	sum := sha256.Sum256([]byte(strings.Join(g.HostIDs, "\x00")))
	g.ID = "sm-" + hex.EncodeToString(sum[:8])
	g.Mismatched = len(g.PlacementDomainKeys) > 1
	if g.Mismatched {
		g.SuggestionWarnings = sharedMachineCapacityWarnings(group)
	}
	return g
}

// Compare each dimension independently. Missing measurements are not evidence
// of disagreement, but must not hide conflicts between other members either.
func sharedMachineCapacityWarnings(group []core.Host) []string {
	var warnings []string
	check := func(resource string, measure func(core.Resources) int64) {
		var first int64
		var missing, inconsistent bool
		for _, h := range group {
			value := measure(h.Capacity)
			switch {
			case value <= 0:
				missing = true
			case first == 0:
				first = value
			case value != first:
				inconsistent = true
			}
		}
		if missing {
			warnings = append(warnings, "Verify "+resource+" capacity before assigning a shared domain. At least one agent reports no positive value.")
		}
		if inconsistent {
			warnings = append(warnings, "Agents report different "+resource+" capacities. Verify their limits before assigning a shared domain.")
		}
	}
	check("CPU", func(r core.Resources) int64 { return r.CPUMillis })
	check("memory", func(r core.Resources) int64 { return r.MemoryBytes })
	return warnings
}

// explicitDomainUsers maps each explicit placement domain to the
// non-archived hosts that use it.
func explicitDomainUsers(hosts []core.Host) map[string]map[string]bool {
	users := map[string]map[string]bool{}
	for _, h := range hosts {
		id := strings.TrimSpace(h.PlacementDomainID)
		if id == "" || h.State == core.HostArchived {
			continue
		}
		if users[id] == nil {
			users[id] = map[string]bool{}
		}
		users[id][h.ID] = true
	}
	return users
}

// suggestedSharedMachineDomain reuses a member's explicit domain (most
// common, then lexically first) only when no host outside the group uses it,
// so two groups can never be steered into one domain. Otherwise it derives an
// ID from the group's sorted host IDs. It is never derived from fingerprints:
// separate clones that share a cloned machine-id would collide.
func suggestedSharedMachineDomain(group []core.Host, hostIDs []string, users map[string]map[string]bool) string {
	inGroup := map[string]bool{}
	for _, id := range hostIDs {
		inGroup[id] = true
	}
	counts := map[string]int{}
	for _, h := range group {
		if id := strings.TrimSpace(h.PlacementDomainID); id != "" && domainOnlyUsedBy(users[id], inGroup) {
			counts[id]++
		}
	}
	best := ""
	for id, n := range counts {
		if best == "" || n > counts[best] || (n == counts[best] && id < best) {
			best = id
		}
	}
	if best != "" {
		return best
	}
	// Never generate an ID an unrelated host already uses: accepting it would
	// merge that host's capacity with this group.
	seed := "runnerhub/placement-domain-suggestion/v2/" + strings.Join(hostIDs, "\x00")
	for attempt := 0; ; attempt++ {
		sum := sha256.Sum256([]byte(seed + "/" + strconv.Itoa(attempt)))
		candidate := "machine-" + hex.EncodeToString(sum[:6])
		if domainOnlyUsedBy(users[candidate], inGroup) {
			return candidate
		}
	}
}

// DomainUsedOutsideGroup reports whether a non-archived host outside the
// group currently uses domain.
func DomainUsedOutsideGroup(hosts []core.Host, group SharedMachineGroup, domain string) bool {
	inGroup := map[string]bool{}
	for _, id := range group.HostIDs {
		inGroup[id] = true
	}
	return !domainOnlyUsedBy(explicitDomainUsers(hosts)[domain], inGroup)
}

func domainOnlyUsedBy(users, group map[string]bool) bool {
	for id := range users {
		if !group[id] {
			return false
		}
	}
	return true
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v = strings.TrimSpace(v); v != "" {
			return v
		}
	}
	return ""
}
