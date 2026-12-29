package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agentupdatedocker"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
	dockerprovider "github.com/eutelic/runnerhub/internal/providers/docker"
	firecrackerprovider "github.com/eutelic/runnerhub/internal/providers/firecracker"
	processprovider "github.com/eutelic/runnerhub/internal/providers/process"
	proxmoxprovider "github.com/eutelic/runnerhub/internal/providers/proxmox"
	truenasprovider "github.com/eutelic/runnerhub/internal/providers/truenas"
)

var version = "dev"

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	name := env("RUNNERHUB_HOST_NAME", hostname())
	kind := env("RUNNERHUB_PROVIDER", "docker")
	stateDir := env("RUNNERHUB_STATE_DIR", "/var/lib/runnerhub")
	// Restrict the agent's state directory (including per-host credentials) to
	// the agent OS user. Note: for RUNNERHUB_PROVIDER=process, native workflows
	// still execute as this same OS account without per-job user isolation.
	must(ensurePrivateDir(stateDir))
	providers := map[string]provider.Provider{}
	var hostPortProber agent.HostPortProber
	var egressChecker agent.EgressChecker
	var jobDiagnostics agent.JobDiagnosticsCollector
	var localWorkers agent.LocalWorkerCounter

	switch kind {
	case "docker":
		mirror, err := registryMirrorConfig(os.Getenv)
		must(err)
		p, err := dockerprovider.New(dockerprovider.Config{
			HostID:                 name,
			PortProbeImage:         env("RUNNERHUB_PORT_PROBE_IMAGE", ""),
			StateDir:               stateDir,
			CgroupRoot:             env("RUNNERHUB_CGROUP_ROOT", "/sys/fs/cgroup"),
			AllowedImages:          []string{env("RUNNERHUB_RUNNER_IMAGE", images.DefaultRunnerImage)},
			PullPolicy:             env("RUNNERHUB_DOCKER_PULL_POLICY", "always"),
			DinDImage:              env("RUNNERHUB_DIND_IMAGE", images.DefaultDinDImage),
			AllowPrivilegedWorkers: boolEnv("RUNNERHUB_ALLOW_PRIVILEGED_WORKERS", false),
			BudgetContainers:       boolEnv("RUNNERHUB_DOCKER_BUDGET_CONTAINER", false),
			EgressDNS:              strings.Fields(strings.ReplaceAll(env("RUNNERHUB_EGRESS_DNS", ""), ",", " ")),
			IsolateWorkers:         boolEnv("RUNNERHUB_DOCKER_ISOLATE_WORKERS", false),
			RegistryMirror:         mirror,
		})
		must(err)
		go p.WarmRunnerImage(ctx)
		hostPortProber = p
		localWorkers = p
		egressChecker = p
		var selected provider.Provider = p
		if boolEnv("RUNNERHUB_DIAGNOSTICS_ENABLED", false) {
			selected = newDiagnosticProvider(p, env("RUNNERHUB_DOCKER_BINARY", "docker"))
			log.Printf("worker startup diagnostics enabled")
		}
		if boolEnv("RUNNERHUB_JOB_DIAGNOSTICS_ENABLED", false) {
			jobDiagnostics = p
			log.Printf("job failure diagnostics enabled: redacted runner log tails are sent to the control plane")
		}
		providers[kind] = selected

	case "process":
		p, err := processprovider.New(processprovider.Config{
			HostID:              name,
			RunnerDir:           mustEnv("RUNNERHUB_RUNNER_DIR"),
			AndroidEmulatorOnly: boolEnv("RUNNERHUB_ANDROID_EMULATOR_ONLY", false),
			StateDir:            filepath.Join(stateDir, "process"),
		})
		must(err)
		providers[kind] = p
		localWorkers = p

	case "firecracker":
		p, err := firecrackerprovider.New(firecrackerprovider.Config{
			HostID:      name,
			KernelImage: mustEnv("RUNNERHUB_FIRECRACKER_KERNEL"),
			RootFS:      mustEnv("RUNNERHUB_FIRECRACKER_ROOTFS"),
			Bridge:      mustEnv("RUNNERHUB_FIRECRACKER_BRIDGE"),
			StateDir:    filepath.Join(stateDir, "firecracker"),
		})
		must(err)
		providers[kind] = p
		localWorkers = p

	case "proxmox":
		p, err := proxmoxprovider.New(proxmoxprovider.Config{
			HostID:       name,
			BaseURL:      mustEnv("RUNNERHUB_PROXMOX_URL"),
			TokenID:      mustEnv("RUNNERHUB_PROXMOX_TOKEN_ID"),
			TokenSecret:  mustEnv("RUNNERHUB_PROXMOX_TOKEN_SECRET"),
			Node:         mustEnv("RUNNERHUB_PROXMOX_NODE"),
			TemplateVMID: mustIntEnv("RUNNERHUB_PROXMOX_TEMPLATE_VMID"),
			SnippetDir:   mustEnv("RUNNERHUB_PROXMOX_SNIPPET_DIR"),
			SnippetStore: env("RUNNERHUB_PROXMOX_SNIPPET_STORE", "local"),
		})
		must(err)
		providers[kind] = p

	case "truenas":
		p, err := truenasprovider.New(truenasprovider.Config{
			HostID:        name,
			Root:          mustEnv("RUNNERHUB_TRUENAS_ROOT"),
			AllowedImages: []string{env("RUNNERHUB_RUNNER_IMAGE", images.DefaultRunnerImage)},
		})
		must(err)
		providers[kind] = p

	default:
		log.Fatalf("unsupported provider %q", kind)
	}

	var updater agent.AgentUpdater
	if kind == "docker" {
		self, _ := os.Hostname()
		deployment := agentupdatedocker.DetectDeployment(ctx, nil, self)
		decorated := dockerAgentCapabilityProvider{Provider: providers[kind], deployment: deployment}
		if image := strings.TrimSpace(os.Getenv("RUNNERHUB_AGENT_UPDATER_IMAGE")); image != "" {
			launcher := &agentupdatedocker.Launcher{
				ApprovedHelperImage: image,
				ControlURL:          mustEnv("RUNNERHUB_CONTROL_PLANE_URL"),
				AllowInsecureHTTP:   boolEnv("RUNNERHUB_ALLOW_INSECURE_HTTP", false),
			}
			if deployment != agentupdatedocker.DeploymentStandalone {
				log.Printf("in-place agent updates disabled: agent deployment is %q; update it through its Compose project or TrueNAS app", deployment)
			} else if err := launcher.Available(ctx); err == nil {
				updater = launcher
				decorated.selfUpdate = true
			} else {
				log.Printf("pinned detached updater unavailable: %v", err)
			}
		}
		providers[kind] = decorated
	}

	enrollmentToken, err := readEnrollmentToken()
	must(err)
	// Drop bootstrap token variables from the agent process environment as soon
	// as they are read; client.enroll also clears its in-memory copy once
	// the rotating per-host credential has been persisted.
	clearEnrollmentTokenEnv()
	credentialFile := env("RUNNERHUB_CREDENTIAL_FILE", filepath.Join(stateDir, "agent-credentials.json"))
	client, err := agent.NewClient(agent.ClientConfig{
		ControlPlaneURL:     mustEnv("RUNNERHUB_CONTROL_PLANE_URL"),
		EnrollmentToken:     enrollmentToken,
		CredentialFile:      credentialFile,
		Name:                name,
		Provider:            kind,
		AgentVersion:        version,
		Updater:             updater,
		HostPortProber:      hostPortProber,
		EgressChecker:       egressChecker,
		JobDiagnostics:      jobDiagnostics,
		Sleep:               idleSleep(ctx, localWorkers),
		PlacementDomainID:   env("RUNNERHUB_PLACEMENT_DOMAIN_ID", ""),
		MachineFingerprints: machineFingerprints(),
		MachineClock:        machineClock(),
		AllowInsecureHTTP:   boolEnv("RUNNERHUB_ALLOW_INSECURE_HTTP", false),
	}, providers)
	must(err)

	if err := client.Run(ctx); err != nil && ctx.Err() == nil {
		log.Fatal(err)
	}
}

