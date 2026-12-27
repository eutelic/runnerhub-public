package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/auth"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// hookStore runs a function once, at a point where a concurrent change matters.
type hookStore struct {
	*store.SQLite
	beforeEnqueue, afterList func()
	afterUpdate              func()
	getHostErr               error // returned once
}

func (s *hookStore) UpdateHost(ctx context.Context, id string, mutate func(*core.Host) error) (core.Host, error) {
	h, err := s.SQLite.UpdateHost(ctx, id, mutate)
	runOnce(&s.afterUpdate)
	return h, err
}

func (s *hookStore) GetHost(ctx context.Context, id string) (core.Host, error) {
	if err := s.getHostErr; err != nil {
		s.getHostErr = nil
		return core.Host{}, err
	}
	return s.SQLite.GetHost(ctx, id)
}

func runOnce(hook *func()) {
	if f := *hook; f != nil {
		*hook = nil
		f()
	}
}

func (s *hookStore) EnqueueCommand(ctx context.Context, hostID string, c agent.Command) error {
	runOnce(&s.beforeEnqueue)
	return s.SQLite.EnqueueCommand(ctx, hostID, c)
}

func (s *hookStore) ListHosts(ctx context.Context) ([]core.Host, error) {
	hosts, err := s.SQLite.ListHosts(ctx)
	runOnce(&s.afterList)
	return hosts, err
}

type wakeTest struct {
	*testing.T
	svc *Service
	st  *hookStore
	hub *agenthub.Hub
}

