package agenthub

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

func (e *recoveryEnv) setup(name string) (string, *BootstrapEnrollment) {
	e.t.Helper()
	token, enrollment, err := e.hub.IssueBootstrapToken(context.Background(), name, map[string]string{"new": "true"}, "admin", 5*time.Minute)
	if err != nil {
		e.t.Fatal(err)
	}
	return token, enrollment
}

func (e *recoveryEnv) heartbeat(hostID, proof string) bool {
	e.t.Helper()
	if err := e.hub.Heartbeat(context.Background(), agent.Heartbeat{HostID: hostID, AgentVersion: "v2", Capabilities: provider.Capabilities{Provider: "docker"}}); err != nil {
		e.t.Fatal(err)
	}
	return e.hub.ConfirmRejoin(hostID, proof)
}

func (e *recoveryEnv) hostCount() int {
	e.t.Helper()
	hosts, err := e.db.ListHosts(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return len(hosts)
}

func TestSetupAcceptsOnlyTheHostThatWasGivenItsToken(t *testing.T) {
	e := newRecoveryEnv(t)
	other, err := e.hub.Enroll(context.Background(), recoveryEnrollSecret, agent.EnrollRequest{Name: "compute-1", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	token, enrollment := e.setup("compute-1")
	proof := agent.RejoinProof(token, e.host)
	for name, accepted := range map[string]bool{
		"heartbeat without proof":              e.heartbeat(e.host, ""),
		"proof made with another token":        e.heartbeat(e.host, agent.RejoinProof("another-token", e.host)),
		"proof replayed by a same-name host":   e.heartbeat(other.HostID, proof),
		"token itself presented as the proof":  e.heartbeat(e.host, token),
		"proof made with the enrollment token": e.heartbeat(e.host, agent.RejoinProof(recoveryEnrollSecret, e.host)),
	} {
		if _, ready, err := enrollment.Poll(); accepted || ready || err != nil {
			t.Fatalf("%s counted as success: accepted=%v ready=%v err=%v", name, accepted, ready, err)
		}
	}
	if !e.heartbeat(e.host, proof) {
		t.Fatal("restarted host was not recognized")
	}
	host, ready, err := enrollment.Poll()
	if err != nil || !ready || host.ID != e.host || host.AgentVersion != "v2" || !enrollment.Rejoined() {
		t.Fatalf("host=%+v ready=%v err=%v", host, ready, err)
	}
	if e.heartbeat(e.host, proof) {
		t.Fatal("proof accepted twice")
	}
	if _, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker"}); err == nil {
		t.Fatal("token still enrolls a new host after the setup finished")
	}
}

func TestRejoinNeedsALiveSetup(t *testing.T) {
	for name, end := range map[string]func(*recoveryEnv, string, context.CancelFunc){
		"expired":   func(e *recoveryEnv, _ string, _ context.CancelFunc) { e.now = e.now.Add(6 * time.Minute) },
		"revoked":   func(e *recoveryEnv, token string, _ context.CancelFunc) { e.hub.RevokeEnrollmentToken(token) },
		"cancelled": func(_ *recoveryEnv, _ string, cancel context.CancelFunc) { cancel() },
	} {
		t.Run(name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			token, enrollment, err := e.hub.IssueBootstrapToken(ctx, "compute-1", nil, "", 5*time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			end(e, token, cancel)
			if e.heartbeat(e.host, agent.RejoinProof(token, e.host)) || enrollment.Finish().ID != "" {
				t.Fatal("ended setup accepted a host")
			}
		})
	}
}

func TestRejoinRefusesAnotherNameOrRunnerType(t *testing.T) {
	for _, tc := range []struct{ name, setupName, provider string }{
		{"other name", "compute-2", "docker"}, {"other runner type", "compute-1", "process"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, expired := range []bool{false, true} {
				e := newRecoveryEnv(t)
				token, enrollment := e.setup(tc.setupName)
				if expired {
					_, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: tc.setupName, Provider: tc.provider, StoredHostID: e.host, StoredToken: e.t1})
					if err == nil {
						t.Fatal("enrolled as a second host")
					}
				} else {
					if err := e.hub.Heartbeat(context.Background(), agent.Heartbeat{HostID: e.host, Capabilities: provider.Capabilities{Provider: tc.provider}}); err != nil {
						t.Fatal(err)
					}
					e.hub.ConfirmRejoin(e.host, agent.RejoinProof(token, e.host))
				}
				var refusal *RejoinRefusal
				if _, _, err := enrollment.Poll(); !errors.As(err, &refusal) || e.hostCount() != 1 {
					t.Fatalf("expired=%v: err=%v hosts=%d", expired, err, e.hostCount())
				}
			}
		})
	}
}

