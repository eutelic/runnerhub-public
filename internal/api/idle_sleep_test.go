package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
	"github.com/eutelic/runnerhub/internal/warm"
)

func machineID(digit string) []core.MachineFingerprint {
	return []core.MachineFingerprint{{Source: core.MachineFingerprintMachineID, Hash: strings.Repeat(digit, 64)}}
}

func machineClock(suspended time.Duration) core.MachineClock {
	return core.MachineClock{BootID: strings.Repeat("e", 64), SuspendedMillis: suspended.Milliseconds()}
}

// idleTest has an idle host, nas, that may sleep after 10 minutes, and pi,
// which wakes it. The clock starts so that this time ends at the present.
type idleTest struct{ *autoWakeTest }

func newIdleTest(t *testing.T) idleTest {
	a := newAutoWakeTest(t)
	a.jobs["big"] = 0
	a.now = time.Now().UTC().Add(-10 * time.Minute)
	a.svc.MachineFingerprints = machineID("d")
	a.edit("nas", func(h *core.Host) {
		h.State, h.LastSeenAt, h.MachineFingerprints = core.HostOnline, a.now, machineID("a")
		h.SystemTags = map[string]string{core.IdleSleepTag: core.IdleSleepAllowed}
		h.WakeVerified = &core.WakeVerification{At: a.now, ViaHostID: "pi", MAC: h.WakeSettings.MAC}
		h.WakeVerifiedMachine = machineID("a")
		h.IdleSleep = &core.IdleSleepSettings{AfterMinutes: 10}
		h.MachineClock = &core.SeenMachineClock{MachineClock: machineClock(0), At: a.now}
	})
	a.edit("pi", func(h *core.Host) { h.MachineFingerprints = machineID("b") })
	return idleTest{a}
}

func (i idleTest) sleepPass(d time.Duration) {
	i.Helper()
	i.pass(d)
	i.readHistory()
	if err := i.svc.idleSleepPass(i.Context(), func() time.Time { return i.now }); err != nil {
		i.Fatal(err)
	}
}

// idle lets the 10 minutes pass.
func (i idleTest) idle() {
	i.Helper()
	i.sleepPass(0)
	for range 10 {
		i.sleepPass(time.Minute)
	}
}

func (i idleTest) hold() string {
	i.svc.workerScheduleMu.Lock()
	defer i.svc.workerScheduleMu.Unlock()
	return i.svc.idleSleepHold(i.Context(), "nas", i.now, 0)
}

// command returns the sleep command that nas has been sent.
func (i idleTest) command() agent.Command {
	i.Helper()
	cmds := i.hub.Next("nas")
	if len(cmds) != 1 || cmds[0].Type != agent.CommandSleepHost || cmds[0].Provider != "docker" {
		i.Fatalf("commands %+v", cmds)
	}
	return cmds[0]
}

func (i idleTest) answer(cmd agent.Command, ok bool, reason string) error {
	return i.hub.HandleResult(i.Context(), "nas", agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: ok, SafeError: reason})
}

func (i idleTest) audited(action, result string) string {
	i.Helper()
	audits, err := i.st.ListAudit(i.Context(), 100)
	if err != nil {
		i.Fatal(err)
	}
	for _, a := range audits {
		if a.Action == action && a.Result == result {
			return a.SafeDetail
		}
	}
	return ""
}

func TestIdleHostSleepsAndWakesForJobs(t *testing.T) {
	i := newIdleTest(t)
	i.sleepPass(0)
	for range 9 {
		i.sleepPass(time.Minute)
	}
	if h := i.host("nas"); h.Sleep != nil {
		t.Fatal("asked before the idle time was over")
	}
	i.call("view", "GET", "", "", 200, "Idle since ")
	i.sleepPass(time.Minute)
	h := i.host("nas")
	if h.Sleep == nil || !h.Sleep.AcceptedAt.IsZero() || h.Unavailable == nil || h.Unavailable.Kind != core.UnavailableSleep {
		t.Fatalf("host %+v", h)
	}
	i.call("view", "GET", "", "", 200, `"sleepState":"going_to_sleep"`)
	if pi := i.host("pi"); pi.Sleep != nil {
		t.Fatal("a host that did not opt in was asked to sleep")
	}

	cmd := i.command()
	if err := i.answer(cmd, true, ""); err != nil {
		t.Fatal(err)
	}
	if h := i.host("nas"); h.Sleep == nil || h.Sleep.AcceptedAt.IsZero() || h.Rejoin == nil || !h.Rejoin.Since.Equal(h.Sleep.AcceptedAt) {
		t.Fatalf("sleep %+v, rejoin %+v", h.Sleep, h.Rejoin)
	}
	if err := i.answer(cmd, true, ""); err == nil {
		t.Fatal("the same permission was given twice")
	}
	// Only an offline host can be woken, so its state must not change now.
	i.call("adm", "POST", "/nas/drain", "", 409, "wake it first")
	i.call("adm", "PATCH", "/nas", `{"state":"draining"}`, 409, "wake it first")
	i.call("adm", "PATCH", "/nas", `{"priority":3}`, 200, "")
	i.svc.bulkDrain(httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil))
	if h := i.host("nas"); h.State != core.HostOnline {
		t.Fatalf("state %s", h.State)
	}
	i.edit("pi", func(h *core.Host) { h.State = core.HostOnline }) // It was drained.
	if _, _, err := i.svc.beginAgentUpdate(t.Context(), i.st, store.AgentUpdateLease{HostID: "nas"}); err == nil || !strings.Contains(err.Error(), "asleep") {
		t.Fatalf("update began: %v", err)
	}

	i.edit("nas", func(h *core.Host) { h.State = core.HostOffline })
	i.call("view", "GET", "", "", 200, `"sleepState":"sleeping"`)
	at := i.now.Add(time.Hour)
	storetest.Listened(t, i.st, at, 2*time.Hour)
	if got := i.alert(at); got != "" {
		t.Fatalf("wake alert %q", got)
	}
	if _, err := i.st.GetFleetAlert(t.Context(), "host:nas"); err == nil {
		t.Fatal("a sleeping host is an incident")
	}

	i.jobs["big"] = 1
	i.settle()
	i.want("nas")
	i.result(i.sentTo("pi"), true, "")
	i.wakes()
	if h := i.host("nas"); h.Sleep != nil || h.State != core.HostOnline || !h.WakeIsVerified() || h.Unavailable != nil {
		t.Fatalf("host after waking: %+v", h)
	}
	if i.audited("request_host_sleep", "ok") == "" || i.audited("sleep_host", "ok") == "" || i.audited("end_host_sleep", "ok") == "" {
		t.Fatal("audit events are missing")
	}
}

