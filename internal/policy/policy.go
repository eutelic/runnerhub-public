package policy

import (
	"errors"
	"fmt"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"strings"
)

type Request struct {
	Pool         core.RunnerPool
	Repository   string
	Workflow     string
	Public       bool
	Privileged   bool
	DockerSocket bool
}
type Engine struct {
	AllowPublic         bool
	AllowPrivileged     bool
	AllowedImages       map[string]struct{}
	MaxResources        core.Resources
	RequirePinnedImages bool
}

func (e Engine) ValidatePool(pool core.RunnerPool) error {
	if err := core.ValidatePoolTrust(pool); err != nil {
		return err
	}
	if pool.Isolation == core.IsolationContainerDinD && !e.AllowPrivileged {
		return errors.New("container-dind requires privileged worker mode to be enabled")
	}
	if e.RequirePinnedImages && pool.Image != "" {
		if err := images.ValidatePinned(pool.Image); err != nil {
			return err
		}
	}
	if len(e.AllowedImages) > 0 && pool.Image != "" {
		if _, ok := e.AllowedImages[pool.Image]; !ok {
			return fmt.Errorf("image %q is not allowlisted", pool.Image)
		}
	}
	if e.MaxResources.CPUMillis > 0 && pool.Resources.CPUMillis > e.MaxResources.CPUMillis {
		return errors.New("cpu request exceeds policy")
	}
	if e.MaxResources.MemoryBytes > 0 && pool.Resources.MemoryBytes > e.MaxResources.MemoryBytes {
		return errors.New("memory request exceeds policy")
	}
	if e.MaxResources.DiskBytes > 0 && pool.Resources.DiskBytes > e.MaxResources.DiskBytes {
		return errors.New("disk request exceeds policy")
	}
	if e.MaxResources.GPUs > 0 && pool.Resources.GPUs > e.MaxResources.GPUs {
		return errors.New("gpu request exceeds policy")
	}
	return nil
}
func (e Engine) Evaluate(r Request) error {
	if err := e.ValidatePool(r.Pool); err != nil {
		return err
	}
	// GitHub can assign the repository after a scale-set runner is
	// registered. Only an omitted identity may defer to the verified group.
	if r.Pool.Scope.Kind == core.ScopeOrganization && r.Pool.EffectiveTrust() == core.TrustTrusted {
		if r.Public || len(r.Pool.AllowedRepositories) == 0 || (r.Repository != "" && strings.TrimSpace(r.Repository) == "") {
			return errors.New("organization pool requires an allowlisted private repository")
		}
	}
	if r.Public && (!e.AllowPublic || r.Pool.EffectiveTrust() != core.TrustUntrusted) {
		return errors.New("public repositories are denied by policy")
	}
	if (r.Privileged || r.DockerSocket) && (!e.AllowPrivileged || r.Pool.EffectiveTrust() == core.TrustUntrusted) {
		return errors.New("privileged worker capabilities are denied by policy")
	}
	if len(r.Pool.AllowedRepositories) > 0 && strings.TrimSpace(r.Repository) != "" && !containsFold(r.Pool.AllowedRepositories, r.Repository) {
		return fmt.Errorf("repository %q is not allowed by pool", r.Repository)
	}
	if len(r.Pool.AllowedWorkflows) > 0 && strings.TrimSpace(r.Workflow) != "" && !containsFold(r.Pool.AllowedWorkflows, r.Workflow) {
		return fmt.Errorf("workflow %q is not allowed by pool", r.Workflow)
	}
	return nil
}
func containsFold(xs []string, v string) bool {
	for _, x := range xs {
		if strings.EqualFold(x, v) {
			return true
		}
	}
	return false
}
