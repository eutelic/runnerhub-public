package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

func TestRegistrationRestartAfterUnconfirmedAdmission(t *testing.T) {
	for _, tc := range []struct {
		name        string
		owner       *workerResponse
		unavailable bool
		wantErr     bool
		removed     bool
	}{
		{"absent", nil, false, false, true},
		{"committed", &workerResponse{ID: "w", PoolID: "p", RunnerName: "test", GitHubRunnerID: 42, State: "busy"}, false, false, false},
		{"mismatch", &workerResponse{ID: "w", PoolID: "p", RunnerName: "other", GitHubRunnerID: 42, State: "ready"}, false, true, false},
		{"lookup unavailable", nil, true, true, false},
		{"commit after snapshot", nil, false, true, false},
		{"old controller", nil, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", t.TempDir())
			cfg := config{PoolID: "p", RegistrationURL: "https://github.com/example/test", AppInstallationID: 7}
			j, err := openRegistrationJournal(cfg, 10)
			if err != nil {
				t.Fatal(err)
			}
			var submissions atomic.Int32
			var recovering atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/api/v1/pools/p/scale-workers":
					if recovering.Load() {
						var request map[string]any
						if json.NewDecoder(r.Body).Decode(&request) != nil || len(request) != 3 || request["abandonIfMissing"] != true || request["runnerName"] != "test" || request["githubRunnerId"] != float64(42) {
							t.Error("expected identity-only recovery")
						}
						if tc.name == "commit after snapshot" {
							w.WriteHeader(http.StatusConflict)
							return
						}
						if tc.name == "old controller" {
							w.WriteHeader(http.StatusBadRequest)
							return
						}
						_, _ = w.Write([]byte(`{"poolId":"p","runnerName":"test","githubRunnerId":42,"abandoned":true}`))
						return
					}
					submissions.Add(1)
					data, err := os.ReadFile(j.path(42))
					if err != nil || strings.Contains(string(data), "private-payload") || !strings.Contains(string(data), "test") {
						t.Error("identity not durably recorded before submission or payload leaked")
					}
					w.WriteHeader(http.StatusBadGateway)
				case "/api/v1/workers":
					if recovering.Load() && tc.unavailable {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					workers := []workerResponse{}
					if recovering.Load() && tc.owner != nil {
						workers = append(workers, *tc.owner)
					}
					_ = json.NewEncoder(w).Encode(workers)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(500)
				}
			}))
			defer server.Close()
			gh := &fakeScaleSetRunnerClient{}
			hub := runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}
			s := &scaler{hub: hub, github: gh, journal: j}
			_, err = s.admitRegistration(t.Context(), registration{Name: "test", ID: 42}, "private-payload", false, false)
			if !errors.Is(err, errScaleAdmissionUnconfirmed) || submissions.Load() != 2 || len(gh.removeCalls) != 0 {
				t.Fatalf("admission err=%v calls=%v", err, gh.removeCalls)
			}
			recovering.Store(true)
			restarted, err := openRegistrationJournal(cfg, 10)
			if err != nil {
				t.Fatal(err)
			}
			next := &scaler{hub: hub, github: gh, journal: restarted}
			err = next.syncActiveWorkers(t.Context())
			if (err != nil) != tc.wantErr || (tc.removed && !slices.Equal(gh.removeCalls, []int64{42})) || (!tc.removed && len(gh.removeCalls) != 0) {
				t.Fatalf("restart err=%v removals=%v", err, gh.removeCalls)
			}
			if _, err := os.Stat(j.path(42)); (tc.wantErr && err != nil) || (!tc.wantErr && !errors.Is(err, os.ErrNotExist)) {
				t.Fatalf("recovery record: %v", err)
			}
			if tc.name == "committed" && next.count() != 1 {
				t.Fatal("committed worker not recovered")
			}
		})
	}
}

type hangingRemoval struct{ fakeScaleSetRunnerClient }

func (g *hangingRemoval) RemoveRunner(ctx context.Context, id int64) error {
	g.removeCalls = append(g.removeCalls, id)
	<-ctx.Done()
	return ctx.Err()
}

