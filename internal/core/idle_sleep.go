package core

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
)

const (
	MinIdleSleepMinutes = 10
	MaxIdleSleepMinutes = 7 * 24 * 60

	// IdleSleepTag is reported by an agent. IdleSleepAllowed means that the
	// machine's operator started it with permission to suspend the machine and
	// that it can. Any other value says why it cannot.
	IdleSleepTag     = "agent.idle-sleep"
	IdleSleepAllowed = "allowed"

	// sleepSettleTime is how long an agent may go on reporting after it was
	// allowed to suspend. After that the host is taken to have stayed awake.
	sleepSettleTime = 90 * time.Second
	// wakeSilence is how long a host must have been silent when a wake was
	// requested, for its next heartbeat to show that the wake worked.
	wakeSilence = 30 * time.Second
	// minSuspended is how much longer a machine must have been suspended in
	// total for that to count as sleep. It only has to exceed reading errors.
	minSuspended = 10 * time.Second
	// wakeProofTime is how long after a wake the agent may take to report the
	// machine's clock. An agent that just started does so in its second heartbeat.
	wakeProofTime = time.Minute
	// maxSleepRetryWait limits the wait after repeated failures.
	maxSleepRetryWait = 24 * time.Hour
	// futureTolerance allows for evidence that arrives while it is being looked
	// at. Anything later means that a clock was changed.
	futureTolerance = 10 * time.Second
)

// Fresh reports whether evidence from at is younger than ttl. Evidence from the
// future is not fresh: a clock was changed, so its age is unknown.
func Fresh(at, now time.Time, ttl time.Duration) bool {
	age := now.Sub(at)
	return age < ttl && age > -futureTolerance
}

// IdleSleepSettings lets RunnerHub suspend a host that has nothing to do. It
// only takes effect while the host's agent allows it and its wake is verified.
type IdleSleepSettings struct {
	AfterMinutes int `json:"afterMinutes"`
}

func (s IdleSleepSettings) Validate() error {
	if s.AfterMinutes < MinIdleSleepMinutes || s.AfterMinutes > MaxIdleSleepMinutes {
		return fmt.Errorf("the idle time must be from %d to %d minutes", MinIdleSleepMinutes, MaxIdleSleepMinutes)
	}
	return nil
}

// WakeVerification records that RunnerHub woke the host while it was asleep.
// It counts only for the MAC address and sender that were used.
type WakeVerification struct {
	At        time.Time `json:"at"`
	ViaHostID string    `json:"viaHostId"`
	MAC       string    `json:"mac"`
}

// SleepRequest is the latest request to suspend the host. No new work is placed
// on the host while it exists, and its next heartbeat after sleeping clears it.
type SleepRequest struct {
	RequestedAt time.Time `json:"requestedAt"`
	CommandID   string    `json:"commandId"`
	// AcceptedAt is when the agent was allowed to suspend the machine.
	AcceptedAt time.Time `json:"acceptedAt,omitzero"`
}

// SleepEnding is how the latest sleep request ended. The idle time starts over
// then, and gets longer with each failure in a row.
type SleepEnding struct {
	At       time.Time `json:"at"`
	Failures int       `json:"failures,omitempty"`
}

// MachineClock tells whether a machine slept or restarted between two
// heartbeats: the boot ID changes with a restart, and the time the kernel spent
// suspended (CLOCK_BOOTTIME minus CLOCK_MONOTONIC) grows with sleep. BootID is a
// digest, like a MachineFingerprint.
type MachineClock struct {
	BootID          string `json:"bootId"`
	SuspendedMillis int64  `json:"suspendedMillis"`
}

// SeenMachineClock is the latest MachineClock of a host.
type SeenMachineClock struct {
	MachineClock
	At time.Time `json:"at"`
}

// Valid reports whether an agent sent a usable clock.
func (c *MachineClock) Valid() bool {
	return c != nil && validDigest(c.BootID) && c.SuspendedMillis >= 0
}

// sleptSince needs growth in the suspended time. A restart is no proof: it also
// happens after a crash or by hand, and says nothing about waking from sleep.
func (c MachineClock) sleptSince(before MachineClock) bool {
	return c.BootID == before.BootID && c.SuspendedMillis-before.SuspendedMillis >= minSuspended.Milliseconds()
}

// UnprovenWake is a wake that seems to have worked. It counts once the machine's
// clock shows that the machine was asleep, and not restarted or just out of reach.
type UnprovenWake struct {
	WakeVerification
	Before  MachineClock         `json:"before"`
	Machine []MachineFingerprint `json:"machine"`
}

const (
	SleepPending  = "going_to_sleep"
	SleepSleeping = "sleeping"
)

// SleepState tells a host that RunnerHub put to sleep from one that is offline
// for another reason. A host that did not wake is no longer sleeping.
func (h Host) SleepState(now time.Time) string {
	switch {
	case h.Sleep == nil || h.State == HostArchived || h.WakeState(now) == WakeFailed:
		return ""
	case h.State != HostOffline:
		return SleepPending
	case h.Sleep.AcceptedAt.IsZero():
		return ""
	}
	return SleepSleeping
}

