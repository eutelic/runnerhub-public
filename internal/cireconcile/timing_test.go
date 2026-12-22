package cireconcile

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestExecutionPathRequiresCompleteWorkflowEvidence(t *testing.T) {
	source := []byte(`name: build
on: [push]
jobs:
  plan:
    runs-on: runnerhub
    steps:
      - run: echo plan
  test:
    name: Run tests
    needs: plan
    runs-on: runnerhub
    steps:
      - run: echo test
  lint:
    runs-on: runnerhub
    steps:
      - run: echo lint
`)
	graph, err := workflowparser.ExecutionGraph(source)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	worker := func(id, name string, seconds int) core.Worker {
		return core.Worker{JobID: id, JobName: name, JobResult: "success",
			StartedAt: start, CompletedAt: start.Add(time.Duration(seconds) * time.Second)}
	}
	plan, test, lint := worker("41", "plan", 10), worker("42", "Run tests", 80), worker("43", "lint", 50)
	if got := executionPath(graph, []core.Worker{plan, test}); got != nil {
		t.Fatalf("partial workflow produced a path: %+v", got)
	}
	if got := executionPath(graph, []core.Worker{plan, test, lint}); got == nil ||
		got.Seconds != 90 || got.JobCount != 3 || !reflect.DeepEqual(got.JobIDs, []string{"plan", "test"}) {
		t.Fatalf("unexpected execution path: %+v", got)
	}
	lint.JobID = test.JobID
	if got := executionPath(graph, []core.Worker{plan, test, lint}); got != nil {
		t.Fatalf("ambiguous job ID produced a path: %+v", got)
	}
}

func TestExecutionPathJoinsStaticMatrixExpansions(t *testing.T) {
	source := []byte(`on: [push]
jobs:
  plan:
    runs-on: runnerhub
    steps: [{run: echo plan}]
  crossbuild:
    needs: plan
    runs-on: runnerhub
    strategy:
      matrix:
        goos: [darwin, windows]
    steps: [{run: go build ./...}]
`)
	graph, err := workflowparser.ExecutionGraph(source)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	worker := func(id, name string, seconds int) core.Worker {
		return core.Worker{JobID: id, JobName: name, JobResult: "success",
			StartedAt: start, CompletedAt: start.Add(time.Duration(seconds) * time.Second)}
	}
	workers := []core.Worker{worker("1", "plan", 10), worker("2", "crossbuild (darwin)", 40), worker("3", "crossbuild (windows)", 70)}
	got := executionPath(graph, workers)
	if got == nil || got.Seconds != 80 || !reflect.DeepEqual(got.JobIDs, []string{"plan", "crossbuild"}) {
		t.Fatalf("matrix execution path=%+v", got)
	}
	if got := executionPath(graph, workers[:2]); got != nil {
		t.Fatalf("missing matrix expansion produced a path: %+v", got)
	}
}

func TestPersistExecutionPathsKeepsPassRunsCurrent(t *testing.T) {
	source := []byte(`on: [push]
jobs:
  plan:
    runs-on: runnerhub
    steps:
      - run: echo plan
  test:
    needs: plan
    runs-on: runnerhub
    steps:
      - run: echo test
`)
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC)
	run := store.CIWorkflowRun{Repository: "acme/app", RunID: 9, Attempt: 1, Event: "push",
		HeadSHA: "abc", Path: ".github/workflows/ci.yml", CreatedAt: start}
	key := runIdentityKey(run.Repository, run.RunID, run.Attempt)
	runs := map[string]store.CIWorkflowRun{key: run}
	files := map[string]githubrunner.RepositoryFile{"acme/app:abc:.github/workflows/ci.yml": {Content: source}}
	worker := func(id, name string, seconds int) core.Worker {
		return core.Worker{Repository: "acme/app", WorkflowRunID: 9, WorkflowRunAttempt: 1, JobID: id, JobName: name,
			JobResult: "success", StartedAt: start, CompletedAt: start.Add(time.Duration(seconds) * time.Second)}
	}
	if err := (&Reconciler{}).persistExecutionPaths(ctx, st, []core.Worker{worker("1", "plan", 10), worker("2", "test", 20)}, runs, files); err != nil {
		t.Fatal(err)
	}
	// A later step in the same pass re-upserts the run from this map.
	if runs[key].ExecutionPath == nil || len(runs[key].ExecutionGraph) == 0 {
		t.Fatalf("pass map not updated: %+v", runs[key])
	}
	if err := st.UpsertCIWorkflowRun(ctx, runs[key]); err != nil {
		t.Fatal(err)
	}
	stored, err := st.ListCIWorkflowRuns(ctx, "acme/app", start.Add(-time.Hour), start.Add(time.Hour))
	if err != nil || len(stored) != 1 || stored[0].ExecutionPath == nil {
		t.Fatalf("stored = %+v, %v", stored, err)
	}
}

