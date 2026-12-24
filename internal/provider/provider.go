package provider

import (
	"context"
	"github.com/eutelic/runnerhub/internal/core"
)

type Capabilities struct {
	Provider       string                  `json:"provider"`
	OS             string                  `json:"os"`
	Architecture   string                  `json:"architecture"`
	Capacity       core.Resources          `json:"capacity"`
	IsolationModes []core.IsolationMode    `json:"isolationModes"`
	Features       map[string]bool         `json:"features,omitempty"`
	Labels         map[string]string       `json:"labels,omitempty"`
	ResourceAudit  *core.HostResourceAudit `json:"-"`
}

type WorkerSpec struct {
	TrustClass core.TrustClass `json:"trustClass,omitempty"`
	PIDsLimit  int             `json:"pidsLimit,omitempty"`
	// EgressPolicy is empty for the open default. A provider that cannot
	// enforce a non-empty policy must refuse the worker; RequireTrusted does.
	EgressPolicy       string             `json:"egressPolicy,omitempty"`
	EgressAllow        []string           `json:"egressAllow,omitempty"`
	WorkerID           string             `json:"workerId"`
	PoolID             string             `json:"poolId"`
	RunnerName         string             `json:"runnerName"`
	JITConfig          string             `json:"jitConfig"`
	Labels             []string           `json:"labels"`
	Isolation          core.IsolationMode `json:"isolation"`
	Resources          core.Resources     `json:"resources"`
	AggregateResources bool               `json:"aggregateResources,omitempty"`
	// CPUWeight is the job's cgroup v2 weight (1-100, where 100 is every other
	// process's default) on a host with CPU overcommit. Zero keeps the
	// default. The CPU limit in Resources applies either way.
	CPUWeight int               `json:"cpuWeight,omitempty"`
	Image     string            `json:"image,omitempty"`
	Metadata  map[string]string `json:"metadata,omitempty"`
}

// NewWorkerSpec builds both direct and scale-set commands from the admitted
// pool. Never copy arbitrary metadata, image or DinD options to an untrusted VM.
func NewWorkerSpec(pool core.RunnerPool, w core.Worker, jit string) WorkerSpec {
	s := WorkerSpec{
		WorkerID: w.ID, PoolID: pool.ID, RunnerName: w.RunnerName, JITConfig: jit,
		Labels: pool.Labels, Isolation: pool.Isolation, Resources: pool.Resources,
		TrustClass: pool.EffectiveTrust(),
	}
	if s.TrustClass == core.TrustTrusted {
		s.Image = pool.Image
		s.AggregateResources = w.AggregateResources
		s.Metadata = map[string]string{"repository": w.Repository, "workflow": w.WorkflowRef}
		if pool.RestrictsEgress() {
			s.EgressPolicy, s.EgressAllow = pool.EgressPolicy, pool.EgressAllow
		}
	} else {
		s.PIDsLimit = core.UntrustedPIDsLimit
		s.EgressPolicy = pool.EgressPolicy
	}
	return s
}

// RequireTrusted rejects future or malformed profiles on today's providers,
// including a redelivered command with a missing class but reserved fields.
func (s WorkerSpec) RequireTrusted() error {
	if (s.TrustClass != "" && s.TrustClass != core.TrustTrusted) || s.PIDsLimit != 0 || s.EgressPolicy != "" || len(s.EgressAllow) > 0 {
		return core.ErrUntrustedIsolation
	}
	for _, label := range s.Labels {
		if core.ReservedUntrustedLabel(label) {
			return core.ErrUntrustedIsolation
		}
	}
	return nil
}

type WorkerHandle struct {
	ProviderID string `json:"providerId"`
	HostID     string `json:"hostId"`
}

type WorkerUsage struct {
	CPUMillis           int64 `json:"cpuMillis,omitempty"`
	MemoryBytes         int64 `json:"memoryBytes,omitempty"`
	EnvelopeCPUMillis   int64 `json:"envelopeCpuMillis,omitempty"`
	EnvelopeMemoryBytes int64 `json:"envelopeMemoryBytes,omitempty"`
	AggregateResources  bool  `json:"aggregateResources,omitempty"`
}

type WorkerState struct {
	State       core.WorkerState `json:"state"`
	ExitCode    *int             `json:"exitCode,omitempty"`
	OOMKilled   bool             `json:"oomKilled,omitempty"`
	SafeDetail  string           `json:"safeDetail,omitempty"`
	Diagnostics string           `json:"diagnostics,omitempty"`
	Usage       *WorkerUsage     `json:"usage,omitempty"`
}

type Provider interface {
	Capabilities(context.Context) (Capabilities, error)
	Validate(context.Context, WorkerSpec) error
	// Create may return a handle with an error when Delete must clean up
	// resources from an incomplete creation.
	Create(context.Context, WorkerSpec) (WorkerHandle, error)
	Inspect(context.Context, WorkerHandle) (WorkerState, error)
	Stop(context.Context, WorkerHandle) error
	Delete(context.Context, WorkerHandle) error
}