// wakes is a heartbeat of nas after its machine slept.
func (i idleTest) wakes() { i.Helper(); i.beat(time.Hour) }

// beat is a heartbeat of nas that still allows idle sleep.
func (i idleTest) beat(suspended time.Duration) {
	i.Helper()
	clock := machineClock(suspended)
	err := i.hub.Heartbeat(i.Context(), agent.Heartbeat{HostID: "nas", MachineFingerprints: machineID("a"), MachineClock: &clock,
		Capabilities: provider.Capabilities{Labels: map[string]string{core.IdleSleepTag: core.IdleSleepAllowed}}})
	if err != nil {
		i.Fatal(err)
	}
}

func (i idleTest) sentTo(id string) agent.Command {
	i.Helper()
	cmds := i.hub.Next(id)
	if len(cmds) != 1 {
		i.Fatalf("commands %+v", cmds)
	}
	return cmds[0]
}

func TestSleepingHostThatDoesNotWake(t *testing.T) {
	i := newIdleTest(t)
	i.idle()
	if err := i.answer(i.command(), true, ""); err != nil {
		t.Fatal(err)
	}
	i.edit("nas", func(h *core.Host) { h.State = core.HostOffline })
	i.call("op", "POST", "/nas/wake", "", 202, "")
	i.result(i.sentTo("pi"), true, "")
	deadline := i.host("nas").WakeAttempt.Deadline
	storetest.Listened(t, i.st, deadline, time.Hour)
	if got := i.alert(deadline); got != store.FleetAlertActive {
		t.Fatalf("wake alert %q", got)
	}
	i.now = deadline
	i.sleepPass(0)
	h := i.host("nas")
	if h.WakeVerified != nil || h.Sleep != nil || h.IdleSleep != nil || h.IdleSleepStoppedAt.IsZero() {
		t.Fatalf("host %+v", h)
	}
	if i.audited("verify_host_wake", "error") == "" || i.audited("clear_host_idle_sleep", "ok") == "" {
		t.Fatal("no audit event")
	}
	// It comes back by hand, and must not sleep before a wake has worked again.
	i.wakes()
	if hold := i.host("nas").IdleSleepHold(time.Now()); !strings.Contains(hold, "not verified") {
		t.Fatalf("hold %q", hold)
	}
	i.call("view", "GET", "", "", 200, "because the host did not wake in time. To use it again, an admin must turn it on")
	i.call("adm", "PUT", "/nas/idle-sleep", `{"afterMinutes":30}`, 409, "not verified")

	// A wake that works does not turn it on again. An admin does.
	i.edit("nas", func(h *core.Host) {
		h.State, h.LastSeenAt = core.HostOffline, i.now.Add(-time.Hour)
		h.MachineClock.At = h.LastSeenAt
	})
	i.call("op", "POST", "/nas/wake", "", 202, "")
	i.result(i.sentTo("pi"), true, "")
	i.beat(2 * time.Hour)
	if h := i.host("nas"); !h.WakeIsVerified() || h.IdleSleep != nil {
		t.Fatalf("host %+v", h)
	}
	i.call("adm", "PUT", "/nas/idle-sleep", `{"afterMinutes":30}`, 200, "")
	if h := i.host("nas"); h.IdleSleep == nil || !h.IdleSleepStoppedAt.IsZero() || h.SleepEnded != nil {
		t.Fatalf("host %+v", h)
	}
}

func TestFailedWakeNamesTheSendersError(t *testing.T) {
	for name, settle := range map[string]func(idleTest){
		"next check": func(i idleTest) { i.sleepPass(0) },
		"next wake":  func(i idleTest) { i.call("op", "POST", "/nas/wake", "", 202, "") },
		"heartbeat":  func(i idleTest) { i.wakes() },
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			i.idle()
			if err := i.answer(i.command(), true, ""); err != nil {
				t.Fatal(err)
			}
			i.edit("nas", func(h *core.Host) { h.State = core.HostOffline })
			i.call("op", "POST", "/nas/wake", "", 202, "")
			i.edit("nas", func(h *core.Host) { h.WakeAttempt.Error = "the packet was not sent" })
			settle(i)
			if h := i.host("nas"); h.IdleSleep != nil || !strings.Contains(h.IdleSleepStoppedReason, "the packet was not sent") {
				t.Fatalf("host %+v", h)
			}
			for action, result := range map[string]string{"verify_host_wake": "error", "clear_host_idle_sleep": "ok"} {
				if got := i.audited(action, result); !strings.Contains(got, "the packet was not sent") || strings.Contains(got, "in time") {
					t.Errorf("%s: %q", action, got)
				}
			}
			i.call("view", "GET", "", "", 200, "because the wake request failed: the packet was not sent. To use it again")
		})
	}
}

// A second wake must not hide that the one before it failed.
func TestRetriedWakeForgetsVerification(t *testing.T) {
	i := newIdleTest(t)
	i.edit("nas", func(h *core.Host) {
		h.State, h.LastSeenAt = core.HostOffline, i.now.Add(-time.Hour)
		h.MachineClock.At = h.LastSeenAt
	})
	i.call("op", "POST", "/nas/wake", "", 202, "")
	i.result(i.sentTo("pi"), false, "no route")
	i.call("op", "POST", "/nas/wake", "", 202, "")
	if h := i.host("nas"); h.WakeVerified != nil || h.IdleSleep != nil {
		t.Fatal("still verified, or idle sleep still on")
	}
	if i.audited("clear_host_idle_sleep", "ok") == "" {
		t.Fatal("no audit event")
	}
	i.result(i.sentTo("pi"), true, "")
	i.wakes()
	if !i.host("nas").WakeIsVerified() {
		t.Fatal("the wake that worked was not recorded")
	}
}