func TestPersistExecutionPathsSeparatesMatrixRetries(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	run := store.CIWorkflowRun{Repository: "acme/app", RunID: 9, Attempt: 1, Event: "push",
		HeadSHA: "abc", Path: ".github/workflows/ci.yml", CreatedAt: start}
	key := runIdentityKey(run.Repository, run.RunID, run.Attempt)
	runs := map[string]store.CIWorkflowRun{key: run}
	files := map[string]githubrunner.RepositoryFile{"acme/app:abc:.github/workflows/ci.yml": {Content: []byte(`on: [push]
jobs:
  build:
    runs-on: runnerhub
    strategy:
      matrix:
        os: [linux, windows]
    steps: [{run: echo build}]
`)}}
	linux := core.Worker{Repository: run.Repository, WorkflowRunID: run.RunID, WorkflowRunAttempt: 1,
		JobID: "11", JobName: "build (linux)", JobResult: "success", StartedAt: start, CompletedAt: start.Add(10 * time.Second)}
	windows := linux
	windows.JobID, windows.JobName, windows.CompletedAt = "12", "build (windows)", start.Add(20*time.Second)
	retry := windows
	retry.Repository, retry.WorkflowRunAttempt = "Acme/App", 2
	retry.JobID, retry.GitHubJobID = "12345678-abcd-1234-abcd-123456789abc", "12"
	retry.CompletedAt = start.Add(90 * time.Second)

	persist := func(workers ...core.Worker) *store.CIExecutionPath {
		t.Helper()
		if err := (&Reconciler{}).persistExecutionPaths(ctx, st, workers, runs, files); err != nil {
			t.Fatal(err)
		}
		return runs[key].ExecutionPath
	}
	if got := persist(linux, retry); got != nil || len(runs[key].ExecutionGraph) == 0 {
		t.Fatalf("incomplete attempt should retain only the graph: %+v", runs[key])
	}
	if got := persist(linux, windows, retry); got != nil {
		t.Fatalf("REST job ID claimed by two attempts produced a path: %+v", got)
	}
	retry.GitHubJobID = " 12 "
	if got := persist(linux, windows, retry); got != nil {
		t.Fatal("whitespace masked a conflicting retry claim")
	}
	retry.GitHubJobID = "12"
	unrelated := retry
	unrelated.WorkflowRunID++
	retry.GitHubJobID = "13"
	if got := persist(retry, linux, unrelated, windows); got == nil || got.Seconds != 20 || got.JobCount != 1 {
		t.Fatalf("first attempt should use only its own slowest expansion: %+v", got)
	}
	// Reuse the stored graph when a late correction changes the slowest job.
	files = nil
	windows.CompletedAt = start.Add(5 * time.Second)
	corrected := persist(linux, windows)
	if corrected == nil || corrected.Seconds != 10 {
		t.Fatalf("corrected matrix path = %+v", corrected)
	}
	if got := persist(linux); got != corrected {
		t.Fatal("partial snapshot displaced a complete path")
	}
	if got := persist(linux, windows); got != corrected {
		t.Fatal("unchanged path was replaced")
	}
	stored, err := st.ListCIWorkflowRuns(ctx, run.Repository, start.Add(-time.Hour), start.Add(time.Hour))
	if err != nil || len(stored) != 1 || !reflect.DeepEqual(stored[0].ExecutionPath, corrected) {
		t.Fatalf("stored correction = %+v, %v", stored, err)
	}
}
