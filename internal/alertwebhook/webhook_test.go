package alertwebhook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/store"
)

func openStore(t *testing.T, path string) *store.SQLite {
	t.Helper()
	st, err := store.OpenSQLite(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func testNotifier(t *testing.T, cfg Config, st store.Store, now *time.Time) *Notifier {
	t.Helper()
	d, err := New([]Config{cfg}, st)
	if err != nil {
		t.Fatal(err)
	}
	n := d.Destinations()[0]
	if now != nil {
		n.now = func() time.Time { return *now }
	}
	return n
}

func queueOpen(t *testing.T, st *store.SQLite, id string, now time.Time) {
	t.Helper()
	alert := store.FleetAlert{ID: "alert-" + id, Title: "Host down", Detail: "detail", Severity: "critical", State: "active", FirstSeenAt: now, Announced: true,
		AffectedPools: []store.FleetAlertPool{{ID: "p1", Name: "pool one"}}}
	event := store.FleetAlertDelivery{ID: id, IncidentID: "inc-" + id, Event: "open", State: store.DeliveryPending, Alert: alert, CreatedAt: now, NextAttemptAt: now}
	if err := st.SaveFleetAlertIncident(context.Background(), alert, event.IncidentID, []store.FleetAlertDelivery{event}); err != nil {
		t.Fatal(err)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		ok   bool
	}{
		{"https", Config{URL: "https://example.com/hook"}, true},
		{"http public name", Config{URL: "http://example.com/secret-path"}, false},
		{"http public name opt-in", Config{URL: "http://example.com/hook", AllowHTTP: true}, true},
		{"http private", Config{URL: "http://192.168.1.5:8080/hook"}, true},
		{"http public ip", Config{URL: "http://8.8.8.8/secret-path"}, false},
		{"http localhost", Config{URL: "http://localhost/hook"}, true},
		{"userinfo", Config{URL: "https://user:secret-path@example.com/"}, false},
		{"other scheme", Config{URL: "file:///secret-path"}, false},
		{"unparseable", Config{URL: "https://example.com/%zzsecret-path"}, false},
		{"ntfy without topic", Config{URL: "https://ntfy.sh/", Format: "ntfy"}, false},
		{"short delay", Config{URL: "https://example.com/secret-path", Delay: time.Second}, false},
		{"severity", Config{URL: "https://example.com/secret-path", MinSeverity: "info"}, false},
		{"format", Config{URL: "https://example.com/secret-path", Format: "xml"}, false},
	} {
		_, err := tc.cfg.validate()
		if (err == nil) != tc.ok {
			t.Errorf("%s: err=%v", tc.name, err)
		}
		if err != nil && strings.Contains(err.Error(), "secret-path") {
			t.Errorf("%s: error leaks the URL: %v", tc.name, err)
		}
	}
	cfg := Config{URL: "https://example.com/secret-path", Token: "secret-token"}
	if s := fmt.Sprintf("%v %+v %#v", cfg, cfg, cfg); strings.Contains(s, "secret") {
		t.Fatalf("formatted config leaks: %s", s)
	}
}

func TestConfigFromEnvOffByDefaultAndReadsFiles(t *testing.T) {
	if cfgs, err := ConfigFromEnv(""); len(cfgs) != 0 || err != nil {
		t.Fatalf("%d destinations, err=%v", len(cfgs), err)
	}
	dir := t.TempDir()
	write := func(name, value string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(value), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_URL_FILE", write("url", "https://example.com/hook\n"))
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_TOKEN_FILE", write("token", "tok\n"))
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_DELAY", "7m")
	cfgs, err := ConfigFromEnv("https://hub.example.com/")
	if err != nil || len(cfgs) != 1 {
		t.Fatalf("%d destinations, err=%v", len(cfgs), err)
	}
	if cfg := cfgs[0]; cfg.Name != "" || len(cfg.Kinds) != 0 || cfg.URL != "https://example.com/hook" || cfg.Token != "tok" || cfg.Delay != 7*time.Minute ||
		cfg.MinSeverity != "warning" || cfg.Format != FormatJSON || cfg.PublicURL != "https://hub.example.com" {
		t.Fatalf("delay=%v severity=%s format=%s", cfg.Delay, cfg.MinSeverity, cfg.Format)
	}
	t.Setenv("RUNNERHUB_ALERT_WEBHOOK_TOKEN_FILE", write("empty", " \n"))
	if _, err := ConfigFromEnv(""); err == nil {
		t.Fatal("empty secret file accepted")
	}
}

func TestDeliveryIsSignedAndNotRepeatedAfterRestart(t *testing.T) {
	type request struct {
		header http.Header
		body   []byte
	}
	got := make(chan request, 5)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got <- request{r.Header.Clone(), body}
	}))
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "db")
	st := openStore(t, path)
	now := time.Now().UTC()
	queueOpen(t, st, "e1", now)
	cfg := Config{URL: srv.URL + "/hook", Token: "tok", SigningSecret: "sig", PublicURL: "https://hub"}
	if sent, err := testNotifier(t, cfg, st, &now).deliverNext(t.Context()); !sent || err != nil {
		t.Fatalf("sent=%v err=%v", sent, err)
	}
	r := <-got
	if r.header.Get("Authorization") != "Bearer tok" || r.header.Get("X-RunnerHub-Event-Id") != "e1" ||
		r.header.Get("X-RunnerHub-Signature") != "sha256="+sign("sig", r.header.Get("X-RunnerHub-Timestamp"), r.body) {
		t.Fatalf("headers=%v", r.header)
	}
	var p payload
	if err := json.Unmarshal(r.body, &p); err != nil || p.Version != 1 || p.Event != "open" || p.EventID != "e1" || p.IncidentID != "inc-e1" ||
		p.Alert.AffectedPoolCount != 1 || p.Alert.AffectedPools[0].Name != "pool one" || p.URL != "https://hub/" {
		t.Fatalf("payload=%s err=%v", r.body, err)
	}
	_ = st.Close()
	st = openStore(t, path)
	queueOpen(t, st, "e1", now) // the same event queued again is ignored
	later := now.Add(24 * time.Hour)
	if sent, err := testNotifier(t, cfg, st, &later).deliverNext(t.Context()); sent || err != nil {
		t.Fatalf("resent after restart: sent=%v err=%v", sent, err)
	}
}

