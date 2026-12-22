package fleet

import (
	"regexp"
	"sort"
	"strings"

	"github.com/eutelic/runnerhub/internal/core"
)

// Agent version status relative to the control plane.
const (
	AgentVersionCurrent  = "current"
	AgentVersionOutdated = "outdated"
	AgentVersionUnknown  = "unknown"
)

// Update routes shown next to an outdated host.
const (
	AgentUpdatePathOneClick = "one-click"
	AgentUpdatePathCompose  = "compose-redeploy"
	AgentUpdatePathTrueNAS  = "truenas-app-redeploy"
	AgentUpdatePathManual   = "manual"
)

var fullRevision = regexp.MustCompile(`^[0-9a-f]{40}$`)
var revisionPrefix = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// HostAgentVersion is one non-archived host's agent revision compared with
// the control plane's build revision.
type HostAgentVersion struct {
	HostID       string         `json:"hostId"`
	Name         string         `json:"name"`
	Provider     string         `json:"provider"`
	State        core.HostState `json:"state"`
	AgentVersion string         `json:"agentVersion"`
	Deployment   string         `json:"deployment,omitempty"`
	Status       string         `json:"status"`
	UpdatePath   string         `json:"updatePath"`
}

// AgentVersionReport compares each host's agent revision with the control
// plane revision. The control plane and agent images are built from the same
// source commit, so a different revision means the agent was not redeployed
// with the control plane. A host that already runs the separately verified
// agent-update target revision is also current: selective publishing can
// carry an unchanged agent image forward under a newer control-plane commit.
type AgentVersionReport struct {
	ControlPlaneRevision string             `json:"controlPlaneRevision"`
	AgentTargetRevision  string             `json:"agentTargetRevision,omitempty"`
	Comparable           bool               `json:"comparable"`
	OutdatedHosts        int                `json:"outdatedHosts"`
	Hosts                []HostAgentVersion `json:"hosts"`
}

func normalizeRevision(v string) string { return strings.ToLower(strings.TrimSpace(v)) }

func sameRevision(agent, reference string) bool {
	if agent == "" || reference == "" {
		return false
	}
	if agent == reference {
		return true
	}
	// Agents may report an abbreviated commit; accept an unambiguous prefix.
	return revisionPrefix.MatchString(agent) && strings.HasPrefix(reference, agent)
}

// AgentVersions builds the per-host report. Without a full 40-hex control
// plane revision (for example a local "dev" build) every host is "unknown":
// a hash difference alone is never reported as outdated.
func AgentVersions(hosts []core.Host, controlPlaneRevision, agentTargetRevision string) AgentVersionReport {
	control := normalizeRevision(controlPlaneRevision)
	target := normalizeRevision(agentTargetRevision)
	if !fullRevision.MatchString(target) {
		target = ""
	}
	r := AgentVersionReport{ControlPlaneRevision: strings.TrimSpace(controlPlaneRevision), AgentTargetRevision: target, Comparable: fullRevision.MatchString(control), Hosts: []HostAgentVersion{}}
	for _, h := range hosts {
		if h.State == core.HostArchived {
			continue
		}
		v := HostAgentVersion{HostID: h.ID, Name: h.Name, Provider: h.Provider, State: h.State, AgentVersion: h.AgentVersion, Status: AgentVersionUnknown, UpdatePath: AgentUpdatePathManual}
		if h.Provider == "docker" {
			v.Deployment = h.SystemTags["agent.deployment"]
			switch v.Deployment {
			case "standalone":
				v.UpdatePath = AgentUpdatePathOneClick
			case "compose":
				v.UpdatePath = AgentUpdatePathCompose
			case "truenas-app":
				v.UpdatePath = AgentUpdatePathTrueNAS
			}
		}
		agent := normalizeRevision(h.AgentVersion)
		if r.Comparable && revisionPrefix.MatchString(agent) {
			v.Status = AgentVersionOutdated
			if sameRevision(agent, control) || sameRevision(agent, target) {
				v.Status = AgentVersionCurrent
			}
		}
		if v.Status == AgentVersionOutdated {
			r.OutdatedHosts++
		}
		r.Hosts = append(r.Hosts, v)
	}
	sort.SliceStable(r.Hosts, func(i, j int) bool {
		if r.Hosts[i].Name != r.Hosts[j].Name {
			return r.Hosts[i].Name < r.Hosts[j].Name
		}
		return r.Hosts[i].HostID < r.Hosts[j].HostID
	})
	return r
}