// idleSleep is this machine's own permission to be suspended. The control plane
// cannot suspend a machine whose operator did not start the agent with it.
func idleSleep(ctx context.Context, workers agent.LocalWorkerCounter) *agent.SleepConfig {
	if !boolEnv("RUNNERHUB_ALLOW_IDLE_SLEEP", false) {
		return nil
	}
	sleep := agent.NewSleepConfig(ctx, agent.NewSystemdSuspender(mustEnv("RUNNERHUB_CONTROL_PLANE_URL")), workers)
	log.Printf("RUNNERHUB_ALLOW_IDLE_SLEEP is set (experimental); suspending this machine: %s", sleep.Status)
	return sleep
}

// machineFingerprints reports namespaced digests of trustworthy machine
// identifiers so the control plane can warn when two agent identities share
// one machine. Containerized agents need RUNNERHUB_MACHINE_ID_FILE pointing at
// a read-only bind mount of the host /etc/machine-id to report that source.
func machineFingerprints() []core.MachineFingerprint {
	report := agent.CollectMachineFingerprints(os.DirFS("/"), agent.MachineFingerprintOptions{
		MachineIDFile: env("RUNNERHUB_MACHINE_ID_FILE", ""),
		Disabled:      boolEnv("RUNNERHUB_MACHINE_FINGERPRINT_DISABLED", false),
	})
	sources := make([]string, 0, len(report.Fingerprints))
	for _, f := range report.Fingerprints {
		sources = append(sources, f.Source)
	}
	log.Printf("machine fingerprint sources: [%s] containerized=%t notes=%q", strings.Join(sources, ","), report.Containerized, report.Notes)
	return report.Fingerprints
}

// machineClock lets the control plane tell a machine that slept from one that
// was only out of reach.
func machineClock() func() *core.MachineClock {
	if boolEnv("RUNNERHUB_MACHINE_FINGERPRINT_DISABLED", false) {
		return nil
	}
	return func() *core.MachineClock { return agent.ReadMachineClock(os.DirFS("/")) }
}

func env(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}

func mustEnv(key string) string {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		log.Fatalf("%s is required", key)
	}
	return value
}

func mustIntEnv(key string) int {
	value := mustEnv(key)
	n, err := strconv.Atoi(value)
	if err != nil {
		log.Fatalf("%s must be an integer", key)
	}
	return n
}

func boolEnv(key string, fallback bool) bool {
	value := strings.TrimSpace(os.Getenv(key))
	if value == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(value)
	if err != nil {
		log.Fatalf("%s must be true or false", key)
	}
	return parsed
}

func hostname() string {
	host, _ := os.Hostname()
	return host
}

func must(err error) {
	if err != nil {
		log.Fatal(err)
	}
}

func ensurePrivateDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	if runtime.GOOS != "windows" {
		return os.Chmod(dir, 0700)
	}
	return nil
}
