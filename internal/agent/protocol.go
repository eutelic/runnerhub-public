package agent

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"time"
)

type EnrollRequest struct {
	Name              string                `json:"name"`
	Provider          string                `json:"provider"`
	Capabilities      provider.Capabilities `json:"capabilities"`
	AgentVersion      string                `json:"agentVersion"`
	PlacementDomainID string                `json:"placementDomainId,omitempty"`
	// StoredHostID and StoredToken are the credential this machine held until
	// the control plane rejected it. They travel in StoredCredentialHeader,
	// because older controllers reject unknown fields.
	StoredHostID string `json:"-"`
	StoredToken  string `json:"-"`
}
type EnrollResponse struct {
	HostID              string `json:"hostId"`
	AgentToken          string `json:"agentToken"`
	PollIntervalSeconds int    `json:"pollIntervalSeconds"`
}

// StoredCredentialHeader carries "<host ID>:<token>" on an enrollment request.
// #nosec G101 -- HTTP header name, not a credential.
const StoredCredentialHeader = "X-RunnerHub-Stored-Credential"

// RejoinProofHeader carries RejoinProof on heartbeats. A controller answers it
// with "1" once a machine setup has accepted the proof.
const RejoinProofHeader = "X-RunnerHub-Rejoin-Proof"

// RejoinProof shows that the agent using hostID's stored credential was also
// given enrollmentToken, without spending or revealing the token. Machine setup
// uses it to recognize an enrolled host that it has just restarted.
func RejoinProof(enrollmentToken, hostID string) string {
	m := hmac.New(sha256.New, []byte(enrollmentToken))
	_, _ = m.Write([]byte("runnerhub/rejoin/v1\x00" + hostID))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

const ResourceAuditHeader = "X-RunnerHub-Host-Resource-Audit"

// RegistryMirrorAuditHeader is set on heartbeat responses by controllers that
// accept HostResourceAudit.RegistryMirror. Older controllers reject unknown fields.
const RegistryMirrorAuditHeader = "X-RunnerHub-Registry-Mirror-Audit"

// MachineFingerprintHeader is set on heartbeat responses by controllers that
// accept Heartbeat.MachineFingerprints. Older controllers reject unknown
// fields, so agents send fingerprints only after seeing it.
const MachineFingerprintHeader = "X-RunnerHub-Machine-Fingerprint"

// CommandConcurrencyHeader is set on heartbeat responses by controllers that
// support batched command polling (limit and inspect_only query parameters)
// and prioritized command leasing. Older controllers omit it.
const CommandConcurrencyHeader = "X-RunnerHub-Command-Concurrency"

// HostCPUHeader is set on heartbeat responses by controllers that accept
// Heartbeat.HostCPUBusyPercent. Older controllers reject unknown fields.
const HostCPUHeader = "X-RunnerHub-Host-CPU"

// MachineClockHeader is set on heartbeat responses by controllers that accept
// Heartbeat.MachineClock. Older controllers reject unknown fields.
const MachineClockHeader = "X-RunnerHub-Machine-Clock"

// EgressCheckHeader is set on heartbeat responses while a pool that this host
// could serve needs internet-only egress. The agent then verifies in the
// background that it can enforce it and reports the result in its capabilities.
const EgressCheckHeader = "X-RunnerHub-Egress-Check"

// JobDiagnosticsHeader is set on heartbeat responses by controllers that accept
// CommandResult.JobDiagnostics. Older controllers reject unknown fields.
const JobDiagnosticsHeader = "X-RunnerHub-Job-Diagnostics"

// UsesMutationSlot reports whether a command waits for other mutations and they
// for it. Inspects and wake packets touch no worker, so they run alongside.
func (t CommandType) UsesMutationSlot() bool {
	return t != CommandInspect && t != CommandWakeHost
}

type Heartbeat struct {
	HostID        string                          `json:"hostId"`
	At            time.Time                       `json:"at"`
	AgentVersion  string                          `json:"agentVersion,omitempty"`
	Capabilities  provider.Capabilities           `json:"capabilities"`
	ResourceAudit *core.HostResourceAudit         `json:"resourceAudit,omitempty"`
	Active        map[string]provider.WorkerState `json:"active,omitempty"`
	// MachineFingerprints carries namespaced digests only, never raw IDs. It
	// replaces the host's stored evidence on each heartbeat; an empty list
	// means no trustworthy source (or the controller has not advertised
	// MachineFingerprintHeader yet).
	MachineFingerprints []core.MachineFingerprint `json:"machineFingerprints,omitempty"`
	// HostCPUBusyPercent is whole-machine CPU use over about the last minute.
	// It is absent until enough samples exist and on unsupported platforms.
	HostCPUBusyPercent *int `json:"hostCpuBusyPercent,omitempty"`
	// MachineClock shows whether the machine slept or restarted since the last
	// heartbeat. It is absent on unsupported platforms.
	MachineClock *core.MachineClock `json:"machineClock,omitempty"`
}
type CommandType string

const (
	CommandCreate          CommandType = "create"
	CommandInspect         CommandType = "inspect"
	CommandStop            CommandType = "stop"
	CommandDelete          CommandType = "delete"
	CommandUpdateAgent     CommandType = "update-agent"
	CommandHostPortProbe   CommandType = "host-port-probe"
	CommandHostDiagnostics CommandType = "host-diagnostics"
	CommandWakeHost        CommandType = "wake-host"
	// CommandSleepHost asks the agent whether the machine can be suspended. An OK
	// result asks the control plane for permission: only a 2xx answer to it lets
	// the agent suspend the machine.
	CommandSleepHost CommandType = "sleep-host"
)

// UnsupportedCommandError is what an agent answers to a command type it does
// not know. Released agents send this text, so it must not change.
const UnsupportedCommandError = "unsupported command type"

// AgentUpdateSpec is never an arbitrary Docker execution request. It is
// generated only from a durable operation targeting the current host ID.
// The host launcher must independently verify both pinned official images.
type AgentUpdateSpec struct {
	HostID         string `json:"hostId"`
	OperationID    string `json:"operationId"`
	TargetImage    string `json:"targetImage"`
	TargetRevision string `json:"targetRevision"`
	HelperImage    string `json:"helperImage"`
}

// HostPortProbeSpec asks the enrolled Docker host to check a single TCP
// host-port mapping. It contains no shell command, image reference, or host
// path supplied by the caller.
type HostPortProbeSpec struct {
	HostID string `json:"hostId"`
	Port   int    `json:"port"`
}

type HostPortProbeResult struct {
	Port   int    `json:"port"`
	Status string `json:"status"`
}

// HostDiagnosticsSpec requests a fixed, read-only host capability and network
// probe. It cannot select commands, images, paths, or network destinations.
type HostDiagnosticsSpec struct {
	HostID string `json:"hostId"`
}

// WakeHostSpec asks for one Wake-on-LAN packet. The agent decides where it
// goes: the control plane cannot choose an address, port or payload.
type WakeHostSpec struct {
	MAC string `json:"mac"`
}

type HostNetworkProbeResult struct {
	Target         string `json:"target"`
	Status         string `json:"status"`
	DurationMillis int64  `json:"durationMillis"`
}

type HostDiagnosticsResult struct {
	HostID       string                   `json:"hostId"`
	ObservedAt   time.Time                `json:"observedAt"`
	Capabilities provider.Capabilities    `json:"capabilities"`
	Network      []HostNetworkProbeResult `json:"network"`
}

type Command struct {
	LeaseAttempt    int                    `json:"leaseAttempt,omitempty"`
	ID              string                 `json:"id"`
	Type            CommandType            `json:"type"`
	WorkerID        string                 `json:"workerId"`
	Provider        string                 `json:"provider"`
	Spec            *provider.WorkerSpec   `json:"spec,omitempty"`
	Handle          *provider.WorkerHandle `json:"handle,omitempty"`
	AgentUpdate     *AgentUpdateSpec       `json:"agentUpdate,omitempty"`
	HostPortProbe   *HostPortProbeSpec     `json:"hostPortProbe,omitempty"`
	HostDiagnostics *HostDiagnosticsSpec   `json:"hostDiagnostics,omitempty"`
	WakeHost        *WakeHostSpec          `json:"wakeHost,omitempty"`
	CreatedAt       time.Time              `json:"createdAt"`
}
type CommandLeaseRenewal struct {
	HostID    string `json:"hostId"`
	CommandID string `json:"commandId"`
	Attempt   int    `json:"attempt"`
}

type CommandResult struct {
	CommandID string                 `json:"commandId"`
	WorkerID  string                 `json:"workerId"`
	OK        bool                   `json:"ok"`
	Handle    *provider.WorkerHandle `json:"handle,omitempty"`
	State     *provider.WorkerState  `json:"state,omitempty"`
	// ProviderDeleteDurationNanos measures the agent-side provider Delete call only.
	// Zero means unavailable (for example, an older agent); it does not imply success.
	ProviderDeleteDurationNanos int64                  `json:"providerDeleteDurationNanos,omitempty"`
	SafeError                   string                 `json:"safeError,omitempty"`
	HostPortProbe               *HostPortProbeResult   `json:"hostPortProbe,omitempty"`
	HostDiagnostics             *HostDiagnosticsResult `json:"hostDiagnostics,omitempty"`
	// JobDiagnostics accompanies an inspect or delete result when the host opted
	// in and the worker failed after it was given a job.
	JobDiagnostics *core.JobDiagnostics `json:"jobDiagnostics,omitempty"`
	At             time.Time            `json:"at"`
}
type HostView struct {
	Host         core.Host             `json:"host"`
	Capabilities provider.Capabilities `json:"capabilities"`
}
