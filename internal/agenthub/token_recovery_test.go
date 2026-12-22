package agenthub

import (
	"context"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	recoveryEnrollSecret = "0123456789abcdef"
	recoveryAgentSecret  = "0123456789abcdef0123456789abcdef"
)

type recoveryEnv struct {
	t    *testing.T
	db   *store.SQLite
	hub  *Hub
	now  time.Time
	host string
	t1   string
}

func newRecoveryEnv(t *testing.T) *recoveryEnv {
	t.Helper()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	e := &recoveryEnv{t: t, db: db, now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	e.hub = e.newHub(db)
	enrolled, err := e.hub.Enroll(context.Background(), recoveryEnrollSecret, agent.EnrollRequest{
		Name: "compute-1", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.host, e.t1 = enrolled.HostID, enrolled.AgentToken
	return e
}

func (e *recoveryEnv) newHub(st store.Store) *Hub {
	e.t.Helper()
	hub, err := New(st, recoveryEnrollSecret, recoveryAgentSecret)
	if err != nil {
		e.t.Fatal(err)
	}
	hub.now = func() time.Time { return e.now }
	return hub
}

func (e *recoveryEnv) rotate(token string) string {
	e.t.Helper()
	out, err := e.hub.RotateToken(context.Background(), e.host, token)
	if err != nil {
		e.t.Fatalf("rotate: %v", err)
	}
	return out
}

func TestLostRotationResponseIsRecoveredWithinOverlap(t *testing.T) {
	e := newRecoveryEnv(t)
	t2 := e.rotate(e.t1) // response carrying t2 is lost; the agent still holds t1
	if t2 == "" || t2 == e.t1 {
		t.Fatalf("rotation minted %q", t2)
	}
	e.now = e.now.Add(30 * time.Second)

	for i := 0; i < 3; i++ { // retries are idempotent
		if !e.hub.Authenticate(e.host, e.t1) {
			t.Fatal("previous-generation token must authenticate inside the overlap")
		}
		if got := e.rotate(e.t1); got != t2 {
			t.Fatalf("attempt %d: recovery returned %q, want the unchanged current token %q", i, got, t2)
		}
	}
	host, err := e.db.GetHost(context.Background(), e.host)
	if err != nil {
		t.Fatal(err)
	}
	if host.TokenGeneration != 2 || host.PreviousTokenGeneration != 1 {
		t.Fatalf("recovery must not advance generations: gen=%d prev=%d", host.TokenGeneration, host.PreviousTokenGeneration)
	}
	if want := e.now.Add(-30*time.Second + tokenOverlapWindow); !host.PreviousTokenExpiresAt.Equal(want) {
		t.Fatalf("recovery must not extend the overlap window: got %s want %s", host.PreviousTokenExpiresAt, want)
	}

	// The agent now holds t2 and rotation resumes normally.
	t3 := e.rotate(t2)
	if t3 == "" || t3 == t2 {
		t.Fatalf("normal rotation after recovery minted %q", t3)
	}
	if e.hub.Authenticate(e.host, e.t1) {
		t.Fatal("t1 is now two generations old and must be rejected")
	}
}

func TestRecoveredTokenKeepsOriginalExpiry(t *testing.T) {
	e := newRecoveryEnv(t)
	t2 := e.rotate(e.t1)
	e.now = e.now.Add(4 * time.Minute)
	got := e.rotate(e.t1)
	if got != t2 {
		t.Fatal("recovery must re-deliver byte-identical token, so its expiry is never extended")
	}
}

func TestRecoveryDeniedOnceCurrentGenerationWasUsed(t *testing.T) {
	e := newRecoveryEnv(t)
	t2 := e.rotate(e.t1)
	if !e.hub.Authenticate(e.host, t2) {
		t.Fatal("current token must authenticate")
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("previous-generation token must not obtain the current token after it was used, got %q", got)
	}
	if !e.hub.Authenticate(e.host, e.t1) {
		t.Fatal("previous token still authenticates inside the overlap (unchanged behaviour)")
	}
}

func TestRecoveryDeniedAfterUseSurvivesRestart(t *testing.T) {
	e := newRecoveryEnv(t)
	t2 := e.rotate(e.t1)
	if !e.hub.Authenticate(e.host, t2) {
		t.Fatal("current token must authenticate")
	}
	restarted := e.newHub(e.db) // fresh process: no in-memory markers
	if got, err := restarted.RotateToken(context.Background(), e.host, e.t1); err != nil || got != "" {
		t.Fatalf("persisted use marker must block recovery after restart, got %q err=%v", got, err)
	}
}

// failingUpserts hides HostUpdater (exercising the read-modify-write fallback)
// and makes UpsertHost fail on demand while reads keep working.
type failingUpserts struct {
	store.Store
	fail bool
}

func (f *failingUpserts) UpsertHost(ctx context.Context, h core.Host) error {
	if f.fail {
		return errors.New("disk full")
	}
	return f.Store.UpsertHost(ctx, h)
}

// failingUpdater is the production shape: a store with HostUpdater whose
// UpdateHost fails on demand while reads keep working.
type failingUpdater struct {
	store.Store
	updater store.HostUpdater
	fail    atomic.Bool
}

func newFailingUpdater(db *store.SQLite) *failingUpdater {
	return &failingUpdater{Store: db, updater: db}
}

func (f *failingUpdater) UpdateHost(ctx context.Context, id string, mutate func(*core.Host) error) (core.Host, error) {
	if f.fail.Load() {
		return core.Host{}, errors.New("database is locked")
	}
	return f.updater.UpdateHost(ctx, id, mutate)
}

func TestFailedFirstUseIsRetryableAndNotAccepted(t *testing.T) {
	e := newRecoveryEnv(t)
	flaky := newFailingUpdater(e.db)
	e.hub = e.newHub(flaky)
	t2 := e.rotate(e.t1)

	flaky.fail.Store(true)
	err := e.hub.AuthenticateAgent(context.Background(), e.host, t2)
	if !errors.Is(err, ErrAgentAuthUnavailable) || errors.Is(err, ErrAgentUnauthorized) {
		t.Fatalf("storage failure must be retryable, not an invalid credential: %v", err)
	}
	if e.hub.Authenticate(e.host, t2) {
		t.Fatal("first use must not be accepted when it could not be recorded")
	}
	// The failed attempt recorded nothing, so the lost-response recovery still works.
	flaky.fail.Store(false)
	if got := e.rotate(e.t1); got != t2 {
		t.Fatalf("nothing was recorded as used, recovery must still redeliver t2, got %q", got)
	}
	// The agent retries and is accepted; from then on recovery is closed.
	if err := e.hub.AuthenticateAgent(context.Background(), e.host, t2); err != nil {
		t.Fatalf("retry after storage recovered: %v", err)
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("recovery must be closed after the durable first use, got %q", got)
	}
}

func TestFailedFirstUseWithoutUpdaterIsRetryable(t *testing.T) {
	e := newRecoveryEnv(t)
	wrapped := &failingUpserts{Store: e.db}
	e.hub = e.newHub(wrapped)
	t2 := e.rotate(e.t1)
	wrapped.fail = true
	if err := e.hub.AuthenticateAgent(context.Background(), e.host, t2); !errors.Is(err, ErrAgentAuthUnavailable) {
		t.Fatalf("fallback path must report a retryable failure, got %v", err)
	}
	wrapped.fail = false
	if err := e.hub.AuthenticateAgent(context.Background(), e.host, t2); err != nil {
		t.Fatal(err)
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("recovery must be closed after durable first use, got %q", got)
	}
}

func TestReadFailureIsRetryableUnknownHostIsUnauthorized(t *testing.T) {
	e := newRecoveryEnv(t)
	if err := e.hub.AuthenticateAgent(context.Background(), "missing-host", e.t1); !errors.Is(err, ErrAgentUnauthorized) {
		t.Fatalf("unknown host with a well-formed token must be unauthorized, got %v", err)
	}
	e.db.Close()
	if err := e.hub.AuthenticateAgent(context.Background(), e.host, e.t1); !errors.Is(err, ErrAgentAuthUnavailable) {
		t.Fatalf("a failing store must be retryable, got %v", err)
	}
}

func TestRestartAfterFailedFirstUsePersistenceStaysConsistent(t *testing.T) {
	e := newRecoveryEnv(t)
	flaky := newFailingUpdater(e.db)
	e.hub = e.newHub(flaky)
	t2 := e.rotate(e.t1)
	flaky.fail.Store(true)
	if err := e.hub.AuthenticateAgent(context.Background(), e.host, t2); !errors.Is(err, ErrAgentAuthUnavailable) {
		t.Fatalf("got %v", err)
	}
	// Process restart: a fresh Hub on the same durable store has no memory of the attempt.
	restarted := e.newHub(e.db)
	if err := restarted.AuthenticateAgent(context.Background(), e.host, t2); err != nil {
		t.Fatalf("agent retry after restart: %v", err)
	}
	if got, err := restarted.RotateToken(context.Background(), e.host, e.t1); err != nil || got != "" {
		t.Fatalf("recovery must be closed once the retry was durably accepted, got %q err=%v", got, err)
	}
	// And the other order: recovery served first, then the agent is still accepted.
	e2 := newRecoveryEnv(t)
	t2b := e2.rotate(e2.t1)
	if got := e2.newHub(e2.db).rotateForTest(t, e2.host, e2.t1); got != t2b {
		t.Fatalf("recovery after restart got %q", got)
	}
	if err := e2.newHub(e2.db).AuthenticateAgent(context.Background(), e2.host, t2b); err != nil {
		t.Fatalf("current token must still authenticate after recovery: %v", err)
	}
}

func (h *Hub) rotateForTest(t *testing.T, hostID, token string) string {
	t.Helper()
	out, err := h.RotateToken(context.Background(), hostID, token)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// openSharedStores opens two independent connections to one database file,
// as two control-plane instances would.
func openSharedStores(t *testing.T) (*store.SQLite, *store.SQLite) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "hub.db")
	a, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	b, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { a.Close(); b.Close() })
	return a, b
}

func TestTwoHubsSharingOneStoreNeverBothUseAndRecover(t *testing.T) {
	dbA, dbB := openSharedStores(t)
	e := &recoveryEnv{t: t, db: dbA, now: time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)}
	hubA, hubB := e.newHub(dbA), e.newHub(dbB)
	enrolled, err := hubA.Enroll(context.Background(), recoveryEnrollSecret, agent.EnrollRequest{
		Name: "compute-1", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	host, t1 := enrolled.HostID, enrolled.AgentToken
	t2 := hubA.rotateForTest(t, host, t1)

	// Instance A accepts the real agent's first use of t2; instance B must then
	// refuse to hand t2 to the previous-generation holder.
	if err := hubA.AuthenticateAgent(context.Background(), host, t2); err != nil {
		t.Fatal(err)
	}
	if got := hubB.rotateForTest(t, host, t1); got != "" {
		t.Fatalf("instance B recovered a credential instance A already accepted: %q", got)
	}
	if err := hubB.AuthenticateAgent(context.Background(), host, t1); err != nil {
		t.Fatalf("previous token still authenticates in the overlap: %v", err)
	}

	// Reverse order on a fresh host: B recovers before any use, A still accepts t2.
	enrolled, err = hubA.Enroll(context.Background(), recoveryEnrollSecret, agent.EnrollRequest{
		Name: "compute-2", Provider: "docker", Capabilities: provider.Capabilities{Provider: "docker"},
	})
	if err != nil {
		t.Fatal(err)
	}
	host, t1 = enrolled.HostID, enrolled.AgentToken
	t2 = hubA.rotateForTest(t, host, t1)
	if got := hubB.rotateForTest(t, host, t1); got != t2 {
		t.Fatalf("unused current credential must be recoverable from the other instance, got %q", got)
	}
	if err := hubA.AuthenticateAgent(context.Background(), host, t2); err != nil {
		t.Fatal(err)
	}
	if got := hubB.rotateForTest(t, host, t1); got != "" {
		t.Fatalf("recovery must close after use, got %q", got)
	}
}

func TestConcurrentFirstUseAndRecovery(t *testing.T) {
	for i := 0; i < 25; i++ {
		e := newRecoveryEnv(t)
		t2 := e.rotate(e.t1)
		other := e.newHub(e.db)

		var usedDone atomic.Bool
		var wg sync.WaitGroup
		var useErr error
		var recovered string
		var recoverErr error
		var closedBeforeStart bool
		start := make(chan struct{})
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			useErr = e.hub.AuthenticateAgent(context.Background(), e.host, t2)
			usedDone.Store(true)
		}()
		go func() {
			defer wg.Done()
			<-start
			closedBeforeStart = usedDone.Load()
			recovered, recoverErr = other.RotateToken(context.Background(), e.host, e.t1)
		}()
		close(start)
		wg.Wait()

		if useErr != nil {
			t.Fatalf("iteration %d: the real agent's first use failed: %v", i, useErr)
		}
		if recoverErr != nil {
			t.Fatalf("iteration %d: recovery errored: %v", i, recoverErr)
		}
		if closedBeforeStart && recovered != "" {
			t.Fatalf("iteration %d: recovery handed out the credential after its first use completed", i)
		}
		if recovered != "" && recovered != t2 {
			t.Fatalf("iteration %d: recovery returned an unexpected token", i)
		}
		if got := e.rotate(e.t1); got != "" {
			t.Fatalf("iteration %d: once first use is durable recovery must be closed, got %q", i, got)
		}
	}
}

func TestRecoveryDeniedAfterOverlapExpires(t *testing.T) {
	e := newRecoveryEnv(t)
	e.rotate(e.t1)
	e.now = e.now.Add(tokenOverlapWindow + time.Second)
	if e.hub.Authenticate(e.host, e.t1) {
		t.Fatal("previous token must be rejected after the overlap")
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("expired previous-generation token must not obtain a token, got %q", got)
	}
}

func TestRecoveryDeniedForTokensOlderThanPrevious(t *testing.T) {
	e := newRecoveryEnv(t)
	t2 := e.rotate(e.t1)
	e.rotate(t2) // t3 current, t2 previous, t1 two generations old
	if e.hub.Authenticate(e.host, e.t1) {
		t.Fatal("two-generations-old token must be rejected")
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("two-generations-old token must not obtain a token, got %q", got)
	}
}

func TestRecoveryDeniedAfterRevocationAndArchive(t *testing.T) {
	e := newRecoveryEnv(t)
	e.rotate(e.t1)
	if _, err := e.hub.RevokeHostCredentials(context.Background(), e.host); err != nil {
		t.Fatal(err)
	}
	if e.hub.Authenticate(e.host, e.t1) {
		t.Fatal("revoked credentials must not authenticate")
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("revoked previous token must not obtain a token, got %q", got)
	}

	e = newRecoveryEnv(t)
	e.rotate(e.t1)
	host, err := e.db.GetHost(context.Background(), e.host)
	if err != nil {
		t.Fatal(err)
	}
	host.State = core.HostArchived
	if err := e.db.UpsertHost(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	if e.hub.Authenticate(e.host, e.t1) {
		t.Fatal("archived host must not authenticate")
	}
	if got, _ := e.hub.RotateToken(context.Background(), e.host, e.t1); got != "" {
		t.Fatalf("archived host must not obtain a token, got %q", got)
	}
}

func TestRecoveryDeniedForLegacyHostWithoutRecordedExpiry(t *testing.T) {
	e := newRecoveryEnv(t)
	e.rotate(e.t1)
	host, err := e.db.GetHost(context.Background(), e.host)
	if err != nil {
		t.Fatal(err)
	}
	host.TokenExpiresAt = time.Time{} // row written before expiries were recorded
	if err := e.db.UpsertHost(context.Background(), host); err != nil {
		t.Fatal(err)
	}
	if got := e.rotate(e.t1); got != "" {
		t.Fatalf("unknown current-token expiry must fail closed, got %q", got)
	}
}
