package agenthub

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestSleepResultIsNeverConfirmedTwice(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	if err := h.Enqueue("nas", agent.Command{ID: "s", WorkerID: "s", Type: agent.CommandSleepHost}); err != nil {
		t.Fatal(err)
	}
	ready := agent.CommandResult{CommandID: "s", WorkerID: "s", OK: true}
	if err := h.HandleResult(t.Context(), "nas", ready); err == nil {
		t.Fatal("confirmed although nothing decides about it")
	}
	answer := errors.New("stay awake")
	h.SetResultHandler(func(context.Context, string, agent.CommandResult) error { return answer })
	if err := h.HandleResult(t.Context(), "nas", ready); !errors.Is(err, answer) {
		t.Fatalf("refusal was lost: %v", err)
	}
	answer = nil
	if err := h.HandleResult(t.Context(), "nas", ready); err != nil {
		t.Fatal(err)
	}
	if err := h.HandleResult(t.Context(), "nas", ready); err == nil {
		t.Fatal("a repeated result was confirmed")
	}
}

func TestSleepCommandIsNotDeliveredLate(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 0, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	var reasons []string
	h.SetResultHandler(func(_ context.Context, _ string, r agent.CommandResult) error {
		if r.OK {
			t.Error("a late command was reported as OK")
		}
		reasons = append(reasons, r.SafeError)
		return nil
	})
	if err := h.Enqueue("nas", agent.Command{ID: "s", WorkerID: "s", Type: agent.CommandSleepHost}); err != nil {
		t.Fatal(err)
	}
	now = now.Add(sleepCommandTTL + time.Second)
	if got := h.Next("nas"); len(got) != 0 {
		t.Fatalf("late command delivered: %+v", got)
	}
	if len(reasons) != 1 || !strings.Contains(reasons[0], "in time") {
		t.Fatalf("reasons %q", reasons)
	}
	if n, err := st.(store.PendingCommandCounter).CountPendingCommands(t.Context(), "nas"); err != nil || n != 0 {
		t.Fatalf("%d pending commands, %v", n, err)
	}
}

func TestHeartbeatVerifiesWakeAndEndsSleep(t *testing.T) {
	h, st := newTestHub(t)
	defer st.Close()
	now := time.Date(2026, 8, 9, 12, 0, 0, 0, time.UTC)
	h.now = func() time.Time { return now }
	machine := []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)}}
	if err := st.UpsertHost(t.Context(), core.Host{ID: "nas", State: core.HostOffline, LastSeenAt: now.Add(-time.Hour), MachineFingerprints: machine,
		WakeSettings: &core.WakeSettings{MAC: "00:11:22:aa:bb:cc", ViaHostID: "pi"},
		Sleep:        &core.SleepRequest{CommandID: "s", RequestedAt: now.Add(-time.Hour), AcceptedAt: now.Add(-time.Hour)},
		MachineClock: &core.SeenMachineClock{MachineClock: core.MachineClock{BootID: strings.Repeat("c", 64)}, At: now.Add(-time.Hour)},
		WakeAttempt:  &core.WakeAttempt{CommandID: "c", RequestedAt: now.Add(-20 * time.Second), SentAt: now.Add(-19 * time.Second), Deadline: now.Add(time.Minute)},
	}); err != nil {
		t.Fatal(err)
	}
	clock := core.MachineClock{BootID: strings.Repeat("c", 64), SuspendedMillis: 60_000}
	beat := func(machine []core.MachineFingerprint) core.Host {
		t.Helper()
		if err := h.Heartbeat(t.Context(), agent.Heartbeat{HostID: "nas", MachineFingerprints: machine, MachineClock: &clock}); err != nil {
			t.Fatal(err)
		}
		got, err := st.GetHost(t.Context(), "nas")
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := beat(nil); !got.WakeIsVerified() || got.Sleep != nil || got.State != core.HostOnline || !got.WakeVerified.At.Equal(now) {
		t.Fatalf("host %+v", got)
	}
	if got := beat(machine); !got.WakeIsVerified() {
		t.Fatal("the same machine lost its verification")
	}
	if got := beat([]core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("b", 64)}}); got.WakeVerified != nil {
		t.Fatal("another machine kept the verification")
	}
	audits, err := st.ListAudit(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	var seen []string
	for _, a := range audits {
		seen = append(seen, a.Action+" "+a.Result)
	}
	if got := strings.Join(seen, ", "); got != "verify_host_wake error, verify_host_wake ok, end_host_sleep ok" {
		t.Fatalf("audit %s", got)
	}
}
