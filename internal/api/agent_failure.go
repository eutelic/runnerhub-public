package api

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/publicerr"
	"github.com/eutelic/runnerhub/internal/store"
)

const imagePullTimeoutReason = "an image that the worker needs did not finish downloading in time; check the host's connection to the registry, and restart the RunnerHub agent on the host if the download is stuck"

// agentFailureReasons map what Docker, scripts and the operating system print
// to a reason with a next step. The first match wins, so a pattern stands
// before the more general ones that match the same text.
var agentFailureReasons = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	// First, because the agent quotes what the registry last answered, and only
	// this reason pauses the host.
	{agentText(`image pull: not finished after`), imagePullTimeoutReason},
	{agentText(`add exactly`), "the DNS server for internet-only workers is on a private network; add exactly its address with port 53 to the pool's egress allowlist, or change RUNNERHUB_EGRESS_DNS on the agent"},
	{agentText(`could not send the wake packet`), "the agent could not send the wake packet; check the sending host's network connection"},
	{agentText(`no free address pool|predefined address pools`), "Docker on the host has no free address pool for the worker's network; add default-address-pools to its configuration"},
	{agentText(`network \S+ (?:belongs to something else|does not have the expected owner and settings)`), "a Docker network with the name of the worker's network belongs to something else; remove or rename it on the host"},
	{agentText(`egress DNS server .* (?:must be an IPv4 address|is not reachable from a worker)`), "RUNNERHUB_EGRESS_DNS on the agent names a DNS server that internet-only workers cannot use; set it to IPv4 addresses that containers can reach"},
	{agentText(`no_pinned_helper_image`), "the internet-only firewall needs a runner image that is pinned by digest; add one to the images the host allows"},
	{agentText(`image must be digest-pinned`), "the host requires images that are pinned by digest; check the agent's image settings"},
	{agentText(`runner image returned (?:no|invalid)`), "the runner image has no usable runner user; use RunnerHub's runner image or one based on it"},
	{agentText(`proxmox vmid \d+ is already owned`), "the Proxmox VM ID chosen for the worker belongs to another VM"},
	{agentText(`proxmox returned (?:401|403)`), "Proxmox refused the request; check the API token and its permissions"},
	{agentText(`proxmox (?:task failed|returned)`), "Proxmox could not finish the request; check its task log"},
	{agentText(`firecracker bridge|create tap|attach tap to bridge`), "the network for microVMs could not be set up; check the Firecracker bridge on the host and that the agent may create network devices"},
	{agentText(`native runner template`), "the runner files on the host cannot be copied for a worker; reinstall the runner in its folder"},
	{agentText(`disk quota exceeded`), "the disk quota on the host is used up; free some space or raise the quota"},
	{agentText(`no space left on device|not enough free disk space`), "the host's disk is full; free some space on it"},
	{agentText(`cannot allocate memory`), "the host ran out of memory; free some or lower the pool's concurrency"},
	{agentText(`cannot connect to the docker daemon|is the docker daemon running`), "the agent could not reach Docker on the host; check that Docker is running and that the agent may use it"},
	{agentText(`could not select device driver|nvidia-container|unknown or invalid runtime name: nvidia|nvml|libnvidia`), "Docker could not use the host's GPU; check the GPU driver and the NVIDIA Container Toolkit on the host"},
	{agentText(`container name .* is already in use|container is not owned by this worker`), "a container with the worker's name already exists on the host; remove it if RunnerHub does not clean it up"},
	{agentText(`port is already allocated|address already in use`), "a network port that the worker needs is already in use on the host"},
	{agentText(`toomanyrequests|rate limit`), "the image registry is rate limiting the host; try again later or sign the host in to the registry"},
	{agentText(`^Docker-in-Docker image pull:.*(?:pull access denied|\bunauthorized\b|: denied\b)`), "the image registry refused the Docker-in-Docker image; check the agent's image setting and the host's registry sign-in"},
	{agentText(`^Docker-in-Docker image pull:.*(?:deadline exceeded|awaiting headers|i/o timeout|tls handshake timeout)`), "the Docker-in-Docker image pull took too long. Check the host's connection to the registry"},
	{agentText(`^Docker-in-Docker image pull:.*(?:manifest unknown|no such image|manifest for |not found)`), "the Docker-in-Docker image was not found. Check the agent's image setting"},
	{agentText(`manifest unknown|no such image|manifest for `), "the runner image was not found; check the pool's image name and tag"},
	{agentText(`is not allowlisted`), "the runner image is not on the host's allowlist; allow it on the host or change the pool's image"},
	// Docker reports an entrypoint without its executable bit as
	// "permission denied: unknown", which is no answer from a registry.
	{agentText(`(?:container process|oci runtime|runc|crun).*(?:exec: |open executable).*(?:permission denied|executable file not found|no such file or directory)|exec format error`), "the runner image's entrypoint could not be started; check that it exists in the image, is executable and fits the host's processor"},
	{agentText(`pull access denied|\bunauthorized\b|(?:^|: )denied\b`), "the image registry refused the runner image; check the image name and the host's registry sign-in"},
	{agentText(`cgroup|budget container|aggregate|systemd`), "the host could not set up the worker's resource limits; check the host's cgroup and systemd setup"},
	{agentText(`permission denied|operation not permitted`), "the agent lacks a permission that it needs on the host; check the account it runs as"},
	{agentText(`certificate signed by unknown authority|unable to get local issuer certificate|self.signed certificate`), "the host does not trust the certificate of a service it needs, such as the image registry; install that service's certificate authority on the host"},
	{agentText(`(?:image pull|failed to pull|/v2/).*(?:500 internal server error|502 bad gateway|503 service unavailable|504 gateway timeout)`), "the image registry is unavailable. Check the registry if the next worker also fails"},
	{agentText(`(?:image pull|failed to pull|/v2/).*(?:deadline exceeded|awaiting headers|i/o timeout|tls handshake timeout)`), "the image registry took too long to answer; check the host's network connection"},
	{agentText(`(?:image pull|failed to pull|/v2/).*(?:` + networkFailure + `)`), "the host could not reach the image registry; check the host's network connection and DNS"},
	{agentText(`deadline exceeded|signal: killed`), "the step took too long or was stopped on the host; check the host's load and network connection"},
	{agentText(networkFailure), "the host could not reach a service it needs, such as the image registry; check the host's network connection and DNS"},
	{agentText(`device or resource busy|device busy|resource busy`), "something on the host is still in use; check for leftover containers, mounts or networks if this continues"},
	{agentText(`image pull`), "the host could not pull the runner image; check the image name and the host's connection to the registry"},
	{agentText(`worker network|default bridge's DNS servers`), "the worker's own network could not be set up or removed; check Docker on the host"},
	{agentText(`registration`), "the runner registration failed on the host; check the pool's GitHub settings"},
	{agentText(`\bdind\b|docker-in-docker`), "the Docker-in-Docker sidecar could not be used; check Docker on the host"},
}

