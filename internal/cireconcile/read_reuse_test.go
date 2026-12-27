package cireconcile

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/store"
)

const (
	testActionSHA    = "d23441a48e516b6c34aea4fa41551a30e30af803"
	testWorkflowPath = ".github/workflows/ci.yml"
)

type pushFixture struct {
	t     *testing.T
	st    *store.SQLite
	inner *quotaBackend
	rec   *Reconciler
	now   time.Time
}

func newPushFixture(t *testing.T, shared map[string]string) *pushFixture {
	t.Helper()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	f := &pushFixture{t: t, st: st, now: time.Now().UTC(),
		inner: &quotaBackend{shared: shared, fakeGitHub: fakeGitHub{files: map[string]githubrunner.RepositoryFile{}}}}
	f.addHost("host")
	f.rec = &Reconciler{Store: st, GitHub: f.inner, Now: func() time.Time { return f.now }}
	return f
}

func (f *pushFixture) addHost(id string) {
	f.t.Helper()
	if err := f.st.UpsertHost(f.t.Context(), core.Host{ID: id, Name: id, State: core.HostOnline, Architecture: "amd64"}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pushFixture) addRun(id int64, tree, workflow string) {
	f.t.Helper()
	sha := fmt.Sprintf("%040x", id)
	f.inner.files[sha+":"+testWorkflowPath] = githubrunner.RepositoryFile{SHA: "blob", Content: []byte(workflow)}
	if err := f.st.UpsertCIWorkflowRun(f.t.Context(), store.CIWorkflowRun{Repository: "acme/app", RunID: id, Attempt: 1, HeadSHA: sha,
		HeadTreeSHA: tree, HeadBranch: "main", Event: "push", Path: testWorkflowPath, CreatedAt: f.now.Add(-2 * time.Hour)}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *pushFixture) addJob(worker string, run int64, job, host string, completed time.Time) {
	f.t.Helper()
	if err := f.st.UpsertWorker(f.t.Context(), core.Worker{ID: worker, HostID: host, Repository: "acme/app", WorkflowRunID: run, WorkflowRunAttempt: 1,
		JobName: job, GitHubRunnerOS: "linux", Isolation: core.IsolationContainerTrusted, Image: images.DefaultRunnerImage,
		StartedAt: completed.Add(-time.Minute), CompletedAt: completed, JobResult: "success"}); err != nil {
		f.t.Fatal(err)
	}
}

// pass runs one reconciliation and returns the number of files it read.
func (f *pushFixture) pass() int {
	f.t.Helper()
	before := f.inner.reads
	if err := f.rec.Once(f.t.Context()); err != nil {
		f.t.Fatal(err)
	}
	return f.inner.reads - before
}

func (f *pushFixture) worker(id string) core.Worker {
	f.t.Helper()
	worker, err := f.st.GetWorker(f.t.Context(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return worker
}

// The called workflow tests a branch of another repository. Its job must never
// be compared as if it were the plain job with a similar name.
func TestReconcileDoesNotMistakeReusableWorkflowJobs(t *testing.T) {
	const callee = "on: workflow_call\njobs:\n  unit:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@" + testActionSHA +
		"\n        with:\n          repository: acme/shared-tests\n          ref: main\n      - run: go test ./...\n"
	const matrix = "    strategy:\n      matrix:\n        os: [linux]\n"
	for _, tc := range []struct{ plain, call, matrix, job string }{
		{"test", "test (shared)", "", "test (shared) / unit"},
		{"test", "test (${{ matrix.os }})", matrix, "test (linux) / unit"},
		{"call / unit", "call", "", "call / unit"},
	} {
		t.Run(tc.call, func(t *testing.T) {
			f := newPushFixture(t, map[string]string{"tools/ci:.github/workflows/t.yml": callee})
			workflow := "on: [push]\njobs:\n  test:\n    name: " + tc.plain + "\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@" + testActionSHA +
				"\n      - run: go test ./...\n  shared:\n    name: " + tc.call + "\n" + tc.matrix + "    uses: tools/ci/.github/workflows/t.yml@" + testActionSHA + "\n"
			for i := int64(1); i <= 2; i++ {
				f.addRun(i, "tree", workflow)
				f.addJob(fmt.Sprint(i), i, tc.job, "host", f.now.Add(time.Duration(i-3)*10*time.Minute))
			}
			f.pass()
			runs, err := f.st.ListCIWorkflowRuns(t.Context(), "acme/app", f.now.Add(-24*time.Hour), f.now)
			if err != nil || len(runs) != 2 || runs[0].Classification == nil || !runs[0].Classification.OrdinaryValidation {
				t.Fatalf("the called workflow was not expanded: %+v, err = %v", runs, err)
			}
			if worker := f.worker("2"); worker.ValidationKey != "" || worker.ValidationExclusionReason != validationExclusionWorkflowParse {
				t.Errorf("key = %q, exclusion = %q", worker.ValidationKey, worker.ValidationExclusionReason)
			}
			findings, err := f.st.ListCIFindings(t.Context(), "acme/app", f.now.Add(-24*time.Hour), f.now)
			if err != nil || len(findings) != 0 {
				t.Errorf("findings = %+v, err = %v", findings, err)
			}
		})
	}
}

// A leg of the computed job tests a branch of another repository. It must never
// be compared as if it were the plain job of the same name.
func TestReconcileDoesNotMistakeComputedJobNames(t *testing.T) {
	for _, tc := range []struct{ name, matrix string }{
		{"${{ matrix.task }}", "task: [test, lint]"},
		{"test${{ matrix.suffix }}", "suffix: ['', -race]"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPushFixture(t, nil)
			workflow := "on: [push]\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@" + testActionSHA +
				"\n      - run: go test ./...\n  shared:\n    name: " + tc.name + "\n    runs-on: runnerhub\n    strategy:\n      matrix:\n        " + tc.matrix +
				"\n    steps:\n      - uses: actions/checkout@" + testActionSHA + "\n        with:\n          repository: acme/shared\n          ref: main\n      - run: go test ./...\n"
			for i := int64(1); i <= 2; i++ {
				f.addRun(i, "tree", workflow)
				f.addJob(fmt.Sprint(i), i, "test", "host", f.now.Add(time.Duration(i-3)*10*time.Minute))
			}
			f.pass()
			if worker := f.worker("2"); worker.ValidationKey != "" || worker.ValidationExclusionReason != validationExclusionWorkflowParse {
				t.Errorf("key = %q, exclusion = %q", worker.ValidationKey, worker.ValidationExclusionReason)
			}
			findings, err := f.st.ListCIFindings(t.Context(), "acme/app", f.now.Add(-24*time.Hour), f.now)
			if err != nil || len(findings) != 0 {
				t.Errorf("findings = %+v, err = %v", findings, err)
			}
		})
	}
}

const mixedWorkflow = "on: [push]\njobs:\n  excluded:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@" + testActionSHA +
	"\n      - run: go test ./...\n      - uses: actions/upload-artifact@" + testActionSHA +
	"\n  late:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@" + testActionSHA + "\n      - run: go test ./...\n"

func TestReconcileDoesNotReadAgainForSettledExclusions(t *testing.T) {
	f := newPushFixture(t, nil)
	const runs = maxContentsReadsPerPass + 5
	for i := int64(1); i <= runs; i++ {
		f.addRun(i, fmt.Sprint("tree", i), mixedWorkflow)
		f.addJob(fmt.Sprint(i), i, "excluded", "host", f.now.Add(-time.Hour))
	}
	for pass, want := range []int{maxContentsReadsPerPass, runs - maxContentsReadsPerPass, 0} {
		if reads := f.pass(); reads != want {
			t.Fatalf("pass %d read %d files, want %d", pass, reads, want)
		}
	}
	if reason := f.worker("1").ValidationExclusionReason; reason != validationExclusionOpaqueAction {
		t.Fatalf("exclusion = %q", reason)
	}
	// A job that finishes after its run was classified needs the file again.
	f.addJob("late", runs, "late", "host", f.now.Add(-time.Second))
	if reads := f.pass(); reads != 1 || f.worker("late").ValidationKey == "" {
		t.Fatalf("read %d files, late job = %+v", reads, f.worker("late"))
	}
}

func TestReconcileRetriesExclusionsThatCanChange(t *testing.T) {
	f := newPushFixture(t, nil)
	f.addRun(1, "tree", mixedWorkflow)
	f.addJob("1", 1, "late", "new-host", f.now.Add(-time.Minute))
	f.pass()
	if reason := f.worker("1").ValidationExclusionReason; reason != validationExclusionMissingHostContext {
		t.Fatalf("exclusion = %q", reason)
	}
	f.addHost("new-host")
	f.pass()
	if worker := f.worker("1"); worker.ValidationKey == "" || worker.ValidationExclusionReason != "" {
		t.Fatalf("exclusion = %q", worker.ValidationExclusionReason)
	}
}

func TestReconcileRechecksExclusionOfEarlierAnalyzer(t *testing.T) {
	f := newPushFixture(t, nil)
	f.addRun(1, "tree", mixedWorkflow)
	f.addJob("1", 1, "late", "host", f.now.Add(-time.Minute))
	worker := f.worker("1")
	worker.ValidationExclusionAnalysisVersion, worker.ValidationExclusionReason = "ci-efficiency-v4", validationExclusionOpaqueAction
	if err := f.st.UpsertWorker(t.Context(), worker); err != nil {
		t.Fatal(err)
	}
	f.pass()
	if worker := f.worker("1"); worker.ValidationKey == "" || worker.ValidationExclusionReason != "" {
		t.Fatalf("exclusion of an earlier analyzer was reused: %q", worker.ValidationExclusionReason)
	}
}

func TestReconcileForgetsUnparsableWorkflowsOutsideLookback(t *testing.T) {
	f := newPushFixture(t, nil)
	f.addRun(1, "tree", "on: [push]\njobs: [\n")
	f.addJob("1", 1, "test", "host", f.now.Add(-time.Minute))
	_ = f.rec.Once(t.Context())
	if len(f.rec.unparsedWorkflows) != 1 {
		t.Fatalf("remembered %d workflows, want 1", len(f.rec.unparsedWorkflows))
	}
	f.now = f.now.Add(DefaultAnalyticsLookback + time.Hour)
	f.pass()
	if len(f.rec.unparsedWorkflows) != 0 {
		t.Fatalf("still remembered: %v", f.rec.unparsedWorkflows)
	}
}

func TestReconcileRemembersOnlyTheStartOfAParseError(t *testing.T) {
	f := newPushFixture(t, nil)
	// The parser quotes the unknown key, here in characters of two bytes.
	f.addRun(1, "tree", "? "+strings.Repeat("\u00e9", 5000)+"\n: x\non: [push]\njobs: {}\n")
	f.addJob("1", 1, "test", "host", f.now.Add(-time.Minute))
	_ = f.rec.Once(t.Context())
	if len(f.rec.unparsedWorkflows) != 1 {
		t.Fatalf("remembered %d workflows, want 1", len(f.rec.unparsedWorkflows))
	}
	for _, err := range f.rec.unparsedWorkflows {
		if text := err.Error(); len(text) > maxParseErrorBytes || len(text) < maxParseErrorBytes/2 || !utf8.ValidString(text) ||
			!strings.HasPrefix(text, "parse workflow for purpose: ") || !errors.Is(err, workflowparser.ErrUnclassifiable) {
			t.Errorf("remembered %d bytes: %v", len(text), err)
		}
	}
	if reason := f.worker("1").ValidationExclusionReason; reason != validationExclusionWorkflowParse {
		t.Errorf("exclusion = %q", reason)
	}
}

func TestReconcileReadsUnparsableWorkflowOnce(t *testing.T) {
	f := newPushFixture(t, nil)
	f.addRun(1, "tree", "on: [push]\njobs: [\n")
	f.addJob("1", 1, "test", "host", f.now.Add(-time.Minute))
	for pass := range 3 {
		if err := f.rec.Once(t.Context()); err == nil {
			t.Fatalf("pass %d hid the parse failure", pass)
		}
	}
	if reason := f.worker("1").ValidationExclusionReason; f.inner.reads != 1 || reason != validationExclusionWorkflowParse {
		t.Fatalf("reads = %d, exclusion = %q", f.inner.reads, reason)
	}
}
