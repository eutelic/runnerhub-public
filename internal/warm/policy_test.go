package warm

import (
	"reflect"
	"strings"
	"testing"
	"time"
)

var start = time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)

func every(gap time.Duration, count int, last time.Time) []time.Time {
	out := make([]time.Time, count)
	for i := range out {
		out[i] = last.Add(-time.Duration(i) * gap)
	}
	return out
}

func coldStarts(d time.Duration, n int) []time.Duration {
	out := make([]time.Duration, n)
	for i := range out {
		out[i] = d
	}
	return out
}

func TestDecideTargets(t *testing.T) {
	pairs := append(every(10*time.Minute, 12, start), every(10*time.Minute, 12, start.Add(-10*time.Second))...)
	for _, tc := range []struct {
		name     string
		in       Input
		want     int
		mode     string
		contains string
	}{
		{"steady", Input{Cap: 2, Arrivals: every(5*time.Minute, 24, start), ColdStarts: coldStarts(time.Minute, 5)}, 1, ModeAdaptive, "12 job arrivals"},
		{"pairs", Input{Cap: 2, Arrivals: pairs, ColdStarts: coldStarts(time.Minute, 5)}, 2, ModeAdaptive, "justify 2"},
		{"hard maximum", Input{Cap: 1, Arrivals: pairs, ColdStarts: coldStarts(time.Minute, 5)}, 1, ModeAdaptive, ""},
		{"cap of zero", Input{Cap: 0, Static: 1, Arrivals: pairs, ColdStarts: coldStarts(time.Minute, 5)}, 0, ModeAdaptive, ""},
		{"negative cap", Input{Cap: -1, Static: 1}, 0, ModeStatic, ""},
		{"fast cold start is not worth it", Input{Cap: 2, Arrivals: every(5*time.Minute, 24, start), ColdStarts: coldStarts(5*time.Second, 5)}, 0, ModeAdaptive, ""},
		{"slow cold start stays bounded", Input{Cap: 2, Arrivals: every(45*time.Minute, 24, start), ColdStarts: coldStarts(time.Hour, 5)}, 0, ModeAdaptive, ""},
		{"quiet ignores the static setting", Input{Cap: 2, Static: 2, Arrivals: every(3*time.Hour, 24, start), ColdStarts: coldStarts(time.Minute, 5)}, 0, ModeAdaptive, ""},
		{"no data", Input{Cap: 2, Static: 1}, 1, ModeStatic, "0 of 10 jobs"},
		{"too few jobs", Input{Cap: 2, Arrivals: every(time.Minute, 9, start), ColdStarts: coldStarts(time.Minute, 5)}, 0, ModeStatic, "9 of 10 jobs"},
		{"too few cold starts", Input{Cap: 2, Static: 1, Arrivals: every(time.Minute, 60, start), ColdStarts: coldStarts(time.Minute, 4)}, 1, ModeStatic, "4 of 5"},
		{"old jobs are not data", Input{Cap: 2, Static: 1, Arrivals: every(time.Minute, 60, start.Add(-Lookback)), ColdStarts: coldStarts(time.Minute, 5)}, 1, ModeStatic, ""},
		{"future jobs are not data", Input{Cap: 2, Static: 1, Arrivals: every(time.Second, 60, start.Add(time.Hour)), ColdStarts: coldStarts(time.Minute, 5)}, 1, ModeStatic, ""},
		{"suppressed", Input{Cap: 2, Static: 2, Suppressed: "host is draining", Arrivals: pairs, ColdStarts: coldStarts(time.Minute, 5)}, 0, ModeSuppressed, "host is draining"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.in.Now = start
			got, state := Decide(tc.in, State{})
			if got.Target != tc.want || got.Mode != tc.mode || !strings.Contains(got.Reason, tc.contains) || state.Target != tc.want {
				t.Fatalf("got %+v state %+v; want %d %s", got, state, tc.want, tc.mode)
			}
			if again, _ := Decide(tc.in, State{}); !reflect.DeepEqual(got, again) {
				t.Fatalf("not deterministic: %+v and %+v", got, again)
			}
		})
	}
}