const networkFailure = `no such host|server misbehaving|temporary failure in name resolution|connection refused|i/o timeout|tls handshake|x509:|no route to host|network is unreachable|dial tcp`

func agentText(pattern string) *regexp.Regexp { return regexp.MustCompile(`(?is)` + pattern) }

const (
	agentFailureLogged  = "; the full error is in the RunnerHub server log"
	agentFailureUnknown = "the agent could not finish this step on the host; see the RunnerHub server log"
)

// knownAgentReasons are the fixed texts of agents and of RunnerHub itself that
// can be a worker's failure reason. Everything else counts as raw output. A
// new reason in an agent or a provider belongs here too: without an entry
// viewers see agentFailureUnknown.
var knownAgentReasons = func() map[string]bool {
	known := map[string]bool{agentFailureUnknown: true}
	for _, mapped := range agentFailureReasons {
		known[mapped.reason+agentFailureLogged] = true
	}
	for _, reason := range []string{
		// The control plane.
		core.HostLostReason, core.NativeRunnerUnverifiedReason, core.MicroVMUnverifiedReason,
		store.UndeliveredCreateReason, admissionAbandonedReason, providerExitedBeforeRunnable, providerDisappearedBeforeCleanup, memoryKillBeforeRunnerFinished,
		"exact GitHub runner registration disappeared",
		"provisioning timed out before provider handle was recorded",
		"durable command payload could not be decrypted",
		"the sending agent collected the wake command too late",
		"the sending agent collected the wake command but did not confirm sending the packet",
		// The agent.
		agent.UnsupportedCommandError, "missing worker spec", "missing worker handle",
		"worker has already been cleaned up",
		"wake command does not match this enrolled provider",
		"host diagnostics request does not match this enrolled provider",
		"agent update command does not match enrolled Docker host and operation",
		"detached Docker updater unavailable on this host",
		"host port probe command does not match this enrolled Docker host",
		"host port probe is unavailable on this host",
		"host port could not be verified",
		// Worker states.
		"runner exited", "container absent", "container exited", "container exited; OOM killed", "OOM killed", "container exited successfully",
		"Docker-in-Docker sidecar absent", "Docker-in-Docker sidecar exited", "aggregate resource group unavailable",
		"network isolation lost: the internet-only firewall rules could not be restored, so the worker was stopped",
		"native runner process exited unsuccessfully", "native runner exit code could not be persisted",
		"microvm process exited unsuccessfully", "microvm exit code could not be persisted", "truenas app crashed",
		// Checks before a worker is created.
		"container-dind requires host RUNNERHUB_ALLOW_PRIVILEGED_WORKERS=true",
		"aggregate resource groups are only supported for container-dind workers",
		"resource requests cannot be negative",
		"process provider requires host-persistent isolation",
		"dedicated Android KVM host rejects non-emulator native jobs",
		"android emulator worker rejected: Linux amd64 KVM device unavailable to runner account at job creation",
		"android emulator worker rejected: host CPU/RAM/disk capacity no longer meets reservation",
		"android emulator worker rejected: reservation requires 4 CPU, 8 GiB RAM and 20 GiB disk",
		"jit config required", "worker id and runner name are required", "worker id and runner name required",
		"worker id, pool id and runner name are required", "worker id, pool id, runner name and jit config are required",
		"firecracker requires linux", "/dev/kvm unavailable",
		"firecracker provider requires microvm isolation",
		"gpu passthrough is not enabled for firecracker provider",
		"proxmox provider requires vm-provider isolation",
		"proxmox snippet directory is required for JIT bootstrap",
		"truenas custom-app provider currently supports container-trusted only",
		// Clean-up that is retried.
		"native runner still running after interrupt; retained provider handle for safe retry",
		"firecracker worker operation in progress; retry later",
		"could not stop native runner process tree",
		"proxmox partial VM cleanup failed while deleting the cloned VM",
		"proxmox partial VM cleanup failed while inspecting the bootstrap directory",
		"proxmox partial VM cleanup failed while removing the bootstrap snippet",
		"systemd aggregate cleanup is pending",
		"internet-only egress rules are being changed",
		"internet-only egress was lost while the worker was starting",
	} {
		known[reason] = true
	}
	return known
}()

