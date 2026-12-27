package core

import (
	"strings"
	"testing"
	"time"
)

var (
	sleepNow      = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	sleepMachine  = []MachineFingerprint{{Source: MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)}}
	otherMachine  = []MachineFingerprint{{Source: MachineFingerprintMachineID, Hash: strings.Repeat("b", 64)}}
	awakeClock    = &MachineClock{BootID: strings.Repeat("c", 64), SuspendedMillis: 5000}
	sleptClock    = &MachineClock{BootID: strings.Repeat("c", 64), SuspendedMillis: 15000}
	rebootedClock = &MachineClock{BootID: strings.Repeat("d", 64)}
	sleepSettings = WakeSettings{MAC: "00:11:22:aa:bb:cc", ViaHostID: "pi", AutoWake: true}
)

func verifiedHost() Host {
	settings := sleepSettings
	return Host{ID: "nas", MachineClock: &SeenMachineClock{MachineClock: *awakeClock, At: sleepNow}, State: HostOnline, LastSeenAt: sleepNow, WakeSettings: &settings, MachineFingerprints: sleepMachine,
		SystemTags:   map[string]string{IdleSleepTag: IdleSleepAllowed},
		WakeVerified: &WakeVerification{At: sleepNow.Add(-time.Hour), ViaHostID: "pi", MAC: settings.MAC}, WakeVerifiedMachine: sleepMachine}
}

// wokenHost is offline, and its wake packet was sent.
func wokenHost() Host {
	h := verifiedHost()
	h.WakeVerified, h.WakeVerifiedMachine = nil, nil
	h.State, h.LastSeenAt = HostOffline, sleepNow.Add(-time.Hour)
	h.MachineClock = &SeenMachineClock{MachineClock: *awakeClock, At: h.LastSeenAt}
	h.WakeAttempt = &WakeAttempt{CommandID: "c", RequestedAt: sleepNow.Add(-time.Minute), SentAt: sleepNow.Add(-50 * time.Second), Deadline: sleepNow.Add(time.Minute)}
	return h
}

// heartbeat does what the hub does.
func heartbeat(h *Host, at time.Time, machine []MachineFingerprint, clock *MachineClock) SleepEnd {
	before := *h
	h.LastSeenAt, h.State, h.MachineFingerprints, h.MachineClock = at, HostOnline, machine, nil
	if clock != nil {
		h.MachineClock = &SeenMachineClock{MachineClock: *clock, At: at}
	}
	return h.ObserveHeartbeat(before)
}

func TestWakeIsVerifiedOnlyByAWakeThatWorked(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Host)
		want   bool
	}{
		"woke in time":                  {func(*Host) {}, true},
		"packet not confirmed":          {func(h *Host) { h.WakeAttempt.SentAt = time.Time{} }, false},
		"packet not sent":               {func(h *Host) { h.WakeAttempt.Error = "no route" }, false},
		"too late":                      {func(h *Host) { h.WakeAttempt.Deadline = sleepNow }, false},
		"no wake request":               {func(h *Host) { h.WakeAttempt = nil }, false},
		"was not offline":               {func(h *Host) { h.State = HostOnline }, false},
		"had only just stopped":         {func(h *Host) { h.LastSeenAt = h.WakeAttempt.RequestedAt.Add(-10 * time.Second) }, false},
		"unknown machine":               {func(h *Host) { h.MachineFingerprints = nil }, false},
		"packet from the future":        {func(h *Host) { h.WakeAttempt.SentAt = sleepNow.Add(1) }, false},
		"clock never reported":          {func(h *Host) { h.MachineClock = nil }, false},
		"clock not reported at the end": {func(h *Host) { h.MachineClock.At = h.LastSeenAt.Add(-wakeProofTime) }, false},
	} {
		h := wokenHost()
		tc.change(&h)
		heartbeat(&h, sleepNow, nil, sleptClock)
		if h.WakeIsVerified() != tc.want {
			t.Errorf("%s: verified %t, want %t", name, h.WakeIsVerified(), tc.want)
		}
		if tc.want && (h.WakeVerified.ViaHostID != "pi" || !h.WakeVerified.At.Equal(sleepNow)) {
			t.Errorf("%s: %+v", name, h.WakeVerified)
		}
		if h.WakeAttempt != nil {
			t.Errorf("%s: attempt not over", name)
		}
	}
}

