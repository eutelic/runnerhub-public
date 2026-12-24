package cireconcile

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/store"
)

type actionBackend struct {
	fakeGitHub
	actionError error
	reads       *[]string
}

func (b actionBackend) GetRepositoryFile(_ context.Context, _ core.GitHubScope, path, ref string) (githubrunner.RepositoryFile, error) {
	*b.reads = append(*b.reads, path)
	if b.actionError != nil && !strings.HasPrefix(path, ".github/workflows/") {
		return githubrunner.RepositoryFile{}, b.actionError
	}
	file, ok := b.files[ref+":"+path]
	if !ok {
		return githubrunner.RepositoryFile{}, githubrunner.ErrNotFound
	}
	return file, nil
}

func TestClassifyPushRunReadsLocalCompositesFromRepository(t *testing.T) {
	const workflow = `on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@0123456789012345678901234567890123456789
      - uses: ./.github/actions/test
`
	const action = "runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n"
	head := strings.Repeat("a", 40)
	const path = ".github/workflows/ci.yml"
	files := func(extra map[string]string) map[string]githubrunner.RepositoryFile {
		out := map[string]githubrunner.RepositoryFile{head + ":" + path: {Content: []byte(workflow)}}
		for name, content := range extra {
			out[head+":"+name] = githubrunner.RepositoryFile{Content: []byte(content)}
		}
		return out
	}
	// action.yml is probed before action.yaml.
	resolved := files(map[string]string{".github/actions/test/action.yaml": action})

	for _, tc := range []struct {
		name    string
		event   string
		files   map[string]githubrunner.RepositoryFile
		failure error
		purpose workflowparser.WorkflowPurpose
		reads   int
		retry   bool
	}{
		{name: "push", event: "push", files: resolved, purpose: workflowparser.PurposeValidation, reads: 3},
		{name: "missing metadata", event: "push", files: files(nil), purpose: workflowparser.PurposeUnknown, reads: 3},
		{name: "pull request checks out another commit", event: "pull_request", files: resolved, purpose: workflowparser.PurposeUnknown, reads: 1},
		{name: "oversized", event: "push", files: files(map[string]string{".github/actions/test/action.yml": action + strings.Repeat("\n", 64<<10)}),
			purpose: workflowparser.PurposeUnknown, reads: 2},
		{name: "symlink", event: "push", files: resolved, failure: errors.New("github returned incomplete repository file metadata"),
			purpose: workflowparser.PurposeUnknown, reads: 2},
		{name: "timeout", event: "push", files: resolved, failure: context.DeadlineExceeded, reads: 2, retry: true},
		{name: "access denied", event: "push", files: resolved, failure: errWorkflowReadDenied, reads: 2, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads []string
			r := &Reconciler{GitHub: actionBackend{fakeGitHub: fakeGitHub{files: tc.files}, actionError: tc.failure, reads: &reads}}
			run := store.CIWorkflowRun{Repository: "eutelic/runnerhub", Path: path, Event: tc.event, HeadSHA: head}
			got, err := r.classifyWorkflowRun(context.Background(), run, map[string]githubrunner.RepositoryFile{}, nil)
			if (err != nil) != tc.retry || got.Purpose != tc.purpose || len(reads) != tc.reads {
				t.Fatalf("classification = %+v, reads = %v, err = %v", got, reads, err)
			}
		})
	}
}

func TestClassifyBoundsRemoteActionReads(t *testing.T) {
	var workflow strings.Builder
	workflow.WriteString("on: [push]\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@0123456789012345678901234567890123456789\n")
	head := strings.Repeat("a", 40)
	files := map[string]githubrunner.RepositoryFile{}
	for i := range maxRemoteActionReads + 1 {
		fmt.Fprintf(&workflow, "      - uses: ./a%d\n", i)
		files[fmt.Sprintf("%s:a%d/action.yml", head, i)] = githubrunner.RepositoryFile{
			Content: []byte("runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n")}
	}
	files[head+":.github/workflows/ci.yml"] = githubrunner.RepositoryFile{Content: []byte(workflow.String())}
	var reads []string
	r := &Reconciler{GitHub: actionBackend{fakeGitHub: fakeGitHub{files: files}, reads: &reads}}
	run := store.CIWorkflowRun{Repository: "eutelic/runnerhub", Path: ".github/workflows/ci.yml", Event: "push", HeadSHA: head}
	got, err := r.classifyWorkflowRun(context.Background(), run, map[string]githubrunner.RepositoryFile{}, nil)
	if err != nil || got.Purpose != workflowparser.PurposeUnknown || len(reads) != maxRemoteActionReads+1 {
		t.Fatalf("classification = %+v, reads = %d, err = %v", got, len(reads), err)
	}
}

