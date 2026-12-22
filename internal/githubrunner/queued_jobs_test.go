package githubrunner

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

type staticToken string

func (s staticToken) Token(context.Context, core.GitHubScope) (string, error) { return string(s), nil }

var queueScope = core.GitHubScope{Kind: core.ScopeRepository, Owner: "o", Repository: "r"}

func queueBackend(t *testing.T, h http.HandlerFunc) *HTTPBackend {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	b, err := NewHTTPBackendWithBaseURL(srv.Client(), staticToken("t"), srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestListQueuedWorkflowJobsReadsActiveRunsByAttempt(t *testing.T) {
	b := queueBackend(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/repos/o/r/actions/runs" && r.URL.Query().Get("status") == "queued":
			// Run 9 is too new to contain a stuck job and must not be fetched.
			fmt.Fprint(w, `{"workflow_runs":[{"id":9,"run_attempt":1,"created_at":"2026-12-20T23:00:00Z"}]}`)
		case r.URL.Path == "/repos/o/r/actions/runs" && r.URL.Query().Get("status") == "in_progress":
			fmt.Fprint(w, `{"workflow_runs":[{"id":7,"run_attempt":2,"created_at":"2026-12-20T21:57:35Z"}]}`)
		case r.URL.Path == "/repos/o/r/actions/runs/7/attempts/2/jobs":
			fmt.Fprint(w, `{"total_count":2,"jobs":[
				{"id":1,"name":"plan","status":"in_progress"},
				{"id":2,"name":"build","status":"queued","created_at":"2026-12-20T21:57:59Z"}]}`)
		default:
			t.Errorf("unexpected request %s", r.URL)
			http.NotFound(w, r)
		}
	})
	jobs, _, err := b.ListQueuedWorkflowJobs(context.Background(), queueScope, time.Date(2026, 12, 20, 22, 30, 0, 0, time.UTC), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 1 || jobs[0].ID != 2 || jobs[0].RunID != 7 || jobs[0].RunAttempt != 2 {
		t.Fatalf("want queued job 2 of run 7 attempt 2, got %+v", jobs)
	}
	if want := time.Date(2026, 12, 20, 21, 57, 59, 0, time.UTC); !jobs[0].CreatedAt.Equal(want) {
		t.Fatalf("CreatedAt = %s, want the job's own %s", jobs[0].CreatedAt, want)
	}
}

func TestListQueuedWorkflowJobsRotatesThroughRuns(t *testing.T) {
	const total = 25
	b := queueBackend(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/actions/runs" {
			var runs []string
			if r.URL.Query().Get("status") == "queued" {
				for i := 1; i <= total; i++ {
					runs = append(runs, fmt.Sprintf(`{"id":%d,"run_attempt":1,"created_at":"2026-12-20T00:00:00Z"}`, i))
				}
			}
			fmt.Fprintf(w, `{"workflow_runs":[%s]}`, strings.Join(runs, ","))
			return
		}
		fmt.Fprint(w, `{"total_count":1,"jobs":[{"id":1,"status":"queued"}]}`)
	})
	seen, offset := map[int64]bool{}, 0
	for range 3 {
		jobs, next, err := b.ListQueuedWorkflowJobs(context.Background(), queueScope, time.Now(), offset)
		if err != nil {
			t.Fatal(err)
		}
		if len(jobs) != maxQueuedRunsPerScan {
			t.Fatalf("scan read %d runs, want %d", len(jobs), maxQueuedRunsPerScan)
		}
		for _, j := range jobs {
			seen[j.RunID] = true
		}
		offset = next
	}
	if len(seen) != total {
		t.Fatalf("three scans covered %d of %d runs", len(seen), total)
	}
}
