package api

import (
	"context"
	"errors"
	"log"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/scheduler"
)

// egressSettingsRequest is shared by every pool edit. An omitted policy keeps
// the pool's current one, so an older client or a bootstrap script that
// re-posts a pool cannot lift a restriction by accident. "open" lifts it.
type egressSettingsRequest struct {
	EgressPolicy string    `json:"egressPolicy,omitempty"`
	EgressAllow  *[]string `json:"egressAllow,omitempty"`
}

func (in egressSettingsRequest) egressSettings() egressSettingsRequest { return in }

func (in egressSettingsRequest) applyEgress(p *core.RunnerPool) {
	if policy := strings.TrimSpace(in.EgressPolicy); policy != "" {
		p.EgressPolicy = policy
		if policy == core.EgressOpen {
			p.EgressAllow = nil
		}
	}
	if in.EgressAllow != nil {
		p.EgressAllow = *in.EgressAllow
	}
	p.NormalizeEgress()
}

// decodePoolEdit decodes a pool edit and requires an admin for its egress
// settings: the profile is a security boundary, like the warm reserve is a
// capacity one.
func (s *Service) decodePoolEdit(w http.ResponseWriter, r *http.Request, in interface {
	egressSettings() egressSettingsRequest
}) bool {
	if !decode(w, r, in) {
		return false
	}
	settings := in.egressSettings()
	if (settings.EgressPolicy != "" || settings.EgressAllow != nil) && !s.canEditWarmSettings(r) {
		problem(w, http.StatusForbidden, errEgressAdmin)
		return false
	}
	return true
}

var errEgressAdmin = errors.New("admin role required to update the network egress policy")

// keepPoolEgress applies the same rules to POST /pools, which is a full upsert.
func (s *Service) keepPoolEgress(r *http.Request, before core.RunnerPool, p *core.RunnerPool) error {
	if p.EffectiveTrust() != core.TrustTrusted || before.EffectiveTrust() != core.TrustTrusted {
		return nil // An untrusted policy is only a reference; its pool stays disabled.
	}
	if p.EgressPolicy == "" && len(p.EgressAllow) == 0 {
		p.EgressPolicy, p.EgressAllow = before.EgressPolicy, before.EgressAllow
	}
	p.NormalizeEgress()
	if (p.EgressPolicy != before.EgressPolicy || !slices.Equal(p.EgressAllow, before.EgressAllow)) && !s.canEditWarmSettings(r) {
		return errEgressAdmin
	}
	return nil
}

func egressAuditDetail(p core.RunnerPool) string {
	if !p.RestrictsEgress() {
		return "egress=" + core.EgressOpen
	}
	return "egress=" + p.EgressPolicy + " allow=[" + strings.Join(p.EgressAllow, ",") + "]"
}

// outdatedEgressWorkers names the pool's idle workers that were created under a
// looser profile, so that tightening one does not leave open runners waiting
// for jobs.
func outdatedEgressWorkers(pool core.RunnerPool, workers []core.Worker) []string {
	var ids []string
	for _, w := range workers {
		if w.PoolID == pool.ID && w.State == core.WorkerReady && w.AllowsMoreEgress(pool) {
			ids = append(ids, w.ID)
		}
	}
	return ids
}

// egressPoolsLifetime bounds how long a saved profile goes unnoticed by
// heartbeats. Saving one also requests a check directly.
const egressPoolsLifetime = 30 * time.Second

// restrictedPools lists the enabled restricted pools. Every Docker heartbeat
// asks, so the list is shared for a short time instead of read each time.
func (s *Service) restrictedPools(ctx context.Context) ([]core.RunnerPool, error) {
	s.egressChecksMu.Lock()
	pools, fresh := s.egressPools, !s.egressPoolsAt.IsZero() && time.Since(s.egressPoolsAt) < egressPoolsLifetime
	s.egressChecksMu.Unlock()
	if fresh {
		return pools, nil
	}
	pools, err := s.Store.ListPools(ctx)
	if err != nil {
		return nil, err
	}
	pools = slices.DeleteFunc(pools, func(p core.RunnerPool) bool { return p.ScaleSetDisabled || !p.RestrictsEgress() })
	s.egressChecksMu.Lock()
	s.egressPools, s.egressPoolsAt = pools, time.Now()
	s.egressChecksMu.Unlock()
	return pools, nil
}

// egressRequestLifetime gives an admin time to repeat a preflight that found
// only unverified hosts.
const egressRequestLifetime = 10 * time.Minute

// requestEgressCheck asks a host to verify enforcement for a pool that is not
// saved yet. Saving a profile needs an eligible host, so without this the first
// restricted profile could never be created.
func (s *Service) requestEgressCheck(host core.Host, pool core.RunnerPool) {
	if !scheduler.WantsEgressCheck(host, pool) {
		return
	}
	s.egressChecksMu.Lock()
	defer s.egressChecksMu.Unlock()
	if s.egressChecks == nil {
		s.egressChecks = map[string]time.Time{}
	}
	s.egressChecks[host.ID] = time.Now().Add(egressRequestLifetime)
}

// wantsEgressCheck reports whether this heartbeat's host has to verify
// internet-only egress. Hosts that no restricted pool could use are left alone.
func (s *Service) wantsEgressCheck(ctx context.Context, b agent.Heartbeat) bool {
	if b.Capabilities.Provider != "docker" {
		return false
	}
	s.egressChecksMu.Lock()
	until, requested := s.egressChecks[b.HostID]
	if requested && time.Now().After(until) {
		delete(s.egressChecks, b.HostID)
		requested = false
	}
	s.egressChecksMu.Unlock()
	if requested {
		return true
	}
	pools, err := s.restrictedPools(ctx)
	if err != nil {
		log.Printf("egress check for host %s: %v", b.HostID, err)
		return false
	}
	if len(pools) == 0 {
		return false
	}
	host, err := s.Store.GetHost(ctx, b.HostID)
	if err != nil {
		log.Printf("egress check for host %s: %v", b.HostID, err)
		return false
	}
	return slices.ContainsFunc(pools, func(p core.RunnerPool) bool { return scheduler.WantsEgressCheck(host, p) })
}
