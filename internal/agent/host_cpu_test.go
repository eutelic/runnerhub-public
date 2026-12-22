package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
)

type hostCPUTestProvider struct {
	provider.Provider
	name string
}

func (p hostCPUTestProvider) Capabilities(context.Context) (provider.Capabilities, error) {
	return provider.Capabilities{Provider: p.name}, nil
}

func TestAgentReportsHostCPUOnlyToSupportingControllers(t *testing.T) {
	var supports atomic.Bool
	var sent atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&raw)
		sent.Store(bytes.Contains(raw, []byte("hostCpuBusyPercent")))
		if supports.Load() {
			w.Header().Set(HostCPUHeader, "1")
		} else if sent.Load() {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	for _, name := range []string{"docker", "proxmox"} {
		supports.Store(false)
		c := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL}, http: server.Client(), hostID: "h"}
		// Counters advance on every read, and the sampler starts with history,
		// so only the header and provider decide.
		ticks := 0
		c.hostCPU.ReadStat = func() (string, error) {
			ticks += 100
			return fmt.Sprintf("cpu %d 0 0 %d 0 0 0 0", ticks, 3*ticks), nil
		}
		c.hostCPU.Sample(time.Now().Add(-45 * time.Second))
		local := name == "docker"
		for i, step := range []struct{ supported, want, wantErr bool }{
			{false, false, false},
			{true, false, false},
			{true, local, false},
			{false, local, local}, // controller rolled back
			{false, false, false},
		} {
			supports.Store(step.supported)
			err := c.sendHeartbeat(t.Context(), hostCPUTestProvider{name: name})
			if (err != nil) != step.wantErr || sent.Load() != step.want {
				t.Fatalf("%s step %d: sent=%v err=%v", name, i, sent.Load(), err)
			}
		}
	}
}
