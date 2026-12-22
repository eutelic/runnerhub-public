package api

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"strings"

	"github.com/eutelic/runnerhub/internal/auth"
)

// ParseTrustedProxies parses a comma-separated list of CIDRs or bare IP
// addresses naming the reverse proxies allowed to report a client address in
// X-Forwarded-For. An empty list trusts no proxy.
func ParseTrustedProxies(list string) ([]netip.Prefix, error) {
	var out []netip.Prefix
	for _, item := range strings.Split(list, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		prefix, err := netip.ParsePrefix(item)
		if err != nil {
			addr, addrErr := netip.ParseAddr(item)
			if addrErr != nil {
				return nil, fmt.Errorf("invalid trusted proxy %q: want a CIDR or IP address", item)
			}
			addr = addr.Unmap().WithZone("")
			prefix = netip.PrefixFrom(addr, addr.BitLen())
		} else if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		out = append(out, prefix.Masked())
	}
	return out, nil
}

func (s *Service) trustedProxy(addr netip.Addr) bool {
	addr = addr.Unmap().WithZone("")
	for _, prefix := range s.TrustedProxies {
		if prefix.Contains(addr) {
			return true
		}
	}
	return false
}

// clientSource returns the key used to rate-limit unauthenticated callers.
// X-Forwarded-For is honored only when the TCP peer is a configured trusted
// proxy (or arrives on the trusted OIDC proxy Unix socket when trusted proxies
// are configured), and then only the right-most entry that is not itself a
// trusted proxy is used, because earlier entries are client-supplied. IPv6
// addresses collapse to their /64 so one subscriber cannot rotate addresses to
// dodge the limit.
func (s *Service) clientSource(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = strings.Trim(strings.TrimSpace(r.RemoteAddr), "[]")
	} else {
		host = strings.TrimSpace(host)
	}
	peer, err := netip.ParseAddr(host)
	if err != nil {
		if auth.IsTrustedOIDCProxy(r.Context()) && len(s.TrustedProxies) > 0 {
			if forwarded, ok := s.resolveForwardedClient(r.Header.Values("X-Forwarded-For")); ok {
				return formatClientSource(forwarded)
			}
		}
		return host
	}
	client := peer.Unmap().WithZone("")
	if s.trustedProxy(client) {
		if forwarded, ok := s.resolveForwardedClient(r.Header.Values("X-Forwarded-For")); ok {
			client = forwarded
		}
	}
	return formatClientSource(client)
}

func (s *Service) resolveForwardedClient(xff []string) (netip.Addr, bool) {
	var client netip.Addr
	hasClient := false
	for vi := len(xff) - 1; vi >= 0; vi-- {
		line := xff[vi]
		for {
			comma := strings.LastIndexByte(line, ',')
			item := line
			if comma >= 0 {
				item = line[comma+1:]
				line = line[:comma]
			}
			if strings.TrimSpace(item) != "" {
				hop, ok := parseXFFHop(item)
				if !ok {
					// A malformed hop means earlier entries cannot be trusted.
					return client, hasClient
				}
				client = hop
				hasClient = true
				if !s.trustedProxy(client) {
					return client, true
				}
			}
			if comma < 0 {
				break
			}
		}
	}
	return client, hasClient
}

// parseXFFHop parses a single X-Forwarded-For hop formatted as addr, addr:port,
// [ipv6], or [ipv6]:port. IPv6 zone IDs are rejected because they are peer-local.
func parseXFFHop(raw string) (netip.Addr, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return netip.Addr{}, false
	}
	if addr, err := netip.ParseAddr(s); err == nil {
		if addr.Zone() != "" {
			return netip.Addr{}, false
		}
		return addr.Unmap(), true
	}
	if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		if addr, err := netip.ParseAddr(s[1 : len(s)-1]); err == nil && addr.Is6() && addr.Zone() == "" {
			return addr.Unmap(), true
		}
		return netip.Addr{}, false
	}
	if ap, err := netip.ParseAddrPort(s); err == nil && ap.Addr().Zone() == "" {
		return ap.Addr().Unmap(), true
	}
	return netip.Addr{}, false
}

func formatClientSource(client netip.Addr) string {
	if client.Is6() && !client.Is4In6() {
		if prefix, err := client.Prefix(64); err == nil {
			return prefix.String()
		}
	}
	return client.String()
}