// Work can arrive between the decision and the agent's answer.
func TestSleepIsCheckedAgainBeforeSuspending(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(idleTest)
		want   string
	}{
		"worker": {func(i idleTest) {
			if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: "w", HostID: "nas", PoolID: "big", State: core.WorkerProvisioning}); err != nil {
				i.Fatal(err)
			}
		}, "has workers"},
		"command": {func(i idleTest) {
			if err := i.hub.Enqueue("nas", agent.Command{ID: "x", WorkerID: "x", Type: agent.CommandHostDiagnostics}); err != nil {
				i.Fatal(err)
			}
		}, "pending commands"},
		"job": {func(i idleTest) {
			status := i.svc.scaleSetStatuses["big"]
			status.Jobs = &listenerJobs{Available: 1, ObservedAt: i.now}
			i.svc.scaleSetStatuses["big"] = status
		}, "jobs are queued"},
		"turned off":  {func(i idleTest) { i.call("adm", "DELETE", "/nas/idle-sleep", "", 200, "") }, "off"},
		"drained":     {func(i idleTest) { i.call("adm", "POST", "/nas/drain", "", 200, "") }, "not online"},
		"sender lost": {func(i idleTest) { i.edit("pi", func(h *core.Host) { h.State = core.HostOffline }) }, "is not online"},
		"new settings": {func(i idleTest) {
			i.call("adm", "PUT", "/nas/wake-settings", `{"mac":"00:11:22:aa:bb:dd","viaHostId":"pi","autoWake":true}`, 200, "")
		}, "not verified"},
		"too late": {func(i idleTest) {
			i.edit("nas", func(h *core.Host) {
				r := *h.Sleep
				r.RequestedAt = r.RequestedAt.Add(-sleepAnswerTimeout)
				h.Sleep = &r
			})
		}, "too late"},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			i.idle()
			cmd := i.command()
			tc.change(i)
			if err := i.answer(cmd, true, ""); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("answer %v, want %q", err, tc.want)
			}
			if h := i.host("nas"); h.Sleep != nil {
				t.Fatalf("still closed to new work: %+v", h.Sleep)
			}
			if !i.acked(cmd.ID) || !strings.Contains(i.audited("sleep_host", "refused"), tc.want) {
				t.Fatalf("audit %q", i.audited("sleep_host", "refused"))
			}
		})
	}
}

// The agent learns the decision from the HTTP status alone.
func TestSleepAnswerOverHTTP(t *testing.T) {
	i := newIdleTest(t)
	i.idle()
	cmd := i.command()
	body, _ := json.Marshal(agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: true})
	rr := httptest.NewRecorder()
	i.svc.Handler().ServeHTTP(rr, httptest.NewRequest("POST", "/api/v1/agent/results", strings.NewReader(string(body))))
	if rr.Code != http.StatusUnauthorized || !i.host("nas").Sleep.AcceptedAt.IsZero() {
		t.Fatalf("accepted without a credential: %d", rr.Code)
	}
}

func TestAgentRefusesToSleep(t *testing.T) {
	i := newIdleTest(t)
	i.idle()
	if err := i.answer(i.command(), false, "2 workers are still on this machine"); err != nil {
		t.Fatal(err)
	}
	h := i.host("nas")
	if h.Sleep != nil || h.Unavailable != nil {
		t.Fatalf("host %+v", h)
	}
	i.call("view", "GET", "", "", 200, "Kept awake: its agent refused: 2 workers are still on this machine.")
	i.sleepPass(time.Minute)
	if i.host("nas").Sleep != nil {
		t.Fatal("asked again without waiting for the idle time")
	}
}

func TestUnansweredSleepRequestExpires(t *testing.T) {
	i := newIdleTest(t)
	i.idle()
	id := i.host("nas").Sleep.CommandID
	// Also while RunnerHub maintenance keeps every host awake.
	if err := i.st.SetMaintenance(t.Context(), store.MaintenanceState{Paused: true}); err != nil {
		t.Fatal(err)
	}
	i.sleepPass(sleepAnswerTimeout)
	if i.host("nas").Sleep != nil || !i.acked(id) || i.audited("end_host_sleep", "error") == "" {
		t.Fatal("the request did not expire")
	}
}

// Whatever ended a request, the host must be idle for the whole time again.
func TestEndedSleepRequestRestartsIdleTime(t *testing.T) {
	for name, tc := range map[string]struct {
		end      func(idleTest)
		failures int
	}{
		"stayed awake": {func(i idleTest) {
			if err := i.answer(i.command(), true, ""); err != nil {
				i.Fatal(err)
			}
			i.edit("nas", func(h *core.Host) {
				r := *h.Sleep
				r.AcceptedAt = r.AcceptedAt.Add(-2 * time.Minute)
				h.Sleep = &r
			})
			i.beat(0)
		}, 1},
		"woke at once": {func(i idleTest) {
			if err := i.answer(i.command(), true, ""); err != nil {
				i.Fatal(err)
			}
			i.edit("nas", func(h *core.Host) { h.State = core.HostOffline })
			i.wakes()
		}, 0},
		"agent refused": {func(i idleTest) {
			if err := i.answer(i.command(), false, "inhibited"); err != nil {
				i.Fatal(err)
			}
		}, 1},
		"control plane refused": {func(i idleTest) {
			cmd := i.command()
			i.edit("pi", func(h *core.Host) { h.State = core.HostOffline })
			if err := i.answer(cmd, true, ""); err == nil {
				i.Fatal("allowed without a sender")
			}
			i.edit("pi", func(h *core.Host) { h.State = core.HostOnline })
		}, 0},
		"no answer": {func(i idleTest) { i.sleepPass(sleepAnswerTimeout) }, 1},
		"clock set back": {func(i idleTest) {
			i.edit("nas", func(h *core.Host) {
				r := *h.Sleep
				r.RequestedAt = i.now.Add(time.Hour)
				h.Sleep = &r
			})
			i.sleepPass(0)
		}, 1},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			i.idle()
			tc.end(i)
			h := i.host("nas")
			if h.Sleep != nil || h.SleepEnded == nil || h.SleepEnded.Failures != tc.failures {
				t.Fatalf("sleep %+v, ended %+v", h.Sleep, h.SleepEnded)
			}
			i.sleepPass(time.Second)
			for range 9 {
				i.sleepPass(time.Minute)
			}
			if i.host("nas").Sleep != nil {
				t.Fatal("asked again without a new idle time")
			}
			i.sleepPass(time.Minute)
			if i.host("nas").Sleep == nil {
				t.Fatalf("not asked after a new idle time: %q", i.hold())
			}
		})
	}
}

func TestRepeatedFailuresDelaySleep(t *testing.T) {
	i := newIdleTest(t)
	i.edit("nas", func(h *core.Host) { h.SleepEnded = &core.SleepEnding{At: i.now, Failures: 3} })
	i.idle()
	if i.host("nas").Sleep != nil {
		t.Fatal("asked after the normal idle time")
	}
	i.call("view", "GET", "", "", 200, "sleeps after 40 minutes without work. It waits longer because the last 3 requests to sleep failed")
	for range 30 {
		i.sleepPass(time.Minute)
	}
	if i.host("nas").Sleep == nil {
		t.Fatalf("not asked after the longer time: %q", i.hold())
	}
}

