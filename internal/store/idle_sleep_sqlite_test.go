//go:build !localtest

package store

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
)

func TestIdleSleepStateSurvivesStaleWrites(t *testing.T) {
	ctx := t.Context()
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 1, 5, 12, 0, 0, 0, time.UTC)
	stale := core.Host{ID: "h", State: core.HostOnline}
	if err := st.UpsertHost(ctx, stale); err != nil {
		t.Fatal(err)
	}
	want, err := st.UpdateHost(ctx, "h", func(h *core.Host) error {
		h.IdleSleep = &core.IdleSleepSettings{AfterMinutes: 30}
		h.WakeVerified = &core.WakeVerification{At: now, ViaHostID: "pi", MAC: "00:11:22:aa:bb:cc"}
		h.WakeVerifiedMachine = []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)}}
		h.Sleep = &core.SleepRequest{CommandID: "s", RequestedAt: now, AcceptedAt: now}
		h.SleepEnded = &core.SleepEnding{At: now, Failures: 2}
		h.IdleSleepStoppedAt, h.IdleSleepStoppedReason = now, "why"
		h.MachineClock = &core.SeenMachineClock{MachineClock: core.MachineClock{BootID: "b", SuspendedMillis: 1}, At: now}
		h.WakeUnproven = &core.UnprovenWake{WakeVerification: *h.WakeVerified, Before: h.MachineClock.MachineClock, Machine: h.WakeVerifiedMachine}
		h.Rejoin = &core.RejoinCredential{Since: now}
		return nil
	})
	if err != nil || want.Unavailable == nil || want.Unavailable.Kind != core.UnavailableSleep {
		t.Fatalf("a host that goes to sleep takes work: %+v %v", want, err)
	}
	if err := st.UpsertHost(ctx, stale); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetHost(ctx, "h")
	if err != nil || !reflect.DeepEqual(got.IdleSleep, want.IdleSleep) || !reflect.DeepEqual(got.WakeVerified, want.WakeVerified) ||
		!reflect.DeepEqual(got.WakeVerifiedMachine, want.WakeVerifiedMachine) || !reflect.DeepEqual(got.Sleep, want.Sleep) ||
		!reflect.DeepEqual(got.SleepEnded, want.SleepEnded) || !got.IdleSleepStoppedAt.Equal(now) || got.IdleSleepStoppedReason != "why" || !reflect.DeepEqual(got.MachineClock, want.MachineClock) ||
		!reflect.DeepEqual(got.WakeUnproven, want.WakeUnproven) || !reflect.DeepEqual(got.Rejoin, want.Rejoin) || got.Rejoin == nil {
		t.Fatalf("lost by a stale write: %+v %v", got, err)
	}
	if b, err := json.Marshal(got); err != nil || strings.Contains(string(b), "machineClock") || strings.Contains(string(b), "wakeUnproven") || strings.Contains(string(b), "rejoin") {
		t.Fatalf("the API would return %s %v", b, err)
	}
}

func TestCountPendingCommands(t *testing.T) {
	ctx := t.Context()
	st, err := OpenSQLite(filepath.Join(t.TempDir(), "runnerhub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	for id, host := range map[string]string{"a": "h", "b": "h", "c": "other"} {
		if err := st.EnqueueCommand(ctx, host, agent.Command{ID: id, WorkerID: id, Type: agent.CommandInspect}); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.AckCommand(ctx, "a", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, err := st.CountPendingCommands(ctx, "h"); err != nil || n != 1 {
		t.Fatalf("%d pending, %v", n, err)
	}
}
