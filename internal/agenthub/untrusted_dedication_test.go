package agenthub

import (
	"context"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestAgentCannotSelfAssignUntrustedDedication(t *testing.T) {
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	h, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	caps := provider.Capabilities{Provider: "firecracker", OS: "linux", Architecture: "amd64", Labels: map[string]string{
		core.UntrustedDedicatedTag: "true", "Workload.Untrusted-Only": "true",
		core.AndroidEmulatorDedicatedTag: "true", " WorkLoad.Other ": "true", "gpu": "true"}}
	res, err := h.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "vm", Provider: "firecracker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	check := func(stage string, wantDedicated bool) {
		t.Helper()
		host, err := st.GetHost(ctx, res.HostID)
		if err != nil {
			t.Fatal(err)
		}
		if core.UntrustedDedicatedHost(host) != wantDedicated {
			t.Fatalf("%s: dedicated=%v want %v host=%+v", stage, !wantDedicated, wantDedicated, host)
		}
		for _, k := range []string{core.UntrustedDedicatedTag, "Workload.Untrusted-Only", core.AndroidEmulatorDedicatedTag, " WorkLoad.Other "} {
			if _, ok := h.caps[res.HostID].Capabilities.Labels[k]; ok {
				t.Fatalf("%s: agent label %q reached cached capabilities", stage, k)
			}
			if _, ok := host.SystemTags[k]; ok {
				t.Fatalf("%s: agent label %q reached SystemTags", stage, k)
			}
			if _, ok := host.Tags[k]; ok != (wantDedicated && k == core.UntrustedDedicatedTag) {
				t.Fatalf("%s: merged Tags disagree with control plane: %+v", stage, host.Tags)
			}
		}
		if host.SystemTags["gpu"] != "true" {
			t.Fatalf("%s: legitimate agent labels were dropped", stage)
		}
	}
	check("enroll", false)
	if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: res.HostID, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	check("heartbeat", false)

	// An admin-authorized control-plane flag survives later agent heartbeats.
	if _, err := st.UpdateHost(ctx, res.HostID, func(host *core.Host) error {
		host.UserTags = map[string]string{core.UntrustedDedicatedTag: "true"}
		host.Tags = core.MergeHostTags(host.SystemTags, host.UserTags)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	caps.Labels = map[string]string{core.UntrustedDedicatedTag: "false", "gpu": "true"}
	if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: res.HostID, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	check("heartbeat after admin dedication", true)
}
