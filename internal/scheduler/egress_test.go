package scheduler

import (
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

func TestInternetOnlyPoolNeedsVerifiedHost(t *testing.T) {
	resources := core.Resources{CPUMillis: 4000, MemoryBytes: 8 << 30, DiskBytes: 100 << 30}
	host := func(provider string, system map[string]string) core.Host {
		return core.Host{ID: "h", Name: "nas", Provider: provider, State: core.HostOnline, Capacity: resources, SystemTags: system,
			UserTags: map[string]string{core.EgressInternetOnlyTag: "true"},
			Tags:     core.MergeHostTags(system, map[string]string{core.EgressInternetOnlyTag: "true", "isolation.container-trusted": "true"})}
	}
	pool := core.RunnerPool{ID: "p", Isolation: core.IsolationContainerTrusted, MaxConcurrency: 4,
		Resources: core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}}
	verified := map[string]string{core.EgressInternetOnlyTag: "true"}
	noNetwork := map[string]string{core.EgressInternetOnlyTag: "true", core.WorkerNetworkUnavailableTag: "pools_full"}
	for name, tc := range map[string]struct {
		policy string
		host   core.Host
		want   string
	}{
		"open pool on an old agent":       {"", host("docker", nil), ""},
		"explicitly open pool":            {core.EgressOpen, host("docker", nil), ""},
		"verified host":                   {core.EgressInternetOnly, host("docker", verified), ""},
		"old agent with an operator tag":  {core.EgressInternetOnly, host("docker", nil), "update the agent"},
		"unsupported host":                {core.EgressInternetOnly, host("docker", map[string]string{core.EgressUnavailableReasonTag: "iptables_not_found_on_host"}), "iptables_not_found_on_host"},
		"not checked yet":                 {core.EgressInternetOnly, host("docker", map[string]string{core.EgressUnavailableReasonTag: core.EgressNotChecked}), "not verified the internet-only egress policy yet"},
		"other provider":                  {core.EgressInternetOnly, host("truenas", verified), "requires a Docker host"},
		"open pool, no free network":      {"", host("docker", noNetwork), "cannot give an isolated worker its own Docker network (pools_full)"},
		"restricted pool has its own tag": {core.EgressInternetOnly, host("docker", noNetwork), ""},
		"no free network, not Docker":     {"", host("truenas", noNetwork), ""},
		"unknown policy":                  {"future", host("docker", verified), "cannot enforce the future"},
	} {
		t.Run(name, func(t *testing.T) {
			p := pool
			p.EgressPolicy = tc.policy
			reason := HostRejectionReason(tc.host, p, core.Resources{})
			if tc.want == "" && reason != "" || !strings.Contains(reason, tc.want) {
				t.Fatalf("reason=%q, want %q", reason, tc.want)
			}
			summary := SummarizeCapacity(p, []core.Host{tc.host}, nil)
			if (summary.CompatibleHosts == 1) != (tc.want == "") || !strings.Contains(summary.Reason, tc.want) {
				t.Fatalf("summary=%+v, want reason %q", summary, tc.want)
			}
		})
	}
}

// An untrusted pool's policy is only a reference. Its hosts must report the
// missing isolation, not a network profile that no Docker host could provide.
func TestUntrustedPoolIsNotRejectedForItsEgressPolicy(t *testing.T) {
	pool := core.RunnerPool{ID: "p", TrustClass: core.TrustUntrusted, EgressPolicy: "untrusted-ci", Isolation: core.IsolationMicroVM}
	host := core.Host{ID: "h", Provider: "firecracker", State: core.HostOnline, Tags: map[string]string{"isolation.microvm": "true"}}
	dedicated := host
	dedicated.UserTags = map[string]string{core.UntrustedDedicatedTag: "true"}
	for _, h := range []core.Host{host, dedicated} {
		reason := HostRejectionReason(h, pool, core.Resources{})
		if reason == "" || strings.Contains(reason, "egress") {
			t.Errorf("reason=%q", reason)
		}
	}
}