func TestSetupRestoresHostWithExpiredCredential(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		e, stored := newRecoveryEnv(t), ""
		if legacy {
			e, stored = newLegacyEnv(t)
		} else {
			stored = e.t1
		}
		e.updateHost(func(h *core.Host) {
			h.State, h.SchedulingDisabled, h.Priority = core.HostOffline, true, 7
			h.UserTags = map[string]string{"kept": "true"}
		})
		e.now = e.now.Add(72 * time.Hour)
		if e.hub.Authenticate(e.host, stored) {
			t.Fatal("credential did not expire")
		}
		token, enrollment := e.setup("compute-1")
		request := agent.EnrollRequest{Name: "compute-1", Provider: "docker", AgentVersion: "v2", StoredHostID: e.host, StoredToken: stored}
		restored, err := e.hub.Enroll(context.Background(), token, request)
		if err != nil || restored.HostID != e.host || e.hostCount() != 1 {
			t.Fatalf("legacy=%v: restored=%q err=%v hosts=%d", legacy, restored.HostID, err, e.hostCount())
		}
		if _, ready, err := enrollment.Poll(); ready || err != nil {
			t.Fatalf("legacy=%v: setup is over before the agent used its credential: %v", legacy, err)
		}
		if !e.hub.Authenticate(e.host, restored.AgentToken) {
			t.Fatal("renewed credential rejected")
		}
		host, ready, err := enrollment.Poll()
		if err != nil || !ready || !enrollment.Rejoined() || host.ID != e.host || host.State != core.HostOnline ||
			host.AgentVersion != "v2" || !host.SchedulingDisabled || host.Priority != 7 || host.UserTags["kept"] != "true" || host.UserTags["new"] != "" {
			t.Fatalf("legacy=%v: host=%+v ready=%v err=%v", legacy, host, ready, err)
		}
		if !e.hub.Authenticate(e.host, restored.AgentToken) || e.hub.Authenticate(e.host, stored) {
			t.Fatal("want only the new credential to work")
		}
		// The old credential is replaced now, so it cannot be restored again.
		request.StoredToken = stored
		again, _ := e.setup("compute-1")
		if _, err := e.hub.Enroll(context.Background(), again, request); err == nil {
			t.Fatal("replaced credential restored the host")
		}
	}
}

func TestSetupRefusesRevokedReplacedOrForgedCredential(t *testing.T) {
	for name, change := range map[string]func(*recoveryEnv) string{
		"revoked": func(e *recoveryEnv) string {
			if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
				e.t.Fatal(err)
			}
			return e.t1
		},
		"revoked legacy": func(e *recoveryEnv) string {
			legacy := e.legacyToken(e.host, e.now.Add(-time.Hour))
			if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
				e.t.Fatal(err)
			}
			return legacy
		},
		"revoked after a lost rotation": func(e *recoveryEnv) string {
			e.rotate(e.t1)
			if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
				e.t.Fatal(err)
			}
			return e.t1
		},
		"replaced by one that was used": func(e *recoveryEnv) string {
			t2 := e.rotate(e.t1)
			if !e.hub.Authenticate(e.host, t2) {
				e.t.Fatal("rotated token rejected")
			}
			e.now = e.now.Add(time.Hour)
			return e.t1
		},
		"two generations back": func(e *recoveryEnv) string {
			e.rotate(e.rotate(e.t1))
			e.now = e.now.Add(time.Hour)
			return e.t1
		},
		"forged":  func(e *recoveryEnv) string { return e.t1 + "x" },
		"missing": func(*recoveryEnv) string { return "" },
	} {
		t.Run(name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			stored := change(e)
			token, enrollment := e.setup("compute-1")
			_, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: stored})
			var refusal *RejoinRefusal
			if _, _, polled := enrollment.Poll(); err == nil || !errors.As(polled, &refusal) || e.hostCount() != 1 {
				t.Fatalf("enroll err=%v poll err=%v hosts=%d", err, polled, e.hostCount())
			}
		})
	}
}

