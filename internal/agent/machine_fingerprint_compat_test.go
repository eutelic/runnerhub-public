package agent

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
)

// fingerprintServer mimics a controller. When supports is false it behaves
// like an older release: unknown JSON fields are a 400 and no header is set.
func fingerprintServer(t *testing.T, supports *atomic.Bool, sent chan<- bool) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		hasField := strings.Contains(string(body), "machineFingerprints")
		switch r.URL.Path {
		case "/api/v1/agent/enroll":
			if hasField {
				t.Error("enroll must never carry machine fingerprints")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(EnrollResponse{HostID: "h1", AgentToken: "token"})
		case "/api/v1/agent/heartbeat":
			sent <- hasField
			if supports.Load() {
				w.Header().Set(MachineFingerprintHeader, "1")
			} else if hasField {
				http.Error(w, `json: unknown field "machineFingerprints"`, http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
}

func TestNewAgentAgainstOldControllerNeverSendsFingerprints(t *testing.T) {
	var supports atomic.Bool
	sent := make(chan bool, 1)
	server := fingerprintServer(t, &supports, sent)
	defer server.Close()
	fps := []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat("a", 64)}}
	c := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL, Provider: "process", MachineFingerprints: fps,
		CredentialFile: filepath.Join(t.TempDir(), "cred.json")}, http: server.Client()}
	p := auditTestProvider{}
	if err := c.enroll(t.Context(), p); err != nil {
		t.Fatalf("enroll against old controller: %v", err)
	}
	for _, step := range []struct {
		supported, wantSent, wantError bool
	}{
		{false, false, false}, // old controller: never advertised, never sent
		{false, false, false},
		{true, false, false}, // upgrade: first response advertises support
		{true, true, false},
		{false, true, true},   // rollback: one rejected heartbeat ...
		{false, false, false}, // ... then the agent stops sending
	} {
		supports.Store(step.supported)
		err := c.sendHeartbeat(t.Context(), p)
		if (err != nil) != step.wantError {
			t.Fatalf("supported=%t: err=%v", step.supported, err)
		}
		if got := <-sent; got != step.wantSent {
			t.Fatalf("supported=%t: sent fingerprints=%t want %t", step.supported, got, step.wantSent)
		}
	}
}