// knownAgentReason matches fixed reasons with one variable part, unless that
// part names an address or a path.
var knownAgentReason = regexp.MustCompile(`^(?:` + strings.Join([]string{
	`image "[A-Za-z0-9._:/@-]{1,255}" is not allowlisted`,
	`docker provider supports [a-z-]+ and [a-z-]+`,
	`GitHub confirmed terminal job conclusion: [a-z_]+`,
	`GitHub job completed with [a-z_]+; state reconciled by administrator`,
	regexp.QuoteMeta(core.ForcedAgentUpdateReasonPrefix) + `[A-Za-z0-9_-]{1,64}`,
}, "|") + `)$`)

// agentReasonFrame is what RunnerHub and the Docker provider put around a
// reason. It stays, because it says how the worker ended.
var agentReasonFrame = regexp.MustCompile(`(?s)^((?:` + regexp.QuoteMeta(core.InspectionLostReasonPrefix) + `\d+ consecutive times: )?(?:container exited(?:; OOM killed)?; )?)(docker error: )?(.*?)( \(exit code -?\d+\))?$`)

// agentFailureReason returns text from an agent as viewers may see it. Agents
// redact secrets that they recognise, but quote Docker and script output, which
// can hold anything. Only known reasons are shown.
func agentFailureReason(text string) string {
	return formatAgentFailure(text, true)
}