// The agent never saw the newer credential, so it must be able to come back with
// the one before, however late and however often the answer is lost.
func TestSetupRestoresHostAfterALostAnswer(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		// A zero wait means that only renewals are lost, not a rotation before.
		for _, wait := range []time.Duration{0, time.Second, time.Hour, 72 * time.Hour} {
			e := newRecoveryEnv(t)
			stored := e.t1
			if legacy {
				e, stored = newLegacyEnv(t)
			}
			if wait > 0 {
				e.rotate(stored) // lost
			} else {
				e.now = e.now.Add(72 * time.Hour)
			}
			var restored agent.EnrollResponse
			var lost []string
			for range 3 { // Every renewal but the last is lost, too.
				e.now = e.now.Add(wait)
				token, _ := e.setup("compute-1")
				var err error
				restored, err = e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: stored})
				if err != nil || restored.HostID != e.host || e.hostCount() != 1 {
					t.Fatalf("legacy=%v wait=%s: restored=%q err=%v", legacy, wait, restored.HostID, err)
				}
				lost = append(lost, restored.AgentToken)
			}
			for _, token := range lost {
				if token != restored.AgentToken && e.hub.Authenticate(e.host, token) {
					t.Fatalf("legacy=%v wait=%s: a lost credential works beside the renewed one", legacy, wait)
				}
			}
			if !e.hub.Authenticate(e.host, restored.AgentToken) {
				t.Fatal("renewed credential rejected")
			}
			token, _ := e.setup("compute-1")
			if _, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: stored}); err == nil {
				t.Fatal("old credential accepted after the renewed one was used")
			}
		}
	}
}

func TestSetupRefusesARevokedHostWithOnlyALegacyCredential(t *testing.T) {
	e, stored := newLegacyEnv(t)
	if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
		t.Fatal(err)
	}
	token, _ := e.setup("compute-1")
	if _, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: stored}); err == nil {
		t.Fatal("revoked credential restored the host")
	}
}

func TestRefusedClaimRevealsNothingAboutTheHost(t *testing.T) {
	e := newRecoveryEnv(t)
	e.updateHost(func(h *core.Host) { h.Name = "secret-name" })
	token, enrollment := e.setup("compute-1")
	_, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: e.t1 + "x"})
	_, _, polled := enrollment.Poll()
	for _, text := range []string{fmt.Sprint(err), fmt.Sprint(polled)} {
		if err == nil || polled == nil || strings.Contains(text, "secret-name") || strings.Contains(text, e.host) || strings.Contains(text, "archive") {
			t.Fatalf("refusal of an unverified claim: %q", text)
		}
	}
}

func TestRenewalRecordsItsAdminAndEndsAWake(t *testing.T) {
	e := newRecoveryEnv(t)
	ctx := context.Background()
	if err := e.db.EnqueueCommand(ctx, "waker", agent.Command{ID: "wake-1", WorkerID: e.host, Type: agent.CommandWakeHost, CreatedAt: e.now}); err != nil {
		t.Fatal(err)
	}
	e.updateHost(func(h *core.Host) {
		h.EnrolledBy, h.State = "github:alice", core.HostOffline
		h.WakeAttempt = &core.WakeAttempt{CommandID: "wake-1"}
	})
	e.now = e.now.Add(48 * time.Hour)
	token, enrollment := e.setup("compute-1")
	if _, err := e.hub.Enroll(ctx, token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: e.t1}); err != nil {
		t.Fatal(err)
	}
	host, err := e.db.GetHost(ctx, enrollment.Finish().ID)
	if err != nil || host.EnrolledBy != "github:alice" || host.RenewedBy != "admin" || host.WakeAttempt != nil {
		t.Fatalf("host: %+v, %v", host, err)
	}
	if command, err := e.db.GetCommand(ctx, "wake-1"); err != nil || command.AckedAt.IsZero() {
		t.Fatalf("wake command still pending: %+v, %v", command, err)
	}
	audit, err := e.db.ListAudit(ctx, 1)
	if err != nil || len(audit) != 1 || audit[0].Action != "renew_host_credential" || audit[0].Actor != "admin" || audit[0].ResourceID != e.host {
		t.Fatalf("audit: %+v, %v", audit, err)
	}
}

