package provider_test

import (
	"errors"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/providers/docker"
	"github.com/eutelic/runnerhub/internal/providers/firecracker"
	"github.com/eutelic/runnerhub/internal/providers/process"
	"github.com/eutelic/runnerhub/internal/providers/proxmox"
	"github.com/eutelic/runnerhub/internal/providers/truenas"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

func isolatedPool() core.RunnerPool {
	return core.RunnerPool{
		ID: "public", Name: "public", TrustClass: core.TrustUntrusted, RunnerGroupID: 7,
		Scope:               core.GitHubScope{Kind: core.ScopeOrganization, Owner: "acme"},
		AllowedRepositories: []string{"acme/app"}, ScaleSetName: "runnerhub-untrusted-app",
		Labels: []string{"runnerhub-untrusted-app"}, Isolation: core.IsolationMicroVM,
		Resources:      core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30, DiskBytes: 10 << 30},
		MaxConcurrency: 1, EgressPolicy: "untrusted-ci",
	}
}

func TestUntrustedPolicyOverrides(t *testing.T) {
	e := policy.Engine{AllowPrivileged: true, AllowPublic: true}
	p := isolatedPool()
	if err := core.ValidateRunnerPool(p); err != nil {
		t.Fatal(err)
	}
	if err := e.ValidatePool(p); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func(*core.RunnerPool){
		"unknown":       func(p *core.RunnerPool) { p.TrustClass = "custom" },
		"repository":    func(p *core.RunnerPool) { p.Scope.Kind = core.ScopeRepository },
		"host override": func(p *core.RunnerPool) { p.HostSelector = map[string]string{"privileged": "true"} },
		"no selection":  func(p *core.RunnerPool) { p.AllowedRepositories = nil },
		"dind":          func(p *core.RunnerPool) { p.Isolation = core.IsolationContainerDinD },
		"docker":        func(p *core.RunnerPool) { p.Isolation = core.IsolationContainerTrusted },
		"native":        func(p *core.RunnerPool) { p.Isolation = core.IsolationHostPersistent },
		"cpu":           func(p *core.RunnerPool) { p.Resources.CPUMillis = 0 },
		"memory":        func(p *core.RunnerPool) { p.Resources.MemoryBytes = 0 },
		"disk":          func(p *core.RunnerPool) { p.Resources.DiskBytes = -1 },
		"gpu":           func(p *core.RunnerPool) { p.Resources.GPUs = 1 },
		"network":       func(p *core.RunnerPool) { p.EgressPolicy = "host" },
		"no egress":     func(p *core.RunnerPool) { p.EgressPolicy = "" },
		"publisher":     func(p *core.RunnerPool) { p.ScaleSetName = "runnerhub-publisher"; p.Labels = []string{p.ScaleSetName} },
		"vercel":        func(p *core.RunnerPool) { p.ScaleSetName = "runnerhub-vercel"; p.Labels = []string{p.ScaleSetName} },
		"extra label":   func(p *core.RunnerPool) { p.Labels = append(p.Labels, "runnerhub") },
		"custom image":  func(p *core.RunnerPool) { p.Image = "custom" },
		"tune":          func(p *core.RunnerPool) { p.AutoTuneResources = true },
		"warm":          func(p *core.RunnerPool) { p.MinIdle = 1 },
		"adaptive warm": func(p *core.RunnerPool) { p.AdaptiveWarmMax = 1 },
		"label collision": func(p *core.RunnerPool) {
			p.TrustClass = core.TrustTrusted
			p.EgressPolicy = ""
			p.ScaleSetName = "runnerhub"
		},
	} {
		t.Run(name, func(t *testing.T) {
			bad := p
			edit(&bad)
			if e.ValidatePool(bad) == nil {
				t.Fatal("accepted unsafe override")
			}
		})
	}
	for _, req := range []policy.Request{{Pool: p, Privileged: true}, {Pool: p, DockerSocket: true}, {Pool: core.RunnerPool{}, Public: true}} {
		if e.Evaluate(req) == nil {
			t.Fatalf("global opt-in bypassed pool policy: %+v", req)
		}
	}
}

func TestUntrustedSpecAndProviderRefusal(t *testing.T) {
	p := isolatedPool()
	p.Image = "override"
	spec := provider.NewWorkerSpec(p, core.Worker{ID: "w", RunnerName: "r", AggregateResources: true, Repository: "acme/app"}, "test")
	if spec.TrustClass != core.TrustUntrusted || spec.Resources != p.Resources || spec.PIDsLimit != 512 || spec.EgressPolicy != "untrusted-ci" ||
		spec.AggregateResources || spec.Metadata != nil || spec.Image != "" {
		t.Fatal("untrusted command inherited trusted options or lost limits")
	}
	for _, prov := range []provider.Provider{&docker.Provider{}, &truenas.Provider{}, &process.Provider{}, &firecracker.Provider{}, &proxmox.Provider{}} {
		if _, err := prov.Create(t.Context(), spec); !errors.Is(err, core.ErrUntrustedIsolation) {
			t.Errorf("%T missing launch gate: %v", prov, err)
		}
	}
	for _, tc := range []provider.WorkerSpec{{TrustClass: "other"}, {PIDsLimit: 512}, {EgressPolicy: p.EgressPolicy}, {Labels: p.Labels}} {
		if tc.RequireTrusted() == nil {
			t.Fatal("incomplete or unknown command failed open")
		}
	}
}

func TestUntrustedPlacementRequiresDedicatedHostAndIsolation(t *testing.T) {
	p := isolatedPool()
	h := core.Host{ID: "vm", Provider: "firecracker", State: core.HostOnline, Capacity: p.Resources,
		Tags: map[string]string{"isolation.microvm": "true", core.UntrustedDedicatedTag: "true"}}
	if reason := scheduler.HostRejectionReason(h, p, core.Resources{}); reason != "untrusted workers require a dedicated host" {
		t.Fatalf("generic tag spoofed dedicated host: %q", reason)
	}
	h.UserTags = map[string]string{core.UntrustedDedicatedTag: "true"}
	if reason := scheduler.HostRejectionReason(h, p, core.Resources{}); reason != core.ErrUntrustedIsolation.Error() {
		t.Fatalf("host tag alone authorized launch: %q", reason)
	}
	p.TrustClass = core.TrustTrusted
	p.ScaleSetName, p.Labels, p.EgressPolicy = "runnerhub", []string{"runnerhub"}, ""
	if reason := scheduler.HostRejectionReason(h, p, core.Resources{}); reason == "" {
		t.Fatal("trusted job placed on untrusted host")
	}
}
