package api

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

// Docker reports a memory kill of any process in the container, also when the
// step went on and the runner finished. GitHub's result decides, whichever
// report comes first.
func TestMemoryKillDoesNotFailAJobThatPassed(t *testing.T) {
	const oom = "container exited; OOM killed"
	for _, tc := range []struct {
		name, result, detail string
		started, exitFirst   bool
		code                 int
		wantReason           string
	}{
		{name: "passed, exit first", result: "success", detail: oom, started: true, exitFirst: true},
		{name: "passed, GitHub first", result: "succeeded", detail: oom, started: true},
		{name: "passed, exit before the started event", result: "success", detail: oom, exitFirst: true},
		{name: "failed, exit first", result: "failure", detail: oom, started: true, exitFirst: true, wantReason: memoryKillBeforeRunnerFinished},
		{name: "failed, GitHub first", result: "failure", detail: oom, started: true, wantReason: memoryKillBeforeRunnerFinished},
		{name: "runner killed", result: "success", detail: oom, started: true, exitFirst: true, code: 137, wantReason: oom + " (exit code 137)"},
		{name: "sidecar killed", result: "success", detail: "Docker-in-Docker sidecar exited", started: true, exitFirst: true, wantReason: "Docker-in-Docker sidecar exited (exit code 0)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			wk := registeringScaleWorker()
			if err := st.UpsertHost(ctx, core.Host{ID: wk.HostID}); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertWorker(ctx, wk); err != nil {
				t.Fatal(err)
			}
			hub, err := agenthub.New(st, "enrollment-secret-long-enough", "agent-secret-long-enough-for-hmac-and-encryption")
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st, Hub: hub}
			event := func(state, result string) {
				t.Helper()
				body := fmt.Sprintf(`{"poolId":%q,"runnerName":%q,"state":%q,"repository":%q,"workflowRef":%q,"workflowRunId":4200,"jobId":"12345","result":%q}`,
					wk.PoolID, wk.RunnerName, state, wk.Repository, wk.WorkflowRef, result)
				if rec := postScaleEventBody(svc, body); rec.Code != http.StatusOK {
					t.Fatalf("%s event status=%d body=%s", state, rec.Code, rec.Body.String())
				}
			}
			exit := func() {
				t.Helper()
				code := tc.code
				if err := svc.HandleAgentResult(ctx, wk.HostID, agent.CommandResult{WorkerID: wk.ID, OK: true,
					State: &provider.WorkerState{State: core.WorkerFailed, ExitCode: &code, OOMKilled: true, SafeDetail: tc.detail}}); err != nil {
					t.Fatal(err)
				}
			}
			if tc.started {
				event("started", "")
			}
			if tc.exitFirst {
				exit()
				if got, _ := st.GetWorker(ctx, wk.ID); got.FailureReason == "" || got.FailedAt.IsZero() {
					t.Fatalf("before GitHub's result the kill is not shown: %+v", got)
				}
			}
			event("completed", tc.result)
			if !tc.exitFirst {
				exit()
			}
			got, err := st.GetWorker(ctx, wk.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.JobResult != tc.result || got.FailureReason != tc.wantReason || got.FailedAt.IsZero() != (tc.wantReason == "") || !got.ProviderOOMKilled {
				t.Fatalf("result=%q reason=%q failedAt=%v oom=%t, want reason %q", got.JobResult, got.FailureReason, got.FailedAt, got.ProviderOOMKilled, tc.wantReason)
			}
			if commands := hub.Next(wk.HostID); len(commands) != 1 || commands[0].Type != agent.CommandDelete {
				t.Fatalf("want one clean-up, got %+v", commands)
			}
		})
	}
	if got := agentFailureReason(memoryKillBeforeRunnerFinished); got != memoryKillBeforeRunnerFinished || strings.Contains(got, agentFailureUnknown) {
		t.Fatalf("viewers see %q", got)
	}
}
