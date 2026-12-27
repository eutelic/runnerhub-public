package cireconcile

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/cievidence"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// The producer and the analyzer declare the receipt format separately. This
// runs real receipts through the analyzer.
func TestAnalyzerAcceptsProducedReceipts(t *testing.T) {
	const repo = "acme/app"
	const image = "ghcr.io/acme/runner:1@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const checkout = "      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n"
	gitDir, evidence := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", gitDir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")

	workflow := "on: push\njobs:\n  app:\n    runs-on: runnerhub\n    steps:\n" + checkout + "      - run: go build ./cmd/app\n" +
		"  image:\n    runs-on: runnerhub\n    steps:\n" + checkout + "      - run: docker build -t image .\n"
	classification, err := workflowparser.ClassifyWorkflow([]byte(workflow))
	if err != nil || !classification.EligibleForSavings() {
		t.Fatalf("classification = %+v, %v", classification, err)
	}
	commits := []map[string]string{
		{".github/workflows/ci.yml": workflow, "go.mod": "module example.com/app\n", "cmd/app/main.go": "package main\n\nfunc main() {}\n",
			"Dockerfile": "FROM scratch AS build\nCOPY assets/ /assets/\nFROM scratch AS image\nCOPY --from=build /assets /assets\n", "assets/a": "a\n"},
		{"docs/a.md": "both jobs are unaffected\n"},
		{"assets/a": "only the image is affected\n"},
	}
	ledger := cievidence.Ledger{Repository: repo}
	runs := map[string]store.CIWorkflowRun{}
	classifications := map[string]workflowparser.WorkflowClassification{}
	var workers []core.Worker
	start := time.Now().UTC().Add(-3 * time.Hour)
	for i, files := range commits {
		for name, content := range files {
			file := filepath.Join(gitDir, name)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "-A")
		git("commit", "-q", "-m", "change")
		run := store.CIWorkflowRun{Repository: repo, RunID: int64(i + 1), Attempt: 1, Event: "push", Path: ".github/workflows/ci.yml",
			HeadSHA: git("rev-parse", "HEAD"), HeadTreeSHA: git("rev-parse", "HEAD^{tree}"), CreatedAt: start.Add(time.Duration(i) * time.Hour)}
		key := runIdentityKey(repo, run.RunID, 1)
		runs[key], classifications[key] = run, classification
		for j, job := range []string{"app", "image"} {
			id := int64(10*(i+1) + j)
			worker := core.Worker{ID: fmt.Sprintf("%s-%d", job, i+1), Repository: repo, WorkflowRunID: run.RunID, WorkflowRunAttempt: 1,
				JobID: fmt.Sprint(id), JobName: job, JobResult: "succeeded", StartedAt: run.CreatedAt, CompletedAt: run.CreatedAt.Add(time.Minute)}
			workers = append(workers, worker)
			ledger.Executions = append(ledger.Executions, cievidence.Execution{RunID: run.RunID, Attempt: 1, JobID: id, JobName: job,
				Event: run.Event, WorkflowPath: run.Path, HeadSHA: run.HeadSHA, HeadTreeSHA: run.HeadTreeSHA,
				StartedAt: worker.StartedAt, CompletedAt: worker.CompletedAt,
				Image: image, Isolation: core.IsolationContainerDinD, RunnerOS: "linux", Architecture: "amd64"})
		}
	}
	summary, err := cievidence.Produce(context.Background(), ledger, cievidence.Options{GitDir: gitDir, EvidenceDir: evidence})
	if err != nil || summary.Written != 4 {
		t.Fatalf("summary = %+v, %v", summary, err)
	}

	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	root, err := os.OpenRoot(evidence)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := persistOptimizerFindings(context.Background(), root, st, st, workers, runs, classifications); err != nil {
		t.Fatal(err)
	}
	findings, err := st.ListCIFindings(context.Background(), repo, start, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]bool{}
	for _, finding := range findings {
		got[finding.JobID] = finding.Class == ciaudit.EvidenceDependencyProven
	}
	if len(got) != 3 || !got["app-2"] || !got["image-2"] || !got["app-3"] {
		t.Errorf("findings = %+v", findings)
	}
	// The affected image build has no finding, but it was evaluated.
	for run, want := range map[int64]int{1: 0, 2: 2, 3: 2} {
		if covered := runs[runIdentityKey(repo, run, 1)].OptimizerCoverage; len(covered) != want {
			t.Errorf("run %d coverage = %v, want %d jobs", run, covered, want)
		}
	}
}
