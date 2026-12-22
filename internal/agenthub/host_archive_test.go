package agenthub

import (
	"context"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestArchivingOldEnrollmentRevokesAgentAuthentication(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	caps := provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}
	enrollment, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "compute", Provider: "docker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	if !hub.Authenticate(enrollment.HostID, enrollment.AgentToken) {
		t.Fatal("newly enrolled agent should authenticate")
	}
	host, err := st.GetHost(ctx, enrollment.HostID)
	if err != nil {
		t.Fatal(err)
	}
	host.State = core.HostOffline
	host.LastSeenAt = time.Now().Add(-24 * time.Hour)
	if err := st.UpsertHost(ctx, host); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ArchiveHost(ctx, enrollment.HostID, "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if hub.Authenticate(enrollment.HostID, enrollment.AgentToken) {
		t.Fatal("archived host token still authenticates")
	}
	if err := hub.Heartbeat(ctx, agent.Heartbeat{HostID: enrollment.HostID, Capabilities: caps}); err == nil {
		t.Fatal("archived host heartbeat unexpectedly succeeded")
	}
}

func TestMarkStaleMarksLiveHostsPastArchivedAndSkipsDraining(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	caps := provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}

	liveEnroll, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "live-stale", Provider: "docker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	drainingEnroll, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "draining-stale", Provider: "docker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}
	archivedEnroll, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "archived-first", Provider: "docker", Capabilities: caps})
	if err != nil {
		t.Fatal(err)
	}

	staleAt := time.Now().Add(-10 * time.Minute)

	liveHost, err := st.GetHost(ctx, liveEnroll.HostID)
	if err != nil {
		t.Fatal(err)
	}
	liveHost.State = core.HostOnline
	liveHost.LastSeenAt = staleAt
	if err := st.UpsertHost(ctx, liveHost); err != nil {
		t.Fatal(err)
	}

	drainingHost, err := st.GetHost(ctx, drainingEnroll.HostID)
	if err != nil {
		t.Fatal(err)
	}
	drainingHost.State = core.HostDraining
	drainingHost.LastSeenAt = staleAt
	if err := st.UpsertHost(ctx, drainingHost); err != nil {
		t.Fatal(err)
	}

	// Archive last so its updated_at sorts ahead of the stale live and draining hosts.
	archivedHost, err := st.GetHost(ctx, archivedEnroll.HostID)
	if err != nil {
		t.Fatal(err)
	}
	archivedHost.State = core.HostOffline
	archivedHost.LastSeenAt = staleAt
	if err := st.UpsertHost(ctx, archivedHost); err != nil {
		t.Fatal(err)
	}
	if _, err := st.ArchiveHost(ctx, archivedEnroll.HostID, "", time.Now()); err != nil {
		t.Fatal(err)
	}

	listed, err := st.ListHosts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) < 3 || listed[0].ID != archivedEnroll.HostID {
		t.Fatalf("expected archived host first in ListHosts, got %+v", listed)
	}

	if err := hub.MarkStale(ctx, 30*time.Second); err != nil {
		t.Fatalf("MarkStale returned error: %v", err)
	}

	gotLive, err := st.GetHost(ctx, liveEnroll.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if gotLive.State != core.HostOffline {
		t.Fatalf("live host state = %s, want %s", gotLive.State, core.HostOffline)
	}

	gotDraining, err := st.GetHost(ctx, drainingEnroll.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if gotDraining.State != core.HostDraining {
		t.Fatalf("draining host state = %s, want %s", gotDraining.State, core.HostDraining)
	}

	gotArchived, err := st.GetHost(ctx, archivedEnroll.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if gotArchived.State != core.HostArchived {
		t.Fatalf("archived host state = %s, want %s", gotArchived.State, core.HostArchived)
	}
}
