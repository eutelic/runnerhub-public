package agenthub

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func (e *recoveryEnv) renew(stored string) (string, *BootstrapEnrollment) {
	e.t.Helper()
	token, enrollment := e.setup("compute-1")
	res, err := e.hub.Enroll(context.Background(), token, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: stored})
	if err != nil || res.HostID != e.host {
		e.t.Fatalf("renew: %q, %v", res.HostID, err)
	}
	return res.AgentToken, enrollment
}

// lostRenewal returns the credential of a renewal whose answer was lost, and the
// one that the agent got from the next. Both have the same generation.
func (e *recoveryEnv) lostRenewal() (lost, held string) {
	e.t.Helper()
	e.now = e.now.Add(72 * time.Hour)
	lost, _ = e.renew(e.t1)
	e.now = e.now.Add(time.Second)
	held, _ = e.renew(e.t1)
	return lost, held
}

func (e *recoveryEnv) refusedEverywhere(when, token string) {
	e.t.Helper()
	if e.hub.Authenticate(e.host, token) {
		e.t.Fatalf("%s: the lost credential authenticates", when)
	}
	if got := e.rotate(token); got != "" {
		e.t.Fatalf("%s: the lost credential fetched a new one", when)
	}
	if next, err := e.hub.AuthenticateHeartbeat(context.Background(), e.host, token); err == nil || next != "" {
		e.t.Fatalf("%s: the lost credential sent a heartbeat", when)
	}
	setup, _ := e.setup("compute-1")
	if _, err := e.hub.Enroll(context.Background(), setup, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: token}); err == nil {
		e.t.Fatalf("%s: the lost credential was renewed", when)
	}
}

func TestLostRenewalNeverWorksBesideTheRenewedCredential(t *testing.T) {
	e := newRecoveryEnv(t)
	lost, held := e.lostRenewal()
	e.refusedEverywhere("before the renewed one is used", lost)
	if !e.hub.Authenticate(e.host, held) {
		t.Fatal("renewed credential rejected")
	}
	e.refusedEverywhere("after it is used", lost)

	// Now the renewed one is the previous credential, with its overlap.
	next := e.rotate(held)
	e.refusedEverywhere("during the overlap", lost)
	e.now = e.now.Add(4 * time.Minute)
	if !e.hub.Authenticate(e.host, held) || e.rotate(held) != next {
		t.Fatal("a lost rotation answer is not repeated")
	}
	e.now = e.now.Add(2 * time.Minute)
	if e.hub.Authenticate(e.host, held) || !e.hub.Authenticate(e.host, next) {
		t.Fatal("overlap did not end")
	}
}

// Rejoining after a lost rotation also issues a second credential of the same
// generation.
func TestLostRotationDoesNotWorkAfterRejoining(t *testing.T) {
	s := newSleeper(t)
	old := s.token
	lost, err := s.answer(old)
	if err != nil {
		t.Fatal(err)
	}
	s.now = s.now.Add(time.Second)
	s.allow()
	s.offline()
	s.now = s.now.Add(time.Hour)
	held, err := s.answer(old)
	if err != nil || held == "" || held == lost {
		t.Fatalf("not back: %v", err)
	}
	s.refused(lost)
	if again, err := s.answer(old); err != nil || again != held {
		t.Fatalf("lost answer not repeated: %v", err)
	}
	s.token = held
	if err := s.beat(); err != nil {
		t.Fatal(err)
	}
	s.refused(lost)
}

// Whichever of two credentials of one generation the agents use first, only the
// recorded one may ever be accepted, also by another control-plane process.
func TestConcurrentUseOfLostAndRenewedCredential(t *testing.T) {
	path := filepath.Join(t.TempDir(), "runnerhub.db")
	e := newRecoveryEnv(t)
	db, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	e.db, e.hub = db, e.newHub(db)
	enrolled, err := e.hub.Enroll(t.Context(), recoveryEnrollSecret, agent.EnrollRequest{Name: "compute-1", Provider: "docker"})
	if err != nil {
		t.Fatal(err)
	}
	e.host, e.t1 = enrolled.HostID, enrolled.AgentToken
	other, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	hubs := []*Hub{e.hub, e.newHub(other)}

	lost, held := e.lostRenewal()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for n := range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			hub := hubs[n%2]
			if hub.Authenticate(e.host, lost) {
				t.Error("lost credential authenticated")
			}
			if next, _ := hub.RotateToken(context.Background(), e.host, lost); next != "" {
				t.Error("lost credential rotated")
			}
			if n < 4 {
				if err := hub.AuthenticateAgent(context.Background(), e.host, held); err != nil {
					t.Errorf("renewed credential: %v", err)
				}
			}
		}()
	}
	close(start)
	wg.Wait()
}

