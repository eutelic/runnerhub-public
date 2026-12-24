package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

func TestJobStatisticsReport(t *testing.T) {
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	cell := &jobStatsCell{}
	l := managedListener{ready: true, jobStats: cell}
	want := func(after time.Duration, want string) {
		t.Helper()
		got, err := json.Marshal(l.report("p", now.Add(after)))
		if err != nil || string(got) != want {
			t.Fatalf("report %s %v, want %s", got, err, want)
		}
	}
	const none = `{"poolId":"p","state":"ready","detail":""}`
	want(0, none)
	cell.observe(nil, now) // Nothing is known yet, so nothing is confirmed.
	want(0, none)
	cell.observe(&scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAvailableJobs: 2, TotalAssignedJobs: 5}}, now)
	want(40*time.Second, `{"poolId":"p","state":"ready","detail":"","jobs":{"available":2,"ageSeconds":40}}`)
	cell.observe(nil, now.Add(time.Minute)) // An empty poll confirms the count.
	want(70*time.Second, `{"poolId":"p","state":"ready","detail":"","jobs":{"available":2,"ageSeconds":10}}`)
	l.ready = false
	want(0, `{"poolId":"p","state":"starting","detail":""}`)
	l.ready = true
	cell.observe(&scaleset.RunnerScaleSetMessage{}, now)
	want(0, none)
	l.jobStats = nil
	want(0, none)
}

func TestScaleObservesStatistics(t *testing.T) {
	cell := &jobStatsCell{}
	// The jobs of a message that is delivered again still count.
	s := &scaler{jobStats: cell, allowedRepositories: map[string]bool{"acme/app": true}}
	_ = s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAvailableJobs: 3},
		JobAvailableMessages: []*scaleset.JobAvailable{{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 1, OwnerName: "other", RepositoryName: "app"}}}})
	if got := cell.latest.Load(); got == nil || got.available != 3 {
		t.Fatalf("statistics %+v", got)
	}
}

func TestStatusReportFallsBackForOlderControlPlane(t *testing.T) {
	var bodies []string
	status := http.StatusBadRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(body))
		if strings.Contains(string(body), "jobs") {
			http.Error(w, `json: unknown field "jobs"`, status)
		}
	}))
	defer srv.Close()
	client := runnerHubClient{base: srv.URL, http: srv.Client()}
	report := scaleSetStatusReport{PoolID: "p", State: "ready", Jobs: &jobStatusReport{Available: 1}}
	if err := client.reportStatus(t.Context(), report); err != nil {
		t.Fatal(err)
	}
	if want := []string{`{"poolId":"p","state":"ready","detail":"","jobs":{"available":1,"ageSeconds":0}}`, `{"poolId":"p","state":"ready","detail":""}`}; !slices.Equal(bodies, want) {
		t.Fatalf("sent %q", bodies)
	}
	bodies, status = nil, http.StatusConflict
	if err := client.reportStatus(t.Context(), report); err == nil || len(bodies) != 1 {
		t.Fatalf("sent %q, error %v", bodies, err)
	}
}
