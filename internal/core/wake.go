package core

import (
	"errors"
	"net"
	"time"
)

// DefaultWakeTimeout is how long a woken host has to send a heartbeat.
const DefaultWakeTimeout = 3 * time.Minute

// WakeSettings is how to wake a host with Wake-on-LAN. The operator chooses
// the sending host: RunnerHub does not know which hosts share a LAN.
type WakeSettings struct {
	MAC       string `json:"mac"`
	ViaHostID string `json:"viaHostId"`
	// AutoWake lets queued jobs that no awake host can take wake this host.
	AutoWake bool `json:"autoWake,omitempty"`
}

// WakeAttempt is the latest wake request. The host's next heartbeat clears it.
type WakeAttempt struct {
	RequestedAt time.Time `json:"requestedAt"`
	RequestedBy string    `json:"requestedBy"`
	Deadline    time.Time `json:"deadline"`
	CommandID   string    `json:"commandId"`
	// SentAt is when the sending agent confirmed the packet.
	SentAt time.Time `json:"sentAt,omitzero"`
	// Error is set when the packet is known or presumed not to have been sent.
	Error string `json:"error,omitempty"`
	// Reason is set only for an automatic wake.
	Reason string `json:"reason,omitempty"`
	// AutoAttempts counts automatic wakes since a job last started on the host or
	// its wake settings were saved, including this one. A manual wake keeps it.
	AutoAttempts int `json:"autoAttempts,omitempty"`
}

// AutoWakeRecord is the latest automatic wake before the host came online.
type AutoWakeRecord struct {
	RequestedAt time.Time `json:"requestedAt"`
	Reason      string    `json:"reason"`
	// Late means that the host did not answer in time or was then woken by hand,
	// so this may not be what started it.
	Late bool `json:"late,omitempty"`
	// Attempts is WakeAttempt.AutoAttempts, carried over until a job starts on
	// the host. A wake that led to no job counts as failed.
	Attempts int `json:"attempts,omitempty"`
}

const (
	// DefaultAutoWakeCooldown is how long automatic wake leaves a host alone
	// after it did not wake, or woke and no job started on it.
	DefaultAutoWakeCooldown = 15 * time.Minute
	// MaxAutoWakeAttempts is how many automatic wakes in a row may fail before
	// automatic wake gives up on the host.
	MaxAutoWakeAttempts = 3
)

// AutoWakeAttempts counts the automatic wakes that led to no job so far.
func (h Host) AutoWakeAttempts() int {
	switch {
	case h.WakeAttempt != nil:
		return h.WakeAttempt.AutoAttempts
	case h.LastAutoWake != nil:
		return h.LastAutoWake.Attempts
	}
	return 0
}

// EndWakeAttempt records that the host is awake as of LastSeenAt. The count of
// automatic attempts lives on, also after a wake by hand.
func (h *Host) EndWakeAttempt() {
	a := h.WakeAttempt
	if a == nil {
		return
	}
	switch {
	case a.Reason != "":
		h.LastAutoWake = &AutoWakeRecord{RequestedAt: a.RequestedAt, Reason: a.Reason,
			Late: h.WakeState(h.LastSeenAt) != WakeWaking, Attempts: a.AutoAttempts}
	case a.AutoAttempts > 0:
		record := AutoWakeRecord{RequestedAt: a.RequestedAt}
		if h.LastAutoWake != nil {
			record = *h.LastAutoWake
		}
		record.Late, record.Attempts = true, a.AutoAttempts
		h.LastAutoWake = &record
	}
	h.WokeAt, h.WakeAttempt = h.LastSeenAt, nil
}

// ResetAutoWake forgets the failed automatic wakes, but not why the host was
// last woken. It reports whether that changed anything. A runner that continues
// after the wake can start a job before the host's first heartbeat, so the
// attempt itself is covered too.
func (h *Host) ResetAutoWake() bool {
	if h.AutoWakeAttempts() == 0 && (h.LastAutoWake == nil || h.LastAutoWake.Attempts == 0) {
		return false
	}
	if a := h.WakeAttempt; a != nil {
		reset := *a
		reset.AutoAttempts = 0
		h.WakeAttempt = &reset
	}
	if r := h.LastAutoWake; r != nil {
		reset := *r
		reset.Attempts = 0
		h.LastAutoWake = &reset
	}
	return true
}

// AutoWakeHold explains why an offline host must not be woken automatically
// yet, or returns "". The cooldown counts from the deadline of an attempt that
// failed, or from the last heartbeat of a host that woke without starting a job.
func (h Host) AutoWakeHold(now time.Time, cooldown time.Duration) string {
	attempts := h.AutoWakeAttempts()
	var problem string
	var ended time.Time
	switch {
	case h.WakeState(now) == WakeFailed:
		problem, ended = "it did not wake last time", h.WakeAttempt.Deadline
	case h.WakeAttempt == nil && attempts > 0:
		problem, ended = "no job started on it after the last automatic wake", h.LastSeenAt
	default:
		return ""
	}
	if attempts >= MaxAutoWakeAttempts {
		return problem + ", and several automatic attempts in a row led to nothing, so automatic wake is paused until a job starts on the host or its wake settings are saved again"
	}
	if next := ended.Add(cooldown); now.Before(next) {
		return problem + "; the next automatic attempt is possible from " + next.UTC().Format("2006-01-02 15:04 MST")
	}
	return ""
}

const (
	WakeWaking = "waking"
	WakeFailed = "failed"
)

// WakeState is empty without a wake attempt. It never affects placement.
func (h Host) WakeState(now time.Time) string {
	switch a := h.WakeAttempt; {
	case a == nil || h.State == HostArchived:
		return ""
	case a.Error != "" || !now.Before(a.Deadline):
		return WakeFailed
	}
	return WakeWaking
}

// WakeTimedOut is the failure of a wake that nothing reported an error for.
const WakeTimedOut = "the host did not wake in time"

// WakeFailure says how the latest wake failed, or returns "" if it did not.
func (h Host) WakeFailure(now time.Time) string {
	switch {
	case h.WakeState(now) != WakeFailed:
		return ""
	case h.WakeAttempt.Error != "":
		return "the wake request failed: " + h.WakeAttempt.Error
	}
	return WakeTimedOut
}

// NormalizeMAC returns a network adapter's address in lower-case colon form.
func NormalizeMAC(v string) (string, error) {
	mac, err := net.ParseMAC(v)
	if err != nil || len(mac) != 6 {
		return "", errors.New("a MAC address such as 00:11:22:aa:bb:cc is required")
	}
	if mac[0]&1 != 0 || mac.String() == "00:00:00:00:00:00" {
		return "", errors.New("the MAC address must belong to one network adapter, not a broadcast, multicast or empty address")
	}
	return mac.String(), nil
}
