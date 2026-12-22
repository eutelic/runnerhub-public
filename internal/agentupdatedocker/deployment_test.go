package agentupdatedocker

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agentupdate"
)

func TestClassifyContainerDeployment(t *testing.T) {
	tests := []struct {
		name   string
		cname  string
		labels map[string]string
		want   Deployment
	}{
		{"bootstrap docker run", "/runnerhub-agent", nil, DeploymentStandalone},
		{"oci labels only", "/runnerhub-agent", map[string]string{"org.opencontainers.image.revision": "abc"}, DeploymentStandalone},
		{"compose project", "/runnerhub-agent-1", map[string]string{"com.docker.compose.project": "runnerhub"}, DeploymentCompose},
		{"compose wins over canonical name", "/runnerhub-agent", map[string]string{"com.docker.compose.project": "runnerhub"}, DeploymentCompose},
		{"truenas app project", "/ix-runnerhub-agent-1", map[string]string{"com.docker.compose.project": "ix-runnerhub"}, DeploymentTrueNASApp},
		{"truenas config path", "/agent", map[string]string{"com.docker.compose.project": "runnerhub", "com.docker.compose.project.config_files": "/mnt/.ix-apps/app_configs/runnerhub/docker-compose.yaml"}, DeploymentTrueNASApp},
		{"unknown name", "/some-agent", nil, DeploymentUnknown},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ClassifyContainer(tt.cname, tt.labels); got != tt.want {
				t.Fatalf("ClassifyContainer=%q, want %q", got, tt.want)
			}
		})
	}
}

func TestDetectDeploymentInspectsOwnContainerAndFailsClosed(t *testing.T) {
	cli := newFakeCLI()
	compose := fixture()
	compose.ID = strings.Repeat("f", 64)
	compose.Name = "/ix-runnerhub-agent-1"
	compose.Config.Labels = map[string]string{"com.docker.compose.project": "ix-runnerhub"}
	cli.containers[compose.ID] = &compose
	if got := DetectDeployment(context.Background(), cli, compose.ID); got != DeploymentTrueNASApp {
		t.Fatalf("own TrueNAS container classified as %q", got)
	}
	// Hostname that is not a container falls back to the canonical name.
	if got := DetectDeployment(context.Background(), cli, "custom-hostname"); got != DeploymentStandalone {
		t.Fatalf("bootstrap container classified as %q", got)
	}
	// Unsafe hostnames are never passed to Docker.
	cli.calls = nil
	DetectDeployment(context.Background(), cli, "--format={{.Config.Env}}")
	if len(cli.calls) != 1 || cli.calls[0] != "inspect runnerhub-agent" {
		t.Fatalf("unsafe hostname reached Docker: %v", cli.calls)
	}
	cli.fail = "inspect"
	if got := DetectDeployment(context.Background(), cli, compose.ID); got != DeploymentUnknown {
		t.Fatalf("inspection failure classified as %q", got)
	}
}

// A Compose/TrueNAS-managed agent must be refused before any Docker mutation,
// with an error that names the correct update path.
func TestAdapterRefusesComposeManagedAgentWithoutMutation(t *testing.T) {
	for _, project := range []string{"runnerhub", "ix-runnerhub"} {
		t.Run(project, func(t *testing.T) {
			cli := newFakeCLI()
			cli.containers[oldID].Config.Labels = map[string]string{"com.docker.compose.project": project, "com.docker.compose.service": "agent"}
			target := agentupdate.Target{Image: agentupdate.AgentImage + "@sha256:" + strings.Repeat("c", 64), Revision: strings.Repeat("d", 40)}
			a := &Adapter{Docker: cli, CredentialFile: credentialFile(t, "host-compute"), JournalDir: t.TempDir()}
			outcome := agentupdate.Run(context.Background(), agentupdate.Request{HostID: "host-compute", Target: target}, a, alwaysDrained{}, nil)
			if outcome.State != "failed" || outcome.Step != "inspect-failed" || !errors.Is(outcome.Err, ErrComposeManaged) {
				t.Fatalf("compose-managed agent not refused: %+v", outcome)
			}
			for _, call := range cli.calls {
				if !strings.HasPrefix(call, "inspect") {
					t.Fatalf("Docker mutated a compose-managed agent: %v", cli.calls)
				}
			}
			if !cli.containers[oldID].State.Running || !slices.Equal(cli.calls, []string{"inspect runnerhub-agent"}) {
				t.Fatalf("unexpected Docker activity: %v", cli.calls)
			}
		})
	}
}
