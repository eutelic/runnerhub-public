package cireconcile

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

type quotaBackend struct {
	fakeGitHub
	quota  githubrunner.RateLimit
	known  bool
	err    error
	reads  int
	shared map[string]string
}

func (b *quotaBackend) RateLimit(core.GitHubScope) (githubrunner.RateLimit, bool) {
	return b.quota, b.known
}

func (b *quotaBackend) GetRepositoryFile(ctx context.Context, scope core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	b.reads++
	if b.err != nil {
		return githubrunner.RepositoryFile{}, b.err
	}
	return b.fakeGitHub.GetRepositoryFile(ctx, scope, path, ref)
}

func (b *quotaBackend) GetSharedRepositoryFile(_ context.Context, _, target core.GitHubScope, path, _ string) (githubrunner.RepositoryFile, error) {
	b.reads++
	source, ok := b.shared[target.Owner+"/"+target.Repository+":"+path]
	if !ok {
		return githubrunner.RepositoryFile{}, githubrunner.ErrNotFound
	}
	return githubrunner.RepositoryFile{Content: []byte(source)}, b.err
}

var gateScope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}

func TestGateKeepsQuotaReserve(t *testing.T) {
	inner := &quotaBackend{known: true, quota: githubrunner.RateLimit{Limit: 5000, Remaining: 1001, ResetAt: time.Now().Add(time.Hour)}}
	gate := newRateLimitGate(inner)
	if _, err := gate.GetRepositoryFile(t.Context(), gateScope, "a", "sha"); err != nil {
		t.Fatal(err)
	}
	inner.quota.Remaining = 1000
	for _, read := range []func() error{
		func() error { _, err := gate.GetRepositoryFile(t.Context(), gateScope, "b", "sha"); return err },
		func() error {
			_, err := gate.GetSharedRepositoryFile(t.Context(), gateScope, gateScope, "b", "sha")
			return err
		},
		func() error { _, err := gate.GetPullRequest(t.Context(), gateScope, 1); return err },
	} {
		if err := read(); !errors.Is(err, errGitHubDeferred) {
			t.Fatalf("read inside the reserve: %v", err)
		}
	}
	limits := gate.rateLimitErrors()
	if inner.reads != 1 || len(limits) != 1 || !retryGitHubAPIError(limits[0]) || errors.Unwrap(limits[0]) == nil || !gate.limitedRepository("acme/app") {
		t.Fatalf("reads = %d, limits = %v", inner.reads, limits)
	}
}

func TestGateLimitsFileReadsPerPassAndAccount(t *testing.T) {
	inner := &quotaBackend{shared: map[string]string{}}
	gate := newRateLimitGate(inner)
	for i := range maxContentsReadsPerPass {
		if _, err := gate.GetRepositoryFile(t.Context(), gateScope, fmt.Sprint(i), "sha"); err != nil {
			t.Fatal(err)
		}
	}
	_, err := gate.GetRepositoryFile(t.Context(), gateScope, "more", "sha")
	_, sharedErr := gate.GetSharedRepositoryFile(t.Context(), gateScope, core.GitHubScope{Owner: "tools", Repository: "ci"}, "more", "sha")
	if !errors.Is(err, errContentsReadLimit) || !errors.Is(sharedErr, errContentsReadLimit) || inner.reads != maxContentsReadsPerPass {
		t.Fatalf("reads = %d, err = %v, shared err = %v", inner.reads, err, sharedErr)
	}
	if !transientActionRead(err) {
		t.Fatal("the pass limit must not be stored as a classification")
	}
	other := core.GitHubScope{Kind: core.ScopeRepository, Owner: "other", Repository: "app"}
	if _, err := gate.GetRepositoryFile(t.Context(), other, "a", "sha"); err != nil {
		t.Fatalf("another account was limited: %v", err)
	}
	if maxContentsReadsPerPass <= maxRemoteActionReads+1 {
		t.Fatal("one classification must fit into a pass")
	}
}

func TestGateRemembersMissingFiles(t *testing.T) {
	inner := &quotaBackend{err: githubrunner.ErrNotFound}
	missing, now := map[string]time.Time{}, time.Now()
	read := func(at time.Time, path string) {
		t.Helper()
		gate := newRateLimitGate(inner)
		gate.missing, gate.now = missing, at
		if _, err := gate.GetRepositoryFile(t.Context(), gateScope, path, "sha"); !errors.Is(err, githubrunner.ErrNotFound) {
			t.Fatal(err)
		}
	}
	read(now, "a")
	read(now.Add(missingFileTTL-time.Second), "a")
	if inner.reads != 1 {
		t.Fatalf("reads = %d, want one for a remembered 404", inner.reads)
	}
	read(now.Add(missingFileTTL), "a")
	if inner.reads != 2 {
		t.Fatalf("reads = %d, want a new read after the TTL", inner.reads)
	}
	for i := range maxMissingFiles + 10 {
		read(now.Add(missingFileTTL), fmt.Sprint(i))
	}
	if len(missing) != maxMissingFiles {
		t.Fatalf("remembered %d files", len(missing))
	}
	read(now.Add(3*missingFileTTL), "new")
	if len(missing) != 1 {
		t.Fatalf("expired entries kept: %d", len(missing))
	}
}

