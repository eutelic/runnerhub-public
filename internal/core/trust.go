package core

import (
	"encoding/json"
	"errors"
	"strings"
)

type TrustClass string

const (
	TrustTrusted   TrustClass = "trusted"
	TrustUntrusted TrustClass = "untrusted"

	UntrustedPrefix       = "runnerhub-untrusted-"
	UntrustedDedicatedTag = "workload.untrusted-only"
	UntrustedPIDsLimit    = 512
)

// Only omission defaults to trusted. Explicit null or an unknown class is invalid.
func (c *TrustClass) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	switch TrustClass(value) {
	case TrustTrusted, TrustUntrusted:
		*c = TrustClass(value)
		return nil
	default:
		return errors.New("unknown pool trust class")
	}
}

// EffectiveTrust preserves the private-only policy for legacy configurations.
func (p RunnerPool) EffectiveTrust() TrustClass {
	if p.TrustClass == "" {
		return TrustTrusted
	}
	return p.TrustClass
}

// ReservedControlPlaneTag reports host tags that only the control plane may
// assign. Agents cannot report them and operators cannot edit them through
// the generic tag APIs.
func ReservedControlPlaneTag(key string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(key)), "workload.")
}

// UntrustedDedicatedHost reads the admin-authorized dedication flag. It lives
// only in UserTags, which agent heartbeats never rewrite.
func UntrustedDedicatedHost(h Host) bool {
	return h.UserTags[UntrustedDedicatedTag] == "true"
}

// DeleteUntrustedDedicatedTag removes the dedication flag and any case or
// whitespace variant of it, so an agent-reported copy can never survive in
// SystemTags next to the control-plane value.
func DeleteUntrustedDedicatedTag(tags map[string]string) {
	for k := range tags {
		if strings.EqualFold(strings.TrimSpace(k), UntrustedDedicatedTag) {
			delete(tags, k)
		}
	}
}

func ReservedUntrustedLabel(label string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(label)), "runnerhub-untrusted")
}

// ValidatePoolTrust runs for both API writes and already persisted pools.
// Never silently convert an incompatible profile to one with different privileges.
func ValidatePoolTrust(p RunnerPool) error {
	switch p.EffectiveTrust() {
	case TrustTrusted:
		if ReservedUntrustedLabel(p.ScaleSetName) || strings.HasPrefix(p.EgressPolicy, "untrusted-") {
			return errors.New("untrusted scale-set names and egress profiles are reserved")
		}
		for _, label := range p.Labels {
			if ReservedUntrustedLabel(label) {
				return errors.New("untrusted runner label on a trusted pool")
			}
		}
		return validateTrustedEgress(p)
	case TrustUntrusted:
		return validateUntrustedPool(p)
	default:
		return errors.New("unknown pool trust class")
	}
}

func validateUntrustedPool(p RunnerPool) error {
	if p.Scope.Kind != ScopeOrganization || p.RunnerGroupID <= 0 || len(p.AllowedRepositories) == 0 {
		return errors.New("untrusted pools require a dedicated organization group and explicit repository allowlist")
	}
	if !strings.HasPrefix(p.ScaleSetName, UntrustedPrefix) || !poolNamePattern.MatchString(p.ScaleSetName) ||
		len(p.Labels) != 1 || p.Labels[0] != p.ScaleSetName {
		return errors.New("untrusted pools require exactly one matching runnerhub-untrusted-<name> scale-set label")
	}
	if p.Isolation != IsolationMicroVM && p.Isolation != IsolationVMProvider {
		return errors.New("untrusted workers require disposable VM or microVM isolation")
	}
	for k, v := range p.HostSelector {
		if k != UntrustedDedicatedTag || v != "true" {
			return errors.New("untrusted pools cannot override dedicated host selection")
		}
	}
	if p.Image != "" || p.Resources.GPUs != 0 || p.MinIdle != 0 || p.AdaptiveWarmMax != 0 || p.AutoTuneResources {
		return errors.New("untrusted pools cannot use custom images, GPUs, warm workers or automatic tuning")
	}
	if p.Resources.CPUMillis <= 0 || p.Resources.MemoryBytes <= 0 || p.Resources.DiskBytes <= 0 {
		return errors.New("untrusted workers require positive CPU, memory and disk limits")
	}
	if !strings.HasPrefix(p.EgressPolicy, "untrusted-") || !poolNamePattern.MatchString(p.EgressPolicy) || len(p.EgressAllow) > 0 {
		return errors.New("untrusted workers require a dedicated untrusted-<name> egress policy")
	}
	return nil
}

// No current provider attests both process limits and per-guest egress.
// Keep registration closed independently of operator-supplied host labels.
var ErrUntrustedIsolation = errors.New("no provider verifies untrusted VM isolation, process limits and network egress")