// Two setups that renew at the same time must leave one working credential.
func TestConcurrentRenewalsLeaveOneCredential(t *testing.T) {
	e := newRecoveryEnv(t)
	e.now = e.now.Add(72 * time.Hour)
	base := e.now
	tokens := make([]string, 6)
	var wg sync.WaitGroup
	for n := range tokens {
		// Each setup has its own clock, so that their expiries differ.
		hub := e.newHub(e.db)
		hub.now = func() time.Time { return base.Add(time.Duration(n) * time.Second) }
		setup, _, err := hub.IssueBootstrapToken(t.Context(), "compute-1", nil, "admin", 5*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := hub.Enroll(context.Background(), setup, agent.EnrollRequest{Name: "compute-1", Provider: "docker", StoredHostID: e.host, StoredToken: e.t1})
			if err != nil {
				t.Errorf("setup %d: %v", n, err)
			}
			tokens[n] = res.AgentToken
		}()
	}
	wg.Wait()
	working := 0
	for _, token := range tokens {
		if e.hub.Authenticate(e.host, token) {
			working++
		}
	}
	if working != 1 {
		t.Fatalf("%d credentials work, want 1", working)
	}
}

// A host record from an older release has no expiry for the previous credential,
// or for both. An upgrade in the middle of a rotation must not lock its agent out.
func TestCredentialsRecordedByOlderReleasesKeepWorking(t *testing.T) {
	for name, forget := range map[string]func(*core.Host){
		"previous": func(h *core.Host) { h.PreviousTokenExpiry = time.Time{} },
		"both":     func(h *core.Host) { h.PreviousTokenExpiry, h.TokenExpiresAt = time.Time{}, time.Time{} },
	} {
		t.Run(name, func(t *testing.T) {
			e := newRecoveryEnv(t)
			t2 := e.rotate(e.t1)
			e.updateHost(forget)
			if !e.hub.Authenticate(e.host, e.t1) {
				t.Fatal("previous credential rejected during its overlap")
			}
			if name == "previous" && e.rotate(e.t1) != t2 {
				t.Fatal("lost rotation answer not repeated")
			}
			if !e.hub.Authenticate(e.host, t2) {
				t.Fatal("current credential rejected")
			}
			if t3 := e.rotate(t2); t3 == "" || !e.hub.Authenticate(e.host, t3) || !e.hub.Authenticate(e.host, t2) {
				t.Fatal("rotation after the upgrade failed")
			}
		})
	}
}

func TestSetupCountsOnlyTheUseOfTheRenewedCredential(t *testing.T) {
	e := newRecoveryEnv(t)
	e.now = e.now.Add(72 * time.Hour)
	ready := func(b *BootstrapEnrollment) bool {
		t.Helper()
		_, ok, err := b.Poll()
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	_, first := e.renew(e.t1) // lost
	if ready(first) || first.Finish().ID != e.host || !first.RenewalUnused() {
		t.Fatal("setup is over although the answer was lost")
	}
	e.now = e.now.Add(time.Second)
	held, second := e.renew(e.t1)
	if ready(second) || !e.hub.Authenticate(e.host, held) || !ready(second) {
		t.Fatal("want success once the renewed credential is used")
	}
	if ready(first) {
		t.Fatal("the credential of another setup confirmed the first one")
	}
	// Heartbeats rotate the credential before the next poll.
	e.rotate(held)
	if !ready(second) || second.RenewalUnused() {
		t.Fatal("a rotated credential was used")
	}
	if _, err := e.hub.RevokeHostCredentials(t.Context(), e.host); err != nil {
		t.Fatal(err)
	}
	if ready(second) {
		t.Fatal("revocation counts as use")
	}
}