func TestWakeVerificationIsForgotten(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*Host)
		want   bool
	}{
		"same settings": {func(h *Host) { s := sleepSettings; h.SetWakeSettings(&s) }, true},
		"automatic wake changed": {func(h *Host) {
			s := sleepSettings
			s.AutoWake = false
			h.SetWakeSettings(&s)
		}, true},
		"MAC changed":      {func(h *Host) { s := sleepSettings; s.MAC = "00:11:22:aa:bb:dd"; h.SetWakeSettings(&s) }, false},
		"sender changed":   {func(h *Host) { s := sleepSettings; s.ViaHostID = "other"; h.SetWakeSettings(&s) }, false},
		"settings removed": {func(h *Host) { h.SetWakeSettings(nil) }, false},
		"changed and back": {func(h *Host) {
			h.SetWakeSettings(nil)
			s := sleepSettings
			h.SetWakeSettings(&s)
		}, false},
		"agent restarted": {func(h *Host) { heartbeat(h, sleepNow, nil, nil); heartbeat(h, sleepNow, sleepMachine, nil) }, true},
		"another machine": {func(h *Host) { heartbeat(h, sleepNow, nil, nil); heartbeat(h, sleepNow, otherMachine, nil) }, false},
		"failed wake": {func(h *Host) {
			h.State = HostOffline
			h.WakeAttempt = &WakeAttempt{Error: "x"}
			h.DropFailedWake(sleepNow)
		}, false},
		"woke much later": {func(h *Host) {
			h.State = HostOffline
			h.WakeAttempt = &WakeAttempt{Deadline: sleepNow}
			heartbeat(h, sleepNow, nil, sleptClock)
		}, false},
		"wake in progress": {func(h *Host) { h.WakeAttempt = &WakeAttempt{Deadline: sleepNow.Add(1)}; h.DropFailedWake(sleepNow) }, true},
	} {
		h := verifiedHost()
		tc.change(&h)
		if h.WakeSettings != nil && h.WakeIsVerified() != tc.want || (h.WakeVerified != nil) != tc.want || (h.WakeVerifiedMachine != nil) != tc.want {
			t.Errorf("%s: %+v, want verified %t", name, h.WakeVerified, tc.want)
		}
	}
}

func TestSleepStateAndAvailability(t *testing.T) {
	pending, accepted := &SleepRequest{RequestedAt: sleepNow}, &SleepRequest{RequestedAt: sleepNow, AcceptedAt: sleepNow}
	for name, tc := range map[string]struct {
		state  HostState
		sleep  *SleepRequest
		wake   *WakeAttempt
		want   string
		closed bool
	}{
		"awake":              {HostOnline, nil, nil, "", false},
		"asked":              {HostOnline, pending, nil, SleepPending, true},
		"allowed":            {HostOnline, accepted, nil, SleepPending, true},
		"sleeping":           {HostOffline, accepted, nil, SleepSleeping, false},
		"being woken":        {HostOffline, accepted, &WakeAttempt{Deadline: sleepNow.Add(1)}, SleepSleeping, false},
		"did not wake":       {HostOffline, accepted, &WakeAttempt{Deadline: sleepNow}, "", false},
		"lost before asking": {HostOffline, pending, nil, "", false},
		"archived":           {HostArchived, accepted, nil, "", true},
	} {
		h := Host{State: tc.state, Sleep: tc.sleep, WakeAttempt: tc.wake}
		if got := h.SleepState(sleepNow); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
		if u := h.UnavailableAt(sleepNow); (u != nil) != tc.closed || u != nil && u.Kind != UnavailableSleep {
			t.Errorf("%s: unavailable %+v", name, u)
		}
	}
}

