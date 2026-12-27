package agenthub

import (
	"bytes"
	"context"
	"errors"
	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
	"log"
	"os"
	"strings"
	"testing"
	"time"
)

func TestEnrollAndHeartbeat(t *testing.T) {
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	h, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	req := agent.EnrollRequest{Name: "lab", Provider: "docker", PlacementDomainID: "machine-01", Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}}
	res, err := h.Enroll(context.Background(), "0123456789abcdef", req)
	if err != nil {
		t.Fatal(err)
	}
	if res.HostID == "" || !h.Authenticate(res.HostID, res.AgentToken) {
		t.Fatal("enrolled token did not authenticate")
	}
	stored, err := st.GetHost(context.Background(), res.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.PlacementDomainID != "machine-01" {
		t.Fatalf("enrollment placement domain=%q", stored.PlacementDomainID)
	}
	if err := h.Heartbeat(context.Background(), agent.Heartbeat{HostID: res.HostID, Capabilities: req.Capabilities}); err != nil {
		t.Fatal(err)
	}
}
func TestSameHostnameEnrollmentsDoNotCollide(t *testing.T) {
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	h, _ := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	req := agent.EnrollRequest{Name: "duplicated-hostname", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker"}}
	a, err := h.Enroll(context.Background(), "0123456789abcdef", req)
	if err != nil {
		t.Fatal(err)
	}
	b, err := h.Enroll(context.Background(), "0123456789abcdef", req)
	if err != nil {
		t.Fatal(err)
	}
	if a.HostID == b.HostID {
		t.Fatalf("duplicate hostname reused host id %q", a.HostID)
	}
	hosts, err := st.ListHosts(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(hosts) != 2 {
		t.Fatalf("expected two distinct hosts, got %d", len(hosts))
	}
}

func TestHeartbeatRefreshesAgentVersion(t *testing.T) {
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	h, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	req := agent.EnrollRequest{Name: "lab", Provider: "docker", AgentVersion: "old", Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}}
	res, err := h.Enroll(context.Background(), "0123456789abcdef", req)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Heartbeat(context.Background(), agent.Heartbeat{HostID: res.HostID, AgentVersion: "new", Capabilities: req.Capabilities}); err != nil {
		t.Fatal(err)
	}
	host, err := st.GetHost(context.Background(), res.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if host.AgentVersion != "new" {
		t.Fatalf("agent version=%q, want new", host.AgentVersion)
	}
}

func TestHeartbeatPreservesHostPriority(t *testing.T) {
	st, _ := store.OpenSQLite(":memory:")
	defer st.Close()
	h, err := New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	req := agent.EnrollRequest{Name: "priority-host", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}}
	res, err := h.Enroll(context.Background(), "0123456789abcdef", req)
	if err != nil {
		t.Fatal(err)
	}
	host, err := st.GetHost(context.Background(), res.HostID)
	if err != nil {
		t.Fatal(err)
	}
	host.Priority = 100
	if err := st.UpsertHost(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	if err := h.Heartbeat(context.Background(), agent.Heartbeat{HostID: res.HostID, Capabilities: req.Capabilities}); err != nil {
		t.Fatal(err)
	}
	got, err := st.GetHost(context.Background(), res.HostID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Priority != 100 {
		t.Fatalf("priority=%d, want 100 after heartbeat", got.Priority)
	}
}

func TestCapabilityTagsExposeVerifiedProviderFeatures(t *testing.T) {
	tags := capabilityTags(provider.Capabilities{
		Provider: "docker",
		Features: map[string]bool{"aggregateResourceGroups": true, "disabled": false},
	})
	if tags["feature.aggregateResourceGroups"] != "true" {
		t.Fatalf("aggregate feature tag=%q", tags["feature.aggregateResourceGroups"])
	}
	if _, ok := tags["feature.disabled"]; ok {
		t.Fatal("disabled provider feature was advertised")
	}
}

type failingLeaseStore struct {
	store.Store
	err error
}

func (f failingLeaseStore) LeaseCommands(context.Context, string, time.Time, time.Time, int) ([]agent.Command, error) {
	return nil, f.err
}

func TestHubNextContextSurfacesStoreError(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	wantErr := errors.New("sqlite busy")
	h, err := New(failingLeaseStore{Store: st, err: wantErr}, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	cmds, err := h.NextContext(context.Background(), "host-1")
	if !errors.Is(err, wantErr) || cmds != nil {
		t.Fatalf("NextContext = (%+v, %v), want (nil, %v)", cmds, err, wantErr)
	}
}

func TestIdleSleepStatusKeepsCommandOutputPrivate(t *testing.T) {
	var logged bytes.Buffer
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	_, hub, id, caps := newInterleavingHub(t, "host")
	beat := func(status string) string {
		t.Helper()
		caps.Labels = map[string]string{core.IdleSleepTag: status}
		if err := hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: id, Capabilities: caps}); err != nil {
			t.Fatal(err)
		}
		h, err := hub.store.GetHost(t.Context(), id)
		if err != nil {
			t.Fatal(err)
		}
		return h.SystemTags[core.IdleSleepTag]
	}
	for _, fixed := range []string{core.IdleSleepAllowed, "not supported without systemd"} {
		if got := beat(fixed); got != fixed {
			t.Errorf("%q became %q", fixed, got)
		}
	}
	if logged.Len() != 0 {
		t.Errorf("logged %s", &logged)
	}
	for _, raw := range []string{"the systemd version is unknown: exit status 1: 10.9.8.7", "odd output from 10.9.8.7"} {
		logged.Reset()
		if got := beat(raw); got == "" || strings.Contains(got, "10.9.8.7") {
			t.Errorf("%q became %q", raw, got)
		}
		beat(raw)
		if n := strings.Count(logged.String(), "10.9.8.7"); n != 1 {
			t.Errorf("logged %d times: %s", n, &logged)
		}
	}
}
