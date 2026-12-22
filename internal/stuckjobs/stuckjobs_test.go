package stuckjobs

import (
	"testing"
	"time"
)

func TestEvaluate(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	p := DefaultPolicy()
	pool := []string{"linux-small", "linux", "self-hosted"}
	old := Job{Labels: []string{"self-hosted", "linux", "linux-small"}, QueuedAt: now.Add(-10 * time.Minute)}
	fresh := Job{Labels: []string{"linux-small"}, QueuedAt: now.Add(-1 * time.Minute)}

	cases := []struct {
		name     string
		job      Job
		poolLbls []string
		assigned bool
		retrig   int
		want     Decision
	}{
		{"old and unmatched", Job{Labels: []string{"gpu"}, QueuedAt: old.QueuedAt}, pool, false, 0, DecisionIgnore},
		{"declared generic label", Job{Labels: []string{"linux"}, QueuedAt: old.QueuedAt}, pool, false, 0, DecisionRetrigger},
		{"undeclared os label", Job{Labels: []string{"linux-small", "windows"}, QueuedAt: old.QueuedAt}, pool, false, 0, DecisionIgnore},
		{"no labels", Job{QueuedAt: old.QueuedAt}, pool, false, 0, DecisionIgnore},
		{"unknown queue time", Job{Labels: []string{"linux-small"}}, pool, false, 0, DecisionWait},
		{"fresh", fresh, pool, false, 0, DecisionWait},
		{"old but assigned", old, pool, true, 0, DecisionWait},
		{"old and unassigned", old, pool, false, 0, DecisionRetrigger},
		{"old at retry cap", old, pool, false, 2, DecisionGiveUp},
		{"label case-insensitive", Job{Labels: []string{"Linux-Small"}, QueuedAt: old.QueuedAt}, pool, false, 0, DecisionRetrigger},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Evaluate(tc.job, tc.poolLbls, tc.assigned, tc.retrig, now, p); got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
		})
	}
}
