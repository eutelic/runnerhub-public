package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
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
	cell.observe(nil, now.Add(time.Minute)) // An empty poll cannot confirm the count.
	want(70*time.Second, `{"poolId":"p","state":"ready","detail":"","jobs":{"available":2,"ageSeconds":70}}`)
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

func TestRefreshJobStatisticsRejectsMissingAndUnrelatedCounts(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		s := &scaler{scaleSetID: 9, hasAssignedStats: true, lastAssignedJobs: 1, logger: slog.Default(), jobStats: &jobStatsCell{}}
		s.readScaleSet = func(ctx context.Context, id int) (*scaleset.RunnerScaleSet, error) {
			calls++
			if id != 9 {
				t.Fatalf("read scale set %d", id)
			}
			switch calls {
			case 1:
				<-ctx.Done()
				return nil, ctx.Err()
			case 2:
				return &scaleset.RunnerScaleSet{ID: 9}, nil
			case 3:
				return &scaleset.RunnerScaleSet{ID: 10, Statistics: &scaleset.RunnerScaleSetStatistic{}}, nil
			default:
				return &scaleset.RunnerScaleSet{ID: 9, Statistics: &scaleset.RunnerScaleSetStatistic{
					TotalAvailableJobs: 4, TotalAssignedJobs: 2, TotalRunningJobs: 1, TotalRegisteredRunners: 5,
				}}, nil
			}
		}
		for attempt := 1; attempt <= 3; attempt++ {
			start := time.Now()
			s.refreshJobStatistics(t.Context())
			s.refreshJobStatistics(t.Context())
			if calls != attempt || !s.hasAssignedStats || s.lastAssignedJobs != 1 || s.jobStats.latest.Load() != nil || time.Since(start) > 10*time.Second {
				t.Fatalf("attempt %d: calls=%d assigned=%d stats=%v elapsed=%v", attempt, calls, s.lastAssignedJobs, s.jobStats.latest.Load(), time.Since(start))
			}
			time.Sleep(jobStatisticsRetry)
		}
		s.refreshJobStatistics(t.Context())
		if stats := s.jobStats.latest.Load(); stats == nil || stats.available != 4 || s.lastAssignedJobs != 2 {
			t.Fatalf("assigned=%d stats=%v", s.lastAssignedJobs, stats)
		}
	})
}

// The control plane forgets counts after 3 minutes, which restarts a host's
// idle time. One failed lookup, fast or slow, must not get there.
func TestOneFailedLookupKeepsJobStatisticsUsable(t *testing.T) {
	for name, failure := range map[string]time.Duration{"refused": 0, "timed out": time.Minute} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				calls := 0
				s := &scaler{scaleSetID: 9, logger: slog.Default(), jobStats: &jobStatsCell{}}
				s.readScaleSet = func(ctx context.Context, _ int) (*scaleset.RunnerScaleSet, error) {
					if calls++; calls%2 == 0 {
						select {
						case <-ctx.Done():
							return nil, ctx.Err()
						case <-time.After(failure):
							return nil, errors.New("refused")
						}
					}
					return &scaleset.RunnerScaleSet{ID: 9, Statistics: &scaleset.RunnerScaleSetStatistic{}}, nil
				}
				s.refreshJobStatistics(t.Context())
				var oldest time.Duration
				for range 60 {
					time.Sleep(50 * time.Second)
					oldest = max(oldest, time.Since(s.jobStats.latest.Load().observedAt))
					s.refreshJobStatistics(t.Context())
				}
				if calls < 10 || oldest >= 3*time.Minute {
					t.Fatalf("%d lookups, oldest count %v", calls, oldest)
				}
			})
		})
	}
}

func TestJobCountLookupReportsRateLimitOnlyWhenThrottled(t *testing.T) {
	for _, kind := range []string{"slow reply", "429", "429 without a wait time", "403", "cooldown"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs strings.Builder
				s := &scaler{logger: slog.New(slog.NewTextHandler(&logs, nil))}
				tracker := &githubRateLimitTracker{}
				client := newGitHubRetryClient(tracker)
				if kind == "cooldown" {
					tracker.sharedUntil = time.Now().Add(time.Minute)
				}
				client.HTTPClient.Transport = demandTransport(func(r *http.Request) (*http.Response, error) {
					if kind == "slow reply" || r.Context().Err() != nil {
						<-r.Context().Done()
						return nil, r.Context().Err()
					}
					code := http.StatusTooManyRequests
					if kind == "403" {
						code = http.StatusForbidden
					}
					header := http.Header{"Retry-After": {"60"}}
					if kind == "429 without a wait time" {
						header = http.Header{}
					}
					return &http.Response{StatusCode: code, Header: header, Body: http.NoBody}, nil
				})
				s.readScaleSet = func(ctx context.Context, _ int) (*scaleset.RunnerScaleSet, error) {
					req, _ := http.NewRequestWithContext(ctx, http.MethodGet, "https://example.test/stats", nil)
					resp, err := client.StandardClient().Do(req)
					if resp != nil {
						resp.Body.Close()
					}
					return nil, err
				}
				s.refreshJobStatistics(t.Context())
				want := "rate limited"
				if kind == "slow reply" {
					want = "request deadline exceeded"
				}
				if !strings.Contains(logs.String(), want) {
					t.Fatalf("want %q in %s", want, logs.String())
				}
			})
		})
	}
}
