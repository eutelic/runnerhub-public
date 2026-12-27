package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/machinebootstrap"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

// setupAgent is a provider whose agent only enrolls and sends heartbeats.
type setupAgent struct {
	provider.Provider
	kind string
}

func (p setupAgent) Capabilities(context.Context) (provider.Capabilities, error) {
	labels := map[string]string{}
	if p.kind == "process" {
		labels[core.AndroidEmulatorCapabilityTag] = "true"
	}
	return provider.Capabilities{Provider: p.kind, Labels: labels}, nil
}

// setupMachine stands in for SSH: it starts the real agent client with the
// machine's credential file and the token of this setup.
type setupMachine struct {
	t          *testing.T
	url        string
	kind       string
	credential string
	withhold   bool // the agent never sees the new token
	wait       time.Duration
}

func (m setupMachine) start(ctx context.Context, name, token string) (stop func()) {
	m.t.Helper()
	client, err := agent.NewClient(agent.ClientConfig{
		ControlPlaneURL: m.url, EnrollmentToken: token, CredentialFile: m.credential, Name: name,
		Provider: m.kind, AgentVersion: "v2", PollInterval: 20 * time.Millisecond,
	}, map[string]provider.Provider{m.kind: setupAgent{kind: m.kind}})
	if err != nil {
		m.t.Fatal(err)
	}
	done := make(chan struct{})
	ctx, cancel := context.WithCancel(ctx)
	go func() { defer close(done); _ = client.Run(ctx) }()
	stop = func() { cancel(); <-done }
	m.t.Cleanup(stop)
	return stop
}

func (m setupMachine) Bootstrap(ctx context.Context, req machinebootstrap.Request, token string, wait machinebootstrap.WaitForHost) (core.Host, error) {
	if m.withhold {
		token = ""
	}
	m.start(context.Background(), req.HostName, token)
	ctx, cancel := context.WithTimeout(ctx, m.wait)
	defer cancel()
	host, err := wait(ctx, req.HostName)
	req.RevokeEnrollment()
	if err != nil {
		return core.Host{}, fmt.Errorf("SENSITIVE_REMOTE_OUTPUT: %w", err)
	}
	return host, nil
}

// asleepFor lets RunnerHub have put the host to sleep, with a credential that was
// good for another hour then.
func asleepFor(d time.Duration) func(*testing.T, *Service, *setupMachine, string) {
	return func(t *testing.T, svc *Service, m *setupMachine, id string) {
		slept := time.Now().Add(-d).UTC()
		claims := fmt.Sprintf("1.%d", slept.Add(time.Hour).Unix())
		mac := hmac.New(sha256.New, []byte("0123456789abcdef0123456789abcdef"))
		mac.Write([]byte(id + "." + claims))
		credential, _ := json.Marshal(map[string]string{"hostId": id, "token": claims + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil))})
		if err := os.WriteFile(m.credential, credential, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.Store.(store.HostUpdater).UpdateHost(t.Context(), id, func(h *core.Host) error {
			h.LastSeenAt, h.TokenExpiresAt = slept, slept.Add(time.Hour)
			h.Sleep = &core.SleepRequest{CommandID: "sleep-1", RequestedAt: slept, AcceptedAt: slept}
			h.Rejoin = &core.RejoinCredential{Since: slept}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			h, err := svc.Store.GetHost(context.Background(), id)
			if err != nil || h.Sleep != nil || (h.RenewedBy != "") != (d > 30*24*time.Hour) {
				t.Errorf("sleep %+v, renewed by %q, %v", h.Sleep, h.RenewedBy, err)
			}
		})
	}
}