// Without a live record of the old host, a new identity duplicates nothing.
// The shared enrollment token keeps enrolling deliberately, as documented.
func TestRejectedCredentialStillAllowsDeliberateEnrollment(t *testing.T) {
	for _, name := range []string{"archived", "unknown", "shared token"} {
		t.Run(name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			token, _ := e.setup("compute-1")
			request := agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: e.t1}
			switch name {
			case "archived":
				e.updateHost(func(h *core.Host) { h.State = core.HostArchived })
			case "unknown":
				request.StoredHostID = "host-of-another-control-plane"
			case "shared token":
				token = recoveryEnrollSecret
			}
			enrolled, err := e.hub.Enroll(context.Background(), token, request)
			if err != nil || enrolled.HostID == e.host || e.hostCount() != 2 {
				t.Fatalf("enrolled=%q err=%v hosts=%d", enrolled.HostID, err, e.hostCount())
			}
		})
	}
}

// A host that slept for too long can only come back through a setup. That ends
// its sleep and keeps its settings for the next one.
func TestSetupRenewsAHostThatSleptTooLong(t *testing.T) {
	s := newSleeper(t)
	s.allow()
	s.edit(func(h *core.Host) {
		h.IdleSleep, h.State = &core.IdleSleepSettings{AfterMinutes: 30}, core.HostOffline
	})
	s.now = s.now.Add(rejoinLimit + time.Hour)
	old := s.token
	s.refused(old)
	s.token = s.renew(old)
	if h := s.host(); h.Rejoin != nil || h.Sleep != nil || h.IdleSleep == nil || h.State != core.HostOnline {
		t.Fatalf("host %+v", h)
	}
	s.refused(old)
	for range 3 {
		s.now = s.now.Add(2 * time.Second)
		if err := s.beat(); err != nil {
			t.Fatal(err)
		}
	}
	// The next sleep works as usual.
	s.allow()
	s.offline()
	s.now = s.now.Add(72 * time.Hour)
	if err := s.beat(); err != nil {
		t.Fatal(err)
	}
}

// The machine froze before a rotated credential arrived, came back with the one
// before, and that answer was lost too. The setup must not make a credential
// work again that rejoining has used up.
func TestSetupDoesNotReviveASpentCredential(t *testing.T) {
	s := newSleeper(t)
	old := s.token
	if _, err := s.answer(old); err != nil { // lost
		t.Fatal(err)
	}
	s.now = s.now.Add(time.Second)
	s.allow()
	s.offline()
	s.now = s.now.Add(time.Hour)
	if next, err := s.answer(old); err != nil || next == "" { // lost
		t.Fatalf("not back: %v", err)
	}
	s.now = s.now.Add(tokenOverlapWindow + time.Second)
	s.refused(old)
	s.token = s.renew(old)
	s.now = s.now.Add(time.Second)
	s.refused(old)
	if err := s.beat(); err != nil {
		t.Fatal(err)
	}
}

func (s *sleeper) renew(stored string) string {
	s.Helper()
	token, _, err := s.hub.IssueBootstrapToken(s.Context(), "nas", nil, "admin", 5*time.Minute)
	if err != nil {
		s.Fatal(err)
	}
	res, err := s.hub.Enroll(s.Context(), token, agent.EnrollRequest{Name: "nas", Provider: "process", StoredHostID: s.id, StoredToken: stored})
	if err != nil || res.HostID != s.id {
		s.Fatalf("setup: %q, %v", res.HostID, err)
	}
	return res.AgentToken
}