// The second look has to find what arrived before the host was closed to work.
func TestHostIsCheckedAgainOnceClosed(t *testing.T) {
	i := newIdleTest(t)
	i.sleepPass(0)
	i.st.afterUpdate = func() {
		if i.host("nas").Sleep == nil {
			t.Error("looked before the host was closed")
		}
		if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: "w", HostID: "nas", PoolID: "big", State: core.WorkerProvisioning}); err != nil {
			t.Error(err)
		}
	}
	i.svc.workerScheduleMu.Lock()
	err := i.svc.requestSleep(t.Context(), "nas", i.now)
	i.svc.workerScheduleMu.Unlock()
	if err != nil || i.host("nas").Sleep != nil {
		t.Fatalf("still closed: %v", err)
	}
	if cmds := i.hub.Next("nas"); len(cmds) != 0 || i.audited("request_host_sleep", "ok") != "" {
		t.Fatalf("asked although a worker had arrived: %+v", cmds)
	}
}

// A network dropout can look like a wake that worked.
func TestDropoutDoesNotVerifyWake(t *testing.T) {
	i := newIdleTest(t)
	i.edit("nas", func(h *core.Host) {
		h.WakeVerified, h.WakeVerifiedMachine = nil, nil
		h.State, h.LastSeenAt = core.HostOffline, i.now.Add(-time.Hour)
		h.MachineClock.At = h.LastSeenAt
	})
	i.call("op", "POST", "/nas/wake", "", 202, "")
	i.result(i.sentTo("pi"), true, "")
	i.beat(0)
	if h := i.host("nas"); h.WakeVerified != nil || h.State != core.HostOnline {
		t.Fatalf("host %+v", h)
	}
}

// The agent must keep an expired credential until its heartbeat is answered.
func TestSleepingHostRejoinsOverHTTP(t *testing.T) {
	i := newIdleTest(t)
	res, err := i.hub.Enroll(t.Context(), "0123456789abcdef", agent.EnrollRequest{Name: "long", Provider: "process"})
	if err != nil {
		t.Fatal(err)
	}
	send := func(method, path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rr := httptest.NewRecorder()
		i.svc.Handler().ServeHTTP(rr, req)
		return rr
	}
	poll, beat := "/api/v1/agent/commands?host_id="+res.HostID, `{"hostId":"`+res.HostID+`","at":"2026-01-05T12:00:00Z","capabilities":{}}`
	first := send("POST", "/api/v1/agent/heartbeat", beat, res.AgentToken).Header().Get("X-RunnerHub-Agent-Token")
	if first == "" {
		t.Fatal("the token is not rotated")
	}
	// The answer with the rotated token was lost, and its overlap is over.
	i.edit(res.HostID, func(h *core.Host) {
		h.State, h.PreviousTokenExpiresAt = core.HostOffline, time.Now().Add(-time.Hour)
	})
	if rr := send("GET", poll, "", res.AgentToken); rr.Code != http.StatusUnauthorized {
		t.Fatalf("ordinary offline host: %d", rr.Code)
	}
	i.edit(res.HostID, func(h *core.Host) { h.Rejoin = &core.RejoinCredential{Since: time.Now().Add(-2 * time.Hour)} })
	if rr := send("GET", poll, "", res.AgentToken); rr.Code != http.StatusServiceUnavailable {
		t.Fatalf("command poll before the heartbeat: %d", rr.Code)
	}
	rr := send("POST", "/api/v1/agent/heartbeat", beat, res.AgentToken)
	next := rr.Header().Get("X-RunnerHub-Agent-Token")
	if rr.Code != http.StatusNoContent || next == "" {
		t.Fatalf("heartbeat: %d %s", rr.Code, rr.Body)
	}
	if rr := send("GET", poll, "", next); rr.Code != http.StatusOK {
		t.Fatalf("command poll with the new token: %d", rr.Code)
	}
	for _, spent := range []string{res.AgentToken, "x"} {
		if rr := send("POST", "/api/v1/agent/heartbeat", beat, spent); rr.Code != http.StatusUnauthorized {
			t.Fatalf("spent token: %d", rr.Code)
		}
	}
}

// A job that starts and ends between two checks counts, however it was admitted.
func TestShortJobRestartsIdleTime(t *testing.T) {
	for name, admit := range map[string]func(idleTest){
		"job": func(i idleTest) { i.place() },
		"by hand": func(i idleTest) {
			i.svc.GitHub, i.svc.Catalog = &apiFakeGH{}, apiFakeCatalog{}
			req := httptest.NewRequest("POST", "/api/v1/pools/big/workers", strings.NewReader(`{"repository":"acme/app"}`))
			req.Header.Set("Authorization", "Bearer adm")
			rr := httptest.NewRecorder()
			i.svc.Handler().ServeHTTP(rr, req)
			if rr.Code >= 300 {
				i.Fatalf("worker: %d %s", rr.Code, rr.Body)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			i.svc.Scheduler = scheduler.Scheduler{Store: i.st}
			i.sleepPass(0)
			for range 9 {
				i.sleepPass(time.Minute)
			}
			i.edit("nas", func(h *core.Host) { h.LastSeenAt = time.Now().UTC() })
			admit(i)
			workers, err := i.st.ListWorkers(t.Context())
			if err != nil || len(workers) != 1 || workers[0].HostID != "nas" {
				t.Fatalf("workers %+v, %v", workers, err)
			}
			workers[0].State = core.WorkerDeleted
			if err := i.st.UpsertWorker(t.Context(), workers[0]); err != nil {
				t.Fatal(err)
			}
			for _, cmd := range i.hub.Next("nas") {
				if err := i.st.AckCommand(t.Context(), cmd.ID, time.Now()); err != nil {
					t.Fatal(err)
				}
			}
			i.sleepPass(time.Minute)
			if hold := i.hold(); hold != "" || i.host("nas").Sleep != nil {
				t.Fatalf("the job did not count; hold %q", hold)
			}
		})
	}
}

func TestIdleSleepCommandCannotBeQueued(t *testing.T) {
	i := newIdleTest(t)
	i.st.beforeEnqueue = func() { i.edit("nas", func(h *core.Host) { h.SchedulingDisabled = true }) }
	i.idle()
	// It was queued just before the host changed, so the answer is refused.
	if err := i.answer(i.command(), true, ""); err == nil || !strings.Contains(err.Error(), "disabled for scheduling") {
		t.Fatalf("answer %v", err)
	}
	i.svc.Hub = nil
	if err := i.svc.requestSleep(t.Context(), "nas", i.now); err == nil || i.host("nas").Sleep != nil {
		t.Fatalf("asked without a command channel: %v", err)
	}
}

