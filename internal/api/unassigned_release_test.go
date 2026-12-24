package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

// The listener's events can arrive after a worker was released because its host
// was offline. None of them may make it count as supply again.
func TestScaleEventsAfterUnassignedRelease(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
		result     string
	}{
		{"job started", `"state":"busy","jobId":"7","workflowRunId":8`, http.StatusOK, ""},
		{"job completed", `"state":"completed","result":"succeeded","jobId":"7","workflowRunId":8,"repository":"o/r","workflowRef":"o/r/.github/workflows/ci.yml@refs/heads/main","jobName":"build"`, http.StatusOK, "succeeded"},
		{"idle removal", `"state":"idle-removed","githubRunnerId":1`, http.StatusConflict, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := openOutcomeStore(t)
			w := core.Worker{ID: "w", HostID: "A", PoolID: "p", ProviderID: "docker", ProviderHandle: "c", RunnerName: "r", GitHubRunnerID: 1,
				State: core.WorkerReady, Repository: "o/r", Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}, CreatedAt: time.Now().UTC(), RegisteredAt: time.Now().UTC()}
			w.AbandonUnassigned(time.Now())
			if err := st.UpsertWorker(t.Context(), w); err != nil {
				t.Fatal(err)
			}
			rec := httptest.NewRecorder()
			(&Service{Store: st}).scaleEvent(rec, httptest.NewRequest(http.MethodPost, "/api/v1/scale-events", strings.NewReader(`{"poolId":"p","runnerName":"r",`+tc.body+`}`)))
			got, err := st.GetWorker(t.Context(), "w")
			if err != nil || rec.Code != tc.status || got.State != core.WorkerCleanupPending || got.ProviderHandle != "c" || got.JobResult != tc.result {
				t.Fatalf("status %d (%s), worker %+v (%v)", rec.Code, rec.Body, got, err)
			}
		})
	}
}