func TestSetupAgainOnEnrolledHost(t *testing.T) {
	const name = "builder-android"
	for _, kind := range []string{"process", "docker"} {
		for _, tc := range []struct {
			name, state, detail string
			prepare             func(*testing.T, *Service, *setupMachine, string)
		}{
			{"checks in again", "succeeded", "keeps its identity", nil},
			{"agent without this setup's token", "failed", "Remote bootstrap failed", func(_ *testing.T, _ *Service, m *setupMachine, _ string) {
				m.withhold = true
			}},
			{"revoked credential", "failed", "revoked or replaced", func(t *testing.T, svc *Service, _ *setupMachine, id string) {
				if _, err := svc.Hub.RevokeHostCredentials(context.Background(), id); err != nil {
					t.Fatal(err)
				}
			}},
			// It comes back by itself, as from any sleep, and proves the setup.
			{"asleep for 3 days", "succeeded", "keeps its identity", asleepFor(3 * 24 * time.Hour)},
			// Only the setup can renew its credential now.
			{"asleep for 40 days", "succeeded", "keeps its identity", asleepFor(40 * 24 * time.Hour)},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				svc, st, _ := operationService(t)
				t.Cleanup(func() { st.Close() })
				server := httptest.NewServer(svc.Handler())
				t.Cleanup(server.Close)
				ctx := context.Background()
				machine := &setupMachine{t: t, url: server.URL, kind: kind, credential: filepath.Join(t.TempDir(), "agent-credentials.json"), wait: 5 * time.Second}

				enrolled, err := svc.Hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: name, Provider: kind, AgentVersion: "v1"})
				if err != nil {
					t.Fatal(err)
				}
				credential, _ := json.Marshal(map[string]string{"hostId": enrolled.HostID, "token": enrolled.AgentToken})
				if err := os.WriteFile(machine.credential, credential, 0600); err != nil {
					t.Fatal(err)
				}
				if _, err := st.UpdateHost(ctx, enrolled.HostID, func(h *core.Host) error {
					h.State, h.SchedulingDisabled, h.Priority = core.HostOffline, true, 7
					return nil
				}); err != nil {
					t.Fatal(err)
				}
				if tc.prepare != nil {
					tc.prepare(t, svc, machine, enrolled.HostID)
				}
				if machine.withhold {
					machine.wait = 1200 * time.Millisecond
				}
				svc.MachineBootstrap = *machine
				mode := "docker"
				if kind == "process" {
					mode = "android-emulator"
				}
				op, _, err := st.StartOperation(ctx, newHostOperation(name, "test-admin"))
				if err != nil {
					t.Fatal(err)
				}
				svc.performHostBootstrapOperation(op.ID, bootstrapHostRequest{Name: name, Mode: mode, Priority: 3}, "test-admin")

				op, err = st.GetOperation(ctx, op.ID)
				if err != nil || op.State != tc.state || !strings.Contains(op.Detail, tc.detail) || strings.Contains(op.Detail, "SENSITIVE") {
					t.Fatalf("operation: %+v, %v", op, err)
				}
				hosts, err := st.ListHosts(ctx)
				if err != nil || len(hosts) != 1 || hosts[0].ID != enrolled.HostID {
					t.Fatalf("want one host with the old identity, got %+v, %v", hosts, err)
				}
				if tc.state == "succeeded" && (op.HostID != enrolled.HostID || hosts[0].State != core.HostOnline ||
					hosts[0].AgentVersion != "v2" || !hosts[0].SchedulingDisabled || hosts[0].Priority != 7) {
					t.Fatalf("operation host %q, host %+v", op.HostID, hosts[0])
				}
			})
		}
	}
}

// The refused setup must leave the machine the host it was.
func TestSetupUnderAnotherNameLeavesTheHostAsItWas(t *testing.T) {
	svc, st, _ := operationService(t)
	defer st.Close()
	server := httptest.NewServer(svc.Handler())
	defer server.Close()
	ctx := context.Background()
	machine := setupMachine{t: t, url: server.URL, kind: "docker", credential: filepath.Join(t.TempDir(), "agent-credentials.json"), wait: 5 * time.Second}
	enrolled, err := svc.Hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "host-a", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	credential, _ := json.Marshal(map[string]string{"hostId": enrolled.HostID, "token": enrolled.AgentToken})
	if err := os.WriteFile(machine.credential, credential, 0600); err != nil {
		t.Fatal(err)
	}
	svc.MachineBootstrap = machineFunc(func(ctx context.Context, req machinebootstrap.Request, token string, wait machinebootstrap.WaitForHost) (core.Host, error) {
		stopNew := machine.start(context.Background(), req.HostName, token)
		host, err := wait(ctx, req.HostName)
		stopNew()
		return host, err
	})
	op, _, err := st.StartOperation(ctx, newHostOperation("host-b", "test-admin"))
	if err != nil {
		t.Fatal(err)
	}
	svc.performHostBootstrapOperation(op.ID, bootstrapHostRequest{Name: "host-b"}, "test-admin")
	if op, err = st.GetOperation(ctx, op.ID); err != nil || op.State != "failed" || !strings.Contains(op.Detail, `already enrolled as "host-a"`) {
		t.Fatalf("operation: %+v, %v", op, err)
	}
	// The restored container uses the same credential file, without a token.
	before := time.Now()
	machine.start(ctx, "host-a", "")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		hosts, err := st.ListHosts(ctx)
		if err != nil || len(hosts) != 1 || hosts[0].ID != enrolled.HostID || hosts[0].Name != "host-a" {
			t.Fatalf("hosts: %+v, %v", hosts, err)
		}
		if hosts[0].LastSeenAt.After(before) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the previous agent was not accepted again")
		}
	}
}

type machineFunc func(context.Context, machinebootstrap.Request, string, machinebootstrap.WaitForHost) (core.Host, error)

func (f machineFunc) Bootstrap(ctx context.Context, req machinebootstrap.Request, token string, wait machinebootstrap.WaitForHost) (core.Host, error) {
	return f(ctx, req, token, wait)
}

