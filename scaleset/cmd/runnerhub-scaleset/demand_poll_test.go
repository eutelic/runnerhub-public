package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

type testPoll struct {
	listener.Client
	get func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error)
}

func (p testPoll) GetMessage(ctx context.Context, id, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
	return p.get(ctx, id, capacity)
}

type demandTransport func(*http.Request) (*http.Response, error)

func (f demandTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func demandResponse(body string) (*http.Response, error) {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestAssignedDemandRecoversBeforeLongPollReturns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		var polls, reads, creates int
		var worker string
		next := &scaleset.RunnerScaleSetMessage{MessageID: 43, Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
		client := testPoll{get: func(ctx context.Context, id, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
			polls++
			if id != 42 || capacity != 1 {
				t.Errorf("broker poll id=%d capacity=%d", id, capacity)
			}
			time.Sleep(55 * time.Second)
			return next, nil
		}}
		transport := demandTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/v1/workers":
				reads++
				if worker != "" {
					return demandResponse("[" + worker + "]")
				}
				if reads == 2 {
					if elapsed := time.Since(start); elapsed != 10*time.Second {
						t.Fatalf("first retry at %v, want 10s", elapsed)
					}
					return nil, errors.New("controller busy")
				}
				return demandResponse("[]")
			case "/api/v1/pools/p/health":
				if worker != "" {
					// Isolate repeated assigned demand from normal warm replenishment.
					return demandResponse(`{"healthy":true,"warmAllowed":false,"admissionFairness":true}`)
				}
				if time.Since(start) < 15*time.Second {
					return demandResponse(`{"healthy":false}`)
				}
				return demandResponse(`{"healthy":true,"warmAllowed":true,"admissionFairness":true}`)
			case "/api/v1/pools/p/scale-admission":
				return demandResponse(`{"enabled":true,"healthy":true,"verified":true}`)
			case "/api/v1/pools/p/scale-workers":
				creates++
				var in struct {
					RunnerName          string
					Warm, RequireDemand bool
				}
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Warm || !in.RequireDemand || time.Since(start) != 20*time.Second {
					t.Fatalf("unexpected admission at %v: %+v %v", time.Since(start), in, err)
				}
				worker = `{"id":"w","poolId":"p","runnerName":"` + in.RunnerName + `","state":"provisioning","githubRunnerId":7}`
				return demandResponse(worker)
			default:
				t.Fatalf("unexpected %s", r.URL.Path)
				return nil, nil
			}
		})
		gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 7}, EncodedJITConfig: "test"}}
		s := &scaler{max: 3, min: 1, github: gh, logger: slog.Default(), hub: runnerHubClient{base: "http://control", poolID: "p", http: &http.Client{Transport: transport}}}
		if err := s.Scale(t.Context(), &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}); err != nil {
			t.Fatal(err)
		}
		p := demandPoller{Client: client, scaler: s}
		got, err := p.GetMessage(t.Context(), 42, 1)
		if err != nil || got != next || polls != 1 || reads != 6 || creates != 1 || gh.generateCalls != 1 || s.count() != 1 {
			t.Fatalf("result %v %v polls=%d reads=%d creates=%d jit=%d active=%d", got, err, polls, reads, creates, gh.generateCalls, s.count())
		}
		// The delivery repeats the demand already met during the poll.
		if err := s.Scale(t.Context(), got); err != nil {
			t.Fatal(err)
		}
		if reads != 7 || creates != 1 || gh.generateCalls != 1 || s.count() != 1 {
			t.Fatalf("repeated demand: reads=%d creates=%d jit=%d active=%d", reads, creates, gh.generateCalls, s.count())
		}
	})
}

