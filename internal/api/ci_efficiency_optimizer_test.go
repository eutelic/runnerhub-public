package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/cireconcile"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

type optimizerMetadataBackend struct{ failingCIMetadataBackend }

func (optimizerMetadataBackend) GetRepositoryFile(_ context.Context, _ core.GitHubScope, path, _ string) (githubrunner.RepositoryFile, error) {
	switch path {
	case ".github/workflows/test.yml":
		return githubrunner.RepositoryFile{Content: []byte("on: push\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps: [{run: npm test}, {run: vercel deploy}]\n")}, nil
	case ".github/workflows/opaque.yml":
		return githubrunner.RepositoryFile{Content: []byte("on: push\njobs:\n  test:\n    uses: ./.github/workflows/shared.yml\n")}, nil
	}
	return githubrunner.RepositoryFile{Content: []byte(`on: push
jobs:
  build:
    runs-on: ubuntu-latest
    steps:
      - run: docker build .
`)}, nil
}

func TestCIEfficiencyOptimizerEvidenceAndReplay(t *testing.T) {
	const repo = "eutelic/runnerhub"
	head := strings.Repeat("a", 40)
	base := strings.Repeat("b", 40)
	digest := "sha256:" + strings.Repeat("1", 64)
	goGraph := `{"Dir":"/workspace/cmd/target","GoFiles":["main.go"]}`
	nxGraph := `{"graph":{"nodes":{"target":{"data":{"root":"apps/target"}},"other":{"data":{"root":"apps/other"}}},"dependencies":{"target":[],"other":[]}}}`
	dockerGraph := "FROM scratch AS target\nCOPY bin/runner /runner\n"
	now := time.Now().UTC()
	root := t.TempDir()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	dependency := func(kind, graph, changed string) map[string]any {
		return map[string]any{
			"kind": kind, "target": "target", "baseSha": base, "changedPaths": []string{changed},
			"graphComplete": true, "moduleRoot": "/workspace", "baseGraph": graph, "headGraph": graph,
		}
	}
	artifact := map[string]string{
		"definitionHash": "definition", "inputHash": "input", "contextHash": "context", "artifactDigest": digest,
	}
	add := func(id int64, receiptHead string, evidence map[string]any) {
		t.Helper()
		started := now.Add(time.Duration(id-20) * time.Minute)
		run := store.CIWorkflowRun{Repository: repo, RunID: id, Attempt: 1, Path: ".github/workflows/build.yml",
			HeadSHA: head, HeadTreeSHA: "tree", CreatedAt: started.Add(-time.Minute)}
		switch id {
		case 10:
			run.Path = ".github/workflows/test.yml"
		case 11:
			run.Path = ".github/workflows/opaque.yml"
		}
		if err := st.UpsertCIWorkflowRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertWorker(ctx, core.Worker{
			ID: fmt.Sprintf("job-%d", id), Repository: repo, WorkflowRunID: id, WorkflowRunAttempt: 1,
			JobID: fmt.Sprint(id), JobResult: "success", StartedAt: started, CompletedAt: started.Add(30 * time.Second),
		}); err != nil {
			t.Fatal(err)
		}
		if evidence == nil {
			return
		}
		evidence["version"], evidence["headSha"], evidence["replaceable"] = 1, receiptHead, true
		raw, err := json.Marshal(evidence)
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(root, repo, "jobs", fmt.Sprint(id), "1")
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.json", id)), raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	add(1, head, map[string]any{"dependency": dependency("go", goGraph, "docs/change.md"), "artifact": artifact})
	add(2, head, map[string]any{"dependency": dependency("nx", nxGraph, "apps/other/index.ts"), "artifact": artifact})
	add(3, head, map[string]any{"dependency": dependency("docker", dockerGraph, "docs/change.md")})
	add(4, base, map[string]any{"dependency": dependency("go", goGraph, "docs/change.md"), "artifact": artifact})
	add(5, head, map[string]any{"dependency": dependency("nx", nxGraph, "global.config")})
	add(6, head, map[string]any{"dependency": dependency("docker", dockerGraph+"ADD docs /docs\n", "docs/change.md")})
	add(7, head, nil)
	add(8, head, map[string]any{"artifact": map[string]string{"definitionHash": "definition", "inputHash": "input", "contextHash": "context"}})
	add(9, head, map[string]any{"dependency": dependency("go", goGraph, "cmd/target/main.go")})

	// Otherwise valid receipts must never override a side effect or unknown purpose.
	for _, id := range []int64{10, 11} {
		add(id, head, map[string]any{"dependency": dependency("go", goGraph, "docs/change.md"), "artifact": artifact})
	}
	rec := &cireconcile.Reconciler{Store: st, GitHub: optimizerMetadataBackend{}, EvidenceDir: root, Now: func() time.Time { return now }}
	for range 2 {
		if err := rec.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/repositories/eutelic/runnerhub/ci-efficiency?window=7d", nil)
	rep := httptest.NewRecorder()
	(&Service{Store: st}).Handler().ServeHTTP(rep, req)
	if rep.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rep.Code, rep.Body)
	}
	var got ciEfficiencyResponse
	if err := json.NewDecoder(rep.Body).Decode(&got); err != nil {
		t.Fatal(err)
	}

	want := map[string]int{"job-classification": 10, "go-dependencies": 2, "nx-dependencies": 1, "docker-dependencies": 1, "duplicate-artifact-build": 2}
	for name, count := range want {
		coverage := got.Coverage.Optimizer[name]
		if coverage.ObservedJobs != 11 || coverage.CoveredJobs != count || coverage.InsufficientEvidenceJobs != 11-count ||
			coverage.InsufficientReason == "" {
			t.Errorf("%s coverage = %+v", name, coverage)
		}
	}
	expected := map[string]ciaudit.EvidenceClass{
		"job-1:dependency-unaffected":    ciaudit.EvidenceDependencyProven,
		"job-2:dependency-unaffected":    ciaudit.EvidenceDependencyProven,
		"job-3:dependency-unaffected":    ciaudit.EvidenceDependencyProven,
		"job-2:duplicate-artifact-build": ciaudit.EvidenceInputEquivalent,
	}
	for _, finding := range got.Findings {
		key := finding.JobID + ":" + finding.DetectorID
		if want := expected[key]; want == "" || finding.Class != want || len(finding.Evidence) < 2 {
			t.Errorf("unexpected finding %+v", finding)
		}
		delete(expected, key)
	}
	if len(expected) != 0 || got.Waste.ProvablyAvoidable.RunnerSeconds != 90 {
		t.Fatalf("missing findings = %v, waste = %+v", expected, got.Waste)
	}
}