// The timeline and MCP omit variable parts such as an image name even for
// messages the dashboard can otherwise show unchanged.
func formatAgentFailure(text string, allowVariable bool) string {
	if text == "" {
		return ""
	}
	// Only the start is matched: an agent can send up to a megabyte.
	frame := agentReasonFrame.FindStringSubmatch(text[:min(len(text), 4<<10)])
	text = frame[3]
	reason := agentFailureUnknown
	sleep, notSleeping := core.IdleSleepReason(strings.TrimSuffix(text, agentFailureLogged))
	switch {
	case notSleeping && sleep != text:
		reason = sleep + agentFailureLogged
	case frame[2] == "" && isKnownAgentReason(text) && (allowVariable || !knownAgentReason.MatchString(text)):
		reason = text
	case frame[2] == "" && strings.HasPrefix(text, core.ForcedAgentUpdateReasonPrefix):
		reason = "an administrator forced an agent update while the worker was starting"
	default:
		for _, mapped := range agentFailureReasons {
			if mapped.pattern.MatchString(text) {
				reason = mapped.reason + agentFailureLogged
				break
			}
		}
	}
	return frame[1] + reason + frame[4]
}

func isKnownAgentReason(text string) bool {
	if knownAgentReasons[text] || provider.IsRunnerStartupFailure(text) {
		return true
	}
	// A decision depends on this one: see checkRunnerStartup.
	if _, refused := core.DeprecatedRunnerVersion(text); refused {
		return true
	}
	if _, notSleeping := core.IdleSleepReason(text); notSleeping {
		return true
	}
	if publicerr.Reveals(text) || publicerr.Redact(text) != text {
		return false
	}
	// RunnerHub also stores its own errors as failure reasons.
	for _, own := range []string{publicerr.Generic, publicerr.Network, publicerr.File, publicerr.Database, publicerr.Command} {
		if strings.TrimPrefix(text, "the worker could not be queued: ") == own {
			return true
		}
	}
	return knownAgentReason.MatchString(text)
}

// loggedAgentReason is agentFailureReason that writes text to the server log
// when the reason replaces it.
func loggedAgentReason(source, text string) string {
	reason := agentFailureReason(text)
	if reason != text {
		publicerr.LogText(source, text)
	}
	return reason
}

// publicAgentResult replaces the raw errors in res and logs them. The server
// does this, not the agent, because older agents keep sending raw errors.
func publicAgentResult(hostID string, res agent.CommandResult) agent.CommandResult {
	source := fmt.Sprintf("agent %s result for %s", hostID, res.WorkerID)
	res.SafeError = loggedAgentReason(source, res.SafeError)
	// The detail of a running worker is not shown and arrives at every check.
	if res.State != nil && res.State.State == core.WorkerFailed {
		state := *res.State
		state.SafeDetail = loggedAgentReason(source, state.SafeDetail)
		res.State = &state
	}
	return res
}
