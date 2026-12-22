package fleet

import (
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestAgentVersionsFlagsHostsBehindControlPlane(t *testing.T) {
	control := strings.Repeat("a", 40)
	target := strings.Repeat("c", 40)
	hosts := []core.Host{
		{ID: "h-current", Name: "a-current", Provider: "docker", State: core.HostOnline, AgentVersion: control, SystemTags: map[string]string{"agent.deployment": "standalone"}},
		{ID: "h-short", Name: "b-short", Provider: "docker", State: core.HostOnline, AgentVersion: "AAAAAAA"},
		{ID: "h-old", Name: "c-old", Provider: "docker", State: core.HostOnline, AgentVersion: strings.Repeat("b", 40), SystemTags: map[string]string{"agent.deployment": "standalone"}},
		{ID: "h-truenas", Name: "d-truenas", Provider: "docker", State: core.HostOffline, AgentVersion: "f8517937", SystemTags: map[string]string{"agent.deployment": "truenas-app"}},
		{ID: "h-target", Name: "e-target", Provider: "docker", State: core.HostOnline, AgentVersion: target, SystemTags: map[string]string{"agent.deployment": "compose"}},
		{ID: "h-dev", Name: "f-dev", Provider: "process", State: core.HostOnline, AgentVersion: "dev"},
		{ID: "h-archived", Name: "g-archived", Provider: "docker", State: core.HostArchived, AgentVersion: strings.Repeat("b", 40)},
	}
	r := AgentVersions(hosts, control, target)
	if !r.Comparable || r.OutdatedHosts != 2 || len(r.Hosts) != 6 {
		t.Fatalf("unexpected report: %+v", r)
	}
	want := map[string][2]string{
		"h-current": {AgentVersionCurrent, AgentUpdatePathOneClick},
		"h-short":   {AgentVersionCurrent, AgentUpdatePathManual},
		"h-old":     {AgentVersionOutdated, AgentUpdatePathOneClick},
		"h-truenas": {AgentVersionOutdated, AgentUpdatePathTrueNAS},
		"h-target":  {AgentVersionCurrent, AgentUpdatePathCompose},
		"h-dev":     {AgentVersionUnknown, AgentUpdatePathManual},
	}
	for _, h := range r.Hosts {
		if got := [2]string{h.Status, h.UpdatePath}; got != want[h.HostID] {
			t.Fatalf("%s: got %v want %v", h.HostID, got, want[h.HostID])
		}
	}
}

func TestAgentVersionsNeverGuessesWithoutControlPlaneRevision(t *testing.T) {
	hosts := []core.Host{{ID: "h", Name: "h", Provider: "docker", State: core.HostOnline, AgentVersion: strings.Repeat("b", 40)}}
	for _, control := range []string{"", "dev", "v1.2.3", "abc1234"} {
		r := AgentVersions(hosts, control, "")
		if r.Comparable || r.OutdatedHosts != 0 || r.Hosts[0].Status != AgentVersionUnknown {
			t.Fatalf("control %q produced a guess: %+v", control, r)
		}
	}
}
