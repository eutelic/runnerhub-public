package agenthub

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func TestWakeCommandIsNotDeliveredLate(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	var results []agent.CommandResult
	h.SetResultHandler(func(_ context.Context, _ string, r agent.CommandResult) error {
		results = append(results, r)
		return nil
	})
	enqueue := func(id string) {
		t.Helper()
		if err := h.Enqueue("via", agent.Command{ID: id, WorkerID: id, Type: agent.CommandWakeHost, WakeHost: &agent.WakeHostSpec{MAC: "00:11:22:aa:bb:cc"}}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue("prompt")
	now = now.Add(wakeCommandTTL)
	if got := h.Next("via"); len(got) != 1 || got[0].WakeHost == nil || got[0].WakeHost.MAC != "00:11:22:aa:bb:cc" {
		t.Fatalf("command not delivered: %+v", got)
	}
	if err := h.HandleResult(t.Context(), "via", agent.CommandResult{CommandID: "prompt", WorkerID: "prompt", OK: true}); err != nil {
		t.Fatal(err)
	}
	enqueue("late")
	now = now.Add(wakeCommandTTL + time.Second)
	if got := h.Next("via"); len(got) != 0 {
		t.Fatalf("late command delivered: %+v", got)
	}
	if len(results) != 2 || results[1].CommandID != "late" || results[1].OK || !strings.Contains(results[1].SafeError, "too late") {
		t.Fatalf("results %+v", results)
	}
	if rec, err := st.GetCommand(t.Context(), "late"); err != nil || rec.AckedAt.IsZero() {
		t.Fatalf("late command stays queued: %+v %v", rec, err)
	}
}

func TestUnconfirmedWakeCommandIsNotCalledLate(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	var reasons []string
	h.SetResultHandler(func(_ context.Context, _ string, r agent.CommandResult) error {
		reasons = append(reasons, r.SafeError)
		return nil
	})
	if err := h.Enqueue("via", agent.Command{ID: "c", WorkerID: "c", Type: agent.CommandWakeHost}); err != nil {
		t.Fatal(err)
	}
	if got := h.Next("via"); len(got) != 1 {
		t.Fatalf("command not delivered: %+v", got)
	}
	now = now.Add(wakeCommandTTL + time.Second)
	if got := h.Next("via"); len(got) != 0 {
		t.Fatalf("command redelivered after its time: %+v", got)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "did not confirm sending") {
		t.Fatalf("reasons %q", reasons)
	}
}

func TestHeartbeatEndsWakeAttempt(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	settings := &core.WakeSettings{MAC: "00:11:22:aa:bb:cc", ViaHostID: "via"}
	if err := st.UpsertHost(t.Context(), core.Host{ID: "h", State: core.HostOffline, WakeSettings: settings, WakeAttempt: &core.WakeAttempt{CommandID: "c"}}); err != nil {
		t.Fatal(err)
	}
	if err := h.Enqueue("via", agent.Command{ID: "c", WorkerID: "c", Type: agent.CommandWakeHost}); err != nil {
		t.Fatal(err)
	}
	if err := h.Heartbeat(t.Context(), agent.Heartbeat{HostID: "h"}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetHost(t.Context(), "h")
	if err != nil || got.State != core.HostOnline || got.WakeAttempt != nil || got.WakeSettings == nil || *got.WakeSettings != *settings {
		t.Fatalf("host after heartbeat: %+v %v", got, err)
	}
	if left := h.Next("via"); len(left) != 0 {
		t.Fatalf("wake command outlived the attempt: %+v", left)
	}
}

func TestWakeCommandDoesNotWaitForMutations(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	enqueue := func(id string, typ agent.CommandType) {
		t.Helper()
		now = now.Add(time.Second)
		if err := h.Enqueue("via", agent.Command{ID: id, WorkerID: id, Type: typ}); err != nil {
			t.Fatal(err)
		}
	}
	poll := func(opts PollOptions, want ...string) {
		t.Helper()
		var got []string
		for _, c := range h.NextWithOptions("via", opts) {
			got = append(got, c.ID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%+v returned %v, want %v", opts, got, want)
		}
	}
	for _, id := range []string{"create-1", "create-2", "create-3"} {
		enqueue(id, agent.CommandCreate)
	}
	enqueue("inspect", agent.CommandInspect)
	enqueue("wake-1", agent.CommandWakeHost)
	// Older mutations are queued. One still runs at a time, in its own slot.
	poll(PollOptions{Limit: 2, ReserveMutationSlot: true}, "wake-1", "create-1")
	enqueue("wake-2", agent.CommandWakeHost)
	// All inspect slots are busy: the only slot left is for a mutation.
	poll(PollOptions{Limit: 1, ReserveMutationSlot: true}, "create-2")
	// A create is in flight.
	poll(PollOptions{Limit: 8, InspectOnly: true}, "wake-2", "inspect")
	enqueue("wake-3", agent.CommandWakeHost)
	// Agents without concurrency take one command at a time.
	poll(PollOptions{Limit: 1}, "wake-3")
	poll(PollOptions{Limit: 1}, "create-3")
}

func TestHeartbeatRecordsAutomaticWake(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	for id, attempt := range map[string]core.WakeAttempt{
		"auto":   {Reason: "for queued jobs", RequestedAt: now, Deadline: now.Add(time.Minute), AutoAttempts: 2},
		"manual": {RequestedAt: now, Deadline: now.Add(time.Minute)},
		// By hand, after two automatic attempts failed.
		"counted": {RequestedAt: now, Deadline: now.Add(time.Minute), AutoAttempts: 2},
		"late":    {Reason: "for queued jobs", RequestedAt: now, Deadline: now, AutoAttempts: 2},
	} {
		if err := st.UpsertHost(t.Context(), core.Host{ID: id, State: core.HostOffline, WakeAttempt: &attempt}); err != nil {
			t.Fatal(err)
		}
		if err := h.Heartbeat(t.Context(), agent.Heartbeat{HostID: id}); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetHost(t.Context(), id)
		if err != nil || got.WakeAttempt != nil || (got.LastAutoWake != nil) != (id != "manual") || !got.WokeAt.Equal(now) {
			t.Fatalf("%s: %+v %v", id, got, err)
		}
		if r := got.LastAutoWake; r != nil && (r.Attempts != 2 || r.Late != (id != "auto")) {
			t.Fatalf("%s: record %+v", id, r)
		}
		// A stale full write must not lose the record.
		stale := got
		stale.LastAutoWake, stale.WokeAt = nil, time.Time{}
		if err := st.UpsertHost(t.Context(), stale); err != nil {
			t.Fatal(err)
		}
		if got, err = st.GetHost(t.Context(), id); err != nil || (got.LastAutoWake != nil) != (id != "manual") || !got.WokeAt.Equal(now) {
			t.Fatalf("%s after a stale write: %+v %v", id, got, err)
		}
	}
}