type staticToken struct{}

func (staticToken) Token(context.Context, core.GitHubScope) (string, error) { return "token", nil }

// Uses the real backend so the classification follows GitHub's actual error
// shapes, not hand-written messages.
func TestClassifyRetriesOnlyTransientActionReads(t *testing.T) {
	const workflow = `on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@0123456789012345678901234567890123456789
      - uses: ./act
`
	file := func(content string) string {
		return `{"type":"file","sha":"blob","encoding":"base64","content":"` + base64.StdEncoding.EncodeToString([]byte(content)) + `"}`
	}
	for _, tc := range []struct {
		name   string
		status int
		body   string
		retry  bool
	}{
		// GitHub lists a directory as a JSON array.
		{name: "directory", status: 200, body: `[{"type":"file","name":"x"}]`},
		{name: "symlink", status: 200, body: `{"type":"symlink","sha":"blob"}`},
		{name: "empty", status: 200, body: `{"type":"file","sha":"blob","encoding":"base64","content":""}`},
		{name: "not inline base64", status: 200, body: `{"type":"file","sha":"blob","encoding":"none","content":""}`},
		{name: "bad base64", status: 200, body: `{"type":"file","sha":"blob","encoding":"base64","content":"!!"}`},
		{name: "path too large", status: 403, body: `{"message":"This API returns blobs up to 100 MB in size.","errors":[{"code":"too_large"}]}`},
		{name: "unprocessable", status: 422, body: `{"message":"invalid path"}`},
		{name: "server error", status: 502, body: `bad gateway`, retry: true},
		{name: "truncated response", status: 200, body: `{"type":"fi`, retry: true},
		{name: "bad credentials", status: 401, body: `{"message":"Bad credentials"}`, retry: true},
		{name: "access denied", status: 403, body: `{"message":"Resource not accessible by integration"}`, retry: true},
		{name: "rate limited", status: 429, body: `{"message":"API rate limit exceeded"}`, retry: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/.github/workflows/ci.yml") {
					_, _ = io.WriteString(w, file(workflow))
					return
				}
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			backend, err := githubrunner.NewHTTPBackendWithBaseURL(server.Client(), staticToken{}, server.URL)
			if err != nil {
				t.Fatal(err)
			}
			r := &Reconciler{GitHub: newRateLimitGate(backend)}
			got, err := r.classifyWorkflowRun(context.Background(), pushRun(), map[string]githubrunner.RepositoryFile{}, nil)
			want := workflowparser.PurposeUnknown
			if tc.retry {
				want = ""
			}
			if (err != nil) != tc.retry || got.Purpose != want {
				t.Fatalf("classification = %+v, err = %v", got, err)
			}
		})
	}
	t.Run("network", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/.github/workflows/ci.yml") {
				_, _ = io.WriteString(w, file(workflow))
				return
			}
			panic(http.ErrAbortHandler)
		}))
		defer server.Close()
		backend, err := githubrunner.NewHTTPBackendWithBaseURL(server.Client(), staticToken{}, server.URL)
		if err != nil {
			t.Fatal(err)
		}
		r := &Reconciler{GitHub: backend}
		got, err := r.classifyWorkflowRun(context.Background(), pushRun(), map[string]githubrunner.RepositoryFile{}, nil)
		if err == nil {
			t.Fatalf("classification = %+v", got)
		}
	})
}

func pushRun() store.CIWorkflowRun {
	return store.CIWorkflowRun{Repository: "eutelic/runnerhub", Path: ".github/workflows/ci.yml", Event: "push", HeadSHA: strings.Repeat("a", 40)}
}