// WakeIsVerified reports whether the current wake settings are known to work.
func (h Host) WakeIsVerified() bool {
	v, s := h.WakeVerified, h.WakeSettings
	return v != nil && s != nil && !v.At.IsZero() && v.MAC == s.MAC && v.ViaHostID == s.ViaHostID
}

// SetWakeSettings changes the settings, and forgets the verification unless the
// same sender still wakes the same network adapter.
func (h *Host) SetWakeSettings(settings *WakeSettings) {
	h.WakeSettings = settings
	if !h.WakeIsVerified() {
		h.clearWakeVerification()
	}
}

func (h *Host) clearWakeVerification() { h.WakeVerified, h.WakeVerifiedMachine = nil, nil }

// EndSleep ends the sleep request, whatever became of it.
func (h *Host) EndSleep(now time.Time, failed bool) {
	next := SleepEnding{At: now}
	if failed {
		next.Failures = 1
		if h.SleepEnded != nil {
			next.Failures += h.SleepEnded.Failures
		}
	}
	h.Sleep, h.SleepEnded = nil, &next
}

// CancelSleep ends the sleep request because something else needs the host.
// That is no failure, and does not make up for earlier ones.
func (h *Host) CancelSleep(now time.Time) {
	next := SleepEnding{At: now}
	if h.SleepEnded != nil {
		next.Failures = h.SleepEnded.Failures
	}
	h.Sleep, h.SleepEnded = nil, &next
}

// IdleSleepWait is how long the host must be idle before it is asked to sleep.
// It doubles from the second failure in a row on.
func (h Host) IdleSleepWait() time.Duration {
	wait := time.Duration(h.IdleSleep.AfterMinutes) * time.Minute
	if h.SleepEnded == nil {
		return wait
	}
	longest := max(wait, maxSleepRetryWait)
	for range h.SleepEnded.Failures - 1 {
		if wait *= 2; wait >= longest {
			return longest
		}
	}
	return wait
}

// DropFailedWake forgets the verification and the sleep of a host that did not
// wake, so it is offline for real. It also turns idle sleep off: an admin has to
// turn it on again after a wake has worked. It reports whether that changed
// anything.
func (h *Host) DropFailedWake(now time.Time) bool {
	if h.WakeState(now) != WakeFailed || (h.WakeVerified == nil && h.Sleep == nil && h.IdleSleep == nil) {
		return false
	}
	h.clearWakeVerification()
	if h.Sleep != nil {
		h.EndSleep(now, true)
	}
	if h.IdleSleep != nil {
		h.IdleSleep, h.IdleSleepStoppedAt, h.IdleSleepStoppedReason = nil, now, h.WakeFailure(now)
	}
	return true
}

// SleepEnd is how a heartbeat ended a sleep request.
type SleepEnd string

// #nosec G101 -- these are messages for people, not credentials.
const (
	SleepNotEnded SleepEnd = ""
	SleepWoke     SleepEnd = "the host is awake again"
	SleepStayedUp SleepEnd = "the host stayed awake although its agent was allowed to suspend it; see the agent's log"
	SleepLapsed   SleepEnd = "the host went offline before it was allowed to sleep"
)

// ObserveHeartbeat settles the wake attempt and the sleep request of a host that
// reported at LastSeenAt. before is the host as it was until then; h has what the
// heartbeat reported. MachineClock is nil if it had none.
func (h *Host) ObserveHeartbeat(before Host) SleepEnd {
	now, wasOffline := h.LastSeenAt, before.State == HostOffline
	h.DropFailedWake(now)
	h.observeWake(before)
	h.EndWakeAttempt()

	end := SleepNotEnded
	switch s := h.Sleep; {
	case s == nil:
	case wasOffline && s.AcceptedAt.IsZero():
		end = SleepLapsed
	case wasOffline:
		end = SleepWoke
	case !s.AcceptedAt.IsZero() && !Fresh(s.AcceptedAt, now, sleepSettleTime):
		end = SleepStayedUp
	}
	if end != SleepNotEnded {
		h.EndSleep(now, end != SleepWoke)
	}
	if r := h.Rejoin; r != nil && h.Sleep == nil && !r.Since.IsZero() {
		// The host is back, so its credential expires as usual again.
		h.Rejoin = nil
	}
	return end
}

