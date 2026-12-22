package githubqueue

import (
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestReadDeduplicatesRunsAndFiltersQueuedJobs(t *testing.T) {
	responses := map[string]string{
		"/repos/acme/project/actions/runs?status=queued&per_page=5":      `{"total_count":1,"workflow_runs":[{"id":1,"html_url":"run-url"}]}`,
		"/repos/acme/project/actions/runs?status=in_progress&per_page=5": `{"total_count":1,"workflow_runs":[{"id":1}]}`,
		"/repos/acme/project/actions/runs/1/jobs?per_page=100":           `{"total_count":3,"jobs":[{"id":10,"name":"waiting job","status":"queued","labels":["runnerhub"],"created_at":"2026-12-01T00:00:00Z","html_url":"job-url"},{"id":11,"status":"in_progress"},{"id":12,"status":"pending"}]}`,
	}
	var calls []string
	report, err := Read("acme/project", []string{"queued", "in_progress"}, func(path string, out any) error {
		calls = append(calls, path)
		payload, ok := responses[path]
		if !ok {
			t.Fatalf("unexpected request %s", path)
		}
		return json.Unmarshal([]byte(payload), out)
	})
	if err != nil {
		t.Fatal(err)
	}
	if report.Repository != "acme/project" || report.Truncated || report.CheckedRuns != 1 || len(calls) != 3 {
		t.Fatalf("unexpected report %+v, calls %v", report, calls)
	}
	want := []QueuedJob{
		{ID: 10, RunID: 1, RunURL: "run-url", URL: "job-url", Name: "waiting job", Status: "queued", CreatedAt: "2026-12-01T00:00:00Z", Labels: []string{"runnerhub"}},
		{ID: 12, RunID: 1, RunURL: "run-url", Status: "pending"},
	}
	if !reflect.DeepEqual(report.Jobs, want) {
		t.Fatalf("jobs = %+v, want %+v", report.Jobs, want)
	}
}

func TestReadMarksRunListTruncated(t *testing.T) {
	report, err := Read("acme/project", []string{"queued"}, func(path string, out any) error {
		if strings.Contains(path, "/runs?") {
			return json.Unmarshal([]byte(`{"total_count":6,"workflow_runs":[{"id":1}]}`), out)
		}
		return json.Unmarshal([]byte(`{"total_count":1,"jobs":[{"id":10,"status":"queued"}]}`), out)
	})
	if err != nil || !report.Truncated {
		t.Fatalf("report=%+v error=%v, want truncated run list", report, err)
	}
}

func TestReadMarksJobListTruncated(t *testing.T) {
	report, err := Read("acme/project", []string{"queued"}, func(path string, out any) error {
		if strings.Contains(path, "/runs?") {
			return json.Unmarshal([]byte(`{"total_count":1,"workflow_runs":[{"id":1}]}`), out)
		}
		return json.Unmarshal([]byte(`{"total_count":101,"jobs":[{"id":10,"status":"queued"}]}`), out)
	})
	if err != nil || !report.Truncated {
		t.Fatalf("report=%+v error=%v, want truncated job list", report, err)
	}
}

func TestReadReturnsPartialEvidenceOnJobError(t *testing.T) {
	failure := errors.New("GitHub unavailable")
	report, err := Read("owner/repo", []string{"queued"}, func(path string, out any) error {
		if strings.Contains(path, "/jobs?") {
			return failure
		}
		return json.Unmarshal([]byte(`{"total_count":1,"workflow_runs":[{"id":42}]}`), out)
	})
	if !errors.Is(err, failure) || !strings.Contains(err.Error(), "run 42") || report.CheckedRuns != 1 || report.Jobs == nil {
		t.Fatalf("report=%+v error=%v", report, err)
	}
}

func TestReadRejectsInvalidRepository(t *testing.T) {
	for _, repository := range []string{"", "owner", "/repo", "owner/", "a/b/c"} {
		t.Run(repository, func(t *testing.T) {
			_, err := Read(repository, nil, func(string, any) error {
				t.Fatal("unexpected GitHub request")
				return nil
			})
			if err == nil {
				t.Fatal("expected invalid repository error")
			}
		})
	}
}

func TestAllowsActionsRead(t *testing.T) {
	for _, tc := range []struct {
		permission string
		want       bool
	}{{"read", true}, {"WRITE", true}, {"none", false}, {"", false}} {
		if got := AllowsActionsRead(tc.permission); got != tc.want {
			t.Errorf("AllowsActionsRead(%q)=%t, want %t", tc.permission, got, tc.want)
		}
	}
}
