package githubauth

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func resp(r *http.Request, code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header), Request: r}
}

func newTestManager(t *testing.T, dir string, client *http.Client) *Manager {
	t.Helper()
	m, err := New(Config{
		ClientID: "Iv1.test", ClientSecret: "secret", AppSlug: "runnerhub-test",
		PublicURL: "http://runnerhub.local:8787", APIURL: "https://api.github.test", StateDir: dir, HTTPClient: client,
	})
	if err != nil {
		t.Fatal(err)
	}
	recordOwner(t, m, "octouser")
	return m
}

// recordOwner makes login the recorded owner, as its sign-in would have: an
// owner session is honoured only while the owner record names its account.
func recordOwner(t testing.TB, m *Manager, login string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(m.stateDir, OwnerFileName), []byte(login+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func sessionReq(sid string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, "http://runnerhub.local:8787/api/v1/hosts", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: sid})
	return req
}

func expiringSession() session {
	return session{
		Login: "octouser", Token: "old-token", RefreshToken: "old-refresh", CSRF: "csrf",
		ExpiresAt: time.Now().Add(24 * time.Hour), TokenExpiresAt: time.Now().Add(time.Minute), RefreshExpiresAt: time.Now().Add(24 * time.Hour),
	}
}

// B1: refresh must not hold m.mu, must dedupe, and must back off after failure.
func TestRefreshDoesNotHoldManagerLockAndDedupes(t *testing.T) {
	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		close(started)
		<-release
		return resp(r, 200, `{"access_token":"new","expires_in":28800,"refresh_token":"new-refresh"}`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	m.sessions["sid"] = expiringSession()

	var wg sync.WaitGroup
	for i := 0; i < 5; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if s, ok := m.sessionFor(sessionReq("sid"), false); !ok || s.Token != "new" {
				t.Errorf("session=%+v ok=%v", s, ok)
			}
		}()
	}
	<-started
	locked := make(chan struct{})
	go func() {
		m.mu.Lock()
		close(locked) // proves the lock was acquired while the refresh is blocked
		m.mu.Unlock()
	}()
	select {
	case <-locked:
	case <-time.After(2 * time.Second):
		t.Fatal("manager mutex held across refresh HTTP call")
	}
	close(release)
	wg.Wait()
	if n := calls.Load(); n != 1 {
		t.Fatalf("refresh calls=%d, want 1", n)
	}
}

func TestFailedRefreshBacksOffWhileOldTokenValid(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return resp(r, 502, `bad gateway`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	m.sessions["sid"] = expiringSession()
	for i := 0; i < 4; i++ {
		s, ok := m.sessionFor(sessionReq("sid"), false)
		if !ok || s.Token != "old-token" {
			t.Fatalf("attempt %d: session=%+v ok=%v", i, s, ok)
		}
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("refresh calls=%d, want 1 (backoff)", n)
	}
	// After the backoff elapses a retry happens.
	m.mu.Lock()
	m.refreshBackoff["sid"] = time.Now().Add(-time.Second)
	m.mu.Unlock()
	if _, ok := m.sessionFor(sessionReq("sid"), false); !ok {
		t.Fatal("session dropped while old token valid")
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("refresh calls=%d, want 2 after backoff", n)
	}
}

func TestRefreshSurvivesLeaderCancellation(t *testing.T) {
	release := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		<-release
		if r.Context().Err() != nil {
			return nil, r.Context().Err()
		}
		return resp(r, 200, `{"access_token":"new","expires_in":28800,"refresh_token":"rotated"}`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	m.sessions["sid"] = expiringSession()
	ctx, cancel := context.WithCancel(context.Background())
	req := sessionReq("sid").WithContext(ctx)
	done := make(chan struct{})
	go func() { m.sessionFor(req, false); close(done) }()
	time.Sleep(50 * time.Millisecond)
	cancel()
	close(release)
	<-done
	m.mu.Lock()
	got := m.sessions["sid"]
	m.mu.Unlock()
	if got.RefreshToken != "rotated" {
		t.Fatalf("rotated refresh token lost after client cancel: %+v", got)
	}
}

// B5: persist failure after refresh is retried, not silently lost.
func TestRefreshPersistFailureIsRetried(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return resp(r, 200, `{"access_token":"new","expires_in":28800,"refresh_token":"rotated"}`), nil
	})}
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root user: root can write to a read-only directory")
	}
	stateDir := t.TempDir()
	m := newTestManager(t, stateDir, client)
	m.sessions["sid"] = expiringSession()
	// The owner record stays readable, but no session file can be written.
	if err := os.Chmod(stateDir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(stateDir, 0o700) })
	if s, ok := m.sessionFor(sessionReq("sid"), false); !ok || s.RefreshToken != "rotated" {
		t.Fatalf("session=%+v ok=%v", s, ok)
	}
	m.mu.Lock()
	dirty := m.persistDirty
	m.mu.Unlock()
	if !dirty {
		t.Fatal("persist failure not tracked")
	}
	// Disk recovers; the next request persists the rotated token.
	if err := os.Chmod(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, ok := m.sessionFor(sessionReq("sid"), false); !ok {
		t.Fatal("session lost")
	}
	restarted := newTestManager(t, stateDir, client)
	if got := restarted.sessions["sid"]; got.RefreshToken != "rotated" {
		t.Fatalf("rotated refresh token not persisted after retry: %+v", got)
	}
}

