package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestStartupFailureSurvivesCleanup(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	svc := &Service{Store: st}
	now := time.Now().UTC()
	wk := core.Worker{ID: "w", HostID: "h", ProviderID: "docker", State: core.WorkerProvisioning, CreatedAt: now, UpdatedAt: now}
	if err := st.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	if err := svc.HandleAgentResult(t.Context(), "h", agent.CommandResult{WorkerID: "w", SafeError: "runner image pull: 503 Service Unavailable from registry.invalid token=private-value"}); err != nil {
		t.Fatal(err)
	}
	wk, err = st.GetWorker(t.Context(), "w")
	if err != nil || !strings.Contains(wk.FailureReason, "registry is unavailable") || strings.Contains(wk.FailureReason, "private-value") || !wk.RegistrationStartedAt.IsZero() {
		t.Fatalf("stored reason %q, err=%v", wk.FailureReason, err)
	}
	wk.ConfirmProviderRemoval()
	if err := st.UpsertWorker(t.Context(), wk); err != nil {
		t.Fatal(err)
	}
	h := svc.Handler()
	for _, path := range []string{"/api/v1/workers", "/api/v1/workers/w/timeline", "/api/v1/mcp/workers/w"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		body := rec.Body.String()
		if rec.Code != 200 || !strings.Contains(body, "registry is unavailable") || strings.Contains(body, "private-value") || strings.Contains(body, "registry.invalid") {
			t.Errorf("%s: %d %s", path, rec.Code, body)
		}
	}
}

func TestStartupFailureReasonOnlyShowsFixedText(t *testing.T) {
	for _, tc := range []struct{ reason, want string }{
		{"runner image pull: context deadline exceeded", "image registry took too long"},
		{"runner image pull: dial tcp: connect: connection refused", "could not reach the image registry"},
		{"Docker-in-Docker image pull: manifest unknown", "Docker-in-Docker image"},
		{"runner image pull: not finished after 8m0s: context deadline exceeded", "did not finish downloading in time"},
		{"runner image pull: not finished after 8m0s: toomanyrequests: rate limit exceeded", "did not finish downloading in time"},
		{"runner image pull: not finished after 8m0s: write /var/lib/docker/tmp: no space left on device", "did not finish downloading in time"},
		{"runner image pull: lookup registry.invalid: server misbehaving", "could not reach the image registry"},
		{"Docker-in-Docker image pull: unauthorized: authentication required", "refused the Docker-in-Docker image"},
		{core.ForcedAgentUpdateReasonPrefix + "private-value", "administrator forced an agent update"},
		{"runner image pull: no space left on device", "disk is full"},
		{"Docker-in-Docker image pull: context deadline exceeded", "Docker-in-Docker"},
		{"image \"private-value\" is not allowlisted", "allowlist"},
		{"image \"private-value\" is not allowlisted (exit code 1)", "allowlist"},
		{"docker provider supports private-value and second", "agent could not finish"},
		{"unexpected private-value", "agent could not finish"},
	} {
		w := core.Worker{FailureReason: tc.reason, State: core.WorkerFailed}
		for _, reason := range []string{tc.reason, agentFailureReason(tc.reason)} {
			w.FailureReason = reason
			if got := startupFailureReason(w); !strings.Contains(got, tc.want) || strings.Contains(got, "private-value") {
				t.Errorf("%q became %q, want %q", reason, got, tc.want)
			}
		}
		w.StartedAt = time.Now()
		if got := startupFailureReason(w); got != "" {
			t.Errorf("showed startup reason after job: %s", got)
		}
	}
}

func TestRegistrationFailureBeforeAndAfterJob(t *testing.T) {
	const expired = "The runner registration token expired. Check how long workers take to start if this happens again."
	for _, state := range []core.WorkerState{core.WorkerRegistering, core.WorkerBusy} {
		w := core.Worker{State: state}
		if state == core.WorkerBusy {
			w.StartedAt = time.Now()
		}
		code := 0
		res := publicAgentResult("h", agent.CommandResult{OK: true, State: &provider.WorkerState{State: core.WorkerFailed, SafeDetail: expired, ExitCode: &code}})
		applySuccessfulProviderObservation(&w, res, time.Now())
		if state == core.WorkerBusy {
			if w.State != core.WorkerCompleted || w.FailureReason != "" {
				t.Errorf("job outcome changed: %s %q", w.State, w.FailureReason)
			}
		} else if w.State != core.WorkerFailed || startupFailureReason(w) != expired || w.ProviderDiagnostics != "" {
			t.Errorf("registration failure: %s %q", w.State, w.FailureReason)
		}
	}
}
