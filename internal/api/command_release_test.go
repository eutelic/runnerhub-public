package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestReleaseCommandLeaseNeedsTheHostsCredential(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(name string) agent.EnrollResponse {
		res, err := hub.Enroll(t.Context(), "0123456789abcdef", agent.EnrollRequest{Name: name, Provider: "docker",
			Capabilities: provider.Capabilities{Provider: "docker", OS: "linux", Architecture: "amd64"}})
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	host, other := enroll("host"), enroll("other")
	if err := hub.Enqueue(host.HostID, agent.Command{ID: "create", WorkerID: "w", Type: agent.CommandCreate}); err != nil {
		t.Fatal(err)
	}
	if got := hub.Next(host.HostID); len(got) != 1 {
		t.Fatalf("poll: %+v", got)
	}
	svc := &Service{Store: st, Hub: hub}
	for _, tc := range []struct {
		name, host, token string
		status            int
		body              string
		delivered         int
	}{
		{"no credential", host.HostID, "", http.StatusUnauthorized, "", 0},
		{"another host's credential", host.HostID, other.AgentToken, http.StatusUnauthorized, "", 0},
		{"another host", other.HostID, other.AgentToken, http.StatusOK, "false", 0},
		{"the holder", host.HostID, host.AgentToken, http.StatusOK, "true", 1},
	} {
		req := httptest.NewRequest(http.MethodPost, "/api/v1/agent/commands/release",
			strings.NewReader(`{"hostId":"`+tc.host+`","commandId":"create","attempt":1}`))
		req.Header.Set("Content-Type", "application/json")
		if tc.token != "" {
			req.Header.Set("Authorization", "Bearer "+tc.token)
		}
		rec := httptest.NewRecorder()
		svc.Handler().ServeHTTP(rec, req)
		if rec.Code != tc.status || !strings.Contains(rec.Body.String(), tc.body) {
			t.Errorf("%s: %d %s", tc.name, rec.Code, rec.Body)
		}
		if got := hub.Next(host.HostID); len(got) != tc.delivered {
			t.Errorf("%s: the next poll got %+v", tc.name, got)
		}
	}
}
