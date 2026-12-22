package main

import (
	"context"
	"testing"

	"github.com/eutelic/runnerhub/internal/agentupdatedocker"
	"github.com/eutelic/runnerhub/internal/provider"
)

type capsOnlyProvider struct {
	provider.Provider
	caps provider.Capabilities
}

func (p capsOnlyProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return p.caps, nil
}

func TestDockerAgentCapabilitiesAdvertiseDeploymentAndSelfUpdate(t *testing.T) {
	base := capsOnlyProvider{caps: provider.Capabilities{Provider: "docker", Labels: map[string]string{"docker.aggregate-fallback-reason": "x"}}}
	compose := dockerAgentCapabilityProvider{Provider: base, deployment: agentupdatedocker.DeploymentTrueNASApp}
	got, err := compose.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if got.Labels["agent.deployment"] != "truenas-app" || got.Labels["docker.aggregate-fallback-reason"] != "x" || got.Features["agentSelfUpdate"] {
		t.Fatalf("managed agent capabilities: %+v", got)
	}
	if _, leaked := base.caps.Labels["agent.deployment"]; leaked {
		t.Fatal("decorator mutated the provider's label map")
	}
	standalone := dockerAgentCapabilityProvider{Provider: base, deployment: agentupdatedocker.DeploymentStandalone, selfUpdate: true}
	got, _ = standalone.Capabilities(context.Background())
	if got.Labels["agent.deployment"] != "standalone" || !got.Features["agentSelfUpdate"] {
		t.Fatalf("standalone agent capabilities: %+v", got)
	}
}
