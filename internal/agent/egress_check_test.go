package agent

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

type countingEgressChecker int

func (c *countingEgressChecker) RequestEgressCheck() { *c++ }

func TestHeartbeatRequestsEgressCheckOnlyWhenAsked(t *testing.T) {
	header := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if header != "" {
			w.Header().Set(EgressCheckHeader, header)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	var checks countingEgressChecker
	c := &Client{cfg: ClientConfig{ControlPlaneURL: server.URL, EgressChecker: &checks}, http: server.Client(), hostID: "h"}
	for want, value := range []string{"", "1"} {
		header = value
		if err := c.sendHeartbeat(t.Context(), hostCPUTestProvider{name: "docker"}); err != nil {
			t.Fatal(err)
		}
		if int(checks) != want {
			t.Fatalf("header %q: %d checks, want %d", value, checks, want)
		}
	}
	// Providers that cannot enforce the profile have no checker.
	c.cfg.EgressChecker = nil
	if err := c.sendHeartbeat(t.Context(), hostCPUTestProvider{name: "docker"}); err != nil {
		t.Fatal(err)
	}
}
