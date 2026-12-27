package cireconcile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestNxWorkspaceInputsSuppressUnaffectedFinding(t *testing.T) {
	// The workspace files are owned by another project, so unknown-path
	// handling alone cannot prevent an incorrect finding for app.
	const graph = `{"graph":{"nodes":{"app":{"data":{"root":"workspace/app"}},"tools":{"data":{"root":"workspace/tools"}}},"dependencies":{"app":[],"tools":[]}}}`
	job := ciaudit.JobExecution{ID: "job", StartedAt: time.Unix(1, 0), CompletedAt: time.Unix(2, 0)}
	run := store.CIWorkflowRun{HeadSHA: strings.Repeat("a", 40)}
	for _, name := range []string{
		"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
		"pnpm-lock.yaml", "pnpm-workspace.yaml", "bun.lock", "bun.lockb",
		"nx.json", ".npmrc", ".yarnrc.yml", ".nxignore", "workspace.json", "angular.json",
		"project.json", "tsconfig.base.json", "tsconfig.json",
		"src/index.ts",
	} {
		t.Run(name, func(t *testing.T) {
			finding, coverage := dependencyAnalysis(job, run, &dependencyReceipt{
				Kind: "nx", Target: "app", BaseSHA: strings.Repeat("b", 40),
				GraphComplete: true, BaseGraph: graph, HeadGraph: graph,
				ChangedPaths: []string{"workspace/tools/" + name},
			})
			want := ""
			if name == "src/index.ts" {
				want = "dependency-unaffected"
			}
			if coverage != core.CIOptimizerNx || finding.DetectorID != want {
				t.Fatalf("coverage = %v, detector = %q, want Nx coverage and %q", coverage, finding.DetectorID, want)
			}
		})
	}
}

func TestPublicationJobIsPriorBuildEvidence(t *testing.T) {
	findings, runs := publicationJobFindings(t, "succeeded", false)
	if len(findings) != 1 || findings[0].JobID != "job-2" || findings[0].Class != ciaudit.EvidenceInputEquivalent {
		t.Fatalf("findings = %+v", findings)
	}
	// Only the job the analyzer could act on counts as covered.
	for key, run := range runs {
		if covered := run.OptimizerCoverage; (run.RunID == 2) != (len(covered) == 1) {
			t.Errorf("%s coverage = %v", key, covered)
		}
	}
}

func TestOptimizerIgnoresJobsWithoutExplicitSuccess(t *testing.T) {
	for _, result := range []string{"completed", "", "failed", "failure", "canceled", "cancelled"} {
		findings, runs := publicationJobFindings(t, result, false)
		if len(findings) != 0 {
			t.Errorf("result %q: findings = %+v", result, findings)
		}
		for key, run := range runs {
			if len(run.OptimizerCoverage) != 0 {
				t.Errorf("result %q: %s coverage = %v", result, key, run.OptimizerCoverage)
			}
		}
	}
}

func TestOptimizerReportsNoSavingsForAnEstimatedStart(t *testing.T) {
	findings, runs := publicationJobFindings(t, "succeeded", true)
	if len(findings) != 0 {
		t.Errorf("findings = %+v", findings)
	}
	for key, run := range runs {
		if len(run.OptimizerCoverage) != 0 {
			t.Errorf("%s coverage = %v", key, run.OptimizerCoverage)
		}
	}
}

func publicationJobFindings(t *testing.T, result string, estimated bool) ([]ciaudit.Finding, map[string]store.CIWorkflowRun) {
	t.Helper()
	const repo = "eutelic/runnerhub"
	head := strings.Repeat("a", 40)
	dir := t.TempDir()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().UTC()
	publish := workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeDeployment, Confidence: "high", Evidence: []string{"push"}}
	build := workflowparser.WorkflowClassification{Purpose: workflowparser.PurposeBuild, Confidence: "high", Evidence: []string{"build"}}
	runs := map[string]store.CIWorkflowRun{}
	classifications := map[string]workflowparser.WorkflowClassification{}
	var workers []core.Worker
	// Job 1 publishes the image; jobs 2 and 3 rebuild it, but only job 2's
	// receipt attests that the whole execution can be skipped.
	for id, classification := range []workflowparser.WorkflowClassification{publish, build, build} {
		id := int64(id + 1)
		started := now.Add(time.Duration(id-10) * time.Minute)
		key := runIdentityKey(repo, id, 1)
		runs[key] = store.CIWorkflowRun{Repository: repo, RunID: id, Attempt: 1, HeadSHA: head, CreatedAt: started}
		classifications[key] = classification
		workers = append(workers, core.Worker{ID: fmt.Sprintf("job-%d", id), Repository: repo, WorkflowRunID: id,
			WorkflowRunAttempt: 1, JobID: fmt.Sprint(id), JobResult: result, StartedAtEstimated: estimated, StartedAt: started, CompletedAt: started.Add(30 * time.Second)})
		receipt, err := json.Marshal(map[string]any{
			"version": 1, "headSha": head, "replaceable": id == 2,
			"artifact": map[string]string{"definitionHash": "d", "inputHash": "i", "contextHash": "c",
				"artifactDigest": "sha256:" + strings.Repeat("1", 64)},
		})
		if err != nil {
			t.Fatal(err)
		}
		jobs := filepath.Join(dir, repo, "jobs", fmt.Sprint(id), "1")
		if err := os.MkdirAll(jobs, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(jobs, fmt.Sprintf("%d.json", id)), receipt, 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := persistOptimizerFindings(ctx, root, st, st, workers, runs, classifications); err != nil {
		t.Fatal(err)
	}
	findings, err := st.ListCIFindings(ctx, repo, now.Add(-time.Hour), now)
	if err != nil {
		t.Fatal(err)
	}
	return findings, runs
}
