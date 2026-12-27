package api

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/alertwebhook"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// alertFleet drives the reconciler minute by minute with chosen listener
// states and inspects the durable alerts and queued events.
type alertFleet struct {
	t      *testing.T
	st     *store.SQLite
	svc    *Service
	now    time.Time
	states map[string]string
	path   string
	cfg    alertwebhook.Config
	more   []alertwebhook.Config // destinations after cfg
}

func newAlertFleet(t *testing.T, pools int, cfg alertwebhook.Config) *alertFleet {
	t.Helper()
	f := &alertFleet{t: t, now: time.Date(2026, 12, 22, 15, 17, 0, 0, time.UTC), states: map[string]string{}, path: filepath.Join(t.TempDir(), "db"), cfg: cfg}
	f.open()
	for i := range pools {
		id := fmt.Sprintf("p%02d", i)
		if err := f.st.UpsertPool(t.Context(), core.RunnerPool{ID: id, Name: "pool-" + id, GitHubInstallationID: 1}); err != nil {
			t.Fatal(err)
		}
		f.states[id] = "ready"
	}
	t.Cleanup(func() { _ = f.st.Close() })
	return f
}

func (f *alertFleet) open() {
	f.t.Helper()
	st, err := store.OpenSQLite(f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	f.st = st
	f.svc = &Service{Store: st, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("admin-key:admin:admin,view-key:viewer:viewer,op-key:operator:operator")})}
	if f.cfg.URL != "" {
		if f.svc.AlertNotifier, err = alertwebhook.New(append([]alertwebhook.Config{f.cfg}, f.more...), st); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *alertFleet) set(state string, from, to int) {
	for i := from; i < to; i++ {
		f.states[fmt.Sprintf("p%02d", i)] = state
	}
}

func (f *alertFleet) sample() {
	f.t.Helper()
	statuses := map[string]scaleSetStatusResponse{}
	for id, state := range f.states {
		if state != "" {
			statuses[id] = scaleSetStatusResponse{PoolID: id, State: state, UpdatedAt: f.now}
		}
	}
	f.svc.scaleSetStatuses = statuses
	if err := f.svc.reconcileFleetAlertsAt(f.t.Context(), f.now); err != nil {
		f.t.Fatal(err)
	}
}

// run samples once per minute for the given number of minutes.
func (f *alertFleet) run(minutes int) {
	for range minutes {
		f.sample()
		f.now = f.now.Add(time.Minute)
	}
}

func (f *alertFleet) alert(id string) store.FleetAlert {
	f.t.Helper()
	a, err := f.st.GetFleetAlert(f.t.Context(), id)
	if err != nil {
		f.t.Fatalf("%s: %v", id, err)
	}
	return a
}

func (f *alertFleet) openIDs() string {
	f.t.Helper()
	open, err := f.st.ListOpenFleetAlerts(f.t.Context())
	if err != nil {
		f.t.Fatal(err)
	}
	seen := map[string]string{}
	for _, a := range open {
		seen[a.ID] = a.State
	}
	out, _ := json.Marshal(seen)
	return string(out)
}

func (f *alertFleet) wantOpen(want string) {
	f.t.Helper()
	if got := f.openIDs(); got != want {
		f.t.Fatalf("open alerts at %s = %s, want %s", f.now.Format("15:04"), got, want)
	}
}

func (f *alertFleet) act(id, action string) {
	f.t.Helper()
	req := httptest.NewRequest("POST", "/api/v1/fleet-alerts/"+id+"/"+action, nil)
	req.Header.Set("Authorization", "Bearer admin-key")
	res := httptest.NewRecorder()
	f.svc.Handler().ServeHTTP(res, req)
	if res.Code != 200 {
		f.t.Fatalf("%s: %d %s", action, res.Code, res.Body)
	}
}

// drain marks every due event delivered and returns "event alertID severity".
func (f *alertFleet) drain() []string {
	f.t.Helper()
	out := []string{}
	for {
		d, ok, err := f.st.ClaimFleetAlertDelivery(f.t.Context(), "", f.now, f.now.Add(time.Minute))
		if err != nil {
			f.t.Fatal(err)
		}
		if !ok {
			return out
		}
		out = append(out, d.Event+" "+d.Alert.ID+" "+d.Alert.Severity)
		d.State = store.DeliveryDelivered
		if err := f.st.FinishFleetAlertDelivery(f.t.Context(), d); err != nil {
			f.t.Fatal(err)
		}
	}
}

func (f *alertFleet) wantEvents(want ...string) {
	f.t.Helper()
	if got := f.drain(); strings.Join(got, "|") != strings.Join(want, "|") {
		f.t.Fatalf("events at %s = %q, want %q", f.now.Format("15:04"), got, want)
	}
}

var webhookConfig = alertwebhook.Config{URL: "https://alerts.invalid/s3cret-path", Token: "s3cret-token"}

const incidentID = listenerIncidentID

