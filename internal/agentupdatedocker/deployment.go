package agentupdatedocker

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"time"
)

// Deployment classifies how the running Docker agent container is managed.
// Only a standalone `docker run` container created by RunnerHub bootstrap may
// be replaced in place. Compose projects (including TrueNAS apps, which are
// Compose projects named `ix-<app>`) own their container definition; an
// in-place swap would be undone or conflict with the next app redeploy.
type Deployment string

const (
	DeploymentStandalone Deployment = "standalone"
	DeploymentCompose    Deployment = "compose"
	DeploymentTrueNASApp Deployment = "truenas-app"
	DeploymentUnknown    Deployment = "unknown"

	// DeploymentLabel is the capability label the agent advertises. The
	// control plane exposes it as host system tag `agent.deployment`.
	DeploymentLabel = "agent.deployment"

	composeProjectLabel     = "com.docker.compose.project"
	composeConfigFilesLabel = "com.docker.compose.project.config_files"
)

// ErrComposeManaged is returned when the agent container belongs to a
// Compose project. Update it through Compose or the TrueNAS app instead.
var ErrComposeManaged = errors.New("agent container is managed by Docker Compose or a TrueNAS app; update it by redeploying that project")

var containerRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)

// ClassifyContainer reports the deployment kind from a container's Docker name
// and labels. It never trusts a name alone: any Compose label wins.
func ClassifyContainer(name string, labels map[string]string) Deployment {
	if project, ok := labels[composeProjectLabel]; ok {
		config := labels[composeConfigFilesLabel]
		if strings.HasPrefix(project, "ix-") || strings.Contains(config, "/ix-applications/") || strings.Contains(config, "/.ix-apps/") {
			return DeploymentTrueNASApp
		}
		return DeploymentCompose
	}
	if name == "/"+agentName || name == agentName {
		return DeploymentStandalone
	}
	return DeploymentUnknown
}

// DetectDeployment inspects the agent's own container. Inside Docker the
// default hostname is the container ID, so it is tried first; the canonical
// bootstrap name is the fallback. Any failure yields DeploymentUnknown, which
// the control plane treats as not eligible for in-place updates.
func DetectDeployment(ctx context.Context, docker CLI, hostname string) Deployment {
	if docker == nil {
		docker = ExecCLI{}
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	refs := []string{}
	if h := strings.TrimSpace(hostname); containerRef.MatchString(h) {
		refs = append(refs, h)
	}
	refs = append(refs, agentName)
	for _, ref := range refs {
		out, err := docker.Run(ctx, "inspect", ref)
		if err != nil {
			continue
		}
		var items []struct {
			Name   string `json:"Name"`
			Config struct {
				Labels map[string]string `json:"Labels"`
			} `json:"Config"`
		}
		// `docker inspect` also matches images; only containers have a Name.
		if json.Unmarshal(out, &items) != nil || len(items) != 1 || !strings.HasPrefix(items[0].Name, "/") {
			continue
		}
		return ClassifyContainer(items[0].Name, items[0].Config.Labels)
	}
	return DeploymentUnknown
}