func TestBoundedRemovalRetriedAfterRestart(t *testing.T) {
	j := registrationJournal(t.TempDir())
	r := registration{RemovalOnly: true, Name: "test", ID: 42}
	if err := j.save(r); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		gh := &hangingRemoval{}
		s := &scaler{journal: j, github: gh}
		start := time.Now()
		if err := s.finishRemoval(t.Context(), r.ID); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
		if elapsed := time.Since(start); elapsed+shutdownSessionCloseTimeout >= 8*time.Second {
			t.Fatalf("cleanup used %s", elapsed)
		}
	})
	gh := &fakeScaleSetRunnerClient{}
	restarted := &scaler{journal: j, github: gh}
	for i := 0; i < 2; i++ {
		if err := restarted.recoverRegistrations(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(gh.removeCalls, []int64{42}) {
		t.Fatalf("retry calls %v", gh.removeCalls)
	}
}

func TestRegistrationJournalScopeAndWriteFailure(t *testing.T) {
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", t.TempDir())
	a, err := openRegistrationJournal(config{PoolID: "p"}, 1)
	if err != nil {
		t.Fatal(err)
	}
	b, err := openRegistrationJournal(config{PoolID: "p"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("distinct scale sets shared a journal")
	}
	if err := os.Remove(string(a)); err != nil {
		t.Fatal(err)
	}
	gh := &fakeScaleSetRunnerClient{}
	s := &scaler{journal: a, github: gh}
	if _, err := s.admitRegistration(t.Context(), registration{Name: "test", ID: 42}, "jit", false, false); err == nil || !slices.Equal(gh.removeCalls, []int64{42}) {
		t.Fatalf("write failure err=%v removals=%v", err, gh.removeCalls)
	}
}

func TestIdleRemovalFailureRemainsRecoverable(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer server.Close()
	gh := &fakeScaleSetRunnerClient{removeErr: scaleset.NotFoundError}
	s := &scaler{logger: slog.Default(), journal: registrationJournal(t.TempDir()), github: gh, hub: runnerHubClient{poolID: "p", base: server.URL, http: server.Client()}, names: map[string]string{"test": "w"}}
	worker := workerResponse{ID: "w", RunnerName: "test", GitHubRunnerID: 42, State: "ready", PoolID: "p"}
	if n, err := s.removeExcessIdleWorkers(t.Context(), []workerResponse{worker}, 0); err != nil || n != 0 {
		t.Fatalf("count=%d err=%v", n, err)
	}
	if _, err := os.Stat(s.journal.path(42)); err != nil {
		t.Fatal(err)
	}
	gh.removeErr = scaleset.RunnerNotFoundError
	if err := s.recoverRegistrations(t.Context(), nil); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(gh.removeCalls, []int64{42, 42}) {
		t.Fatal(gh.removeCalls)
	}
}

func TestRegistration404MustMatchRunnerDelete(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		want         bool
	}{
		{"POST", "/access_tokens", false}, {"DELETE", "/_apis/distributedtask/pools/0/agents/43", false},
		{"DELETE", "/_apis/distributedtask/pools/0/agents/42", true},
	} {
		attempt := &registrationRemoval{id: 42}
		ctx := context.WithValue(t.Context(), registrationRemovalKey{}, attempt)
		req := httptest.NewRequest(tc.method, tc.path, nil)
		observeRegistrationRemoval(ctx, &http.Response{StatusCode: 404, Request: req})
		if attempt.absent != tc.want {
			t.Errorf("%s %s: absent=%v", tc.method, tc.path, attempt.absent)
		}
	}
}

func TestRegistrationJournalRoot(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", "")
	j, err := openRegistrationJournal(config{}, 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(string(j)); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(t.TempDir(), string(j)); err != nil {
		t.Fatal(err)
	}
	if _, err := openRegistrationJournal(config{}, 1); err == nil {
		t.Fatal("accepted a symlink as journal")
	}
	t.Setenv("RUNNERHUB_SCALESET_STATE_DIR", "missing-state")
	if _, err := openRegistrationJournal(config{}, 1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing configured root: %v", err)
	}
}
