package cireconcile

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/cievidence"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

const evidenceBaseImage = "alpine@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func produceEvidence(ledger cievidence.Ledger, gitDir, evidence string) (cievidence.Summary, error) {
	return cievidence.Produce(context.Background(), ledger, cievidence.Options{GitDir: gitDir, EvidenceDir: evidence, BaseImages: []string{evidenceBaseImage}})
}

// Each case changes something that the job reads although no package graph or
// COPY instruction names it. The analyzer must not call the job unaffected.
func TestHiddenInputsNeverProveAJobUnaffected(t *testing.T) {
	const (
		dockerfile = "FROM scratch AS app\nCOPY src/ /src/\n"
		action     = "uses: docker/build-push-action@d8cbb8045d7f43706b9177cceb36c1f91a6644d5\n        with: {context: ., build-args: '"
		setupGo    = "uses: actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5\n        with: {go-version-file: "
		seed       = "go test fuzz v1\nstring(\"a\")\n"
	)
	files := func(changes ...string) map[string]string {
		out := map[string]string{}
		for i := 0; i < len(changes); i += 2 {
			out[changes[i]] = changes[i+1]
		}
		return out
	}
	for _, tc := range []struct {
		name          string
		steps         []string
		files, change map[string]string
		unaffected    bool
	}{
		// These three show that the fixture can produce a claim at all.
		{name: "unrelated file, go build", steps: []string{"run: go build ./cmd/app"}, change: files("docs/a.md", "b\n"), unaffected: true},
		{name: "unrelated file, go test", steps: []string{"run: go test ./p"}, change: files("docs/a.md", "b\n"), unaffected: true},
		{name: "unrelated file, docker", steps: []string{"run: docker build ."}, change: files("docs/a.md", "b\n"), unaffected: true},

		{name: "fuzz seed", steps: []string{"run: go test ./p"}, change: files("p/testdata/fuzz/FuzzP/s", seed)},
		{name: "fuzz seed behind a link", steps: []string{"run: go test ./p"}, files: files("p/testdata", "->../seeds"), change: files("seeds/fuzz/FuzzP/s", seed)},
		{name: "profile", steps: []string{"run: go build ./cmd/app"}, change: files("cmd/app/default.pgo", "x\n")},
		{name: "profile behind a link", steps: []string{"run: go build ./cmd/app"}, files: files("cmd/app/default.pgo", "->../../docs/a.md"), change: files("docs/a.md", "b\n")},
		{name: "directory seen by Chdir", steps: []string{"run: go test ./p"}, files: files("p/d_test.go", "package p\n\nimport \"testing\"\n\nfunc TestD(t *testing.T) { t.Chdir(\"../docs\") }\n"), change: files("docs/a.md", "")},
		{name: "directory seen through a list of methods", steps: []string{"run: go test ./p"}, files: files("p/d_test.go", "package p\n\nimport (\n\t\"reflect\"\n\t\"testing\"\n)\n\nfunc TestD(t *testing.T) {\n\tfor m := range reflect.TypeOf(t).Methods() {\n\t\t_ = m\n\t}\n}\n"), change: files("docs/a.md", "")},
		{name: "directory seen through a method value", steps: []string{"run: go test ./p"}, files: files("p/d_test.go", "package p\n\nimport (\n\t\"reflect\"\n\t\"testing\"\n)\n\nfunc TestD(t *testing.T) {\n\tpick := reflect.ValueOf(t).\n\t\tMethod\n\t_ = pick\n}\n"), change: files("docs/a.md", "")},
		{name: "directory with the name of a v1 program", steps: []string{"run: go build ./cmd/v1"}, files: files("cmd/v1/main.go", "package main\n\nfunc main() {}\n"), change: files("v1/README", "x\n")},
		{name: "vendor directory", steps: []string{"run: go build ./cmd/app"}, change: files("vendor/README", "x\n")},
		{name: "directory with the name of the program", steps: []string{"run: go build ./cmd/app"}, change: files("app/README", "x\n")},
		{name: "file with the name of the output directory", steps: []string{"run: go build -o bin/app ./cmd/app"}, change: files("bin", "x\n")},
		{name: "file name matching a shell pattern", steps: []string{"run: go test -run Test* ./p"}, change: files("TestNothing", "x\n")},
		{name: "version file behind a link", steps: []string{setupGo + ".go-version}", "run: go build ./cmd/app"}, files: files(".go-version", "->docs/go"), change: files("docs/go", "1.26\n")},
		{name: "version file with an unusual path", steps: []string{setupGo + "docs/../conf}", "run: go build ./cmd/app"}, files: files("conf", "1.25\n"), change: files("conf", "1.26\n")},

		{name: "ignore file behind a link", steps: []string{"run: docker build ."}, files: files(".dockerignore", "->docs/a.md"), change: files("docs/a.md", "src\n")},
		{name: "own ignore file behind a link", steps: []string{"run: docker build ."}, files: files("Dockerfile.dockerignore", "->docs/a.md"), change: files("docs/a.md", "src\n")},
		{name: "build argument from the environment", steps: []string{action + "GITHUB_SHA'}"}, change: files("docs/a.md", "b\n")},
		{name: "replaced frontend", steps: []string{"run: docker build --build-arg BUILDKIT_SYNTAX=x/y ."}, change: files("docs/a.md", "b\n")},
		{name: "replaced frontend in the action", steps: []string{action + "BUILDKIT_SYNTAX=x/y'}"}, change: files("docs/a.md", "b\n")},
		{name: "no-break space in a source", steps: []string{"run: docker build ."}, files: files("Dockerfile", "FROM scratch AS app\nCOPY a\u00a0b /src/\n", "a\u00a0b", "x\n"), change: files("a\u00a0b", "y\n")},
		{name: "ONBUILD in an unchecked base image", steps: []string{"run: docker build ."},
			files: files("Dockerfile", strings.Replace(dockerfile, "scratch", strings.Replace(evidenceBaseImage, ":0", ":f", 1), 1)), change: files("docs/a.md", "b\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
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
			common := files(
				".github/workflows/ci.yml", "on: push\njobs:\n  job:\n    runs-on: runnerhub\n    steps:\n"+
					"      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1\n      - "+strings.Join(tc.steps, "\n      - ")+"\n",
				"go.mod", "module example.com/x/y\n\ngo 1.26\n", "cmd/app/main.go", "package main\n\nfunc main() {}\n",
				"p/p_test.go", "package p\n\nimport \"testing\"\n\nfunc FuzzP(f *testing.F) { f.Fuzz(func(*testing.T, string) {}) }\n",
				"Dockerfile", dockerfile, "src/a", "a\n", "docs/a.md", "a\n", "docs/go", "1.25\n")
			ledger := cievidence.Ledger{Repository: "acme/app"}
			start := time.Now().UTC().Add(-3 * time.Hour)
			for i, set := range []map[string]string{common, tc.files, tc.change} {
				for name, content := range set {
					file := filepath.Join(gitDir, name)
					if err := os.RemoveAll(file); err != nil {
						t.Fatal(err)
					}
					if content == "" {
						continue
					}
					if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
						t.Fatal(err)
					}
					target, link := strings.CutPrefix(content, "->")
					err := error(nil)
					if link {
						err = os.Symlink(target, file)
					} else {
						err = os.WriteFile(file, []byte(content), 0o600)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
				if i == 0 {
					continue
				}
				git("add", "-A")
				git("commit", "-q", "-m", "change")
				at := start.Add(time.Duration(i) * time.Hour)
				ledger.Executions = append(ledger.Executions, cievidence.Execution{RunID: int64(i), Attempt: 1, JobID: int64(i), JobName: "job",
					Event: "push", WorkflowPath: ".github/workflows/ci.yml", HeadSHA: git("rev-parse", "HEAD"), HeadTreeSHA: git("rev-parse", "HEAD^{tree}"),
					StartedAt: at, CompletedAt: at.Add(time.Minute), Image: "runner@sha256:" + strings.Repeat("0", 64),
					Isolation: core.IsolationContainerDinD, RunnerOS: "linux", Architecture: "amd64"})
			}
			summary, err := produceEvidence(ledger, gitDir, evidence)
			if err != nil {
				t.Fatal(err)
			}
			root, err := os.OpenRoot(evidence)
			if err != nil {
				t.Fatal(err)
			}
			defer root.Close()
			second := ledger.Executions[1]
			run := store.CIWorkflowRun{RunID: 2, Attempt: 1, Path: second.WorkflowPath, HeadSHA: second.HeadSHA}
			job := ciaudit.JobExecution{ID: "job-2", Repository: ledger.Repository, GitHubJobID: "2", StartedAt: second.StartedAt, CompletedAt: second.CompletedAt}
			finding, _ := dependencyAnalysis(job, run, readOptimizerReceipt(root, job, run).Dependency)
			if got := finding.DetectorID == "dependency-unaffected"; got != tc.unaffected {
				t.Errorf("unaffected = %v, want %v; summary = %+v", got, tc.unaffected, summary)
			}
		})
	}
}