func TestIdleSleepHolds(t *testing.T) {
	if hold := newIdleTest(t).idleHold(); hold != "" {
		t.Fatalf("idle host is held: %s", hold)
	}
	other := func(change func(*core.Host)) func(idleTest) {
		return func(i idleTest) {
			h := core.Host{ID: "other", Name: "other", Provider: "process", State: core.HostOnline, LastSeenAt: i.now, MachineFingerprints: machineID("c")}
			change(&h)
			if err := i.st.UpsertHost(i.Context(), h); err != nil {
				i.Fatal(err)
			}
		}
	}
	nas := func(change func(*core.Host)) func(idleTest) { return func(i idleTest) { i.edit("nas", change) } }
	hardware := func(digit string) []core.MachineFingerprint {
		return []core.MachineFingerprint{{Source: core.MachineFingerprintDMIProductUUID, Hash: strings.Repeat(digit, 64)}}
	}
	dmi := hardware("a")
	sameHardware := func(state core.HostState) func(idleTest) {
		return func(i idleTest) {
			i.edit("nas", func(h *core.Host) { h.MachineFingerprints = append(machineID("a"), dmi...) })
			other(func(h *core.Host) { h.MachineFingerprints, h.State = append(machineID("c"), dmi...), state })(i)
		}
	}
	busyElsewhere := func(i idleTest) {
		if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: "w", HostID: "other", State: core.WorkerBusy}); err != nil {
			i.Fatal(err)
		}
	}
	pi := func(change func(*core.Host)) func(idleTest) { return func(i idleTest) { i.edit("pi", change) } }
	big := func(change func(*core.RunnerPool)) func(idleTest) {
		return func(i idleTest) {
			p, err := i.st.GetPool(i.Context(), "big")
			if err == nil {
				change(&p)
				err = i.st.UpsertPool(i.Context(), p)
			}
			if err != nil {
				i.Fatal(err)
			}
		}
	}
	for name, tc := range map[string]struct {
		change func(idleTest)
		want   string
	}{
		"control plane":           {func(i idleTest) { i.svc.MachineFingerprints = machineID("a") }, "control plane runs"},
		"control plane elsewhere": {func(i idleTest) { i.svc.MachineFingerprints = machineID("d") }, ""},
		"other machine":           {other(func(*core.Host) {}), ""},
		"same machine":            {other(func(h *core.Host) { h.MachineFingerprints = machineID("a") }), "same machine"},
		"same machine, off":       {other(func(h *core.Host) { h.MachineFingerprints, h.State = machineID("a"), core.HostOffline }), ""},
		"same domain": {func(i idleTest) {
			other(func(h *core.Host) { h.PlacementDomainID = "box" })(i)
			setDomain(i, "nas", "box")
		}, "same machine"},
		"control plane unknown":        {func(i idleTest) { i.svc.MachineFingerprints = nil }, "RUNNERHUB_MACHINE_ID_FILE"},
		"control plane not comparable": {func(i idleTest) { i.svc.MachineFingerprints = dmi }, "RUNNERHUB_MACHINE_ID_FILE"},
		"not comparable":               {other(func(h *core.Host) { h.MachineFingerprints = dmi }), "host other may run on the same machine: it reports no machine ID that can be compared"},
		"not comparable, off":          {other(func(h *core.Host) { h.MachineFingerprints, h.State = dmi, core.HostOffline }), ""},
		"not comparable, off with a worker": {func(i idleTest) {
			other(func(h *core.Host) { h.MachineFingerprints, h.State = dmi, core.HostOffline })(i)
			if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: "w", HostID: "other", State: core.WorkerBusy}); err != nil {
				i.Fatal(err)
			}
		}, "may run on the same machine and still have workers"},
		"not comparable, off with a lost worker": {other(func(h *core.Host) {
			h.MachineFingerprints, h.State, h.PendingLostCleanup = dmi, core.HostOffline, []core.LostWorkerCleanup{{WorkerID: "w"}}
		}), "may run on the same machine and still have workers"},
		// Like a machine and a privileged container on it.
		"same hardware": {func(i idleTest) {
			sameHardware(core.HostOnline)(i)
			busyElsewhere(i)
		}, "host other may run on the same machine: both report the same hardware ID but different machine IDs"},
		"same hardware, idle":              {sameHardware(core.HostOnline), "same hardware ID"},
		"same hardware, off":               {sameHardware(core.HostOffline), ""},
		"same hardware, off with a worker": {func(i idleTest) { sameHardware(core.HostOffline)(i); busyElsewhere(i) }, "still have workers: both report the same hardware ID"},
		"same machine ID, other hardware": {func(i idleTest) {
			i.edit("nas", func(h *core.Host) { h.MachineFingerprints = append(machineID("a"), dmi...) })
			other(func(h *core.Host) { h.MachineFingerprints = append(machineID("a"), hardware("b")...) })(i)
		}, "give one a new /etc/machine-id"},
		"other hardware": {func(i idleTest) {
			i.edit("nas", func(h *core.Host) { h.MachineFingerprints = append(machineID("a"), dmi...) })
			other(func(h *core.Host) { h.MachineFingerprints = append(machineID("c"), hardware("b")...) })(i)
		}, ""},
		"control plane on the same hardware": {func(i idleTest) {
			i.edit("nas", func(h *core.Host) { h.MachineFingerprints = append(machineID("a"), dmi...) })
			i.svc.MachineFingerprints = append(machineID("d"), dmi...)
		}, "the control plane may run on this machine: both report the same hardware ID"},
		"unidentified":      {other(func(h *core.Host) { h.MachineFingerprints = nil }), "no machine ID that can be compared"},
		"unidentified, off": {other(func(h *core.Host) { h.MachineFingerprints, h.State = nil, core.HostOffline }), ""},
		"lost worker there": {other(func(h *core.Host) {
			h.MachineFingerprints, h.State, h.PendingLostCleanup = machineID("a"), core.HostOffline, []core.LostWorkerCleanup{{WorkerID: "w"}}
		}), "lost worker"},
		"worker there": {func(i idleTest) {
			other(func(h *core.Host) { h.MachineFingerprints, h.State = machineID("a"), core.HostOffline })(i)
			if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: "w", HostID: "other", State: core.WorkerBusy}); err != nil {
				i.Fatal(err)
			}
		}, "workers"},
		"finished worker": {func(i idleTest) {
			if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: "w", HostID: "nas", State: core.WorkerCompleted}); err != nil {
				i.Fatal(err)
			}
		}, "workers"},
		"is a sender":            {other(func(h *core.Host) { h.WakeSettings = &core.WakeSettings{MAC: "00:11:22:aa:bb:ee", ViaHostID: "nas"} }), "sends the wake packet for host other"},
		"sender silent":          {pi(func(h *core.Host) { h.LastSeenAt = h.LastSeenAt.Add(-time.Hour) }), "not online"},
		"sender from the future": {pi(func(h *core.Host) { h.LastSeenAt = h.LastSeenAt.Add(time.Minute) }), "impossible time"},
		"host from the future":   {nas(func(h *core.Host) { h.LastSeenAt = h.LastSeenAt.Add(time.Minute) }), "not reported in the last minute"},
		"listener from the future": {func(i idleTest) {
			i.svc.scaleSetStatuses["big"] = scaleSetStatusResponse{State: "ready", UpdatedAt: i.now.Add(time.Minute), Jobs: &listenerJobs{ObservedAt: i.now}}
		}, "unknown"},
		"job count from the future": {func(i idleTest) {
			i.svc.scaleSetStatuses["big"] = scaleSetStatusResponse{State: "ready", UpdatedAt: i.now, Jobs: &listenerJobs{ObservedAt: i.now.Add(time.Minute)}}
		}, "unknown"},
		"sender draining":  {pi(func(h *core.Host) { h.State = core.HostDraining }), "is draining"},
		"sender may sleep": {pi(func(h *core.Host) { h.IdleSleep = &core.IdleSleepSettings{AfterMinutes: 10} }), "may go to sleep itself"},
		"sender in maintenance": {pi(func(h *core.Host) {
			h.MaintenanceWindow = &core.MaintenanceWindow{Start: h.LastSeenAt.Add(-time.Hour), End: h.LastSeenAt.Add(time.Hour)}
		}), "maintenance window"},
		"sender gone": {nas(func(h *core.Host) { h.WakeSettings.ViaHostID, h.WakeVerified.ViaHostID = "gone", "gone" }), "not online"},
		"disabled":    {nas(func(h *core.Host) { h.SchedulingDisabled = true }), "disabled for scheduling"},
		"maintenance paused": {func(i idleTest) {
			if err := i.st.SetMaintenance(i.Context(), store.MaintenanceState{Paused: true}); err != nil {
				i.Fatal(err)
			}
		}, "could not be checked"},
		"store fails": {func(i idleTest) { i.st.Close() }, "could not be checked"},
		"pending command": {func(i idleTest) {
			if err := i.hub.Enqueue("nas", agent.Command{ID: "x", WorkerID: "x", Type: agent.CommandInspect}); err != nil {
				i.Fatal(err)
			}
		}, "pending commands"},
		"agent update": {func(i idleTest) {
			if _, _, err := i.st.BeginAgentUpdateLease(i.Context(), store.AgentUpdateLease{HostID: "nas", OperationID: "o",
				TargetImage: "ghcr.io/eutelic/runnerhub-agent@sha256:" + strings.Repeat("a", 64), TargetRevision: strings.Repeat("b", 40),
				HelperImage: "ghcr.io/eutelic/runnerhub-agent-updater@sha256:" + strings.Repeat("c", 64)}); err != nil {
				i.Fatal(err)
			}
			i.edit("nas", func(h *core.Host) { h.State = core.HostOnline })
		}, "update of its agent"},
		"enrollment": {func(i idleTest) {
			if _, _, err := i.st.StartOperation(i.Context(), newHostOperation("NAS", "adm")); err != nil {
				i.Fatal(err)
			}
		}, "operation on it"},
		"listener not ready": {func(i idleTest) {
			i.svc.scaleSetStatuses["big"] = scaleSetStatusResponse{State: "backing_off", UpdatedAt: i.now, Jobs: &listenerJobs{ObservedAt: i.now}}
		}, "unknown"},
		"listener missing": {func(i idleTest) { i.svc.scaleSetStatuses = nil }, "unknown"},
		"no job count": {func(i idleTest) {
			i.svc.scaleSetStatuses["big"] = scaleSetStatusResponse{State: "ready", UpdatedAt: i.now}
		}, "unknown"},
		"old job count": {func(i idleTest) {
			i.svc.scaleSetStatuses["big"] = scaleSetStatusResponse{State: "ready", UpdatedAt: i.now, Jobs: &listenerJobs{ObservedAt: i.now.Add(-idleSleepJobCountTTL)}}
		}, "unknown"},
		"queued job": {func(i idleTest) {
			i.svc.scaleSetStatuses["big"] = scaleSetStatusResponse{State: "ready", UpdatedAt: i.now, Jobs: &listenerJobs{Available: 1, ObservedAt: i.now}}
		}, "queued in pool big"},
		"assigned job": {func(i idleTest) { i.svc.recordAdmissionIntent("big", 1, i.now) }, "queued in pool big"},
		"job for others": {func(i idleTest) {
			i.pool("gpu", "gpu", map[string]string{"gpu": "true"})
		}, ""},
		"warm runner": {big(func(p *core.RunnerPool) { p.MinIdle = 1 }), "warm runner"},
		"pool off": {func(i idleTest) {
			i.svc.scaleSetStatuses = nil
			big(func(p *core.RunnerPool) { p.ScaleSetDisabled = true })(i)
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			i.sleepPass(0)
			tc.change(i)
			if hold := i.hold(); tc.want == "" && hold != "" || !strings.Contains(hold, tc.want) {
				t.Fatalf("hold %q, want %q", hold, tc.want)
			}
		})
	}
}