func TestCIEfficiencyOptimizerCoverageIncludesRerunsOfOlderRuns(t *testing.T) {
	const repo = "eutelic/runnerhub"
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	// A re-run executes today, but its run was created before the 7d window.
	if err := st.UpsertCIWorkflowRun(ctx, store.CIWorkflowRun{Repository: repo, RunID: 77, Attempt: 2,
		Path: ".github/workflows/ci.yml", HeadSHA: strings.Repeat("a", 40), CreatedAt: now.Add(-10 * 24 * time.Hour),
		ClassificationVersion: ciaudit.AnalyzerVersion,
		Classification: &workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeValidation, Confidence: "high",
			OrdinaryValidation: true, Evidence: []string{"recognized test command"}},
		OptimizerCoverage: map[string]core.CIOptimizerCoverage{"job-rerun": core.CIOptimizerGo}}); err != nil {
		t.Fatal(err)
	}
	// Attempt attribution can be corrected after the first receipt was
	// analyzed. Its old coverage must not carry over to the corrected job.
	if err := st.UpsertCIWorkflowRun(ctx, store.CIWorkflowRun{Repository: repo, RunID: 77, Attempt: 1,
		Path: ".github/workflows/ci.yml", HeadSHA: strings.Repeat("a", 40), CreatedAt: now.Add(-10 * 24 * time.Hour),
		OptimizerCoverage: map[string]core.CIOptimizerCoverage{"job-rerun": core.CIOptimizerDocker}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertWorker(ctx, core.Worker{ID: "job-rerun", Repository: repo, WorkflowRunID: 77, WorkflowRunAttempt: 2,
		JobID: "9001", JobResult: "success", StartedAt: now.Add(-2 * time.Hour), CompletedAt: now.Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	(&Service{Store: st}).Handler().ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/repositories/eutelic/runnerhub/ci-efficiency?window=7d", nil))
	var body struct {
		Coverage struct {
			Optimizer map[string]ciOptimizerCoverage `json:"optimizer"`
		} `json:"coverage"`
		ExecutionPaths struct {
			ObservedAttempts int `json:"observedAttempts"`
		} `json:"executionPaths"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &body); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("status=%d err=%v body=%s", rr.Code, err, rr.Body.String())
	}
	if got := body.Coverage.Optimizer["go-dependencies"]; got.ObservedJobs != 1 || got.CoveredJobs != 1 || got.InsufficientEvidenceJobs != 0 {
		t.Fatalf("go coverage = %+v", got)
	}
	if got := body.Coverage.Optimizer["docker-dependencies"]; got.ObservedJobs != 1 || got.CoveredJobs != 0 || got.InsufficientEvidenceJobs != 1 {
		t.Fatalf("stale first-attempt coverage = %+v", got)
	}
	// Window denominators for runs are unchanged by the wider coverage lookup.
	if body.ExecutionPaths.ObservedAttempts != 0 {
		t.Fatalf("observed attempts = %d", body.ExecutionPaths.ObservedAttempts)
	}
}

func TestOptimizerCoverageConflictingWorkerAssignments(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	job := workers[0]
	other := job
	other.WorkflowRunID++
	runs[0].OptimizerCoverage = map[string]core.CIOptimizerCoverage{job.ID: core.CIOptimizerGo}
	for _, tc := range []struct {
		name    string
		workers []core.Worker
		covered int
	}{
		{"replay", []core.Worker{job, job}, 1},
		{"different run", []core.Worker{other}, 0},
		{"conflict", []core.Worker{job, other, job}, 0},
		{"reverse conflict", []core.Worker{other, job}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := summarizeOptimizerCoverage(runs, tc.workers, now.Add(-2*time.Hour), now)["go-dependencies"]
			if got.ObservedJobs != 1 || got.CoveredJobs != tc.covered || got.InsufficientEvidenceJobs != 1-tc.covered {
				t.Fatalf("coverage = %+v", got)
			}
		})
	}
}

func TestOptimizerCoverageIgnoresLegacyBitsOfIneligibleRuns(t *testing.T) {
	workers, runs, now := evidenceFixture(t)
	job := workers[0]
	eligible := &workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeValidation, Confidence: "high",
		OrdinaryValidation: true, Evidence: []string{"recognized test command"}}
	for _, tc := range []struct {
		name           string
		version        string
		classification *workflowparser.WorkflowClassification
		covered        int
	}{
		{"eligible", ciaudit.AnalyzerVersion, eligible, 1},
		{"side effect", ciaudit.AnalyzerVersion, &workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeDeployment, Confidence: "high", Evidence: []string{"deployment"}}, 0},
		{"unknown", ciaudit.AnalyzerVersion, &workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeUnknown, Confidence: "insufficient", Evidence: []string{"insufficient"}}, 0},
		{"earlier version", "ci-efficiency-v2", eligible, 0},
		{"unclassified", "", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runs[0]
			run.ClassificationVersion, run.Classification = tc.version, tc.classification
			run.OptimizerCoverage = map[string]core.CIOptimizerCoverage{job.ID: core.CIOptimizerGo}
			got := summarizeOptimizerCoverage([]store.CIWorkflowRun{run}, []core.Worker{job}, now.Add(-2*time.Hour), now)["go-dependencies"]
			if got.ObservedJobs != 1 || got.CoveredJobs != tc.covered {
				t.Fatalf("coverage = %+v", got)
			}
		})
	}
}