func newWakeTest(t *testing.T) wakeTest {
	t.Helper()
	db, err := store.OpenSQLite(filepath.Join(t.TempDir(), "wake.db"))
	if err != nil {
		t.Fatal(err)
	}
	st := &hookStore{SQLite: db}
	t.Cleanup(func() { st.Close() })
	hub, err := agenthub.New(st, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	svc := &Service{Store: st, Hub: hub, Auth: auth.New(auth.Config{APIKeys: auth.ParseKeys("adm:admin,op:operator,view:viewer")})}
	hub.SetResultHandler(svc.HandleAgentResult)
	now := time.Now().UTC()
	for _, h := range []core.Host{
		{ID: "nas", Name: "nas", Provider: "docker", State: core.HostOffline, LastSeenAt: now.Add(-time.Hour)},
		{ID: "pi", Name: "pi", Provider: "process", State: core.HostOnline, LastSeenAt: now},
		{ID: "old", Name: "old", State: core.HostArchived},
	} {
		if err := st.UpsertHost(t.Context(), h); err != nil {
			t.Fatal(err)
		}
	}
	return wakeTest{t, svc, st, hub}
}

func (t wakeTest) call(token, method, path, body string, status int, contains string) {
	t.Helper()
	req := httptest.NewRequest(method, "/api/v1/hosts"+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	t.svc.Handler().ServeHTTP(rr, req)
	if rr.Code != status || !strings.Contains(rr.Body.String(), contains) {
		t.Fatalf("%s %s as %s: %d %s, want %d %q", method, path, token, rr.Code, rr.Body.String(), status, contains)
	}
}

func (t wakeTest) host(id string) core.Host {
	t.Helper()
	h, err := t.st.GetHost(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (t wakeTest) edit(id string, change func(*core.Host)) {
	t.Helper()
	if _, err := t.st.UpdateHost(t.Context(), id, func(h *core.Host) error { change(h); return nil }); err != nil {
		t.Fatal(err)
	}
}

const wakeBody = `{"mac":"00-11-22-AA-BB-CC","viaHostId":"pi"}`

// wake configures nas, wakes it and returns the command that pi received.
func (t wakeTest) wake() agent.Command {
	t.Helper()
	t.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")
	t.call("op", "POST", "/nas/wake", "", 202, `"requestedBy"`)
	cmds := t.hub.Next("pi")
	if len(cmds) != 1 {
		t.Fatalf("commands %+v", cmds)
	}
	return cmds[0]
}

func (t wakeTest) result(cmd agent.Command, ok bool, reason string) {
	t.Helper()
	if err := t.hub.HandleResult(t.Context(), "pi", agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: ok, SafeError: reason}); err != nil {
		t.Fatal(err)
	}
}

func TestHostWakeSettingsAPI(t *testing.T) {
	w := newWakeTest(t)
	const path = "/nas/wake-settings"
	w.call("op", "PUT", path, wakeBody, 403, "admin")
	w.call("op", "DELETE", path, "", 403, "admin")
	w.call("adm", "PUT", path, `{"mac":"nope","viaHostId":"pi"}`, 400, "MAC address")
	w.call("adm", "PUT", path, `{"mac":"00:11:22:aa:bb:cc"}`, 400, "enrolled host")
	w.call("adm", "PUT", path, `{"mac":"00:11:22:aa:bb:cc","viaHostId":"nas"}`, 400, "cannot wake itself")
	w.call("adm", "PUT", path, `{"mac":"00:11:22:aa:bb:cc","viaHostId":"gone"}`, 400, "enrolled host")
	w.call("adm", "PUT", path, `{"mac":"00:11:22:aa:bb:cc","viaHostId":"old"}`, 400, "archived")
	w.call("adm", "PUT", path, `{"mac":"00:11:22:aa:bb:cc","viaHostId":"pi","port":7}`, 400, "port")
	w.call("adm", "PUT", "/missing/wake-settings", wakeBody, 404, "")
	w.call("adm", "PUT", "/old/wake-settings", wakeBody, 409, "archived")
	w.call("adm", "PUT", path, wakeBody, 200, `"mac":"00:11:22:aa:bb:cc"`)
	// A stale full write must not undo the setting.
	stale := w.host("nas")
	stale.WakeSettings = nil
	if err := w.st.UpsertHost(t.Context(), stale); err != nil || w.host("nas").WakeSettings == nil {
		t.Fatalf("settings lost: %v", err)
	}
	w.call("adm", "DELETE", path, "", 200, "")
	if w.host("nas").WakeSettings != nil {
		t.Fatal("settings not removed")
	}
	audits, err := w.st.ListAudit(t.Context(), 10)
	if err != nil || len(audits) != 2 || audits[1].Action != "set_host_wake_settings" || audits[0].Action != "clear_host_wake_settings" {
		t.Fatalf("audit %+v %v", audits, err)
	}
}

func TestWakeHostRefusals(t *testing.T) {
	w := newWakeTest(t)
	w.call("view", "POST", "/nas/wake", "", 403, "")
	w.call("op", "POST", "/missing/wake", "", 404, "")
	w.call("op", "POST", "/old/wake", "", 409, "archived")
	w.call("op", "POST", "/nas/wake", "", 400, "no wake settings")
	w.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")

	w.edit("nas", func(h *core.Host) { h.State = core.HostOnline })
	w.call("op", "POST", "/nas/wake", "", 409, "only an offline host")
	w.edit("nas", func(h *core.Host) { h.State = core.HostOffline })
	w.edit("pi", func(h *core.Host) { h.State = core.HostOffline })
	w.call("op", "POST", "/nas/wake", "", 409, "host pi, which sends the wake packet, is not online")
	w.edit("pi", func(h *core.Host) { h.State, h.LastSeenAt = core.HostOnline, time.Now().Add(-time.Hour) })
	w.call("op", "POST", "/nas/wake", "", 409, "is not online")
	if w.host("nas").WakeAttempt != nil || len(w.hub.Next("pi")) != 0 {
		t.Fatal("a refused wake left an attempt or a command")
	}
	w.edit("pi", func(h *core.Host) { h.LastSeenAt = time.Now() })
	w.call("op", "POST", "/nas/wake", "", 202, "")
	w.call("op", "POST", "/nas/wake", "", 409, "already being woken")
}

func TestWakeHostCommandAndResult(t *testing.T) {
	w := newWakeTest(t)
	w.svc.WakeTimeout = 10 * time.Minute
	cmd := w.wake()
	payload, _ := json.Marshal(cmd.WakeHost)
	if cmd.Type != agent.CommandWakeHost || cmd.Provider != "process" || string(payload) != `{"mac":"00:11:22:aa:bb:cc"}` {
		t.Fatalf("command %+v %s", cmd, payload)
	}
	a := w.host("nas").WakeAttempt
	if a == nil || a.CommandID != cmd.ID || a.Deadline.Sub(a.RequestedAt) != 10*time.Minute || a.RequestedBy == "" {
		t.Fatalf("attempt %+v", a)
	}
	w.call("view", "GET", "", "", 200, `"wakeState":"waking"`)

	// Only the sending host may answer, through its own credential.
	body, _ := json.Marshal(agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: true})
	rr := httptest.NewRecorder()
	w.svc.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/agent/results", strings.NewReader(string(body))))
	if rr.Code != 401 {
		t.Fatalf("result without a credential: %d", rr.Code)
	}
	w.result(cmd, true, "")
	if h := w.host("nas"); h.WakeState(time.Now()) != core.WakeWaking {
		t.Fatalf("sending the packet ended the attempt: %+v", h.WakeAttempt)
	}

	// Saving settings drops the attempt. An old agent fails the next one.
	cmd = w.wake()
	w.result(cmd, false, "unsupported command type")
	if h := w.host("nas"); h.WakeState(time.Now()) != core.WakeFailed || !strings.Contains(h.WakeAttempt.Error, "too old") {
		t.Fatalf("attempt %+v", h.WakeAttempt)
	}
	w.call("view", "GET", "", "", 200, `"wakeState":"failed"`)
	w.call("op", "POST", "/nas/wake", "", 202, "") // A failed wake can be retried.
	audits, err := w.st.ListAudit(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	results := map[string]int{}
	for _, a := range audits {
		results[a.Action+" "+a.Result]++
	}
	if results["wake_host ok"] != 3 || results["wake_host_result ok"] != 1 || results["wake_host_result error"] != 1 {
		t.Fatalf("audit %v", results)
	}
}

func TestWakeTimeoutRaisesIncidentThatRecovers(t *testing.T) {
	w := newWakeTest(t)
	cmd := w.wake()
	deadline := w.host("nas").WakeAttempt.Deadline
	storetest.Listened(t, w.st, deadline.Add(-time.Second), time.Hour)
	state := func(at time.Time) string {
		t.Helper()
		if err := w.svc.reconcileFleetAlertsAt(t.Context(), at); err != nil {
			t.Fatal(err)
		}
		a, err := w.st.GetFleetAlert(t.Context(), "wake:nas")
		if err != nil {
			return ""
		}
		if a.Cause != "host_wake_failed" || a.Title != "Host nas did not wake" {
			t.Fatalf("alert %+v", a)
		}
		return a.State
	}
	if got := state(deadline.Add(-time.Second)); got != "" {
		t.Fatalf("alert before the timeout: %q", got)
	}
	storetest.Listened(t, w.st, deadline, 0)
	// The agent never answered, so its command is withdrawn too.
	if got := state(deadline); got != store.FleetAlertActive {
		t.Fatalf("alert after the timeout: %q", got)
	}
	if rec, err := w.st.GetCommand(t.Context(), cmd.ID); err != nil || rec.AckedAt.IsZero() {
		t.Fatalf("command still queued: %+v %v", rec, err)
	}
	if h := w.host("nas"); h.WakeAttempt.Error == "" || h.State != core.HostOffline {
		t.Fatalf("host %+v", h)
	}
	if err := w.hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: "nas"}); err != nil {
		t.Fatal(err)
	}
	if got := state(deadline.Add(time.Minute)); got != store.FleetAlertResolving {
		t.Fatalf("alert after the heartbeat: %q", got)
	}
	if got := state(deadline.Add(time.Minute + fleetAlertSustainment)); got != store.FleetAlertResolved {
		t.Fatalf("alert after recovery: %q", got)
	}
}

// After downtime, a woken host may simply not have reconnected yet.
func TestWakeIncidentWaitsAfterControlPlaneRestart(t *testing.T) {
	w := newWakeTest(t)
	w.result(w.wake(), true, "")
	at := w.host("nas").WakeAttempt.Deadline.Add(time.Hour)
	storetest.Listened(t, w.st, at, time.Minute)
	if err := w.svc.reconcileFleetAlertsAt(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	if a, err := w.st.GetFleetAlert(t.Context(), "wake:nas"); err == nil {
		t.Fatalf("alert just after a restart: %+v", a)
	}
	at = at.Add(fleetAlertSustainment)
	storetest.Listened(t, w.st, at, fleetAlertSustainment)
	if err := w.svc.reconcileFleetAlertsAt(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	if a, err := w.st.GetFleetAlert(t.Context(), "wake:nas"); err != nil || a.State != store.FleetAlertActive || !strings.Contains(a.Detail, "No agent heartbeat") {
		t.Fatalf("alert once settled: %+v %v", a, err)
	}
}

func (t wakeTest) heartbeat(id string) {
	t.Helper()
	if err := t.hub.Heartbeat(t.Context(), agent.Heartbeat{HostID: id}); err != nil {
		t.Fatal(err)
	}
}

func (t wakeTest) acked(id string) bool {
	t.Helper()
	rec, err := t.st.GetCommand(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return !rec.AckedAt.IsZero()
}

func (t wakeTest) alert(at time.Time) string {
	t.Helper()
	if err := t.svc.reconcileFleetAlertsAt(t.Context(), at); err != nil {
		t.Fatal(err)
	}
	a, err := t.st.GetFleetAlert(t.Context(), "wake:nas")
	if err != nil {
		return ""
	}
	return a.State
}

func TestArchivingHostWithdrawsWakeCommand(t *testing.T) {
	for _, body := range []string{"{}", `{"force":true}`} {
		w := newWakeTest(t)
		w.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")
		w.call("op", "POST", "/nas/wake", "", 202, "")
		w.call("adm", "POST", "/nas/archive", body, 200, "")
		if cmds := w.hub.Next("pi"); len(cmds) != 0 {
			t.Fatalf("archived host can still be woken: %+v", cmds)
		}
		w.edit("pi", func(h *core.Host) { h.State, h.LastSeenAt = core.HostOffline, time.Now().Add(-time.Hour) })
		w.call("adm", "POST", "/pi/archive", "{}", 200, "")
	}
}

func TestRetriedWakeKeepsIncidentOpen(t *testing.T) {
	w := newWakeTest(t)
	w.svc.WakeTimeout = 10 * time.Minute
	w.result(w.wake(), false, "no route")
	start := time.Now().UTC()
	storetest.Listened(t, w.st, start.Add(9*time.Minute), time.Hour)
	at := start.Add(9 * time.Minute)
	if got := w.alert(at); got != store.FleetAlertActive {
		t.Fatalf("alert after the failure: %q", got)
	}
	w.call("op", "POST", "/nas/wake", "", 202, "")
	for _, next := range []time.Duration{0, 30 * time.Second, 50 * time.Second} {
		if got := w.alert(at.Add(next)); got != store.FleetAlertActive {
			t.Fatalf("alert while waking again: %q", got)
		}
	}
	w.heartbeat("nas")
	if got := w.alert(at.Add(time.Minute)); got != store.FleetAlertResolving {
		t.Fatalf("alert after the heartbeat: %q", got)
	}
}

// The heartbeat arrives after the sampler has listed the hosts.
func TestHeartbeatDuringSampleRaisesNoWakeIncident(t *testing.T) {
	for _, answered := range []bool{false, true} {
		w := newWakeTest(t)
		cmd := w.wake()
		if answered {
			w.result(cmd, true, "")
		}
		deadline := w.host("nas").WakeAttempt.Deadline
		storetest.Listened(t, w.st, deadline, time.Hour)
		w.st.afterList = func() { w.heartbeat("nas") }
		if got := w.alert(deadline); got != "" || w.st.afterList != nil {
			t.Fatalf("answered=%t: alert %q for a host that woke", answered, got)
		}
	}
}

func TestWakeEndedBeforeCommandIsQueued(t *testing.T) {
	for name, end := range map[string]func(wakeTest){
		"heartbeat":        func(w wakeTest) { w.heartbeat("nas") },
		"settings removed": func(w wakeTest) { w.call("adm", "DELETE", "/nas/wake-settings", "", 200, "") },
	} {
		w := newWakeTest(t)
		w.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")
		var id string
		w.st.beforeEnqueue = func() {
			id = w.host("nas").WakeAttempt.CommandID
			end(w)
		}
		w.call("op", "POST", "/nas/wake", "", 409, "before the wake packet was requested")
		if !w.acked(id) || len(w.hub.Next("pi")) != 0 {
			t.Fatalf("%s: command left without an attempt", name)
		}
	}
}

func (t wakeTest) lastWakeAudit() string {
	t.Helper()
	audits, err := t.st.ListAudit(t.Context(), 1)
	if err != nil || len(audits) != 1 || audits[0].Action != "wake_host" {
		t.Fatalf("audit %+v %v", audits, err)
	}
	return audits[0].Result
}

func TestWakeFinishesAfterClientDisconnects(t *testing.T) {
	w := newWakeTest(t)
	w.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")
	ctx, disconnect := context.WithCancel(t.Context())
	w.st.beforeEnqueue = disconnect
	req := httptest.NewRequest("POST", "/api/v1/hosts/nas/wake", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer op")
	w.svc.Handler().ServeHTTP(httptest.NewRecorder(), req)
	if ctx.Err() == nil || w.host("nas").WakeState(time.Now()) != core.WakeWaking || w.lastWakeAudit() != "ok" {
		t.Fatalf("attempt %+v", w.host("nas").WakeAttempt)
	}
	if cmds := w.hub.Next("pi"); len(cmds) != 1 {
		t.Fatalf("commands %+v", cmds)
	}
}

func TestWakeFailsWhenHostCannotBeCheckedAgain(t *testing.T) {
	w := newWakeTest(t)
	w.call("adm", "PUT", "/nas/wake-settings", wakeBody, 200, "")
	w.st.beforeEnqueue = func() { w.st.getHostErr = errors.New("disk I/O error") }
	w.call("op", "POST", "/nas/wake", "", 500, "")
	h := w.host("nas")
	if h.WakeState(time.Now()) != core.WakeFailed || !strings.Contains(h.WakeAttempt.Error, "withdrawn") || w.lastWakeAudit() != "error" {
		t.Fatalf("attempt %+v", h.WakeAttempt)
	}
	if !w.acked(h.WakeAttempt.CommandID) {
		t.Fatal("command still queued")
	}
	w.call("op", "POST", "/nas/wake", "", 202, "") // It can be retried at once.
}