func (i idleTest) idleHold() string {
	i.Helper()
	i.sleepPass(0)
	return i.hold()
}

func setDomain(i idleTest, id, domain string) {
	i.Helper()
	if _, err := i.st.SetHostPlacementDomain(i.Context(), id, domain); err != nil {
		i.Fatal(err)
	}
}

func TestIdleSleepAPI(t *testing.T) {
	i := newIdleTest(t)
	const path, body = "/nas/idle-sleep", `{"afterMinutes":30}`
	i.call("op", "PUT", path, body, 403, "admin")
	i.call("op", "DELETE", path, "", 403, "admin")
	i.call("adm", "PUT", path, `{"afterMinutes":9}`, 400, "from 10 to")
	i.call("adm", "PUT", path, `{"afterMinutes":30,"force":true}`, 400, "force")
	i.call("adm", "PUT", "/missing/idle-sleep", body, 404, "")
	i.call("adm", "PUT", "/old/idle-sleep", body, 409, "archived")
	i.call("adm", "PUT", "/pi/idle-sleep", body, 409, "RUNNERHUB_ALLOW_IDLE_SLEEP")
	i.call("adm", "PUT", path, body, 200, `"afterMinutes":30`)
	i.call("adm", "DELETE", path, "", 200, "")
	if i.host("nas").IdleSleep != nil {
		t.Fatal("not turned off")
	}
	if i.audited("set_host_idle_sleep", "ok") != "after 30 idle minutes" {
		t.Fatal("no audit event")
	}
	// A verification counts only for the settings that were used.
	i.call("adm", "PUT", "/nas/wake-settings", `{"mac":"00:11:22:aa:bb:cc","viaHostId":"pi"}`, 200, "wakeVerified")
	i.call("adm", "PUT", path, body, 409, "automatic wake is off")
	i.call("adm", "PUT", "/nas/wake-settings", `{"mac":"00:11:22:aa:bb:dd","viaHostId":"pi","autoWake":true}`, 200, "")
	i.call("adm", "PUT", path, body, 409, "not verified")
	i.call("view", "GET", "", "", 200, "")
	rr := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/api/v1/hosts", nil)
	req.Header.Set("Authorization", "Bearer view")
	i.svc.Handler().ServeHTTP(rr, req)
	if strings.Contains(rr.Body.String(), strings.Repeat("a", 64)) {
		t.Fatal("the API returns a machine fingerprint")
	}
}