func TestHeartbeatEndsSleep(t *testing.T) {
	for name, tc := range map[string]struct {
		state    HostState
		accepted time.Time
		want     SleepEnd
	}{
		"woke":              {HostOffline, sleepNow.Add(-time.Hour), SleepWoke},
		"still going down":  {HostOnline, sleepNow.Add(-sleepSettleTime + time.Second), SleepNotEnded},
		"stayed awake":      {HostOnline, sleepNow.Add(-sleepSettleTime), SleepStayedUp},
		"not answered yet":  {HostOnline, time.Time{}, SleepNotEnded},
		"lost, then back":   {HostOffline, time.Time{}, SleepLapsed},
		"clock set back":    {HostOnline, sleepNow.Add(time.Hour), SleepStayedUp},
		"drained meanwhile": {HostDraining, sleepNow.Add(-time.Hour), SleepStayedUp},
	} {
		h := verifiedHost()
		h.State, h.Sleep = tc.state, &SleepRequest{RequestedAt: sleepNow.Add(-time.Hour), AcceptedAt: tc.accepted}
		if got := heartbeat(&h, sleepNow, sleepMachine, nil); got != tc.want || (h.Sleep == nil) != (tc.want != SleepNotEnded) {
			t.Errorf("%s: %q, sleep %+v, want %q", name, got, h.Sleep, tc.want)
		}
		if !h.WakeIsVerified() {
			t.Errorf("%s: verification lost", name)
		}
	}
}

func TestIdleSleepHold(t *testing.T) {
	if hold := verifiedHost().IdleSleepHold(sleepNow); hold != "" {
		t.Fatalf("idle host is held: %s", hold)
	}
	closed := &AvailabilitySchedule{TimeZone: "UTC", Windows: []ScheduleWindow{{Days: []string{"tue"}, Start: "00:00", End: "24:00"}}}
	for want, change := range map[string]func(*Host){
		"":                              func(h *Host) { h.AvailabilitySchedule = closed }, // It opens again.
		"cannot be evaluated":           func(h *Host) { h.AvailabilitySchedule = &AvailabilitySchedule{TimeZone: "Nowhere/None"} },
		"maintenance window":            func(h *Host) { h.MaintenanceWindow = &MaintenanceWindow{Start: sleepNow, End: sleepNow.Add(time.Hour)} },
		"not online":                    func(h *Host) { h.State = HostDraining },
		"not reported":                  func(h *Host) { h.LastSeenAt = sleepNow.Add(-time.Minute) },
		"RUNNERHUB_ALLOW_IDLE_SLEEP":    func(h *Host) { h.SystemTags = nil; h.Tags = map[string]string{IdleSleepTag: IdleSleepAllowed} },
		"not supported on darwin":       func(h *Host) { h.SystemTags = map[string]string{IdleSleepTag: "not supported on darwin"} },
		"no wake settings":              func(h *Host) { h.WakeSettings = nil },
		"automatic wake is off":         func(h *Host) { s := sleepSettings; s.AutoWake = false; h.WakeSettings = &s },
		"not verified; let":             func(h *Host) { h.WakeVerified = nil },
		"update the agent":              func(h *Host) { h.WakeVerified, h.MachineClock = nil, nil },
		"wake request":                  func(h *Host) { h.WakeAttempt = &WakeAttempt{} },
		"automatic wake is paused":      func(h *Host) { h.LastAutoWake = &AutoWakeRecord{Attempts: MaxAutoWakeAttempts} },
		"disabled for scheduling":       func(h *Host) { h.SchedulingDisabled = true },
		"lost worker":                   func(h *Host) { h.PendingLostCleanup = []LostWorkerCleanup{{WorkerID: "w"}} },
		"does not identify the machine": func(h *Host) { h.MachineFingerprints = nil },
	} {
		h := verifiedHost()
		h.Sleep = &SleepRequest{RequestedAt: sleepNow} // Its own request must not count.
		change(&h)
		if hold := h.IdleSleepHold(sleepNow); want == "" && hold != "" || !strings.Contains(hold, want) {
			t.Errorf("hold %q, want %q", hold, want)
		}
	}
	// A clock that was set back makes the age of a heartbeat unknown.
	h := verifiedHost()
	if hold := h.IdleSleepHold(sleepNow.Add(-futureTolerance)); !strings.Contains(hold, "not reported") {
		t.Errorf("heartbeat from the future: hold %q", hold)
	}
	if hold := h.IdleSleepHold(sleepNow.Add(-time.Second)); hold != "" {
		t.Errorf("heartbeat that just arrived: hold %q", hold)
	}
	for minutes, ok := range map[int]bool{-1: false, 0: false, 9: false, 10: true, 10080: true, 10081: false} {
		if err := (IdleSleepSettings{AfterMinutes: minutes}).Validate(); (err == nil) != ok {
			t.Errorf("%d minutes: %v", minutes, err)
		}
	}
}

