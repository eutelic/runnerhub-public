package main

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// changedPoolSession delivers one message and, like GitHub, delivers it again
// until it is acknowledged.
type changedPoolSession struct {
	listener.Client
	delivered int
	acked     []int
}

func (s *changedPoolSession) Session() scaleset.RunnerScaleSetSession {
	return scaleset.RunnerScaleSetSession{SessionID: [16]byte{1}, Statistics: &scaleset.RunnerScaleSetStatistic{}}
}

func (s *changedPoolSession) GetMessage(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
	if len(s.acked) > 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	s.delivered++
	return &scaleset.RunnerScaleSetMessage{MessageID: 7, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}, nil
}

func (s *changedPoolSession) DeleteMessage(_ context.Context, id int) error {
	s.acked = append(s.acked, id)
	return nil
}

// The control plane answers 409 when the pool was disabled or restricted during
// the request (TestScaleWorkerRefusedWhenPoolChangesMeanwhile in internal/api).
// The listener must acknowledge the message, remove the unused runner, and start
// one for the waiting job when the pool allows it again. With 403 it would stop
// and GitHub would deliver the same message again.
func TestPoolChangeRefusalIsAcknowledged(t *testing.T) {
	for _, tc := range []struct {
		status int
		acked  bool
	}{{http.StatusConflict, true}, {http.StatusForbidden, false}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const pool = "/api/v1/pools/p/"
				creates := 0
				var worker *workerResponse
				hub := demandTransport(func(r *http.Request) (*http.Response, error) {
					w := httptest.NewRecorder()
					switch r.URL.Path {
					case "/api/v1/workers":
						workers := []workerResponse{}
						if worker != nil {
							workers = append(workers, *worker)
						}
						_ = json.NewEncoder(w).Encode(workers)
					case pool + "health":
						_ = json.NewEncoder(w).Encode(poolHealthResponse{Healthy: true})
					case pool + "scale-admission":
						_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true})
					case pool + "scale-workers":
						if creates++; creates == 1 {
							w.WriteHeader(tc.status)
							_, _ = w.WriteString(`{"detail":"pool changed or was disabled during the request"}`)
							break
						}
						var created workerResponse
						if err := json.NewDecoder(r.Body).Decode(&created); err != nil {
							t.Error(err)
						}
						created.ID, created.PoolID, created.State = "worker-1", "p", "provisioning"
						worker = &created
						_ = json.NewEncoder(w).Encode(created)
					default:
						t.Errorf("unexpected request %s", r.URL.Path)
						w.WriteHeader(http.StatusNotFound)
					}
					return w.Result(), nil
				})
				gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 123}, EncodedJITConfig: "jit"}}
				session := &changedPoolSession{}
				s := &scaler{max: 1, github: gh, logger: slog.Default(), hub: runnerHubClient{base: "http://hub.test", poolID: "p", http: &http.Client{Transport: hub}}}
				l, err := listener.New(&demandPoller{Client: session, scaler: s}, listener.Config{ScaleSetID: 1, MaxRunners: 1})
				if err != nil {
					t.Fatal(err)
				}
				ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
				defer cancel()
				err = l.Run(ctx, s)
				if stopped := ctx.Err() == nil; stopped == tc.acked {
					t.Fatalf("listener stopped=%t: %v", stopped, err)
				}
				if session.delivered != 1 || slices.Equal(session.acked, []int{7}) != tc.acked {
					t.Fatalf("delivered=%d acknowledged=%v", session.delivered, session.acked)
				}
				if !slices.Equal(gh.removeCalls, []int64{123}) {
					t.Fatalf("removed runners: %v", gh.removeCalls)
				}
				if tc.acked != (worker != nil) || tc.acked && creates != 2 {
					t.Fatalf("worker=%+v after %d requests", worker, creates)
				}
			})
		})
	}
}