func TestSleepResultIdentity(t *testing.T) {
	i := newIdleTest(t)
	i.idle()
	cmd := i.command()
	if err := i.hub.HandleResult(t.Context(), "pi", agent.CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, OK: true}); err == nil {
		t.Fatal("another host answered")
	}
	i.st.getHostErr = errors.New("disk I/O error")
	if err := i.answer(cmd, true, ""); err == nil || !i.host("nas").Sleep.AcceptedAt.IsZero() {
		t.Fatalf("accepted without looking at the host: %v", err)
	}
}

// Any report from an agent shows that it is alive, but only a heartbeat settles
// a sleep request. Otherwise the agent's own answer would end it.
func TestOnlyHeartbeatsEndSleep(t *testing.T) {
	i := newIdleTest(t)
	if err := i.st.UpsertWorker(t.Context(), core.Worker{ID: "old", HostID: "nas", State: core.WorkerDeleted}); err != nil {
		t.Fatal(err)
	}
	i.idle()
	cmd := i.command()
	seen := time.Now().UTC().Add(-30 * time.Second) // Late enough for a lease renewal to count as contact.
	i.edit("nas", func(h *core.Host) { h.LastSeenAt = seen })
	contact := func(want, commandID string) {
		t.Helper()
		if err := i.svc.noteAgentHeard(t.Context(), "nas", commandID); err != nil {
			t.Fatalf("lease renewal: %v", err)
		}
		if err := i.svc.HandleAgentResult(t.Context(), "nas", agent.CommandResult{WorkerID: "old", OK: true}); err != nil {
			t.Fatalf("late worker result: %v", err)
		}
		if h := i.host("nas"); !h.LastSeenAt.Equal(seen) || h.SleepState(time.Now()) != want {
			t.Fatalf("seen %v, sleep state %q; want %v, %q", h.LastSeenAt, h.SleepState(time.Now()), seen, want)
		}
	}
	contact(core.SleepPending, cmd.ID)
	if err := i.answer(cmd, true, ""); err != nil {
		t.Fatal(err)
	}
	// Only now: a host with a worker does not get permission to sleep.
	if err := i.st.UpsertWorker(t.Context(), core.Worker{ID: "w", HostID: "nas", State: core.WorkerBusy}); err != nil {
		t.Fatal(err)
	}
	if err := i.hub.Enqueue("nas", agent.Command{ID: "look", WorkerID: "w", Type: agent.CommandInspect}); err != nil {
		t.Fatal(err)
	}
	workerContact := func(want string) {
		t.Helper()
		before := time.Now().UTC()
		contact(want, "look")
		if w, err := i.st.GetWorker(t.Context(), "w"); err != nil || w.AgentHeardAt.Before(before) {
			t.Fatalf("the renewal did not reach the worker: heard %v, %v", w.AgentHeardAt, err)
		}
	}
	contact(core.SleepPending, cmd.ID)
	workerContact(core.SleepPending)
	i.edit("nas", func(h *core.Host) { h.State = core.HostOffline })
	contact(core.SleepSleeping, cmd.ID)
	workerContact(core.SleepSleeping)
	i.wakes()
	if h := i.host("nas"); h.Sleep != nil || h.State != core.HostOnline || h.SleepState(time.Now()) != "" {
		t.Fatalf("host after a heartbeat: %+v", h)
	}
}

// adaptive gives the pool big an adaptive maximum and 12 past jobs, each with a
// cold start of a minute.
func (i idleTest) adaptive(minIdle int, last time.Time, gap time.Duration) {
	i.Helper()
	i.editPool(func(p *core.RunnerPool) { p.MinIdle, p.AdaptiveWarmMax = minIdle, 1 })
	for n := range 12 {
		at := last.Add(-time.Duration(n) * gap)
		if err := i.st.UpsertWorker(i.Context(), core.Worker{ID: fmt.Sprint("old-", n), PoolID: "big", State: core.WorkerDeleted,
			AcquiredAt: at, CreatedAt: at, StartedAt: at.Add(time.Minute), CompletedAt: at.Add(2 * time.Minute), JobID: "1"}); err != nil {
			i.Fatal(err)
		}
	}
	i.readHistory()
}

// readHistory is what every poll of the listener does first.
func (i idleTest) readHistory() {
	i.Helper()
	pools, err := i.st.ListPools(i.Context())
	if err != nil {
		i.Fatal(err)
	}
	i.svc.refreshWarmHistory(i.Context(), i.now, pools...)
}

// adaptiveTarget is what a listener's poll of the pool's health gives.
func (i idleTest) adaptiveTarget() int {
	i.Helper()
	hosts, workers, err := i.st.PlacementSnapshot(i.Context())
	if err != nil {
		i.Fatal(err)
	}
	pool, err := i.st.GetPool(i.Context(), "big")
	if err != nil {
		i.Fatal(err)
	}
	return *i.svc.poolWarmStatusFromMemory(pool, nil, hosts, workers, nil, false, i.now).WarmTarget
}