// A host that was only out of reach comes back in time too.
func TestWakeNeedsProofOfSleep(t *testing.T) {
	short := &MachineClock{BootID: awakeClock.BootID, SuspendedMillis: awakeClock.SuspendedMillis + minSuspended.Milliseconds() - 1}
	type beat struct {
		after   time.Duration
		machine []MachineFingerprint
		clock   *MachineClock
	}
	for name, tc := range map[string]struct {
		beats []beat
		want  bool
	}{
		"slept":             {[]beat{{0, sleepMachine, sleptClock}}, true},
		"restarted":         {[]beat{{0, sleepMachine, rebootedClock}}, false},
		"slept after boot":  {[]beat{{0, sleepMachine, &MachineClock{BootID: rebootedClock.BootID, SuspendedMillis: 60_000}}}, false},
		"was out of reach":  {[]beat{{0, sleepMachine, awakeClock}}, false},
		"reading error":     {[]beat{{0, sleepMachine, short}}, false},
		"slept, new agent":  {[]beat{{0, nil, nil}, {time.Second, sleepMachine, sleptClock}}, true},
		"agent restarted":   {[]beat{{0, nil, nil}, {time.Second, sleepMachine, awakeClock}}, false},
		"slept only later":  {[]beat{{0, sleepMachine, awakeClock}, {time.Second, sleepMachine, sleptClock}}, false},
		"proof came late":   {[]beat{{0, nil, nil}, {wakeProofTime, sleepMachine, sleptClock}}, false},
		"old agent":         {[]beat{{0, sleepMachine, nil}, {time.Second, sleepMachine, nil}}, false},
		"different machine": {[]beat{{0, nil, nil}, {time.Second, otherMachine, sleptClock}}, false},
		"settings changed":  {[]beat{{0, nil, nil}, {-1, nil, nil}, {time.Second, sleepMachine, sleptClock}}, false},
	} {
		h := wokenHost()
		for _, b := range tc.beats {
			if b.after < 0 {
				h.SetWakeSettings(&WakeSettings{MAC: "00:11:22:aa:bb:dd", ViaHostID: "pi"})
				continue
			}
			heartbeat(&h, sleepNow.Add(b.after), b.machine, b.clock)
		}
		if h.WakeIsVerified() != tc.want || h.WakeUnproven != nil && name != "old agent" {
			t.Errorf("%s: verified %t, want %t, unproven %+v", name, h.WakeIsVerified(), tc.want, h.WakeUnproven)
		}
	}
	if (*MachineClock)(nil).Valid() || (&MachineClock{BootID: "x"}).Valid() || (&MachineClock{BootID: awakeClock.BootID, SuspendedMillis: -1}).Valid() || !awakeClock.Valid() {
		t.Error("clock validation")
	}
}