func TestFleetWideListenerBlipIsOneObservationAndNoNotification(t *testing.T) {
	f := newAlertFleet(t, 41, webhookConfig)
	f.run(1)
	f.set("error", 0, 41)
	f.run(1)
	f.wantOpen(`{"listeners:none-ready":"observing"}`)
	a := f.alert(incidentID)
	if len(a.AffectedPools) != 41 || a.Severity != "critical" || !strings.Contains(a.Detail, "Affected pools (41): pool-p00") || !strings.Contains(a.Detail, "and 31 more") {
		t.Fatalf("incident=%+v", a)
	}
	f.set("ready", 0, 41)
	f.run(1)
	f.wantOpen(`{}`)
	all, _ := f.st.ListFleetAlerts(t.Context())
	if len(all) != 1 {
		t.Fatalf("%d alert rows for one blip", len(all))
	}
	f.now = f.now.Add(time.Hour)
	f.wantEvents()
}

func TestSustainedFleetOutageNotifiesOnceThenResolvesOnce(t *testing.T) {
	f := newAlertFleet(t, 41, webhookConfig)
	f.set("error", 0, 41)
	f.run(5)
	f.wantEvents()
	f.run(1)
	f.wantEvents("open listeners:none-ready critical")
	f.run(10)
	f.wantEvents()
	f.set("ready", 0, 41)
	f.run(5)
	f.wantOpen(`{"listeners:none-ready":"resolving"}`)
	f.wantEvents()
	f.run(1)
	f.wantOpen(`{}`)
	f.wantEvents("resolve listeners:none-ready critical")
	f.run(10)
	f.wantEvents()
}

func TestIsolatedListenerFailuresStayIndividual(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 2)
	f.run(6)
	f.wantOpen(`{"listener:p00":"active","listener:p01":"active"}`)
	f.wantEvents("open listener:p00 warning", "open listener:p01 warning")
}

func TestSinglePoolOutageIsOneCriticalAlert(t *testing.T) {
	f := newAlertFleet(t, 1, webhookConfig)
	f.set("error", 0, 1)
	f.run(6)
	f.wantEvents("open listener:p00 critical")
	// Retrying is not recovery, and must not swap in a second alert.
	f.set("starting", 0, 1)
	f.run(10)
	f.wantOpen(`{"listener:p00":"active"}`)
	f.wantEvents()
}

func TestGrowthFromOneToManyKeepsTheAcknowledgedAlert(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 1)
	f.run(6)
	f.wantEvents("open listener:p00 warning")
	f.act("listener:p00", "acknowledge")
	f.set("error", 0, 4)
	f.run(6)
	f.wantOpen(`{"listener:p00":"active","listeners:none-ready":"active"}`)
	f.wantEvents("open listeners:none-ready warning")
	if a := f.alert(incidentID); len(a.AffectedPools) != 3 || !a.AcknowledgedAt.IsZero() {
		t.Fatalf("incident=%+v", a)
	}
	if f.alert("listener:p00").AcknowledgedAt.IsZero() {
		t.Fatal("individual acknowledgement lost")
	}
}

func TestGrowthWhileObservingFoldsIntoTheIncident(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 1)
	f.run(2)
	f.wantOpen(`{"listener:p00":"observing"}`)
	first := f.alert("listener:p00").FirstSeenAt
	f.set("error", 0, 5)
	f.run(1)
	f.wantOpen(`{"listeners:none-ready":"observing"}`)
	if f.alert("listener:p00").State != store.FleetAlertGrouped {
		t.Fatal("observation was not folded")
	}
	// The blip ends for all but the first: it keeps its original age.
	f.set("ready", 1, 5)
	f.run(1)
	f.wantOpen(`{"listener:p00":"observing"}`)
	if got := f.alert("listener:p00").FirstSeenAt; !got.Equal(first) {
		t.Fatalf("first seen %v, want %v", got, first)
	}
	f.run(2)
	f.wantEvents("open listener:p00 warning")
}

func TestPartialRecoveryToOnePoolHandsOverAcknowledgementAndMute(t *testing.T) {
	for _, action := range []string{"acknowledge", "mute"} {
		t.Run(action, func(t *testing.T) {
			f := newAlertFleet(t, 10, webhookConfig)
			f.now = time.Now().UTC() // the mute action uses the real clock
			f.set("error", 0, 10)
			f.run(6)
			f.wantEvents("open listeners:none-ready critical")
			f.act(incidentID, action)
			before := f.alert(incidentID)
			f.set("ready", 2, 10)
			f.run(7) // two still failing: same incident
			f.wantOpen(`{"listeners:none-ready":"active"}`)
			f.set("ready", 1, 2)
			f.run(5)
			f.wantOpen(`{"listeners:none-ready":"resolving"}`)
			f.wantEvents()
			if d := f.alert(incidentID).Detail; !strings.Contains(d, "pool-p00 is still failing") {
				t.Fatal(d)
			}
			f.run(1)
			f.wantOpen(`{"listener:p00":"active"}`)
			left := f.alert("listener:p00")
			if !left.AcknowledgedAt.Equal(before.AcknowledgedAt) || !left.MutedUntil.Equal(before.MutedUntil) {
				t.Fatalf("%s lost in hand-over: %+v", action, left)
			}
			f.run(10)
			if action == "acknowledge" {
				f.wantEvents("resolve listeners:none-ready warning")
				return
			}
			// Both the resolve and the remaining listener wait for the mute.
			f.wantEvents()
			f.now = before.MutedUntil.Add(time.Minute)
			f.run(1)
			f.wantEvents("resolve listeners:none-ready warning", "open listener:p00 warning")
		})
	}
}