func (i idleTest) editPool(change func(*core.RunnerPool)) {
	i.Helper()
	p, err := i.st.GetPool(i.Context(), "big")
	if err != nil {
		i.Fatal(err)
	}
	change(&p)
	if err := i.st.UpsertPool(i.Context(), p); err != nil {
		i.Fatal(err)
	}
}

// The policy may go below the minimum idle. The host must follow it.
func TestAdaptiveTargetOfZeroLetsTheHostSleep(t *testing.T) {
	i := newIdleTest(t)
	i.adaptive(1, i.now.Add(-3*time.Hour), time.Hour)
	i.idle()
	if h := i.host("nas"); h.Sleep == nil {
		t.Fatalf("still awake: %s", i.hold())
	}
}

func TestMissingAdaptiveRunnerKeepsTheHostAwakeForAWhile(t *testing.T) {
	i := newIdleTest(t)
	i.now = i.now.Add(-time.Hour)
	start := i.now
	i.adaptive(0, start.Add(-10*time.Minute), 5*time.Minute)
	i.sleepPass(0)
	i.adaptiveTarget()
	if hold := i.hold(); !strings.Contains(hold, "pool big still needs a warm runner") {
		t.Fatalf("hold %q", hold)
	}
	// The last job was 10 minutes ago. The target drops 35 minutes after it, and
	// the host sleeps 10 minutes later.
	for i.host("nas").Sleep == nil {
		i.adaptiveTarget()
		if i.sleepPass(time.Minute); i.now.Sub(start) > time.Hour {
			t.Fatalf("awake for good: %s", i.hold())
		}
	}
	if took := i.now.Sub(start); took < 35*time.Minute {
		t.Fatalf("asleep after %s", took)
	}
}

// Asking a host to sleep closes it, which must not hide that it is needed.
func TestMissingAdaptiveRunnerCountsOnceTheHostIsClosed(t *testing.T) {
	i := newIdleTest(t)
	i.sleepPass(0)
	i.adaptive(0, i.now, 5*time.Minute)
	i.edit("nas", func(h *core.Host) { h.Sleep = &core.SleepRequest{RequestedAt: i.now, CommandID: "c"} })
	if h := i.host("nas"); h.Unavailable == nil {
		t.Fatal("the host is not closed")
	}
	if hold := i.hold(); !strings.Contains(hold, "warm runner") {
		t.Fatalf("hold %q", hold)
	}
}

func TestRefusedImageLetsTheHostSleep(t *testing.T) {
	for name, reserve := range map[string]func(idleTest){
		"fixed":    func(i idleTest) { i.editPool(func(p *core.RunnerPool) { p.MinIdle = 1 }) },
		"adaptive": func(i idleTest) { i.adaptive(0, i.now, 5*time.Minute) },
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			reserve(i)
			i.editPool(func(p *core.RunnerPool) { p.Image = oldRunnerImage })
			if hold := i.idleHold(); !strings.Contains(hold, "warm runner") {
				t.Fatalf("hold before the refusals %q", hold)
			}
			pool, err := i.st.GetPool(t.Context(), "big")
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"r1", "r2", "r3"} {
				if err := i.st.UpsertWorker(t.Context(), refusedRunnerWorker(id, pool, i.now)); err != nil {
					t.Fatal(err)
				}
			}
			i.idle()
			if h := i.host("nas"); h.Sleep == nil {
				t.Fatalf("still awake: %s", i.hold())
			}
		})
	}
}

// The check must not change what the policy remembers. It would forget a target
// that it only keeps, or count the time until it lowers one from the check on.
func TestCancelledSleepKeepsTheAdaptiveTarget(t *testing.T) {
	for name, tc := range map[string]struct{ last, gap time.Duration }{
		"kept but not raised again": {2 * time.Minute, 25 * time.Minute},
		"about to be lowered":       {40 * time.Minute, 5 * time.Minute},
	} {
		t.Run(name, func(t *testing.T) {
			i := newIdleTest(t)
			i.sleepPass(0)
			i.adaptive(0, i.now.Add(-tc.last), tc.gap)
			before := warm.State{Target: 1, ChangedAt: i.now.Add(-time.Hour)}
			i.svc.adaptiveWarm.states = map[string]warm.State{"big": before}
			closed := false
			i.st.afterUpdate = func() { closed = closed || i.host("nas").Sleep != nil }
			i.svc.workerScheduleMu.Lock()
			err := i.svc.requestSleep(t.Context(), "nas", i.now)
			i.svc.workerScheduleMu.Unlock()
			if err != nil || !closed || i.host("nas").Sleep != nil {
				t.Fatalf("err=%v, closed %t, sleep %+v", err, closed, i.host("nas").Sleep)
			}
			if got := i.svc.adaptiveWarm.states["big"]; got != before {
				t.Fatalf("the check changed the policy's memory: %+v", got)
			}
			if got := i.adaptiveTarget(); got != 1 {
				t.Fatalf("target %d after the cancelled sleep", got)
			}
		})
	}
}

// blindStore cannot read the job history of a pool.
type blindStore struct{ store.Store }

func (blindStore) ListWorkersForWindow(context.Context, time.Time) ([]core.Worker, error) {
	return nil, errors.New("database is locked")
}

// After a restart nothing is known until the history is read. Later, what was
// read last is out of date if the reads fail.
func TestUnreadHistoryKeepsTheHostAwake(t *testing.T) {
	i := newIdleTest(t)
	i.editPool(func(p *core.RunnerPool) { p.AdaptiveWarmMax = 1 })
	i.pass(0)
	const unread = "job history of pool big has not been read"
	if hold := i.hold(); !strings.Contains(hold, unread) {
		t.Fatalf("hold %q", hold)
	}
	i.readHistory()
	if hold := i.hold(); hold != "" {
		t.Fatalf("hold %q although no job ever ran", hold)
	}
	working := i.svc.Store
	for n, want := range []string{"", "", unread} {
		i.pass(time.Minute)
		i.svc.Store = blindStore{working}
		i.readHistory()
		i.svc.Store = working
		if hold := i.hold(); want == "" && hold != "" || !strings.Contains(hold, want) {
			t.Fatalf("hold %q after %d minutes of failed reads, want %q", hold, n+1, want)
		}
	}
	i.pass(time.Minute)
	i.readHistory()
	if hold := i.hold(); hold != "" {
		t.Fatalf("hold %q after a read that worked", hold)
	}
}
