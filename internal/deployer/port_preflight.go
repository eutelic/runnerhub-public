package deployer

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// portSuggestionWindow bounds how far above the requested port a free
// alternative is searched for, so suggestions stay near the operator's
// chosen range instead of jumping to an arbitrary high port.
const portSuggestionWindow = 100

// TrueNASUsedPortsClient is the optional read-only capability used to
// preflight a deployer port against ports reserved by TrueNAS Apps. It is
// complementary to the host-side bind probe: app.used_ports also reports
// ports reserved by stopped apps (which a bind probe cannot see), but it
// does not report standalone Docker containers or loopback-only listeners.
type TrueNASUsedPortsClient interface {
	UsedPorts(context.Context) ([]int, error)
}

// PortConflictError is a preflight rejection: no TrueNAS app was created or
// updated and no bootstrap file or secret was written.
type PortConflictError struct {
	Port          int    `json:"port"`
	SuggestedPort int    `json:"suggestedPort,omitempty"`
	Source        string `json:"source"`
}

func (e *PortConflictError) Error() string {
	msg := fmt.Sprintf("redeployer port %d is already used by %s; choose a different port", e.Port, e.Source)
	if e.SuggestedPort > 0 {
		msg += fmt.Sprintf(", e.g. %d", e.SuggestedPort)
	}
	return msg
}

func (e *PortConflictError) Is(target error) bool { return target == ErrAppPortConflict }

// UsedPorts returns host ports TrueNAS reports as reserved by installed apps.
func (c *TrueNASClient) UsedPorts(ctx context.Context) ([]int, error) {
	conn, _, err := c.dialer.DialContext(ctx, c.endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("connect to TrueNAS: %w", err)
	}
	defer conn.Close()
	if err := preflightAuthenticate(ctx, c, conn); err != nil {
		return nil, err
	}
	var ports []int
	if err := c.call(ctx, conn, "app.used_ports", []any{}, &ports); err != nil {
		return nil, fmt.Errorf("query TrueNAS used ports: %w", err)
	}
	return ports, nil
}

// SuggestFreePort returns the lowest port above requested (within a small
// window, never below 1024 or above 65535) that is not in used, or 0.
func SuggestFreePort(requested int, used []int) int {
	taken := make(map[int]bool, len(used)+1)
	for _, port := range used {
		taken[port] = true
	}
	taken[requested] = true
	start := max(requested+1, 1024)
	end := min(requested+portSuggestionWindow, 65535)
	for port := start; port <= end; port++ {
		if !taken[port] {
			return port
		}
	}
	return 0
}

// checkTrueNASUsedPorts rejects a port that TrueNAS already reserves for an
// app. ownPort is true when the port belongs to the previously configured
// deployer, which legitimately keeps it during an in-place update. A client
// without the capability, or a failed query, is not treated as "free"; the
// authenticated host-side bind probe remains the authoritative guard.
func checkTrueNASUsedPorts(ctx context.Context, client TrueNASBootstrapClient, port int, ownPort bool) error {
	if ownPort {
		return nil
	}
	lister, ok := client.(TrueNASUsedPortsClient)
	if !ok {
		return nil
	}
	used, err := lister.UsedPorts(ctx)
	if err != nil {
		return nil
	}
	for _, p := range used {
		if p == port {
			return &PortConflictError{Port: port, SuggestedPort: SuggestFreePort(port, used), Source: "a TrueNAS app"}
		}
	}
	return nil
}

// UsedTrueNASPorts lists TrueNAS-reserved app ports with the operator's
// submitted credentials. It is best effort and read-only: it returns nil
// when TrueNAS cannot be queried, so callers must still run the host probe.
func (m *BootstrapManager) UsedTrueNASPorts(ctx context.Context, req BootstrapRequest) []int {
	connection := bootstrapConnection{Endpoint: strings.TrimSpace(req.Endpoint), Username: strings.TrimSpace(req.Username), InsecureSkipVerify: req.InsecureSkipVerify}
	client, err := m.bootstrapClient(connection.config(strings.TrimSpace(req.APIKey)))
	if err != nil || client == nil {
		return nil
	}
	lister, ok := client.(TrueNASUsedPortsClient)
	if !ok {
		return nil
	}
	used, err := lister.UsedPorts(ctx)
	if err != nil {
		return nil
	}
	return used
}

// AsPortConflict extracts preflight details for API responses.
func AsPortConflict(err error) (*PortConflictError, bool) {
	var conflict *PortConflictError
	if errors.As(err, &conflict) {
		return conflict, true
	}
	return nil, false
}