func TestBrokerResultInterruptsCapacityPreflight(t *testing.T) {
	for _, kind := range []string{"withdrawal", "error", "shutdown"} {
		t.Run(kind, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				started := make(chan struct{})
				next := &scaleset.RunnerScaleSetMessage{MessageID: 4, Statistics: &scaleset.RunnerScaleSetStatistic{}}
				failure := errors.New("poll failed")
				client := testPoll{get: func(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
					<-started
					switch kind {
					case "error":
						return nil, failure
					case "shutdown":
						cancel()
						return nil, ctx.Err()
					default:
						return next, nil
					}
				}}
				transport := demandTransport(func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/workers" {
						return demandResponse("[]")
					}
					if r.URL.Path != "/api/v1/pools/p/health" {
						t.Fatalf("unexpected %s", r.URL.Path)
					}
					select {
					case <-started:
						t.Error("repeated health check after broker result")
					default:
						close(started)
					}
					<-r.Context().Done()
					return nil, r.Context().Err()
				})
				gh := &fakeScaleSetRunnerClient{}
				s := &scaler{max: 1, hasAssignedStats: true, lastAssignedJobs: 1, github: gh, logger: slog.Default(), hub: runnerHubClient{base: "http://control", poolID: "p", http: &http.Client{Transport: transport}}}
				p := demandPoller{Client: client, scaler: s}
				msg, err := p.GetMessage(ctx, 3, 1)
				if gh.generateCalls != 0 {
					t.Fatal("generated a runner after demand changed")
				}
				switch kind {
				case "error":
					if err != failure || msg != nil {
						t.Fatalf("lost broker failure: %v", err)
					}
				case "shutdown":
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("lost shutdown: %v", err)
					}
				default:
					if msg != next || err != nil {
						t.Fatalf("lost withdrawal: %v %v", msg, err)
					}
				}
			})
		})
	}
}

func TestBrokerWithdrawalDuringAdmissionFinishesOnlyCurrentRegistration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		withdrawal := &scaleset.RunnerScaleSetMessage{MessageID: 12, Statistics: &scaleset.RunnerScaleSetStatistic{}}
		submitted := make(chan struct{})
		client := testPoll{get: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
			<-submitted
			return withdrawal, nil
		}}
		transport := demandTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/v1/workers":
				return demandResponse("[]")
			case "/api/v1/pools/p/scale-admission":
				return demandResponse(`{"verified":true}`)
			case "/api/v1/pools/p/health":
				return demandResponse(`{"healthy":true}`)
			case "/api/v1/pools/p/scale-workers":
				var in workerResponse
				if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
					t.Fatal(err)
				}
				close(submitted)
				synctest.Wait()
				if err := r.Context().Err(); err != nil {
					t.Fatalf("broker canceled the in-flight worker create: %v", err)
				}
				return demandResponse(`{"id":"w","poolId":"p","runnerName":"` + in.RunnerName + `","state":"provisioning","githubRunnerId":7}`)
			default:
				t.Fatalf("unexpected %s", r.URL.Path)
				return nil, nil
			}
		})
		gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{Runner: &scaleset.RunnerReference{ID: 7}, EncodedJITConfig: "test"}}
		s := &scaler{max: 2, hasAssignedStats: true, lastAssignedJobs: 2, github: gh, logger: slog.Default(), hub: runnerHubClient{base: "http://control", poolID: "p", http: &http.Client{Transport: transport}}}
		p := demandPoller{Client: client, scaler: s}
		got, err := p.GetMessage(t.Context(), 11, 2)
		if err != nil || got != withdrawal || gh.generateCalls != 1 || s.count() != 1 {
			t.Fatalf("result %v %v jit=%d active=%d", got, err, gh.generateCalls, s.count())
		}
	})
}

func TestDemandPollerSkipsRetriesWithoutWaitingJobs(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := testPoll{get: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
			time.Sleep(time.Minute)
			return nil, nil
		}}
		for _, s := range []*scaler{
			{max: 2, min: 1, hasAssignedStats: true},
			{max: 2, lastAssignedJobs: 1},
			{max: 1, hasAssignedStats: true, lastAssignedJobs: 3, lastRunningJobs: 3, names: map[string]string{"runner": "worker"}},
		} {
			p := demandPoller{Client: client, scaler: s}
			if msg, err := p.GetMessage(t.Context(), 1, 1); err != nil || msg != nil {
				t.Fatalf("unexpected delivery: %v %v", msg, err)
			}
		}
	})
}

type shutdownJIT struct {
	fakeScaleSetRunnerClient
	cancel context.CancelFunc
}