func TestRestartDuringRequestRetriesSameEvent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	st := openStore(t, path)
	now := time.Now().UTC()
	queueOpen(t, st, "e1", now)
	if _, ok, err := st.ClaimFleetAlertDelivery(t.Context(), "", now, now.Add(time.Minute)); !ok || err != nil {
		t.Fatal(ok, err)
	}
	_ = st.Close() // crash before the outcome was recorded
	st = openStore(t, path)
	if _, ok, _ := st.ClaimFleetAlertDelivery(t.Context(), "", now.Add(time.Second), now.Add(time.Minute)); ok {
		t.Fatal("claimed twice within the lease")
	}
	d, ok, err := st.ClaimFleetAlertDelivery(t.Context(), "", now.Add(2*time.Minute), now.Add(3*time.Minute))
	if err != nil || !ok || d.ID != "e1" || d.Attempts != 2 || !d.Uncertain {
		t.Fatalf("d=%+v ok=%v err=%v", d, ok, err)
	}
}

func TestRetryBackoffIsBounded(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "120")
		}
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	now := time.Now().UTC().Truncate(time.Millisecond)
	queueOpen(t, st, "e1", now)
	n := testNotifier(t, Config{URL: srv.URL + "/hook"}, st, &now)
	want := []time.Duration{2 * time.Minute, time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute}
	for i, delay := range want {
		if sent, err := n.deliverNext(t.Context()); !sent || err != nil {
			t.Fatalf("attempt %d: sent=%v err=%v", i+1, sent, err)
		}
		now = now.Add(delay - time.Millisecond)
		if sent, _ := n.deliverNext(t.Context()); sent {
			t.Fatalf("attempt %d retried before its backoff", i+2)
		}
		now = now.Add(time.Millisecond)
	}
	if sent, err := n.deliverNext(t.Context()); !sent || err != nil {
		t.Fatal(sent, err)
	}
	last, err := st.LastFleetAlertDelivery(t.Context(), "")
	if err != nil || last.State != store.DeliveryFailed || last.Attempts != maxAttempts || last.LastStatus != 503 {
		t.Fatalf("last=%+v err=%v", last, err)
	}
	now = now.Add(24 * time.Hour)
	if sent, _ := n.deliverNext(t.Context()); sent || hits.Load() != maxAttempts {
		t.Fatalf("kept retrying: %d requests", hits.Load())
	}
}

func TestRedirectIsNotFollowed(t *testing.T) {
	var leaked atomic.Bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { leaked.Store(true) }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	d, err := testNotifier(t, Config{URL: srv.URL + "/hook", Token: "tok"}, st, nil).sendTest(t.Context())
	if err != nil || d.State != store.DeliveryFailed || d.LastStatus != 307 || leaked.Load() {
		t.Fatalf("d=%+v err=%v leaked=%v", d, err, leaked.Load())
	}
}

func TestFailuresNeverExposeSecrets(t *testing.T) {
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, "bad "+r.Header.Get("Authorization")+r.URL.String())
	}))
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	defer srv.Close()
	for _, base := range []string{srv.URL, closed.URL} {
		st := openStore(t, filepath.Join(t.TempDir(), "db"))
		now := time.Now().UTC()
		queueOpen(t, st, "e1", now)
		n := testNotifier(t, Config{URL: base + "/s3cret-path?key=s3cret-query", Token: "s3cret-token", SigningSecret: "s3cret-sign"}, st, &now)
		if _, err := n.deliverNext(t.Context()); err != nil {
			t.Fatal(err)
		}
		last, _ := st.LastFleetAlertDelivery(t.Context(), "")
		out, _ := json.Marshal(last)
		if last.LastError == "" || strings.Contains(string(out)+n.Endpoint(), "s3cret") {
			t.Fatalf("stored result leaks or is empty: %s", out)
		}
	}
	if logs.Len() == 0 || strings.Contains(logs.String(), "s3cret") {
		t.Fatalf("logs: %q", logs.String())
	}
}