func TestFailedWakeTurnsIdleSleepOff(t *testing.T) {
	h := verifiedHost()
	h.State, h.IdleSleep, h.WakeVerified = HostOffline, &IdleSleepSettings{AfterMinutes: 10}, nil
	h.WakeAttempt = &WakeAttempt{Deadline: sleepNow}
	if !h.DropFailedWake(sleepNow) || h.IdleSleep != nil || !h.IdleSleepStoppedAt.Equal(sleepNow) {
		t.Fatalf("host %+v", h)
	}
	if h.IdleSleepStoppedReason != WakeTimedOut {
		t.Fatalf("reason %q", h.IdleSleepStoppedReason)
	}
	if h.DropFailedWake(sleepNow.Add(1)) {
		t.Fatal("reported twice")
	}
	// The sender's own error is the reason, also before the deadline.
	h.IdleSleep, h.WakeAttempt = &IdleSleepSettings{AfterMinutes: 10}, &WakeAttempt{Deadline: sleepNow.Add(time.Hour), Error: "no route"}
	if !h.DropFailedWake(sleepNow) || !strings.Contains(h.IdleSleepStoppedReason, "no route") {
		t.Fatalf("reason %q", h.IdleSleepStoppedReason)
	}
	if h.WakeAttempt.Error = ""; h.WakeFailure(sleepNow) != "" {
		t.Fatal("a wake that is not over has failed")
	}
}

func TestIdleSleepBacksOffAfterFailures(t *testing.T) {
	h := Host{IdleSleep: &IdleSleepSettings{AfterMinutes: 30}}
	want := func(d time.Duration) {
		t.Helper()
		if got := h.IdleSleepWait(); got != d {
			t.Fatalf("wait %s, want %s", got, d)
		}
	}
	want(30 * time.Minute)
	for _, d := range []time.Duration{30 * time.Minute, time.Hour, 2 * time.Hour} {
		h.EndSleep(sleepNow, true)
		want(d)
	}
	h.CancelSleep(sleepNow.Add(1)) // Work came in between.
	want(2 * time.Hour)
	if !h.SleepEnded.At.Equal(sleepNow.Add(1)) {
		t.Fatal("the idle time does not start over")
	}
	for range 100 {
		h.EndSleep(sleepNow, true)
	}
	want(24 * time.Hour)
	h.IdleSleep = &IdleSleepSettings{AfterMinutes: MaxIdleSleepMinutes}
	want(7 * 24 * time.Hour)
	h.EndSleep(sleepNow, false)
	h.IdleSleep = &IdleSleepSettings{AfterMinutes: 30}
	want(30 * time.Minute)
}

func TestComparableMachines(t *testing.T) {
	dmi := []MachineFingerprint{{Source: MachineFingerprintDMIProductUUID, Hash: strings.Repeat("a", 64)}}
	if ComparableMachines(sleepMachine, dmi) || ComparableMachines(sleepMachine, nil) || ComparableMachines(nil, nil) {
		t.Fatal("machines without a common source were compared")
	}
	if !ComparableMachines(sleepMachine, otherMachine) || !ComparableMachines(append(dmi, sleepMachine...), otherMachine) {
		t.Fatal("machines with a common source were not compared")
	}
}

func TestSharedMachineID(t *testing.T) {
	id := func(source, digit string) MachineFingerprint {
		return MachineFingerprint{Source: source, Hash: strings.Repeat(digit, 64)}
	}
	mid, dmi := MachineFingerprintMachineID, MachineFingerprintDMIProductUUID
	for name, tc := range map[string]struct {
		a, b []MachineFingerprint
		want string
	}{
		"machine and container": {[]MachineFingerprint{id(mid, "a"), id(dmi, "1")}, []MachineFingerprint{id(mid, "b"), id(dmi, "1")}, dmi},
		"copied disk":           {[]MachineFingerprint{id(mid, "a"), id(dmi, "1")}, []MachineFingerprint{id(mid, "a"), id(dmi, "2")}, mid},
		"separate":              {[]MachineFingerprint{id(mid, "a"), id(dmi, "1")}, []MachineFingerprint{id(mid, "b"), id(dmi, "2")}, ""},
		"another source":        {[]MachineFingerprint{id(mid, "a")}, []MachineFingerprint{id(dmi, "a")}, ""},
		"unknown":               {nil, nil, ""},
	} {
		if got := SharedMachineID(tc.a, tc.b); got != tc.want || SharedMachineID(tc.b, tc.a) != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