func (g *shutdownJIT) GenerateJitRunnerConfig(ctx context.Context, _ *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	g.generateCalls++
	g.cancel()
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestShutdownInterruptsDemandRetryJITAndJoinsPoll(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		joined := false
		client := testPoll{get: func(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
			<-ctx.Done()
			joined = true
			return nil, ctx.Err()
		}}
		transport := demandTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/v1/workers":
				return demandResponse("[]")
			case "/api/v1/pools/p/scale-admission":
				return demandResponse(`{"verified":true}`)
			case "/api/v1/pools/p/health":
				return demandResponse(`{"healthy":true}`)
			default:
				t.Fatalf("unexpected %s", r.URL.Path)
				return nil, nil
			}
		})
		gh := &shutdownJIT{cancel: cancel}
		s := &scaler{max: 1, hasAssignedStats: true, lastAssignedJobs: 1, github: gh, logger: slog.Default(), hub: runnerHubClient{base: "http://control", poolID: "p", http: &http.Client{Transport: transport}}}
		p := demandPoller{Client: client, scaler: s}
		got, err := p.GetMessage(ctx, 11, 1)
		if !errors.Is(err, context.Canceled) || got != nil || !joined || gh.generateCalls != 1 || s.count() != 0 {
			t.Fatalf("result %v %v joined=%t jit=%d active=%d", got, err, joined, gh.generateCalls, s.count())
		}
	})
}

func TestShutdownBeforeDemandRetryWaitsForBroker(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		start := time.Now()
		client := testPoll{get: func(ctx context.Context, _, _ int) (*scaleset.RunnerScaleSetMessage, error) {
			time.Sleep(assignedDemandRetryInterval - time.Nanosecond)
			cancel()
			// Broker cleanup outlasts the pending retry timer.
			time.Sleep(assignedDemandRetryInterval)
			return nil, ctx.Err()
		}}
		transport := demandTransport(func(r *http.Request) (*http.Response, error) {
			t.Errorf("started %s after shutdown", r.URL.Path)
			return nil, context.Canceled
		})
		s := &scaler{max: 1, hasAssignedStats: true, lastAssignedJobs: 1, hub: runnerHubClient{base: "http://control", poolID: "p", http: &http.Client{Transport: transport}}}
		p := demandPoller{Client: client, scaler: s}
		got, err := p.GetMessage(ctx, 11, 1)
		if got != nil || !errors.Is(err, context.Canceled) || time.Since(start) != 2*assignedDemandRetryInterval-time.Nanosecond {
			t.Fatalf("result %v %v after %v", got, err, time.Since(start))
		}
	})
}

type cooldownJIT struct {
	fakeScaleSetRunnerClient
	started chan struct{}
}

func (g *cooldownJIT) GenerateJitRunnerConfig(ctx context.Context, _ *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	g.generateCalls++
	close(g.started)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(5 * time.Minute):
		return nil, errors.New("cooldown unexpectedly elapsed")
	}
}

func TestBrokerResultInterruptsDemandRetryCooldownWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		started := make(chan struct{})
		next := &scaleset.RunnerScaleSetMessage{MessageID: 15, Statistics: &scaleset.RunnerScaleSetStatistic{}}
		client := testPoll{get: func(context.Context, int, int) (*scaleset.RunnerScaleSetMessage, error) {
			<-started
			return next, nil
		}}
		transport := demandTransport(func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/api/v1/workers":
				return demandResponse("[]")
			case "/api/v1/pools/p/health":
				return demandResponse(`{"healthy":true}`)
			case "/api/v1/pools/p/scale-admission":
				return demandResponse(`{"healthy":true,"verified":true}`)
			default:
				t.Fatalf("unexpected %s", r.URL.Path)
				return nil, nil
			}
		})
		gh := &cooldownJIT{started: started}
		s := &scaler{max: 1, hasAssignedStats: true, lastAssignedJobs: 1, github: gh, logger: slog.Default(), hub: runnerHubClient{base: "http://control", poolID: "p", http: &http.Client{Transport: transport}}}
		p := demandPoller{Client: client, scaler: s}
		got, err := p.GetMessage(t.Context(), 14, 1)
		if err != nil || got != next || gh.generateCalls != 1 || time.Since(start) != assignedDemandRetryInterval {
			t.Fatalf("result %v %v jit=%d elapsed=%v", got, err, gh.generateCalls, time.Since(start))
		}
	})
}
