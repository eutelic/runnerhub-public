package workflowpatch

import (
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/rhysd/actionlint"
)

const testPath = ".github/workflows/ci.yml"

const testJobs = `jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1
      - run: go test ./...`

func attach(t *testing.T, path, source, blobSHA string) ciaudit.WorkflowAdvisory {
	t.Helper()
	structure, err := workflowparser.AnalyzeStructure([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	Attach(&structure, path, []byte(source), blobSHA)
	for _, advisory := range structure.Advisories {
		if (advisory.Patch == nil) == (advisory.PatchUnavailable == "") {
			t.Errorf("advisory needs a patch or a reason: %+v", advisory)
		}
		if advisory.DetectorID == ciaudit.AdvisoryConcurrencyMissing {
			return advisory
		}
	}
	t.Fatal("no concurrency advisory")
	return ciaudit.WorkflowAdvisory{}
}

// Git applies each patch, and actionlint checks the result with all its rules.
func TestConcurrencyPatchAppliesWithGit(t *testing.T) {
	for name, source := range map[string]string{
		"blank line before jobs":       "name: ci\non:\n  pull_request:\n  push:\n    branches: [main]\n\n" + testJobs + "\n",
		"comment on jobs":              "on: pull_request\n\n# All checks.\n# Keep them fast.\n" + testJobs + "\n",
		"no final newline":             "on: [pull_request]\n" + testJobs,
		"jobs first":                   testJobs + "\non:\n  pull_request:\n    types: [opened, synchronize]\n",
		"short file, no final newline": "on: pull_request\njobs: {test: {runs-on: ubuntu-latest, steps: [{run: go test ./...}]}}",
	} {
		t.Run(name, func(t *testing.T) {
			advisory := attach(t, testPath, source, blobID([]byte(source)))
			if advisory.Patch == nil {
				t.Fatalf("no patch: %s", advisory.PatchUnavailable)
			}
			dir := t.TempDir()
			file := filepath.Join(dir, testPath)
			if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(source), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("git", "apply", "--whitespace=error-all", "-")
			cmd.Dir, cmd.Stdin = dir, strings.NewReader(advisory.Patch.Diff)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("git apply: %v: %s\n%s", err, out, advisory.Patch.Diff)
			}
			patched, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(advisory.Patch.Diff, "index "+blobID([]byte(source))+".."+blobID(patched)+" ") {
				t.Errorf("the index line does not name both files:\n%s", advisory.Patch.Diff)
			}
			if strings.Contains(source, "# Keep") && !strings.Contains(string(patched), "# Keep them fast.\njobs:") {
				t.Errorf("the comment moved away from the jobs:\n%s", patched)
			}
			linter, err := actionlint.NewLinter(io.Discard, &actionlint.LinterOptions{})
			if err != nil {
				t.Fatal(err)
			}
			problems, err := linter.Lint(testPath, patched, nil)
			if err != nil || len(problems) > 0 {
				t.Errorf("actionlint: %v, %v\n%s", problems, err, patched)
			}
			structure, err := workflowparser.AnalyzeStructure(patched)
			if err != nil {
				t.Fatal(err)
			}
			for _, left := range structure.Advisories {
				if left.DetectorID == ciaudit.AdvisoryConcurrencyMissing {
					t.Error("the patch does not resolve its advisory")
				}
			}
		})
	}
}

func TestNoConcurrencyPatchWithoutCertainty(t *testing.T) {
	const good = "on: pull_request\n" + testJobs + "\n"
	for _, tc := range []struct{ name, path, source, blob, reason string }{
		{name: "other content", source: good, blob: strings.Repeat("a", 40), reason: "blob ID"},
		{name: "other path", path: "ci.yml\n+++ b/x", source: good, reason: "path"},
		{name: "existing group", source: "concurrency: {group: x, cancel-in-progress: false}\n" + good, reason: "already has"},
		{name: "job group", source: good + "    concurrency: x\n", reason: "a job already has"},
		{name: "called workflow", source: "on: [pull_request, workflow_call]\n" + testJobs + "\n", reason: "workflow_call"},
		{name: "review event", source: "on: [pull_request, pull_request_review]\n" + testJobs + "\n", reason: "pull_request_review"},
		{name: "label event", source: "on:\n  pull_request:\n    types: [synchronize, labeled]\n" + testJobs + "\n", reason: "activity"},
		{name: "side effects", source: good + "      - run: docker push app\n", reason: "side effects"},
		{name: "unknown script", source: good + "      - run: ./deploy.sh\n", reason: "side effects"},
		{name: "combined output option", source: good + "      - run: docker buildx build -qo type=registry,name=x/y .\n", reason: "side effects"},
		{name: "make", source: "on: pull_request\n" + strings.Replace(testJobs, "go test ./...", "make build", 1) + "\n", reason: "does not read"},
		{name: "npm script in a second job", source: good + "  web:\n    runs-on: ubuntu-latest\n    steps: [{run: 'npm test'}]\n", reason: "does not read"},
		{name: "windows line ends", source: strings.ReplaceAll(good, "\n", "\r\n"), reason: "laid out"},
		{name: "flow style", source: "{on: pull_request, jobs: {test: {runs-on: ubuntu-latest, steps: [{run: go test ./...}]}}}\n", reason: "laid out"},
		{name: "quoted key", source: strings.Replace(good, "jobs:", "\"jobs\":", 1), reason: "laid out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path, blob := tc.path, tc.blob
			if path == "" {
				path = testPath
			}
			if blob == "" {
				blob = blobID([]byte(tc.source))
			}
			advisory := attach(t, path, tc.source, blob)
			if advisory.Patch != nil || !strings.Contains(advisory.PatchUnavailable, tc.reason) {
				t.Fatalf("patch = %+v, reason = %q, want %q", advisory.Patch, advisory.PatchUnavailable, tc.reason)
			}
		})
	}
}

func TestBlobIDMatchesGit(t *testing.T) {
	if got := blobID([]byte("hello\n")); got != "ce013625030ba8dba906f756967f9e9ca394464a" {
		t.Fatalf("blob ID = %s", got)
	}
}