type failingToken struct{ requests int }

func (f *failingToken) Token(context.Context, core.GitHubScope) (string, error) {
	f.requests++
	return "", errors.New("installation lookup returned 404")
}

func TestGateAsksOncePerPassForAMissingToken(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	tokens := &failingToken{}
	backend, err := githubrunner.NewHTTPBackendWithBaseURL(server.Client(), tokens, server.URL)
	if err != nil {
		t.Fatal(err)
	}
	gate := newRateLimitGate(backend)
	_, first := gate.GetRepositoryFile(t.Context(), gateScope, "a", "sha")
	_, second := gate.GetRepositoryFile(t.Context(), gateScope, "b", "sha")
	if !transientActionRead(first) || errors.Is(first, errGitHubDeferred) || !errors.Is(second, errGitHubDeferred) || tokens.requests != 1 || len(gate.missing) != 0 {
		t.Fatalf("first = %v, second = %v, requests = %d", first, second, tokens.requests)
	}
}

// A backlog larger than one pass is analyzed over several passes, and the wait
// is not reported as a failure.
func TestReconcileSpreadsBacklogOverPasses(t *testing.T) {
	ctx := context.Background()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Now().UTC()
	const runs = maxContentsReadsPerPass + 5
	for i := 1; i <= runs; i++ {
		if err := st.UpsertCIWorkflowRun(ctx, store.CIWorkflowRun{Repository: "acme/app", RunID: int64(i), Attempt: 1,
			HeadSHA: fmt.Sprintf("%040x", i), HeadTreeSHA: "tree", Event: "push", Path: ".github/workflows/ci.yml", CreatedAt: now.Add(-time.Hour)}); err != nil {
			t.Fatal(err)
		}
		if err := st.UpsertWorker(ctx, core.Worker{ID: fmt.Sprint(i), Repository: "acme/app", WorkflowRunID: int64(i), WorkflowRunAttempt: 1,
			StartedAt: now.Add(-time.Hour), CompletedAt: now.Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
	}
	inner := &quotaBackend{}
	r := &Reconciler{Store: st, GitHub: inner, Status: NewStatus(0), Now: func() time.Time { return now }}
	for pass, want := range []int{maxContentsReadsPerPass, runs, runs} {
		if err := r.Once(ctx); err != nil || r.Status.Snapshot().LastError != "" {
			t.Fatalf("pass %d: %v", pass, err)
		}
		stored, err := st.ListCIWorkflowRuns(ctx, "acme/app", now.Add(-24*time.Hour), now)
		if err != nil {
			t.Fatal(err)
		}
		classified := 0
		for _, run := range stored {
			if run.Classification != nil {
				classified++
			}
		}
		if classified != want || inner.reads != want {
			t.Fatalf("pass %d: classified %d, read %d files, want %d", pass, classified, inner.reads, want)
		}
	}
}

func TestClassifyPullRequestActions(t *testing.T) {
	const sha = "0123456789012345678901234567890123456789"
	const action = "runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n"
	head := strings.Repeat("a", 40)
	const headCheckout = "      - uses: actions/checkout@" + sha + "\n        with:\n          ref: ${{ github.event.pull_request.head.sha }}\n"
	for _, tc := range []struct {
		name, steps string
		err         error
		want        workflowparser.WorkflowPurpose
	}{
		{name: "local at the head commit", steps: headCheckout + "      - uses: ./act\n", want: workflowparser.PurposeValidation},
		{name: "local at the merge commit", steps: "      - uses: actions/checkout@" + sha + "\n      - uses: ./act\n", want: workflowparser.PurposeUnknown},
		{name: "remote", steps: "      - uses: tools/ci/test@" + sha + "\n", want: workflowparser.PurposeValidation},
		{name: "remote not visible", steps: "      - uses: tools/private@" + sha + "\n", want: workflowparser.PurposeUnknown},
		{name: "remote read fails for now", steps: "      - uses: tools/ci/test@" + sha + "\n", err: context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inner := &quotaBackend{err: tc.err, shared: map[string]string{"tools/ci:test/action.yml": action},
				fakeGitHub: fakeGitHub{files: map[string]githubrunner.RepositoryFile{head + ":act/action.yml": {Content: []byte(action)}}}}
			r := &Reconciler{GitHub: newRateLimitGate(inner)}
			run := store.CIWorkflowRun{Repository: "acme/app", Path: ".github/workflows/ci.yml", Event: "pull_request", HeadSHA: head}
			source := "on: [pull_request]\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n" + tc.steps
			got, err := r.classifyWithRepository(t.Context(), run, []byte(source), map[string]githubrunner.RepositoryFile{}, nil)
			if got.Purpose != tc.want || (err != nil) != (tc.err != nil) {
				t.Fatalf("classification = %+v, err = %v", got, err)
			}
		})
	}
}