// B2: a cancelled leader must not poison waiters.
func TestDiscoveryLeaderCancellationDoesNotPoisonWaiters(t *testing.T) {
	release := make(chan struct{})
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		<-release
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		return resp(r, 200, `{"installations":[{"id":42,"account":{"login":"eutelic","type":"Organization"}}]}`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	s := session{Login: "octouser", Token: "t"}
	leaderCtx, cancel := context.WithCancel(context.Background())
	leaderReq := httptest.NewRequest(http.MethodGet, "/x", nil).WithContext(leaderCtx)
	waiterReq := httptest.NewRequest(http.MethodGet, "/x", nil)
	leaderErr := make(chan error, 1)
	go func() { _, err := m.cachedInstallations(leaderReq.Context(), s); leaderErr <- err }()
	time.Sleep(50 * time.Millisecond)
	waiterRes := make(chan error, 1)
	go func() {
		items, err := m.cachedInstallations(waiterReq.Context(), s)
		if err == nil && len(items) != 1 {
			err = fmt.Errorf("items=%v", items)
		}
		waiterRes <- err
	}()
	time.Sleep(50 * time.Millisecond)
	cancel()
	if err := <-leaderErr; err == nil {
		t.Fatal("cancelled leader should return its context error")
	}
	close(release)
	if err := <-waiterRes; err != nil {
		t.Fatalf("waiter poisoned by leader cancellation: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("calls=%d, want 1", calls.Load())
	}
}

// B3: invalidation fences in-flight flights.
func TestInvalidateDiscoveryFencesInFlightFlight(t *testing.T) {
	var calls atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		n := calls.Add(1)
		if n == 1 {
			close(firstStarted)
			<-releaseFirst
			return resp(r, 200, `{"installations":[{"id":1,"account":{"login":"stale"}}]}`), nil
		}
		return resp(r, 200, `{"installations":[{"id":2,"account":{"login":"fresh"}}]}`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	s := session{Login: "octouser", Token: "t"}
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	staleDone := make(chan struct{})
	go func() { m.cachedInstallations(req.Context(), s); close(staleDone) }()
	<-firstStarted
	m.invalidateDiscovery(session{Login: "octouser"})
	items, err := m.cachedInstallations(req.Context(), s)
	if err != nil || len(items) != 1 || items[0].ID != 2 {
		t.Fatalf("post-invalidation read joined stale flight: %v %v", items, err)
	}
	close(releaseFirst)
	<-staleDone
	items, _ = m.cachedInstallations(req.Context(), s)
	if len(items) != 1 || items[0].ID != 2 {
		t.Fatalf("stale leader re-cached old data: %v", items)
	}
}

// B4: installations are paginated.
func TestInstallationsArePaginated(t *testing.T) {
	var pages []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		page := r.URL.Query().Get("page")
		pages = append(pages, page)
		var sb strings.Builder
		sb.WriteString(`{"installations":[`)
		count, base := 100, 0
		if page == "2" {
			count, base = 3, 100
		}
		for i := 0; i < count; i++ {
			if i > 0 {
				sb.WriteString(",")
			}
			fmt.Fprintf(&sb, `{"id":%d,"account":{"login":"a%d","type":"Organization"}}`, base+i+1, base+i)
		}
		sb.WriteString(`]}`)
		return resp(r, 200, sb.String()), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	items, err := m.installations(context.Background(), "t")
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 103 || strings.Join(pages, ",") != "1,2" {
		t.Fatalf("items=%d pages=%v", len(items), pages)
	}
}

// Review fix 1: an expired access token must still be refreshed during backoff.
func TestExpiredTokenRefreshesDespiteBackoff(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return resp(r, 200, `{"access_token":"new","expires_in":28800,"refresh_token":"new-refresh"}`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	s := expiringSession()
	s.TokenExpiresAt = time.Now().Add(-time.Second)
	m.sessions["sid"] = s
	m.refreshBackoff["sid"] = time.Now().Add(time.Minute)
	got, ok := m.sessionFor(sessionReq("sid"), false)
	if !ok || got.Token != "new" || calls.Load() != 1 {
		t.Fatalf("session=%+v ok=%v calls=%d", got, ok, calls.Load())
	}
}

// Review fix 1: if that refresh fails, the dead session is dropped.
func TestExpiredTokenFailedRefreshDropsSession(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return resp(r, 502, `bad gateway`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	s := expiringSession()
	s.TokenExpiresAt = time.Now().Add(-time.Second)
	m.sessions["sid"] = s
	m.refreshBackoff["sid"] = time.Now().Add(time.Minute)
	if _, ok := m.sessionFor(sessionReq("sid"), false); ok {
		t.Fatal("expected session dropped")
	}
	m.mu.Lock()
	_, exists := m.sessions["sid"]
	m.mu.Unlock()
	if exists {
		t.Fatal("session still present")
	}
}

func pagedBody(key string, n int) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, `{%q:[`, key)
	for i := 0; i < n; i++ {
		if i > 0 {
			sb.WriteString(",")
		}
		fmt.Fprintf(&sb, `{"id":%d,"full_name":"o/r%d","account":{"login":"a","type":"User"}}`, i+1, i)
	}
	sb.WriteString(`]}`)
	return sb.String()
}

// Review fix 2: endless full pages must stop at maxDiscoveryPages.
func TestDiscoveryPaginationIsBounded(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		key := "installations"
		if strings.Contains(r.URL.Path, "/repositories") {
			key = "repositories"
		}
		return resp(r, 200, pagedBody(key, 100)), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	if _, err := m.installations(context.Background(), "t"); err == nil {
		t.Fatal("installations: expected page-limit error")
	}
	if n := calls.Load(); n != maxDiscoveryPages {
		t.Fatalf("installation calls=%d, want %d", n, maxDiscoveryPages)
	}
	calls.Store(0)
	if _, err := m.repositoriesForInstallation(context.Background(), "t", Installation{ID: 7}); err == nil {
		t.Fatal("repositories: expected page-limit error")
	}
	if n := calls.Load(); n != maxDiscoveryPages {
		t.Fatalf("repository calls=%d, want %d", n, maxDiscoveryPages)
	}
}

// Review fix 3: expires_in <= skew must not loop refreshing.
func TestShortLivedRefreshedTokenDoesNotLoop(t *testing.T) {
	var calls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		return resp(r, 200, `{"access_token":"short","expires_in":60,"refresh_token":"r2"}`), nil
	})}
	m := newTestManager(t, t.TempDir(), client)
	m.sessions["sid"] = expiringSession()
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 3; i++ {
			if s, ok := m.sessionFor(sessionReq("sid"), false); !ok || s.Token != "short" {
				t.Errorf("session=%+v ok=%v", s, ok)
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("refresh loop did not terminate")
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("refresh calls=%d, want 1", n)
	}
}

// Review fix 4: the detached context is derived before the goroutine starts,
// so cancelling/finishing the caller cannot race with the flight.
type detachedTestKey struct{}

func TestDetachedContextDerivedSynchronously(t *testing.T) {
	ctx, cancel := context.WithCancel(context.WithValue(context.Background(), detachedTestKey{}, "v"))
	dctx, dcancel := detachedContext(ctx)
	defer dcancel()
	cancel()
	if dctx.Err() != nil {
		t.Fatal("detached context was cancelled with parent")
	}
	if _, ok := dctx.Deadline(); !ok {
		t.Fatal("detached context must be bounded")
	}
}

// Review fix 5: logout clears refresh backoff bookkeeping.
func TestLogoutClearsRefreshBackoff(t *testing.T) {
	m := newTestManager(t, t.TempDir(), &http.Client{})
	s := expiringSession()
	s.TokenExpiresAt = time.Now().Add(time.Hour)
	m.sessions["sid"] = s
	m.refreshBackoff["sid"] = time.Now().Add(time.Minute)
	req := httptest.NewRequest(http.MethodPost, "http://runnerhub.local:8787/auth/github/logout", nil)
	req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: "sid"})
	req.Header.Set("X-RunnerHub-CSRF", "csrf")
	rec := httptest.NewRecorder()
	m.Logout(rec, req)
	m.mu.Lock()
	_, has := m.refreshBackoff["sid"]
	m.mu.Unlock()
	if has {
		t.Fatal("refreshBackoff entry survived logout")
	}
}
