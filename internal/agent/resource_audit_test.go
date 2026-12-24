package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

type auditTestProvider struct {
	provider.Provider
	audit *core.HostResourceAudit
}

func (p auditTestProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Provider: "docker", ResourceAudit: p.audit}, nil
}

func TestAgentReportsDockerAuditWhenControllerSupportsIt(t *testing.T) {
	var supports atomic.Bool
	reports := make(chan *core.HostResourceAudit, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/agent/heartbeat":
			var heartbeat Heartbeat
			if err := json.NewDecoder(r.Body).Decode(&heartbeat); err != nil {
				t.Errorf("decode heartbeat: %v", err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reports <- heartbeat.ResourceAudit
			if supports.Load() {
				w.Header().Set(ResourceAuditHeader, "1")
			} else if heartbeat.ResourceAudit != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	c := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL}, http: server.Client(), hostID: "docker-host"}
	now := time.Now().UTC()
	p := auditTestProvider{audit: &core.HostResourceAudit{CollectedAt: now}}
	for _, step := range []struct {
		supported, willSend, wantError bool
		at                             time.Time
	}{
		{false, false, false, now},
		{true, false, false, now},
		{true, true, false, now},
		{true, false, false, now},
		{false, true, true, now.Add(3 * time.Minute)},
		{false, false, false, now.Add(3 * time.Minute)},
	} {
		supports.Store(step.supported)
		p.audit = &core.HostResourceAudit{CollectedAt: step.at}
		err := c.sendHeartbeat(t.Context(), p)
		if (err != nil) != step.wantError {
			t.Fatalf("heartbeat on supported=%t: %v", step.supported, err)
		}
		select {
		case sent := <-reports:
			if (sent != nil) != step.willSend || (sent != nil && !sent.CollectedAt.Equal(step.at)) {
				t.Fatalf("heartbeat on supported=%t sent %+v, want audit=%t", step.supported, sent, step.willSend)
			}
		default:
			t.Fatal("no heartbeat received")
		}
	}
}

func TestAgentOmitsRegistryMirrorAuditForOlderControllers(t *testing.T) {
	var supports atomic.Bool
	reports := make(chan *core.HostResourceAudit, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var heartbeat Heartbeat
		if err := json.NewDecoder(r.Body).Decode(&heartbeat); err != nil {
			t.Errorf("decode heartbeat: %v", err)
		}
		reports <- heartbeat.ResourceAudit
		w.Header().Set(ResourceAuditHeader, "1")
		if supports.Load() {
			w.Header().Set(RegistryMirrorAuditHeader, "1")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	c := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL}, http: server.Client(), hostID: "docker-host"}
	now := time.Now().UTC()
	for i, step := range []struct{ supported, wantAudit, wantMirror bool }{
		{false, false, false},
		{false, true, false},
		{true, true, false}, // Support is learned from this response.
		{true, true, true},
		{false, true, true},
		{false, true, false}, // Controller rolled back.
	} {
		supports.Store(step.supported)
		audit := &core.HostResourceAudit{CollectedAt: now.Add(time.Duration(i) * time.Minute), RegistryMirror: &core.AuditRegistryMirror{Enabled: true, State: "running"}}
		if err := c.sendHeartbeat(t.Context(), auditTestProvider{audit: audit}); err != nil {
			t.Fatal(err)
		}
		sent := <-reports
		if (sent != nil) != step.wantAudit || (sent != nil && (sent.RegistryMirror != nil) != step.wantMirror) {
			t.Fatalf("step %d sent %+v", i, sent)
		}
		if audit.RegistryMirror == nil {
			t.Fatal("provider's cached audit was modified")
		}
	}
}
