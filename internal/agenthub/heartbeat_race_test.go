//go:build !localtest

package agenthub

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

// interleavingStore lets a concurrent operator write land after a heartbeat
// has read the host row but before it persists its update.
type interleavingStore struct {
	*store.SQLite
	between func()
	calls   int
}

func (s *interleavingStore) UpdateHost(ctx context.Context, id string, mutate func(*core.Host) error) (core.Host, error) {
	return s.SQLite.UpdateHost(ctx, id, func(h *core.Host) error {
		s.calls++
		if s.calls == 1 && s.between != nil {
			s.between()
		}
		return mutate(h)
	})
}

func TestHeartbeatDoesNotRevertConcurrentDrainOrOperatorEdits(t *testing.T) {
	ctx := context.Background()
	sqlite, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	st := &interleavingStore{SQLite: sqlite}
	h, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	caps := provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}
	res, err := h.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "race-host", Provider: "docker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}

	st.between = func() {
		host, err := sqlite.GetHost(ctx, res.HostID)
		if err != nil {
			t.Fatal(err)
		}
		host.State = core.HostDraining
		host.Priority = 42
		host.UserTags = map[string]string{"lane": "gpu"}
		if err := sqlite.UpsertHost(ctx, host); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: res.HostID, Capabilities: caps, AgentVersion: "v-new"}); err != nil {
		t.Fatal(err)
	}

	got, err := sqlite.GetHost(ctx, res.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.HostDraining {
		t.Fatalf("state=%s, want draining preserved across concurrent heartbeat", got.State)
	}
	if got.Priority != 42 || got.UserTags["lane"] != "gpu" || got.Tags["lane"] != "gpu" {
		t.Fatalf("operator edits lost: priority=%d userTags=%v tags=%v", got.Priority, got.UserTags, got.Tags)
	}
	if got.AgentVersion != "v-new" {
		t.Fatalf("heartbeat fields not applied: agentVersion=%q", got.AgentVersion)
	}
	if st.calls < 2 {
		t.Fatalf("heartbeat update did not retry after concurrent write (calls=%d)", st.calls)
	}
}

func newInterleavingHub(t *testing.T, name string) (*interleavingStore, *Hub, string, provider.Capabilities) {
	t.Helper()
	sqlite, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sqlite.Close() })
	st := &interleavingStore{SQLite: sqlite}
	h, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	caps := provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}
	res, err := h.Enroll(context.Background(), "0123456789abcdef", agent.EnrollRequest{Name: name, Provider: "docker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	return st, h, res.HostID, caps
}

func TestHeartbeatRejectsHostArchivedConcurrently(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, caps := newInterleavingHub(t, "gone-host")
	// Archive lands after the heartbeat read the row but before it writes.
	st.between = func() {
		if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
			host.State = core.HostArchived
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	err := h.Heartbeat(ctx, agent.Heartbeat{HostID: hostID, Capabilities: caps})
	if !errors.Is(err, errArchivedHeartbeat) {
		t.Fatalf("heartbeat err=%v, want archived-host rejection", err)
	}
	got, err := st.GetHost(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.HostArchived {
		t.Fatalf("state=%s, want archived to remain", got.State)
	}
}

func TestMarkStaleDoesNotOverwriteConcurrentHeartbeat(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, caps := newInterleavingHub(t, "fresh-host")
	host, err := st.GetHost(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	host.LastSeenAt = time.Now().UTC().Add(-10 * time.Minute)
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	// A heartbeat lands after MarkStale listed the host as stale.
	st.between = func() {
		st.between = nil
		if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: hostID, Capabilities: caps}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.MarkStale(ctx, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetHost(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.HostOnline || time.Since(got.LastSeenAt) > time.Minute {
		t.Fatalf("fresh heartbeat overwritten: state=%s lastSeen=%s", got.State, got.LastSeenAt)
	}
}

func TestMarkStaleDoesNotOverwriteConcurrentDrain(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, _ := newInterleavingHub(t, "draining-host")
	host, err := st.GetHost(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	host.LastSeenAt = time.Now().UTC().Add(-10 * time.Minute)
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	st.between = func() {
		if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
			host.State = core.HostDraining
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.MarkStale(ctx, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetHost(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.HostDraining {
		t.Fatalf("state=%s, want concurrent drain preserved", got.State)
	}
}

func TestHeartbeatDoesNotRevertConcurrentErrorState(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, caps := newInterleavingHub(t, "error-host")
	// An operator marks the host as errored after the heartbeat read it online.
	st.between = func() {
		if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
			host.State = core.HostError
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: hostID, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetHost(ctx, hostID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != core.HostError {
		t.Fatalf("state=%s, want operator error state preserved", got.State)
	}
}

func TestHeartbeatBringsOfflineHostOnline(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, caps := newInterleavingHub(t, "offline-host")
	if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
		host.State = core.HostOffline
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: hostID, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetHost(ctx, hostID); got.State != core.HostOnline {
		t.Fatalf("state=%s, want online after heartbeat", got.State)
	}
}

func TestMarkStaleKeepsErrorStateThroughReturningHeartbeat(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, caps := newInterleavingHub(t, "errored-stale-host")
	if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
		host.State = core.HostError
		host.LastSeenAt = time.Now().UTC().Add(-10 * time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.MarkStale(ctx, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if err := h.Heartbeat(ctx, agent.Heartbeat{HostID: hostID, Capabilities: caps}); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetHost(ctx, hostID); got.State != core.HostError {
		t.Fatalf("state=%s, want operator error state kept through stale marking and heartbeat", got.State)
	}
}

func TestMarkStaleDoesNotOverwriteConcurrentErrorState(t *testing.T) {
	ctx := context.Background()
	st, h, hostID, _ := newInterleavingHub(t, "racing-error-host")
	if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
		host.LastSeenAt = time.Now().UTC().Add(-10 * time.Minute)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st.calls = 0
	st.between = func() {
		st.between = nil
		if _, err := st.SQLite.UpdateHost(ctx, hostID, func(host *core.Host) error {
			host.State = core.HostError
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.MarkStale(ctx, 30*time.Second); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.GetHost(ctx, hostID); got.State != core.HostError {
		t.Fatalf("state=%s, want concurrent error state preserved", got.State)
	}
}
