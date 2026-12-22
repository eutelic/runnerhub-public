package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/actions/scaleset"
)

func TestScaleAdmissionDoesNotDeleteRunnerAfterLostResponse(t *testing.T) {
	for _, tc := range []struct {
		name      string
		tryStatus int
	}{
		{"replay confirms committed admission", http.StatusAccepted},
		{"replay rejects after uncertain response", http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const pool = "publisher"
			const runnerID = 123
			type admissionRequest struct {
				RunnerName     string `json:"runnerName"`
				GitHubRunnerID int64  `json:"githubRunnerId"`
				JITConfig      string `json:"jitConfig"`
			}
			var first atomic.Pointer[admissionRequest]
			var creates atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/workers":
					if admitted := first.Load(); admitted != nil {
						if tc.tryStatus == http.StatusAccepted {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						_ = json.NewEncoder(w).Encode([]workerResponse{{ID: "other-worker", PoolID: pool,
							RunnerName: admitted.RunnerName, GitHubRunnerID: runnerID + 1, State: "busy"}})
						return
					}
					_ = json.NewEncoder(w).Encode([]workerResponse{})
				case "/api/v1/pools/" + pool + "/scale-admission":
					_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true})
				case "/api/v1/pools/" + pool + "/health":
					_ = json.NewEncoder(w).Encode(poolHealthResponse{Healthy: true})
				case "/api/v1/pools/" + pool + "/scale-workers":
					var request admissionRequest
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Errorf("decode admission: %v", err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if creates.Add(1) == 1 {
						first.Store(&request)
						w.WriteHeader(http.StatusBadGateway) // The response is lost after dispatch.
						return
					}
					if request != *first.Load() {
						t.Error("admission replay changed the original runner identity or JIT configuration")
					}
					w.WriteHeader(tc.tryStatus)
					if tc.tryStatus == http.StatusAccepted {
						_ = json.NewEncoder(w).Encode(workerResponse{ID: "worker-1", PoolID: pool,
							RunnerName: request.RunnerName, GitHubRunnerID: request.GitHubRunnerID, State: "provisioning"})
					}
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			github := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{
				Runner: &scaleset.RunnerReference{ID: runnerID}, EncodedJITConfig: "jit",
			}}
			s := &scaler{max: 1, github: github, logger: slog.Default(), hub: runnerHubClient{
				base: server.URL, poolID: pool, http: server.Client(),
			}}
			count, err := s.HandleDesiredRunnerCount(context.Background(), 1)
			if tc.tryStatus == http.StatusAccepted {
				if err != nil || count != 1 {
					t.Errorf("confirmed admission count=%d err=%v, want one worker", count, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "admission unconfirmed") || count != 0 {
				t.Errorf("unconfirmed admission count=%d err=%v, want no counted worker and an explicit error", count, err)
			}
			if github.generateCalls != 1 || len(github.removeCalls) != 0 || creates.Load() != 2 {
				t.Fatalf("JIT registrations=%d removals=%v submissions=%d, want one registration, no removal and an exact replay",
					github.generateCalls, github.removeCalls, creates.Load())
			}
		})
	}
}

func TestFairAdmissionReportsBeforeJITAndClearsWithdrawnDemand(t *testing.T) {
	reports := make(chan int, 8)
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			_ = json.NewEncoder(w).Encode([]workerResponse{})
		case "/api/v1/pools/p/health":
			_ = json.NewEncoder(w).Encode(poolHealthResponse{AdmissionFairness: true})
		case "/api/v1/pools/p/scale-admission":
			var in struct {
				Target int `json:"target"`
			}
			if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&in) != nil {
				t.Error("expected a POST with admission demand")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			reports <- in.Target
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Enabled: true, Verified: true, Reasons: []string{"waiting for older pool"}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer hub.Close()

	gh := &fakeScaleSetRunnerClient{}
	sc := &scaler{
		max: 5, min: 1, github: gh, logger: slog.Default(),
		hub: runnerHubClient{base: hub.URL, poolID: "p", http: hub.Client()},
	}
	ctx := context.Background()
	demand := &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2}}
	for _, message := range []*scaleset.RunnerScaleSetMessage{demand, nil, {}} {
		if err := sc.Scale(ctx, message); err != nil {
			t.Fatal(err)
		}
	}
	var targets []int
	for len(reports) > 0 {
		targets = append(targets, <-reports)
	}
	if gh.generateCalls != 0 || !slices.Equal(targets, []int{2, 2, 0}) {
		t.Fatalf("JIT calls=%d reported targets=%v", gh.generateCalls, targets)
	}
}

func TestAssignmentVerificationIsRequiredBeforeJIT(t *testing.T) {
	for _, warm := range []bool{false, true} {
		for _, status := range []int{http.StatusForbidden, http.StatusOK} {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v1/pools/p/scale-admission" {
					t.Errorf("unexpected request %s", r.URL.Path)
				}
				var req struct{ Warm bool }
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Warm != warm {
					t.Errorf("request=%+v,err=%v", req, err)
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte(`{"healthy":true,"enabled":false}`))
			}))
			gh := &fakeScaleSetRunnerClient{}
			s := &scaler{github: gh, hub: runnerHubClient{base: server.URL, poolID: "p", http: server.Client()}, logger: slog.Default()}
			target := 1
			capacityLimit := 5
			if warm {
				target = 0
			}
			_, err := s.provisionRunners(t.Context(), t.Context(), poolHealthResponse{Healthy: true, WarmAllowed: &warm, WarmSlots: 1, CapacityLimit: &capacityLimit, MaxIdleAgeSeconds: 90}, target, 1)
			server.Close()
			if err == nil || gh.generateCalls != 0 {
				t.Fatalf("warm=%t status=%d err=%v JIT=%d", warm, status, err, gh.generateCalls)
			}
		}
	}
}
