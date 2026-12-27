package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/cievidence"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestCIExecutionsListsSuccessfulJobsWithTheirCommit(t *testing.T) {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := t.Context()
	now := time.Now().UTC()
	if err := st.UpsertHost(ctx, core.Host{ID: "h", Name: "h", Architecture: "AMD64"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertCIWorkflowRun(ctx, store.CIWorkflowRun{Repository: "acme/app", RunID: 7, Attempt: 1, Path: ".github/workflows/ci.yml",
		Event: "push", HeadSHA: "head", HeadTreeSHA: "tree", CreatedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	worker := core.Worker{ID: "ok", HostID: "h", Repository: "Acme/App", WorkflowRunID: 7, WorkflowRunAttempt: 1, JobID: "70", JobName: "test",
		JobResult: "succeeded", GitHubRunnerOS: "Linux", Image: "image", Isolation: core.IsolationContainerTrusted, State: core.WorkerDeleted,
		StartedAt: now.Add(-30 * time.Minute), CompletedAt: now.Add(-20 * time.Minute)}
	otherRepo, noRun, estimated := worker, worker, worker
	estimated.ID, estimated.JobID, estimated.StartedAtEstimated = "estimated", "71", true
	otherRepo.ID, otherRepo.Repository = "other", "acme/other"
	noRun.ID, noRun.WorkflowRunID = "no-run", 8
	workers := []core.Worker{worker, otherRepo, noRun, estimated}
	for i, result := range []string{"completed", "", "failed", "failure", "canceled", "cancelled"} {
		refused := worker
		refused.ID, refused.JobID, refused.JobResult = "refused-"+result, strconv.Itoa(80+i), result
		workers = append(workers, refused)
	}
	for _, w := range workers {
		if err := st.UpsertWorker(ctx, w); err != nil {
			t.Fatal(err)
		}
	}
	mux := http.NewServeMux()
	service := &Service{Store: st}
	mux.HandleFunc("GET /{owner}/{repo}", service.ciExecutions)
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	response := get("/Acme/App?window=7d")
	var ledger cievidence.Ledger
	if err := json.Unmarshal(response.Body.Bytes(), &ledger); err != nil || response.Code != http.StatusOK {
		t.Fatalf("status %d: %v: %s", response.Code, err, response.Body)
	}
	if ledger.Repository != "acme/app" || len(ledger.Executions) != 1 {
		t.Fatalf("ledger = %+v", ledger)
	}
	want := cievidence.Execution{RunID: 7, Attempt: 1, JobID: 70, JobName: "test", Event: "push", WorkflowPath: ".github/workflows/ci.yml",
		HeadSHA: "head", HeadTreeSHA: "tree", StartedAt: worker.StartedAt, CompletedAt: worker.CompletedAt, Image: "image",
		Isolation: core.IsolationContainerTrusted, RunnerOS: "linux", Architecture: "amd64"}
	if got := ledger.Executions[0]; got != want {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
	if code := get("/acme/app?window=1y").Code; code != http.StatusBadRequest {
		t.Errorf("status for an unknown window = %d", code)
	}
}
