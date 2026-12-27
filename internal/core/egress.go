package core

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
)

// Network egress profiles for trusted Docker pools. The untrusted-<name>
// policies in trust.go are references for a future VM lane, not one of these.
const (
	// EgressOpen is the default and is stored as an empty policy, so pools
	// written before profiles existed are unchanged. API callers send "open" to
	// clear a restriction, because an omitted policy keeps the current one.
	EgressOpen = "open"
	// EgressInternetOnly permits public IPv4 destinations plus the pool's
	// allowlist, and drops everything else, including the Docker host.
	EgressInternetOnly = "internet-only"

	// EgressInternetOnlyTag is the system tag of a host whose agent verified
	// that it can install the internet-only firewall rules.
	EgressInternetOnlyTag = "feature.egressInternetOnly"
	// EgressUnavailableReasonTag explains why a Docker host lacks the feature.
	EgressUnavailableReasonTag = "docker.egress-unavailable-reason"
	// EgressNotChecked is the reason of a host that no restricted pool has
	// needed recently. Agents check only on demand.
	EgressNotChecked = "not_checked"
	// EgressIsolationTag is set while a host cannot restore the firewall rules
	// of its internet-only workers.
	EgressIsolationTag = "docker.egress-isolation"
	// EgressIsolationUnprotected means that running workers may be open.
	EgressIsolationUnprotected = "unprotected"
	// EgressIsolationStopped means that those workers were stopped. It lasts
	// until the host can enforce the rules again.
	EgressIsolationStopped = "workers_stopped"

	// WorkerNetworkUnavailableTag explains why a host that isolates its workers
	// from each other cannot give the next one a network of its own.
	WorkerNetworkUnavailableTag = "docker.worker-network-unavailable-reason"

	maxEgressAllowEntries = 32
	minEgressAllowPrefix  = 8
)

// RestrictsEgress reports whether workers need an enforced network profile. An
// unknown policy counts as restricted, so it can never be treated as open.
func (p RunnerPool) RestrictsEgress() bool {
	return p.EgressPolicy != "" && p.EgressPolicy != EgressOpen
}

// EgressDestination is one parsed allowlist entry. Port 0 permits every port
// and protocol. A port permits both TCP and UDP.
type EgressDestination struct {
	Prefix netip.Prefix
	Port   uint16
}

func (d EgressDestination) String() string {
	host := d.Prefix.String()
	if d.Prefix.IsSingleIP() {
		host = d.Prefix.Addr().String()
	}
	if d.Port == 0 {
		return host
	}
	return host + ":" + strconv.Itoa(int(d.Port))
}

// ParseEgressDestination accepts an IPv4 address or CIDR with an optional
// port. Names are rejected: a firewall rule needs an address, and resolving a
// name once would silently go stale.
func ParseEgressDestination(raw string) (EgressDestination, error) {
	value := strings.TrimSpace(raw)
	invalid := func(why string) (EgressDestination, error) {
		return EgressDestination{}, fmt.Errorf("egress allowlist entry %q %s", raw, why)
	}
	var d EgressDestination
	host, port, hasPort := strings.Cut(value, ":")
	if hasPort {
		if strings.Contains(port, ":") {
			return invalid("must be IPv4; internet-only workers have no IPv6")
		}
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return invalid("has an invalid port")
		}
		d.Port = uint16(n)
	}
	if !strings.Contains(host, "/") {
		host += "/32"
	}
	prefix, err := netip.ParsePrefix(host)
	if err != nil || !prefix.Addr().Is4() {
		return invalid("must be an IPv4 address or CIDR with an optional :port")
	}
	d.Prefix = prefix.Masked()
	if d.Prefix.Bits() < minEgressAllowPrefix {
		return invalid(fmt.Sprintf("is too broad; use /%d or longer", minEgressAllowPrefix))
	}
	if addr := d.Prefix.Addr(); addr.IsUnspecified() || addr.IsLoopback() || addr.IsMulticast() {
		return invalid("is not a reachable unicast destination")
	}
	return d, nil
}

// ParseEgressAllow parses an allowlist, dropping duplicates.
func ParseEgressAllow(entries []string) ([]EgressDestination, error) {
	if len(entries) > maxEgressAllowEntries {
		return nil, fmt.Errorf("egress allowlist cannot exceed %d entries", maxEgressAllowEntries)
	}
	var out []EgressDestination
	for _, raw := range entries {
		d, err := ParseEgressDestination(raw)
		if err != nil {
			return nil, err
		}
		if !slices.Contains(out, d) {
			out = append(out, d)
		}
	}
	return out, nil
}

// NormalizeEgress stores "open" as the empty default and allowlist entries in
// canonical form. Invalid values are left for ValidateRunnerPool to report.
func (p *RunnerPool) NormalizeEgress() {
	if p.EgressPolicy == EgressOpen {
		p.EgressPolicy = ""
	}
	if len(p.EgressAllow) == 0 {
		p.EgressAllow = nil
		return
	}
	parsed, err := ParseEgressAllow(p.EgressAllow)
	if err != nil {
		return
	}
	canonical := make([]string, 0, len(parsed))
	for _, d := range parsed {
		canonical = append(canonical, d.String())
	}
	p.EgressAllow = canonical
}

// AllowsMoreEgress reports whether a worker can reach something that the pool's
// current profile blocks. An exact address with a port can open the Docker host
// itself, which a broader exception never does.
func (w Worker) AllowsMoreEgress(p RunnerPool) bool {
	if !p.RestrictsEgress() {
		return false
	}
	if w.EgressPolicy != p.EgressPolicy {
		return true
	}
	had, err := ParseEgressAllow(w.EgressAllow)
	if err != nil {
		return true
	}
	allowed, err := ParseEgressAllow(p.EgressAllow)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(had, func(d EgressDestination) bool {
		return !slices.ContainsFunc(allowed, func(a EgressDestination) bool {
			if a == d {
				return true
			}
			exact := d.Prefix.IsSingleIP() && d.Port != 0
			return !exact && a.Prefix.Bits() <= d.Prefix.Bits() && a.Prefix.Contains(d.Prefix.Addr()) && (a.Port == 0 || a.Port == d.Port)
		})
	})
}

// AllowsMoreEgress reports whether workers of p can reach something that other's
// profile blocks.
func (p RunnerPool) AllowsMoreEgress(other RunnerPool) bool {
	return Worker{EgressPolicy: p.EgressPolicy, EgressAllow: p.EgressAllow}.AllowsMoreEgress(other)
}

func validateTrustedEgress(p RunnerPool) error {
	if !p.RestrictsEgress() {
		if len(p.EgressAllow) > 0 {
			return errors.New("an egress allowlist requires the internet-only egress policy")
		}
		return nil
	}
	if p.EgressPolicy != EgressInternetOnly {
		return fmt.Errorf("unsupported egress policy %q; use %s or %s", p.EgressPolicy, EgressOpen, EgressInternetOnly)
	}
	if p.Isolation != IsolationContainerTrusted && p.Isolation != IsolationContainerDinD {
		return fmt.Errorf("the internet-only egress policy requires %s or %s isolation", IsolationContainerTrusted, IsolationContainerDinD)
	}
	_, err := ParseEgressAllow(p.EgressAllow)
	return err
}
