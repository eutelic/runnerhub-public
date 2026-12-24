package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

type endedProvider struct {
	provider.Provider
	state   core.WorkerState
	deleted *bool
}

func (p endedProvider) Inspect(context.Context, provider.WorkerHandle) (provider.WorkerState, error) {
	return provider.WorkerState{State: p.state}, nil
}
func (p endedProvider) Delete(context.Context, provider.WorkerHandle) error {
	*p.deleted = true
	return nil
}

type countingCollector struct {
	calls   int
	marks   int
	deleted *bool
	late    bool
}

func (c *countingCollector) MarkJobDiagnosticsDelete(context.Context, provider.WorkerHandle) {
	c.marks++
	c.late = c.late || *c.deleted
}

func (c *countingCollector) CollectJobDiagnostics(context.Context, provider.WorkerHandle, *provider.WorkerState) *core.JobDiagnostics {
	c.calls++
	c.late = c.late || *c.deleted
	return &core.JobDiagnostics{Trigger: core.JobDiagnosticsOOMKilled}
}

func TestJobDiagnosticsNeedOptInAndControllerSupport(t *testing.T) {
	for name, tc := range map[string]struct {
		optIn, supported bool
		command          CommandType
		state            core.WorkerState
		want             bool
	}{
		"off":                                 {supported: true, command: CommandInspect, state: core.WorkerFailed},
		"off on delete":                       {supported: true, command: CommandDelete},
		"older controller":                    {optIn: true, command: CommandInspect, state: core.WorkerFailed},
		"controller support is not known yet": {optIn: true, command: CommandDelete},
		"still running":                       {optIn: true, supported: true, command: CommandInspect, state: core.WorkerReady},
		"container is gone":                   {optIn: true, supported: true, command: CommandInspect, state: core.WorkerDeleted},
		"failed":                              {optIn: true, supported: true, command: CommandInspect, state: core.WorkerFailed, want: true},
		"exited with code 0":                  {optIn: true, supported: true, command: CommandInspect, state: core.WorkerCompleted, want: true},
		"before delete":                       {optIn: true, supported: true, command: CommandDelete, want: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.supported {
					w.Header().Set(JobDiagnosticsHeader, "1")
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			defer srv.Close()
			deleted := false
			collector := &countingCollector{deleted: &deleted}
			cfg := ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "t", Name: "h"}
			if tc.optIn {
				cfg.JobDiagnostics = collector
			}
			c, err := NewClient(cfg, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := c.do(t.Context(), http.MethodPost, "/api/v1/agent/heartbeat", Heartbeat{}, nil, "t"); err != nil {
				t.Fatal(err)
			}
			res := c.execute(t.Context(), endedProvider{state: tc.state, deleted: &deleted}, Command{Type: tc.command, WorkerID: "w", Handle: &provider.WorkerHandle{ProviderID: "c"}})
			body, err := json.Marshal(res)
			if err != nil {
				t.Fatal(err)
			}
			if !res.OK || (collector.calls == 1) != tc.want || strings.Contains(string(body), "jobDiagnostics") != tc.want {
				t.Fatalf("calls=%d result=%s", collector.calls, body)
			}
			// Every delete leaves a record, so that a retry knows about it.
			if marked := tc.optIn && tc.command == CommandDelete && !tc.want; (collector.marks == 1) != marked {
				t.Fatalf("marked %d times", collector.marks)
			}
			if collector.late {
				t.Fatal("captured after the container was deleted")
			}
		})
	}
}

type scriptedCollector struct {
	next  *core.JobDiagnostics
	calls int
	marks int
}

func (c *scriptedCollector) MarkJobDiagnosticsDelete(context.Context, provider.WorkerHandle) {
	c.marks++
}

func (c *scriptedCollector) CollectJobDiagnostics(context.Context, provider.WorkerHandle, *provider.WorkerState) *core.JobDiagnostics {
	c.calls++
	return c.next
}

// A delivered capture is not collected again before the delete. One that never
// arrived, or that has no logs, still is.
func TestJobDiagnosticsSkipDeleteCaptureOnceDelivered(t *testing.T) {
	good := &core.JobDiagnostics{Trigger: core.JobDiagnosticsOOMKilled, WorkerLog: "tail"}
	dropped := &core.JobDiagnostics{Trigger: core.JobDiagnosticsOOMKilled, Dropped: core.JobDiagnosticsLogsUnreadable}
	for name, tc := range map[string]struct {
		capture *core.JobDiagnostics
		status  int
		want    int
	}{
		"delivered":        {capture: good, status: http.StatusNoContent, want: 1},
		"not delivered":    {capture: good, status: http.StatusUnauthorized, want: 2},
		"without logs":     {capture: dropped, status: http.StatusNoContent, want: 2},
		"nothing captured": {status: http.StatusNoContent, want: 2},
	} {
		t.Run(name, func(t *testing.T) {
			status := tc.status
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
			defer srv.Close()
			deleted := false
			collector := &scriptedCollector{next: tc.capture}
			c, err := NewClient(ClientConfig{ControlPlaneURL: srv.URL, EnrollmentToken: "t", Name: "h", JobDiagnostics: collector}, nil)
			if err != nil {
				t.Fatal(err)
			}
			c.acceptsJobDiagnostics = true
			p := endedProvider{state: core.WorkerFailed, deleted: &deleted}
			run := func(kind CommandType) error {
				return c.runCommand(t.Context(), p, Command{Type: kind, WorkerID: "w", Handle: &provider.WorkerHandle{ProviderID: "c"}}, provider.Capabilities{})
			}
			if err := run(CommandInspect); (err == nil) != (tc.status == http.StatusNoContent) {
				t.Fatal(err)
			}
			status = http.StatusNoContent
			if err := run(CommandDelete); err != nil || !deleted {
				t.Fatalf("delete: %t, %v", deleted, err)
			}
			if collector.calls+collector.marks != 2 || collector.calls != tc.want || len(c.capturedJobs) != 0 {
				t.Fatalf("collected %d times, want %d; still tracking %v", collector.calls, tc.want, c.capturedJobs)
			}
		})
	}
}