// observeWake verifies a wake that worked, once the machine's clock proves it.
func (h *Host) observeWake(before Host) {
	now, wasOffline := h.LastSeenAt, before.State == HostOffline
	machine := h.MachineFingerprints
	if len(machine) == 0 {
		machine = before.MachineFingerprints
	}
	clock := h.MachineClock
	if clock == nil {
		h.MachineClock = before.MachineClock
	}
	if u := h.WakeUnproven; u != nil && (wasOffline || !Fresh(u.At, now, wakeProofTime)) {
		h.WakeUnproven = nil
	}
	seen := before.MachineClock
	if a, s := h.WakeAttempt, h.WakeSettings; a != nil && s != nil && wasOffline && h.WakeState(now) == WakeWaking &&
		!a.SentAt.IsZero() && !now.Before(a.SentAt) && a.RequestedAt.Sub(before.LastSeenAt) >= wakeSilence && len(machine) > 0 &&
		seen != nil && Fresh(seen.At, before.LastSeenAt, wakeProofTime) {
		h.WakeUnproven = &UnprovenWake{WakeVerification: WakeVerification{At: now, ViaHostID: s.ViaHostID, MAC: s.MAC}, Before: seen.MachineClock, Machine: machine}
	}
	if u := h.WakeUnproven; u != nil && clock != nil {
		h.WakeUnproven = nil
		if clock.sleptSince(u.Before) {
			verified := u.WakeVerification
			h.WakeVerified, h.WakeVerifiedMachine = &verified, u.Machine
		}
	}
	if h.WakeVerified != nil && (!h.WakeIsVerified() || len(machine) > 0 && !SameMachine(machine, h.WakeVerifiedMachine)) {
		h.clearWakeVerification()
	}
}

// IdleSleepSetup explains what is missing before the host can be put to sleep
// at all, or returns nil.
func (h Host) IdleSleepSetup() error {
	switch tag := h.SystemTags[IdleSleepTag]; {
	case tag == "":
		return errors.New("its agent was not started with RUNNERHUB_ALLOW_IDLE_SLEEP=true")
	case tag != IdleSleepAllowed:
		return errors.New("its agent cannot suspend this machine: " + tag)
	case h.WakeSettings == nil:
		return errors.New("it has no wake settings")
	case !h.WakeSettings.AutoWake:
		return errors.New("automatic wake is off, so queued jobs would not wake it")
	case !h.WakeIsVerified() && h.MachineClock == nil:
		return errors.New("its wake is not verified, and its agent does not report whether the machine slept; update the agent")
	case !h.WakeIsVerified():
		return errors.New("its wake is not verified; let the machine sleep, then wake it with the Wake button")
	}
	return nil
}

// IdleSleepHold explains why the host's own state keeps it awake, or returns "".
func (h Host) IdleSleepHold(now time.Time) string {
	if h.State != HostOnline {
		return "it is not online"
	}
	if !Fresh(h.LastSeenAt, now, time.Minute) {
		return "its agent has not reported in the last minute"
	}
	if err := h.IdleSleepSetup(); err != nil {
		return err.Error()
	}
	switch {
	case h.WakeAttempt != nil:
		return "a wake request for it is not over"
	case h.AutoWakeAttempts() >= MaxAutoWakeAttempts:
		return "automatic wake is paused for it"
	case h.SchedulingDisabled:
		return "it is disabled for scheduling"
	case len(h.PendingLostCleanup) > 0:
		return "it may still run a lost worker"
	case len(h.MachineFingerprints) == 0:
		return "its agent does not identify the machine, so RunnerHub cannot tell what else runs on it"
	}
	h.Sleep = nil
	if u := h.UnavailableAt(now); u != nil && (u.Kind == UnavailableMaintenance || u.Until.IsZero()) {
		return "it is " + u.Reason
	}
	return ""
}

// idleSleepReasons are an agent's fixed reasons for not suspending its machine.
var idleSleepReasons = regexp.MustCompile(`^(?:` + strings.Join([]string{
	`this agent was not started with RUNNERHUB_ALLOW_IDLE_SLEEP=true`,
	`sleep command does not match this enrolled provider`,
	`suspending is not set up`,
	`not supported (?:with this provider|from inside a container|without systemd|on [a-z0-9]{1,20})`,
	`the systemd version is unknown`,
	`systemd \d{1,6} is too old; \d{1,6} or later is required`,
	`systemd-logind does not let this agent suspend the machine \("[a-z-]{0,20}"\)`,
	`the control plane's address (?:is unknown|could not be looked up)`,
	`the control plane runs on this machine`,
	`this machine's addresses are unknown`,
	`\d{1,9} workers are still on this machine`,
}, "|") + `)$`)

// idleSleepFailures are the start of reasons that go on with raw output, and
// what is shown instead.
var idleSleepFailures = []struct{ start, reason string }{
	{"the workers on this machine could not be counted: ", "the workers on this machine could not be counted; check Docker on the host"},
	{"systemd-logind did not say whether this machine can sleep: ", "systemd-logind did not say whether this machine can sleep; check that service on the host"},
	{"the systemd version is unknown: ", "the systemd version is unknown; check that the agent may run systemctl"},
}

// IdleSleepReason returns an agent's reason for not suspending its machine as
// viewers may see it, or false if the text is not one of the known reasons.
func IdleSleepReason(text string) (string, bool) {
	if idleSleepReasons.MatchString(text) {
		return text, true
	}
	for _, failure := range idleSleepFailures {
		if text == failure.reason || strings.HasPrefix(text, failure.start) {
			return failure.reason, true
		}
	}
	return "", false
}
