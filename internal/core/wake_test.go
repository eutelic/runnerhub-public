package core

import (
	"testing"
	"time"
)

func TestNormalizeMAC(t *testing.T) {
	for in, want := range map[string]string{
		"00:11:22:AA:BB:CC":       "00:11:22:aa:bb:cc",
		"00-11-22-aa-bb-cc":       "00:11:22:aa:bb:cc",
		"0011.22aa.bbcc":          "00:11:22:aa:bb:cc",
		"":                        "",
		"00:11:22:aa:bb":          "",
		"00:11:22:aa:bb:cg":       "",
		"00:11:22:aa:bb:cc:dd:ee": "",
		"00:00:00:00:00:00":       "",
		"ff:ff:ff:ff:ff:ff":       "",
		"01:00:5e:00:00:01":       "",
		"192.0.2.1":               "",
	} {
		if got, err := NormalizeMAC(in); got != want || (err == nil) != (want != "") {
			t.Errorf("NormalizeMAC(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestWakeState(t *testing.T) {
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	for name, tc := range map[string]struct {
		host Host
		want string
	}{
		"none":     {Host{State: HostOffline}, ""},
		"waking":   {Host{State: HostOffline, WakeAttempt: &WakeAttempt{Deadline: now.Add(time.Second)}}, WakeWaking},
		"timeout":  {Host{State: HostOffline, WakeAttempt: &WakeAttempt{Deadline: now}}, WakeFailed},
		"error":    {Host{State: HostOffline, WakeAttempt: &WakeAttempt{Deadline: now.Add(time.Hour), Error: "x"}}, WakeFailed},
		"archived": {Host{State: HostArchived, WakeAttempt: &WakeAttempt{Deadline: now}}, ""},
	} {
		if got := tc.host.WakeState(now); got != tc.want {
			t.Errorf("%s: %q, want %q", name, got, tc.want)
		}
	}
}