func TestBlockedDestinations(t *testing.T) {
	for _, ip := range []string{"169.254.169.254", "::ffff:169.254.169.254", "fe80::1", "0.0.0.0", "224.0.0.1", "fd00:ec2::254"} {
		if !forbiddenIP(netip.MustParseAddr(ip)) {
			t.Errorf("%s allowed", ip)
		}
	}
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	d, err := testNotifier(t, Config{URL: "https://169.254.169.254/latest"}, st, nil).sendTest(t.Context())
	if err != nil || d.LastError != errBlockedAddress.Error() {
		t.Fatalf("d=%+v err=%v", d, err)
	}
}

func TestSlowEndpointDoesNotHoldTheDatabase(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		close(started)
		<-release
	}))
	defer srv.Close()
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	now := time.Now().UTC()
	queueOpen(t, st, "e1", now)
	n := testNotifier(t, Config{URL: srv.URL + "/hook"}, st, nil)
	done := make(chan error, 1)
	go func() { _, err := n.deliverNext(context.Background()); done <- err }()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// Acknowledging mid-request withdraws the event but not a success.
	alert, err := st.GetFleetAlert(ctx, "alert-e1")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFleetAlertIncident(ctx, alert, "inc-e1", nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if last, _ := st.LastFleetAlertDelivery(t.Context(), ""); last.State != store.DeliveryDelivered {
		t.Fatalf("last=%+v", last)
	}
}

func TestNtfyFormat(t *testing.T) {
	bodies := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies <- r.URL.Path + " " + string(b)
	}))
	defer srv.Close()
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	now := time.Now().UTC()
	queueOpen(t, st, "e1", now)
	if _, err := testNotifier(t, Config{URL: srv.URL + "/base/topic", Format: "ntfy"}, st, &now).deliverNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := <-bodies; got != `/base/ {"topic":"topic","title":"Host down","message":"detail","priority":5,"tags":["rotating_light"]}` {
		t.Fatal(got)
	}
}

// holdRequests returns a server that parks each request until release sends it
// a status code.
func holdRequests(t *testing.T) (srv *httptest.Server, started chan string, release chan int) {
	t.Helper()
	started, release = make(chan string, 10), make(chan int)
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started <- r.Header.Get("X-RunnerHub-Event")
		w.WriteHeader(<-release)
	}))
	t.Cleanup(srv.Close)
	return srv, started, release
}

func TestResolveDuringRequestFollowsItsOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		silence bool
		want    string
	}{
		{"rejected", 403, false, ""},
		{"rejected after acknowledge", 403, true, ""},
		{"accepted", 200, false, "resolve"},
		{"uncertain", 504, false, "resolve"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, started, release := holdRequests(t)
			st := openStore(t, filepath.Join(t.TempDir(), "db"))
			now := time.Now().UTC()
			queueOpen(t, st, "e1", now)
			n := testNotifier(t, Config{URL: srv.URL + "/hook"}, st, &now)
			done := make(chan error, 1)
			go func() { _, err := n.deliverNext(context.Background()); done <- err }()
			<-started
			alert, err := st.GetFleetAlert(t.Context(), "alert-e1")
			if err != nil {
				t.Fatal(err)
			}
			if tc.silence {
				if err := st.SaveFleetAlertIncident(t.Context(), alert, "inc-e1", nil); err != nil {
					t.Fatal(err)
				}
			}
			alert.State = store.FleetAlertResolved
			resolve := store.FleetAlertDelivery{ID: "r1", IncidentID: "inc-e1", Event: "resolve", State: store.DeliveryPending, Alert: alert, CreatedAt: now, NextAttemptAt: now}
			if err := st.ResolveFleetAlertIncident(t.Context(), alert, "inc-e1", []store.FleetAlertDelivery{resolve}); err != nil {
				t.Fatal(err)
			}
			release <- tc.status
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			now = now.Add(time.Hour)
			d, ok, err := st.ClaimFleetAlertDelivery(t.Context(), "", now, now.Add(time.Minute))
			if err != nil || ok != (tc.want != "") || d.Event != tc.want {
				t.Fatalf("next event %q (claimed %v, err %v), want %q", d.Event, ok, err, tc.want)
			}
		})
	}
}

func TestShutdownRecordsTheRequestInFlight(t *testing.T) {
	srv, started, release := holdRequests(t)
	st := openStore(t, filepath.Join(t.TempDir(), "db"))
	queueOpen(t, st, "e1", time.Now().UTC())
	n := testNotifier(t, Config{URL: srv.URL + "/hook"}, st, nil)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { n.run(ctx, nil); close(done) }()
	<-started
	cancel()
	time.Sleep(100 * time.Millisecond) // let the cancellation reach the client
	select {
	case release <- 200:
	case <-time.After(2 * time.Second):
		t.Fatal("handler gone")
	}
	<-done // the caller closes the store after this
	if last, err := st.LastFleetAlertDelivery(t.Context(), ""); err != nil || last.State != store.DeliveryDelivered {
		t.Fatalf("last=%+v err=%v", last, err)
	}
}