func TestFluctuatingFailuresDoNotFlapOrRepeat(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 4)
	f.run(6)
	f.wantEvents("open listeners:none-ready warning")
	for range 8 {
		f.set("ready", 1, 4)
		f.run(2)
		f.wantOpen(`{"listeners:none-ready":"resolving"}`)
		f.set("backing_off", 0, 4)
		f.run(1)
		f.set("starting", 0, 4)
		f.run(1)
		f.wantOpen(`{"listeners:none-ready":"active"}`)
	}
	f.wantEvents()
}

func TestRestartKeepsIncidentAndDoesNotNotifyTwice(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6)
	f.wantEvents("open listeners:none-ready critical")
	_ = f.st.Close()
	f.open()
	f.set("", 0, 10) // no listener telemetry yet
	f.run(8)
	f.wantOpen(`{"listeners:none-ready":"active"}`)
	f.set("error", 0, 10)
	f.run(3)
	f.wantEvents()
	f.set("ready", 0, 10)
	f.run(6)
	f.wantEvents("resolve listeners:none-ready critical")
}

func TestSeverityRiseNotifiesAgainEvenAfterWarningWasAcknowledged(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 3)
	f.run(6)
	f.wantEvents("open listeners:none-ready warning")
	f.act(incidentID, "acknowledge")
	f.set("error", 3, 10)
	f.run(1) // a blip to critical stays quiet
	f.set("ready", 3, 10)
	f.run(6)
	f.wantEvents()
	f.set("error", 3, 10)
	f.run(6)
	f.wantEvents("open listeners:none-ready critical")
	if f.alert(incidentID).AcknowledgedAt.IsZero() {
		t.Fatal("acknowledgement lost")
	}
}

func TestOpenNeverSentMeansNoResolve(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6) // queued, but the endpoint never took it
	f.set("ready", 0, 10)
	f.run(6)
	f.wantOpen(`{}`)
	f.wantEvents()
}

func TestUncertainOpenIsWithdrawnButResolved(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6)
	if _, ok, err := f.st.ClaimFleetAlertDelivery(t.Context(), "", f.now, f.now.Add(time.Minute)); !ok || err != nil {
		t.Fatal(ok, err) // the outcome is never recorded
	}
	f.set("ready", 0, 10)
	f.run(6)
	// The open may have arrived, so it is resolved, but not sent for a problem
	// that is over.
	f.wantEvents("resolve listeners:none-ready critical")
}

func TestAcknowledgeAndMuteSuppressNotifications(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6)
	f.act(incidentID, "acknowledge") // withdraws the queued event
	f.run(5)
	f.wantEvents()
	f.set("ready", 0, 10)
	f.run(6)
	f.wantEvents()

	g := newAlertFleet(t, 10, webhookConfig)
	g.now = time.Now().UTC() // the mute action uses the real clock
	g.set("error", 0, 10)
	g.run(6)
	g.act(incidentID, "mute")
	g.run(5)
	g.wantEvents()
	g.now = g.now.Add(time.Hour)
	g.run(1)
	g.wantEvents("open listeners:none-ready critical")
	g.act(incidentID, "mute")
	muted := g.alert(incidentID)
	muted.MutedUntil = g.now.Add(time.Hour)
	if err := g.st.UpsertFleetAlert(t.Context(), muted); err != nil {
		t.Fatal(err)
	}
	g.set("ready", 0, 10)
	g.run(6)
	g.wantOpen(`{}`)
	g.wantEvents()
	g.set("error", 0, 10) // a mute outlives a brief recovery
	g.run(1)
	if !g.alert(incidentID).MutedUntil.After(g.now) {
		t.Fatal("mute lost when the alert reopened")
	}
	g.set("ready", 0, 10)
	g.now = g.now.Add(time.Hour)
	g.run(1)
	g.wantEvents("resolve listeners:none-ready critical")
}

func TestMinimumSeverity(t *testing.T) {
	cfg := webhookConfig
	cfg.MinSeverity = "critical"
	f := newAlertFleet(t, 10, cfg)
	f.set("error", 0, 3)
	f.run(12)
	f.wantEvents()
	f.set("ready", 0, 3)
	f.run(6)
	f.wantEvents()
}