func TestFailedDockerSetupReportsAnAgentThatIsNotRunning(t *testing.T) {
	for want, cause := range map[string]error{
		"may have no running agent":  machinebootstrap.ErrAgentNotRestored,
		"could not check":            machinebootstrap.ErrRestoreUnconfirmed,
		"Another setup is still run": machinebootstrap.ErrSetupRunning,
	} {
		for _, observed := range []string{"", "host-1"} {
			if observed != "" && errors.Is(cause, machinebootstrap.ErrSetupRunning) {
				continue
			}
			svc, st, _ := operationService(t)
			defer st.Close()
			svc.MachineBootstrap = bootstrapAttempt(func(machinebootstrap.Request, string) (core.Host, error) {
				return core.Host{ID: observed}, errors.Join(cause, errors.New("SENSITIVE"))
			})
			op, _, err := st.StartOperation(context.Background(), newHostOperation("compute", "test-admin"))
			if err != nil {
				t.Fatal(err)
			}
			svc.performHostBootstrapOperation(op.ID, bootstrapHostRequest{Name: "compute"}, "test-admin")
			op, err = st.GetOperation(context.Background(), op.ID)
			if err != nil || !strings.Contains(op.Detail, want) || strings.Contains(op.Detail, "SENSITIVE") {
				t.Errorf("%v with host %q: %+v, %v", cause, observed, op, err)
			}
		}
	}
}

func TestRefusedAndroidSetupSaysToDrainFirst(t *testing.T) {
	for _, online := range []bool{false, true} {
		svc, st, _ := operationService(t)
		defer st.Close()
		ctx := context.Background()
		if online {
			if err := st.UpsertHost(ctx, core.Host{ID: "host-1", Name: "builder-android", Provider: "process", State: core.HostOnline}); err != nil {
				t.Fatal(err)
			}
		}
		svc.MachineBootstrap = bootstrapAttempt(func(machinebootstrap.Request, string) (core.Host, error) {
			return core.Host{}, errors.Join(machinebootstrap.ErrAndroidAgentRunning, errors.New("SENSITIVE"))
		})
		op := postNativeAndroidEnrollment(t, svc, "")
		final := awaitNativeAndroidOperation(t, st, op.ID, "failed")
		for _, want := range []string{"drain it first", "no busy workers", "systemctl stop runnerhub-android-agent", "offline"} {
			if !strings.Contains(final.Detail, want) || strings.Contains(final.Detail, "SENSITIVE") {
				t.Errorf("online=%v: detail %q lacks %q", online, final.Detail, want)
			}
		}
	}
}

// The renewed credential never reaches the machine. Setup must say so, and the
// next one must work.
func TestSetupFailsWhenTheRenewedCredentialIsLost(t *testing.T) {
	svc, st, _ := operationService(t)
	t.Cleanup(func() { st.Close() })
	server := httptest.NewServer(svc.Handler())
	t.Cleanup(server.Close)
	ctx := t.Context()
	machine := setupMachine{t: t, url: server.URL, kind: "docker", credential: filepath.Join(t.TempDir(), "agent-credentials.json"), wait: 5 * time.Second}
	enrolled, err := svc.Hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{Name: "compute", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	asleepFor(40*24*time.Hour)(t, svc, &machine, enrolled.HostID)
	raw, err := os.ReadFile(machine.credential)
	if err != nil {
		t.Fatal(err)
	}
	var stored struct{ Token string }
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	run := func() store.Operation {
		t.Helper()
		op, _, err := st.StartOperation(ctx, newHostOperation("compute", "test-admin"))
		if err != nil {
			t.Fatal(err)
		}
		svc.performHostBootstrapOperation(op.ID, bootstrapHostRequest{Name: "compute"}, "test-admin")
		if op, err = st.GetOperation(ctx, op.ID); err != nil {
			t.Fatal(err)
		}
		return op
	}
	svc.MachineBootstrap = machineFunc(func(ctx context.Context, req machinebootstrap.Request, token string, wait machinebootstrap.WaitForHost) (core.Host, error) {
		if _, err := svc.Hub.Enroll(ctx, token, agent.EnrollRequest{Name: req.HostName, Provider: "docker", StoredHostID: enrolled.HostID, StoredToken: stored.Token}); err != nil {
			t.Error(err)
		}
		ctx, cancel := context.WithTimeout(ctx, 700*time.Millisecond)
		defer cancel()
		return wait(ctx, req.HostName)
	})
	if op := run(); op.State != "failed" || !strings.Contains(op.Detail, "Run setup again") || !strings.Contains(op.Detail, "new credential") {
		t.Fatalf("operation: %+v", op)
	}
	svc.MachineBootstrap = machine
	if op := run(); op.State != "succeeded" || op.HostID != enrolled.HostID {
		t.Fatalf("next setup: %+v", op)
	}
}
