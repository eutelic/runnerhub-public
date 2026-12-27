package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
)

// runStoredAgent runs an agent that has both a stored credential and an
// enrollment token until handler calls finish.
func runStoredAgent(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, finish func())) *Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { handler(w, r, cancel) }))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "cred.json")
	if err := writeCredential(path, storedCredential{HostID: "host-1", Token: "stored-token"}); err != nil {
		t.Fatal(err)
	}
	c, err := NewClient(ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "one-time-token", CredentialFile: path, Name: "lab", Provider: "process", PollInterval: 10 * time.Millisecond}, map[string]provider.Provider{"process": fakeEnrollProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Run(ctx)
	return c
}

func TestEnrolledAgentProvesItsNewTokenUntilAHeartbeatIsAccepted(t *testing.T) {
	for _, confirmed := range []bool{true, false} {
		var mu sync.Mutex
		var proofs []string
		c := runStoredAgent(t, func(w http.ResponseWriter, r *http.Request, finish func()) {
			if r.URL.Path != "/api/v1/agent/heartbeat" {
				_, _ = w.Write([]byte("[]"))
				return
			}
			mu.Lock()
			defer mu.Unlock()
			proofs = append(proofs, r.Header.Get(RejoinProofHeader))
			switch len(proofs) {
			case 1:
				http.Error(w, "busy", http.StatusServiceUnavailable)
				return
			case 3:
				finish()
			}
			if confirmed {
				w.Header().Set(RejoinProofHeader, "1")
			}
			w.WriteHeader(http.StatusNoContent)
		})
		mu.Lock()
		defer mu.Unlock()
		want := RejoinProof("one-time-token", "host-1")
		if len(proofs) < 3 || proofs[0] != want || proofs[1] != want || proofs[2] != "" {
			t.Fatalf("confirmed=%v: proofs = %q", confirmed, proofs)
		}
		// An older controller or the shared token leaves the token in place.
		if (c.cfg.EnrollmentToken == "") != confirmed {
			t.Fatalf("confirmed=%v: token kept=%v", confirmed, c.cfg.EnrollmentToken != "")
		}
	}
}

func TestRejectedStoredCredentialIsPresentedAtEnrollment(t *testing.T) {
	var presented string
	runStoredAgent(t, func(w http.ResponseWriter, r *http.Request, finish func()) {
		if r.URL.Path == "/api/v1/agent/enroll" {
			presented = r.Header.Get(StoredCredentialHeader)
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				t.Error(err)
			}
			for key := range body {
				if key == "StoredHostID" || key == "StoredToken" {
					t.Errorf("older controllers reject the unknown field %q", key)
				}
			}
			finish()
		}
		http.Error(w, "unauthorized", http.StatusUnauthorized)
	})
	if presented != "host-1:stored-token" {
		t.Fatalf("stored credential header = %q", presented)
	}
}