// claimAll delivers every due event of one destination, like drain.
func (f *alertFleet) claimAll(destination string) string {
	f.t.Helper()
	var out []string
	for {
		d, ok, err := f.st.ClaimFleetAlertDelivery(f.t.Context(), destination, f.now, f.now.Add(time.Minute))
		if err != nil {
			f.t.Fatal(err)
		}
		if !ok {
			return strings.Join(out, "|")
		}
		out = append(out, d.Event+" "+d.Alert.ID+" "+d.Alert.Severity)
		d.State = store.DeliveryDelivered
		if err := f.st.FinishFleetAlertDelivery(f.t.Context(), d); err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestAlertsAreRoutedBySeverityAndKind(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.more = []alertwebhook.Config{
		{Name: "critical", URL: "https://alerts.invalid/a", Format: "slack", MinSeverity: "critical"},
		{Name: "outage", URL: "https://alerts.invalid/b", Format: "discord", Kinds: []string{"listener_outage"}},
		{Name: "hosts", URL: "https://alerts.invalid/c", Kinds: []string{"host_offline", "lost_cleanup_full"}},
	}
	_ = f.st.Close()
	f.open()
	want := func(all, critical, outage, hosts string) {
		t.Helper()
		for name, want := range map[string]string{"": all, "critical": critical, "outage": outage, "hosts": hosts} {
			if got := f.claimAll(name); got != want {
				t.Errorf("%s at %s: got %q, want %q", name, f.now.Format("15:04"), got, want)
			}
		}
	}
	f.set("error", 0, 3)
	f.run(6)
	const warning, critical = "open listeners:none-ready warning", "open listeners:none-ready critical"
	want(warning, "", warning, "")
	f.set("error", 3, 10) // now of kind no_ready_listeners
	f.run(6)
	want(critical, critical, "", "")
	f.set("ready", 0, 10)
	f.run(6)
	// Everyone who heard of it hears that it is over, though its kind changed.
	const over = "resolve listeners:none-ready critical"
	want(over, over, over, "")
}

func TestAlertsNameTheAffectedPool(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 1)
	f.run(1)
	if a := f.alert("listener:p00"); a.AffectedID != "p00" || a.AffectedName != "pool-p00" {
		t.Fatalf("alert=%+v", a)
	}
}

// A kind missing from alertwebhook.Kinds could not be routed.
func TestEveryAlertCauseIsARoutableKind(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]bool{}
	for _, file := range files {
		if strings.HasSuffix(file, "_test.go") {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(src), "fleetAlertCandidate") {
			continue
		}
		for _, m := range regexp.MustCompile(`(?:\bCause:|\bcause :?=|\.Cause =|cause(?:Host|Runner)\w+\s*=)\s*"([a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
			found[m[1]] = true
			if !slices.Contains(alertwebhook.Kinds, m[1]) {
				t.Errorf("%s: cause %q is not in alertwebhook.Kinds", file, m[1])
			}
		}
	}
	if len(found) != len(alertwebhook.Kinds) {
		t.Errorf("found causes %v, want exactly %v", found, alertwebhook.Kinds)
	}
}

func TestDeliveryTestReportsEveryDestination(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if strings.Contains(r.URL.Path, "bad") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, r.URL.String())
		}
	}))
	defer srv.Close()
	f := newAlertFleet(t, 1, alertwebhook.Config{URL: srv.URL + "/s3cret", Token: "s3cret-token"})
	f.more = []alertwebhook.Config{
		{Name: "chat", URL: srv.URL + "/s3cret-bad", Format: "slack", Token: "s3cret-token"},
		{Name: "hosts", URL: srv.URL + "/s3cret", Format: "discord", MinSeverity: "critical", Kinds: []string{"host_offline"}},
	}
	_ = f.st.Close()
	f.open()
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	call := func(method, path, key string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		req.Header.Set("Authorization", "Bearer "+key)
		res := httptest.NewRecorder()
		f.svc.Handler().ServeHTTP(res, req)
		return res.Code, res.Body.String()
	}
	const status, test = "/api/v1/fleet-alert-delivery", "/api/v1/fleet-alert-delivery/test"
	for _, key := range []string{"view-key", "op-key"} {
		if code, _ := call("POST", test, key); code != 403 || hits.Load() != 0 {
			t.Fatalf("%s: %d, %d requests", key, code, hits.Load())
		}
	}
	code, body := call("POST", test, "admin-key")
	var got fleetAlertTestResult
	if err := json.Unmarshal([]byte(body), &got); err != nil || code != 200 || got.State != "failed" || len(got.Results) != 3 {
		t.Fatalf("%d %s", code, body)
	}
	for i, want := range []string{"default delivered 200 ", "chat failed 404 HTTP 404", "hosts delivered 200 "} {
		r := got.Results[i]
		if s := fmt.Sprintf("%s %s %d %s", r.Destination, r.State, r.StatusCode, r.Error); s != want {
			t.Errorf("result %q, want %q", s, want)
		}
	}
	_, viewer := call("GET", status, "view-key")
	_, admin := call("GET", status, "admin-key")
	_, audit := call("GET", "/api/v1/audit?limit=50", "admin-key")
	if strings.Contains(viewer, "endpoint") || strings.Count(admin, `"endpoint":"`+srv.URL+`"`) != 3 || !strings.Contains(admin, `"kinds":["host_offline"]`) {
		t.Errorf("viewer %s\nadmin %s", viewer, admin)
	}
	if strings.Count(audit, "fleet_alert_delivery_test") != 3 || !strings.Contains(audit, "chat: HTTP 404") {
		t.Errorf("audit %s", audit)
	}
	if all := body + viewer + admin + audit + logs.String(); strings.Contains(all, "s3cret") {
		t.Errorf("leaked secret: %s", all)
	}
}

func TestDeliveryDisabledQueuesNothing(t *testing.T) {
	f := newAlertFleet(t, 10, alertwebhook.Config{})
	f.set("error", 0, 10)
	f.run(8)
	f.wantOpen(`{"listeners:none-ready":"active"}`)
	f.set("ready", 0, 10)
	f.run(6)
	f.wantOpen(`{}`)
	f.wantEvents()
}

func TestFleetAlertDeliveryEndpoints(t *testing.T) {
	var mu sync.Mutex
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		requests = append(requests, string(body))
		if len(requests) > 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "s3cret-response")
		}
	}))
	defer srv.Close()
	f := newAlertFleet(t, 1, alertwebhook.Config{URL: srv.URL + "/s3cret-path", Token: "s3cret-token"})
	call := func(method, path, key string) (int, string) {
		req := httptest.NewRequest(method, path, nil)
		if key != "" {
			req.Header.Set("Authorization", "Bearer "+key)
		}
		res := httptest.NewRecorder()
		f.svc.Handler().ServeHTTP(res, req)
		return res.Code, res.Body.String()
	}
	const status, test = "/api/v1/fleet-alert-delivery", "/api/v1/fleet-alert-delivery/test"
	for key, want := range map[string]int{"": 401, "view-key": 403, "op-key": 403} {
		if code, _ := call("POST", test, key); code != want {
			t.Errorf("test as %q = %d, want %d", key, code, want)
		}
	}
	if code, body := call("GET", status, "view-key"); code != 200 || strings.Contains(body, "endpoint") || !strings.Contains(body, `"canTest":false`) {
		t.Fatalf("viewer status %d %s", code, body)
	}
	if len(requests) != 0 {
		t.Fatal("a denied request was sent")
	}
	if code, body := call("POST", test, "admin-key"); code != 200 || !strings.Contains(body, `"state":"delivered"`) {
		t.Fatalf("test %d %s", code, body)
	}
	code, failed := call("POST", test, "admin-key")
	if code != 200 || !strings.Contains(failed, `"state":"failed"`) || !strings.Contains(failed, "HTTP 403") {
		t.Fatalf("test %d %s", code, failed)
	}
	_, shown := call("GET", status, "admin-key")
	if !strings.Contains(shown, `"endpoint":"`+srv.URL+`"`) || !strings.Contains(shown, `"state":"failed"`) {
		t.Fatal(shown)
	}
	_, audit := call("GET", "/api/v1/audit?limit=50", "admin-key")
	if !strings.Contains(audit, "fleet_alert_delivery_test") || strings.Contains(failed+shown+audit, "s3cret") {
		t.Fatalf("missing audit or leaked secret: %s", audit)
	}
	f.svc.AlertNotifier = nil
	if code, body := call("GET", status, "view-key"); code != 200 || !strings.Contains(body, `"configured":false`) {
		t.Fatal(code, body)
	}
	if code, _ := call("POST", test, "admin-key"); code != 409 {
		t.Fatal(code)
	}
}

func (f *alertFleet) sql(query string, args ...any) {
	f.t.Helper()
	db, err := sql.Open("sqlite", f.path)
	if err != nil {
		f.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(query, args...); err != nil {
		f.t.Fatal(err)
	}
}

// legacyAlert stores an alert exactly as the release before grouping did.
func (f *alertFleet) legacyAlert(id, cause, kind, entity, severity, extra string, firstSeen time.Time) {
	f.t.Helper()
	at := func(v time.Time) string { return v.Format(time.RFC3339Nano) }
	if extra == "" {
		extra = `"acknowledgedAt":"0001-01-01T00:00:00Z","mutedUntil":"0001-01-01T00:00:00Z"`
	}
	f.sql(`INSERT INTO fleet_alerts(id,data,updated_at) VALUES(?,?,?)`, id, []byte(fmt.Sprintf(
		`{"id":%q,"title":"legacy","detail":"legacy","href":"/diagnostics.html","severity":%q,"cause":%q,"affectedType":%q,"affectedId":%q,"state":"active","firstSeenAt":%q,"lastSeenAt":%q,"recoveryStartedAt":"0001-01-01T00:00:00Z","resolvedAt":"0001-01-01T00:00:00Z",%s}`,
		id, severity, cause, kind, entity, at(firstSeen), at(f.now), extra)), at(f.now))
}

func (f *alertFleet) legacyOutage(from, to int, start time.Time) {
	for i := from; i < to; i++ {
		id := fmt.Sprintf("p%02d", i)
		f.legacyAlert("listener:"+id, "listener_error", "pool", id, "warning", "", start)
	}
}

func TestUpgradeDuringOutageFoldsLegacyRowsIntoOneIncident(t *testing.T) {
	f := newAlertFleet(t, 41, webhookConfig)
	start := f.now.Add(-20 * time.Minute)
	f.legacyAlert(incidentID, "no_ready_listeners", "fleet", "listeners", "critical", "", start)
	f.legacyOutage(3, 41, start)
	f.legacyAlert("listener:p00", "listener_error", "pool", "p00", "warning", "", start.Add(-72*time.Hour)) // isolated, much older
	f.legacyAlert("listener:p01", "listener_error", "pool", "p01", "warning", `"acknowledgedAt":"2026-12-22T15:00:00Z"`, start)
	f.legacyAlert("listener:p02", "listener_error", "pool", "p02", "warning", `"mutedUntil":"2026-12-22T19:00:00Z"`, start)
	f.set("", 0, 41) // telemetry returns gradually after the restart
	f.run(2)
	f.wantEvents()
	f.set("error", 0, 6)
	f.run(1)
	f.set("error", 0, 41)
	f.run(3)
	f.wantOpen(`{"listener:p00":"active","listener:p01":"active","listener:p02":"active","listeners:none-ready":"active"}`)
	if a := f.alert(incidentID); len(a.AffectedPools) != 38 || !a.FirstSeenAt.Equal(start) || !a.AffectedPools[0].Since.Equal(start) {
		t.Fatalf("incident covers %d pools since %v", len(a.AffectedPools), a.FirstSeenAt)
	}
	if f.alert("listener:p01").AcknowledgedAt.IsZero() || f.alert("listener:p02").MutedUntil.IsZero() {
		t.Fatal("operator action lost")
	}
	got := f.drain()
	if len(got) != 2 {
		t.Fatalf("events=%q, want the incident and the older isolated alert", got)
	}
	f.run(10)
	f.wantEvents()
}

func TestUpgradeDuringPartialOutageAndRecovery(t *testing.T) {
	f := newAlertFleet(t, 41, webhookConfig)
	// One listener was ready, so the old release had no fleet-wide row.
	f.legacyOutage(1, 41, f.now.Add(-20*time.Minute))
	f.set("", 1, 41)
	f.run(1)
	f.set("error", 1, 2) // a single early report must not page on its own
	f.run(1)
	f.set("error", 1, 41)
	f.run(6)
	f.wantOpen(`{"listeners:none-ready":"active"}`)
	f.wantEvents("open listeners:none-ready critical")

	g := newAlertFleet(t, 41, webhookConfig)
	g.legacyOutage(0, 41, g.now.Add(-20*time.Minute))
	g.run(8) // healthy by the time the new release looks
	g.wantOpen(`{}`)
	g.wantEvents()
}

// pause and resume write the stored maintenance state at the test's clock.
func (f *alertFleet) setMaintenance(state store.MaintenanceState) {
	f.t.Helper()
	if err := f.st.SetMaintenance(f.t.Context(), state); err != nil {
		f.t.Fatal(err)
	}
}

func (f *alertFleet) pause() {
	f.t.Helper()
	f.setMaintenance(store.MaintenanceState{Paused: true, Generation: "g", RequestedAt: f.now})
}

func (f *alertFleet) resume() {
	f.t.Helper()
	f.setMaintenance(store.MaintenanceState{Generation: "g", ResumedAt: f.now})
}

// pruneAll applies the history limit the way the notifier does over time.
func (f *alertFleet) pruneAll(keep int) {
	f.t.Helper()
	for {
		n, err := f.st.PruneFleetAlertDeliveries(f.t.Context(), f.now, keep)
		if err != nil {
			f.t.Fatal(err)
		}
		if n == 0 {
			return
		}
	}
}

func TestMaintenanceHoldsNotifiedIncident(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6)
	f.wantEvents("open listeners:none-ready critical")
	f.act(incidentID, "acknowledge")
	f.pause()
	f.set("", 0, 10)
	f.run(30)
	f.wantOpen(`{"listeners:none-ready":"active"}`)
	f.wantEvents()
	f.resume()
	f.set("error", 0, 10)
	f.run(10)
	f.wantEvents() // the same incident continues quietly
	if f.alert(incidentID).AcknowledgedAt.IsZero() {
		t.Fatal("acknowledgement lost across maintenance")
	}
	f.pause()
	f.set("ready", 0, 10) // recovers during maintenance
	f.run(10)
	f.wantEvents()
	f.resume()
	f.run(5)
	f.wantEvents()
	f.run(1)
	f.wantEvents("resolve listeners:none-ready critical")
}

func TestMaintenanceCausedAlertsDoNotPage(t *testing.T) {
	cfg := webhookConfig
	cfg.Delay = 10 * time.Minute
	f := newAlertFleet(t, 10, cfg)
	f.set("error", 0, 10)
	f.run(7) // active, not yet announced
	f.pause()
	f.run(20)
	f.resume()
	f.run(8) // listeners are still coming back
	f.set("ready", 0, 10)
	f.run(10)
	f.wantOpen(`{}`)
	f.wantEvents()
}

func TestMaintenanceWithdrawsUnsentOpen(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6) // queued, never sent
	f.pause()
	f.run(3)
	f.wantEvents()
	f.resume()
	f.run(5)
	f.wantEvents()
	f.run(1) // still failing for the full delay after maintenance
	f.wantEvents("open listeners:none-ready critical")
}

func TestUnfinishedMaintenanceDoesNotSilenceAlertsForever(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.pause()
	f.set("error", 0, 10)
	f.run(110)
	f.wantOpen(`{}`)
	f.wantEvents()
	f.run(25)
	f.wantEvents("open listeners:none-ready critical")
	f.set("ready", 0, 10)
	f.run(6)
	f.wantOpen(`{}`)
	f.wantEvents("resolve listeners:none-ready critical")
}

func TestOscillatingSeverityDoesNotPageRepeatedly(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 10)
	f.run(6)
	f.wantEvents("open listeners:none-ready critical")
	events := []string{}
	for range 40 { // about nine hours
		f.set("ready", 3, 10)
		f.run(7)
		f.set("error", 0, 10)
		f.run(7)
		events = append(events, f.drain()...)
	}
	if len(events) == 0 || len(events) > 2 {
		t.Fatalf("%d repeat pages in nine hours: %q", len(events), events)
	}
}

func TestRestartingListenerTextIsNotMisleading(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 1)
	f.run(6)
	f.set("starting", 0, 1)
	f.run(1)
	if a := f.alert("listener:p00"); a.State != "active" || !strings.Contains(a.Title, "starting") || strings.Contains(a.Detail, "reports a sustained error") {
		t.Fatalf("title=%q detail=%q", a.Title, a.Detail)
	}
	g := newAlertFleet(t, 10, webhookConfig)
	g.set("error", 0, 5)
	g.run(6)
	g.set("starting", 1, 4)
	g.run(1)
	if a := g.alert(incidentID); !strings.Contains(a.Title, "5 of 10 scale-set listeners are not ready") || !strings.Contains(a.Detail, "2 failing, 3 starting") {
		t.Fatalf("title=%q detail=%q", a.Title, a.Detail)
	}
	g.set("starting", 0, 5)
	g.run(1)
	if a := g.alert(incidentID); a.State != "active" || !strings.Contains(a.Detail, "5 starting") {
		t.Fatalf("state=%s detail=%q", a.State, a.Detail)
	}
}

func TestDeliveryTestRequiresCSRFForBrowserSessions(t *testing.T) {
	hits := make(chan struct{}, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits <- struct{}{} }))
	defer srv.Close()
	f := newAlertFleet(t, 1, alertwebhook.Config{URL: srv.URL + "/hook"})
	f.svc.Auth = auth.New(auth.Config{SessionAuthenticator: newPreflightGitHubManager(t, http.NotFound).Authenticate})
	for token, want := range map[string]int{"": 401, "wrong": 401, "csrf-1": 200} {
		req := httptest.NewRequest("POST", "/api/v1/fleet-alert-delivery/test", nil)
		req.AddCookie(&http.Cookie{Name: "runnerhub_session", Value: "sess-1"})
		if token != "" {
			req.Header.Set("X-RunnerHub-CSRF", token)
		}
		res := httptest.NewRecorder()
		f.svc.Handler().ServeHTTP(res, req)
		if res.Code != want {
			t.Errorf("token %q: %d, want %d", token, res.Code, want)
		}
	}
	if len(hits) != 1 {
		t.Fatalf("%d notifications sent, want 1", len(hits))
	}
}

func TestUnrecoveredMemberIsHandedOverWhenTheIncidentCloses(t *testing.T) {
	for _, state := range []string{"starting", ""} {
		t.Run("state "+state, func(t *testing.T) {
			f := newAlertFleet(t, 4, webhookConfig)
			f.set("error", 0, 3)
			f.run(6)
			f.wantEvents("open listeners:none-ready critical")
			f.act(incidentID, "acknowledge")
			f.set("ready", 0, 2)
			f.set(state, 2, 3)
			f.run(7)
			f.wantOpen(`{"listener:p02":"active"}`)
			if f.alert("listener:p02").AcknowledgedAt.IsZero() {
				t.Fatal("acknowledgement lost")
			}
			f.run(10)
			f.wantOpen(`{"listener:p02":"active"}`)
			f.set("ready", 2, 3)
			f.run(6)
			f.wantOpen(`{}`)
		})
	}
}

func TestShortMaintenanceBetweenSamplesInvalidatesUnsentOpens(t *testing.T) {
	for _, restart := range []bool{false, true} {
		f := newAlertFleet(t, 4, webhookConfig)
		f.set("error", 0, 4)
		f.run(6) // queued, not sent
		now := f.now
		f.pause()
		f.now = now.Add(20 * time.Second)
		f.resume()
		if restart {
			_ = f.st.Close()
			f.open()
		}
		f.set("ready", 0, 4)
		f.now = now.Add(30 * time.Second)
		f.wantEvents()
		f.run(10)
		f.wantOpen(`{}`)
		f.wantEvents()
	}
}

func TestLegacyProtectedRowStillCountsAsCorrelated(t *testing.T) {
	f := newAlertFleet(t, 4, webhookConfig)
	start := f.now.Add(-20 * time.Minute)
	f.legacyOutage(0, 2, start)
	f.legacyAlert("listener:p02", "listener_error", "pool", "p02", "warning", `"acknowledgedAt":"2026-12-22T15:00:00Z"`, start)
	f.set("error", 0, 3)
	f.run(8)
	f.wantOpen(`{"listener:p02":"active","listeners:none-ready":"active"}`)
	if got := f.drain(); len(got) != 1 {
		t.Fatalf("events=%q, want one", got)
	}
	if f.alert("listener:p02").AcknowledgedAt.IsZero() {
		t.Fatal("acknowledgement lost")
	}

	g := newAlertFleet(t, 10, webhookConfig)
	for i := range 3 {
		id := fmt.Sprintf("p%02d", i)
		g.legacyAlert("listener:"+id, "listener_error", "pool", id, "warning", "", start.Add(-time.Duration(i)*time.Hour))
	}
	g.set("error", 0, 3)
	g.run(1)
	g.wantOpen(`{"listener:p00":"active","listener:p01":"active","listener:p02":"active"}`)
}

func TestWithdrawnEscalationDoesNotRepeatTheWarning(t *testing.T) {
	f := newAlertFleet(t, 10, webhookConfig)
	f.set("error", 0, 3)
	f.run(6)
	f.wantEvents("open listeners:none-ready warning")
	other := store.FleetAlert{ID: "other", State: store.FleetAlertResolved, FirstSeenAt: f.now}
	for i := range 510 {
		d := store.FleetAlertDelivery{ID: fmt.Sprint("o", i), IncidentID: "other", Event: store.FleetAlertEventTest, State: store.DeliveryDelivered, Alert: other, LastAttemptAt: f.now}
		if err := f.st.FinishFleetAlertDelivery(t.Context(), d); err != nil {
			t.Fatal(err)
		}
	}
	f.pruneAll(store.FleetAlertDeliveryHistory)
	f.set("error", 0, 10)
	f.run(6) // critical queued, not sent
	f.pause()
	f.run(3)
	f.resume()
	f.set("ready", 3, 10)
	f.run(12)
	f.wantEvents()
}

func TestSilentListenersDoNotHideAFailingOne(t *testing.T) {
	t.Run("silent member", func(t *testing.T) {
		f := newAlertFleet(t, 10, webhookConfig)
		f.set("error", 0, 3)
		f.run(2)
		f.set("", 1, 3) // two stop reporting while the first keeps failing
		f.run(4)
		f.wantEvents("open listeners:none-ready warning")
	})
	t.Run("silent listener with its own alert", func(t *testing.T) {
		f := newAlertFleet(t, 2, webhookConfig)
		f.set("error", 0, 1)
		f.run(6)
		f.wantEvents("open listener:p00 warning")
		f.set("error", 1, 2)
		f.run(2) // no listener is ready
		f.wantOpen(`{"listener:p00":"active","listeners:none-ready":"observing"}`)
		f.set("", 0, 1)
		f.run(8)
		f.wantOpen(`{"listener:p00":"active","listener:p01":"active"}`)
		f.wantEvents("open listener:p01 warning")
	})
}

func TestListenerStillStartingAfterFullOutageIsHandedOver(t *testing.T) {
	f := newAlertFleet(t, 3, webhookConfig)
	f.set("error", 0, 2)
	f.set("starting", 2, 3) // never reports an error itself
	f.run(6)
	f.wantEvents("open listeners:none-ready critical")
	f.set("ready", 0, 2)
	f.run(6)
	f.wantOpen(`{"listener:p02":"active"}`)
	f.wantEvents("open listener:p02 warning", "resolve listeners:none-ready critical")
}
