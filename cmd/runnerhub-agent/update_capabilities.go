package main

import (
	"context"

	"github.com/eutelic/runnerhub/internal/agentupdatedocker"
	"github.com/eutelic/runnerhub/internal/provider"
)

// dockerAgentCapabilityProvider decorates the Docker provider's capabilities
// with how this agent container is deployed and whether it can self-update.
//
// Only hosts that have verified a detached, pinned updater image at startup
// AND run as a standalone `docker run` container advertise agentSelfUpdate.
// A newer revision alone is not sufficient for a safe one-click upgrade, and
// Compose/TrueNAS-managed agents must be updated by redeploying their project.
type dockerAgentCapabilityProvider struct {
	provider.Provider
	deployment agentupdatedocker.Deployment
	selfUpdate bool
}

func (p dockerAgentCapabilityProvider) Capabilities(ctx context.Context) (provider.Capabilities, error) {
	cap, err := p.Provider.Capabilities(ctx)
	if err != nil {
		return cap, err
	}
	if p.deployment != "" {
		labels := make(map[string]string, len(cap.Labels)+1)
		for k, v := range cap.Labels {
			labels[k] = v
		}
		labels[agentupdatedocker.DeploymentLabel] = string(p.deployment)
		cap.Labels = labels
	}
	if p.selfUpdate {
		if cap.Features == nil {
			cap.Features = map[string]bool{}
		}
		cap.Features["agentSelfUpdate"] = true
	}
	return cap, nil
}