// Jobs stop. The runner stays for the hold gap plus LowerAfter and no longer,
// however often the policy is asked.
func TestDecideHoldsThenLowers(t *testing.T) {
	arrivals := every(5*time.Minute, 24, start)
	for _, step := range []time.Duration{time.Second, 30 * time.Second, time.Minute} {
		state := State{}
		var dropped time.Duration
		for at := time.Duration(0); at <= time.Hour; at += step {
			var d Decision
			d, state = Decide(Input{Now: start.Add(at), Cap: 2, Arrivals: arrivals, ColdStarts: coldStarts(time.Minute, 5)}, state)
			if d.Target == 0 {
				dropped = at
				break
			}
		}
		want := 30*time.Minute + LowerAfter
		if dropped < want || dropped > want+2*step {
			t.Fatalf("step %s: dropped after %s, want about %s", step, dropped, want)
		}
	}
}

// Arrivals between the raise and hold limits change nothing in either direction.
func TestDecideHysteresisBand(t *testing.T) {
	in := Input{Now: start, Cap: 2, Arrivals: every(25*time.Minute, 24, start), ColdStarts: coldStarts(time.Minute, 5)}
	// Two or three arrivals an hour: a gap of 20 to 30 minutes.
	in.Arrivals = append(every(25*time.Minute, 2, start), every(3*time.Hour, 20, start.Add(-3*time.Hour))...)
	for _, target := range []int{0, 1} {
		state := State{Target: target}
		for at := time.Duration(0); at < 10*time.Minute; at += time.Minute {
			in.Now = start.Add(at)
			var d Decision
			if d, state = Decide(in, state); d.Target != target {
				t.Fatalf("target moved from %d to %d after %s: %s", target, d.Target, at, d.Reason)
			}
		}
	}
}

func TestDecideSuppressionDropsAtOnceAndDelaysTheNextRaise(t *testing.T) {
	in := Input{Now: start, Cap: 2, Arrivals: every(5*time.Minute, 24, start), ColdStarts: coldStarts(time.Minute, 5)}
	d, state := Decide(in, State{})
	if d.Target != 1 {
		t.Fatalf("no reserve before suppression: %+v", d)
	}
	in.Now, in.Suppressed = start.Add(time.Second), "contention"
	if d, state = Decide(in, state); d.Target != 0 || state.Target != 0 {
		t.Fatalf("suppression did not drop to zero: %+v", d)
	}
	in.Suppressed = ""
	in.Now = in.Now.Add(RaiseAfter - time.Second)
	if d, state = Decide(in, state); d.Target != 0 {
		t.Fatalf("raised during the cooldown: %+v", d)
	}
	in.Now = in.Now.Add(time.Second)
	if d, _ = Decide(in, state); d.Target != 1 {
		t.Fatalf("did not recover after the cooldown: %+v", d)
	}
}

func TestDecideAppliesALoweredCapAtOnce(t *testing.T) {
	in := Input{Now: start, Cap: 1, Arrivals: every(5*time.Second, 700, start), ColdStarts: coldStarts(time.Minute, 5)}
	if d, _ := Decide(in, State{Target: 2, ChangedAt: start}); d.Target != 1 {
		t.Fatalf("cap ignored: %+v", d)
	}
}

// The machine clock can be corrected by hours in either direction. The target
// must follow after the usual delays, not when the clock catches up.
func TestDecideSurvivesClockChanges(t *testing.T) {
	busy, quiet := every(5*time.Minute, 2000, start.Add(48*time.Hour)), every(3*time.Hour, 60, start.Add(48*time.Hour))
	for _, shift := range []time.Duration{-24 * time.Hour, 24 * time.Hour} {
		for _, tc := range []struct {
			name     string
			arrivals []time.Time
			state    State
			want     int
			within   time.Duration
		}{
			{"raise", busy, State{ChangedAt: start}, 1, RaiseAfter},
			{"lower", quiet, State{Target: 1, ChangedAt: start, LowSince: start}, 0, LowerAfter},
		} {
			state := tc.state
			var d Decision
			for at := time.Duration(0); at <= tc.within; at += time.Minute {
				d, state = Decide(Input{Now: start.Add(shift + at), Cap: 2, Arrivals: tc.arrivals, ColdStarts: coldStarts(time.Minute, 5)}, state)
			}
			if d.Target != tc.want {
				t.Errorf("%s after a change of %s: %+v", tc.name, shift, d)
			}
		}
	}
}
