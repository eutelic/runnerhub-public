package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/actions/scaleset"
)

var errGitHub = errors.New("GitHub failed")

// idleRemoval is a listener with a control plane and a GitHub in memory. It
// records the order of their calls. Nothing uses the network, so it also works
// with a controlled clock.
type idleRemoval struct {
	*scaler
	workers  []workerResponse
	gone     map[int64]bool // runners GitHub no longer has
	steps    []string
	requests int // for replacement runners
	outdated []string
	health   string
	waiting  bool // messages may be waiting, so a runner that is gone may have run a job

	remove    func(ctx context.Context, id int64) error // replaces a normal answer
	lookup    func(ctx context.Context, id int64) error
	hubStatus func(ctx context.Context, runner string) int
}

func (r *idleRemoval) RemoveRunner(ctx context.Context, id int64) error {
	r.steps = append(r.steps, fmt.Sprintf("remove %d", id))
	if err := r.remove(ctx, id); err != nil {
		return err
	}
	if r.gone[id] {
		return scaleset.RunnerNotFoundError
	}
	r.gone[id] = true
	return nil
}

func (r *idleRemoval) GetRunner(ctx context.Context, id int) (*scaleset.RunnerReference, error) {
	r.steps = append(r.steps, fmt.Sprintf("look up %d", id))
	if err := r.lookup(ctx, int64(id)); err != nil {
		return nil, err
	}
	if r.gone[int64(id)] {
		return nil, scaleset.RunnerNotFoundError
	}
	return &scaleset.RunnerReference{ID: id, Name: runnerName(int64(id))}, nil
}

func (r *idleRemoval) GetRunnerByName(context.Context, string) (*scaleset.RunnerReference, error) {
	return nil, errors.New("no interrupted request in this test")
}

func (r *idleRemoval) GenerateJitRunnerConfig(context.Context, *scaleset.RunnerScaleSetJitRunnerSetting, int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	r.requests++
	return nil, errors.New("no replacement in this test")
}

func (r *idleRemoval) RoundTrip(req *http.Request) (*http.Response, error) {
	w := httptest.NewRecorder()
	switch req.URL.Path {
	case "/api/v1/workers":
		_ = json.NewEncoder(w).Encode(r.workers)
	case "/api/v1/pools/p/health":
		health := poolHealthResponse{Healthy: true}
		if r.health != "" {
			_ = json.Unmarshal([]byte(r.health), &health)
		}
		health.OutdatedEgressWorkers = r.outdated
		_ = json.NewEncoder(w).Encode(health)
	case "/api/v1/pools/p/scale-admission":
		_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true, Healthy: true})
	case "/api/v1/scale-events":
		var event scaleEvent
		raw, _ := io.ReadAll(req.Body)
		_ = json.Unmarshal(raw, &event)
		r.steps = append(r.steps, fmt.Sprintf("%s %d", event.State, event.GitHubRunnerID))
		status := r.hubStatus(req.Context(), event.RunnerName)
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		w.WriteHeader(status)
		if status == http.StatusOK {
			r.workers = slices.DeleteFunc(slices.Clone(r.workers), func(w workerResponse) bool { return w.RunnerName == event.RunnerName })
		}
	default:
		w.WriteHeader(http.StatusNotFound)
	}
	return w.Result(), nil
}

func runnerName(id int64) string { return fmt.Sprintf("runner-%d", id) }

func readyWorker(id int64) workerResponse {
	return workerResponse{ID: fmt.Sprintf("w-%d", id), PoolID: "p", RunnerName: runnerName(id), GitHubRunnerID: id, State: "ready"}
}

func newIdleRemoval(t *testing.T, idle int64) *idleRemoval {
	r := &idleRemoval{
		gone:      map[int64]bool{},
		health:    `{"healthy":true}`,
		remove:    func(context.Context, int64) error { return nil },
		lookup:    func(context.Context, int64) error { return nil },
		hubStatus: func(context.Context, string) int { return http.StatusOK },
	}
	for id := int64(1); id <= idle; id++ {
		r.workers = append(r.workers, readyWorker(id))
	}
	r.scaler = &scaler{journal: registrationJournal(t.TempDir())}
	r.restart()
	return r
}

// restart replaces the listener by a new one with the same journal.
func (r *idleRemoval) restart() {
	r.scaler = &scaler{
		max: 100, github: r, logger: slog.New(slog.DiscardHandler), journal: r.journal, names: map[string]string{},
		hub: runnerHubClient{base: "http://hub", poolID: "p", http: &http.Client{Transport: r}},
	}
	if !r.waiting {
		r.lastEmptyPoll = time.Now().Add(1000 * time.Hour)
	}
}

func (r *idleRemoval) record(t *testing.T, ids ...int64) {
	t.Helper()
	for _, id := range ids {
		if err := r.journal.save(registration{RemovalOnly: true, AskedAt: time.Now().Add(-removalSettles), Name: runnerName(id), ID: id}); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *idleRemoval) pass(t *testing.T, jobs int) {
	t.Helper()
	r.steps = nil
	if _, err := r.HandleDesiredRunnerCount(t.Context(), jobs); err != nil {
		t.Fatalf("the listener would exit: %v", err)
	}
}

// replaces is a pass that must ask GitHub for one new runner.
func (r *idleRemoval) replaces(t *testing.T, jobs int) {
	t.Helper()
	r.steps, r.requests = nil, 0
	if _, err := r.HandleDesiredRunnerCount(t.Context(), jobs); err == nil || r.requests != 1 {
		t.Errorf("err=%v, %d replacements requested; want 1", err, r.requests)
	}
}

func (r *idleRemoval) unsettled() int {
	entries, _ := filepath.Glob(filepath.Join(string(r.journal), "*.json"))
	return len(entries)
}

func (r *idleRemoval) want(t *testing.T, count, unsettled int, steps ...string) {
	t.Helper()
	if !slices.Equal(r.steps, steps) || r.count() != count || r.unsettled() != unsettled {
		t.Errorf("steps=%q count=%d unsettled=%d; want %q, %d, %d", r.steps, r.count(), r.unsettled(), steps, count, unsettled)
	}
}

func failFor(bad int64, err error) func(context.Context, int64) error {
	return func(_ context.Context, id int64) error {
		if id == bad {
			return err
		}
		return nil
	}
}

func hang(ctx context.Context, _ int64) error {
	<-ctx.Done()
	return ctx.Err()
}

// Without a minimum of idle runners, the control plane used to stop the worker
// before GitHub was asked, killing a job assigned in between.
func TestIdleRunnerIsRemovedFromGitHubFirst(t *testing.T) {
	for _, tc := range []struct {
		name      string
		githubErr error
		hubStatus int
		first     []string // steps for the first of two idle workers
		count     int
		unsettled int
	}{
		{"removed", nil, http.StatusOK, []string{"remove 1", "idle-removed 1"}, 0, 0},
		{"already gone", scaleset.RunnerNotFoundError, http.StatusOK, []string{"remove 1", "idle-removed 1"}, 0, 0},
		{"has a job", scaleset.JobStillRunningError, http.StatusOK, []string{"remove 1"}, 1, 0},
		{"GitHub timed out", context.DeadlineExceeded, http.StatusOK, []string{"remove 1"}, 1, 1},
		{"ambiguous 404", scaleset.NotFoundError, http.StatusOK, []string{"remove 1"}, 1, 1},
		{"no longer idle", nil, http.StatusConflict, []string{"remove 1", "idle-removed 1"}, 1, 0},
		{"control plane failed", nil, http.StatusServiceUnavailable, []string{"remove 1", "idle-removed 1"}, 0, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newIdleRemoval(t, 2)
			r.remove = failFor(1, tc.githubErr)
			r.hubStatus = func(_ context.Context, runner string) int {
				if runner == runnerName(1) {
					return tc.hubStatus
				}
				return http.StatusOK
			}
			r.pass(t, 0)
			r.want(t, tc.count, tc.unsettled, append(tc.first, "remove 2", "idle-removed 2")...)
		})
	}
}

// The next listener settles a removal that was interrupted, by asking GitHub
// what happened. It never removes a runner without knowing current demand.
func TestInterruptedIdleRemovalIsSettled(t *testing.T) {
	busy, ended, other := readyWorker(1), readyWorker(1), readyWorker(3)
	busy.State, busy.JobID = "busy", "job"
	ended.State = "deleting"
	other.RunnerName = runnerName(1)
	confirmed := func(r *registration) { r.Removed = true }
	for _, tc := range []struct {
		name      string
		worker    *workerResponse
		asked     func(*registration)
		gone      bool
		lookupErr error
		removeErr error
		hubStatus int
		count     int
		unsettled int
		steps     []string
	}{
		{name: "GitHub removed it", gone: true, steps: []string{"look up 1", "idle-removed 1"}},
		{name: "GitHub still has it", count: 1, steps: []string{"look up 1"}},
		{name: "GitHub still has it for now", asked: func(r *registration) { r.AskedAt = time.Now() }, count: 1, unsettled: 1, steps: []string{"look up 1"}},
		{name: "time missing", asked: func(r *registration) { r.AskedAt = time.Time{} }, count: 1, unsettled: 1, steps: []string{"look up 1"}},
		{name: "time in the future", asked: func(r *registration) { r.AskedAt = time.Now().Add(time.Hour) }, count: 1, unsettled: 1, steps: []string{"look up 1"}},
		{name: "confirmed", asked: confirmed, gone: true, lookupErr: errGitHub, steps: []string{"idle-removed 1"}},
		{name: "confirmed and control plane fails", asked: confirmed, gone: true, lookupErr: errGitHub, hubStatus: http.StatusServiceUnavailable, unsettled: 1, steps: []string{"idle-removed 1"}},
		{name: "confirmed and no longer idle", asked: confirmed, gone: true, hubStatus: http.StatusConflict, count: 1, steps: []string{"idle-removed 1"}},
		{name: "confirmed and worker ended", asked: confirmed, gone: true, worker: &ended},
		{name: "GitHub does not answer", gone: true, lookupErr: errGitHub, count: 1, unsettled: 1, steps: []string{"look up 1"}},
		{name: "ambiguous 404", lookupErr: scaleset.NotFoundError, count: 1, unsettled: 1, steps: []string{"look up 1"}},
		{name: "control plane fails", gone: true, hubStatus: http.StatusServiceUnavailable, unsettled: 1, steps: []string{"look up 1", "idle-removed 1"}},
		{name: "no longer idle", gone: true, hubStatus: http.StatusConflict, count: 1, steps: []string{"look up 1", "idle-removed 1"}},
		{name: "has a job", worker: &busy, count: 1},
		{name: "worker ended", worker: &ended, steps: []string{"remove 1"}},
		// Left by an older listener that stopped the worker first.
		{name: "worker ended and GitHub refuses", worker: &ended, removeErr: scaleset.JobStillRunningError, unsettled: 1, steps: []string{"remove 1"}},
		{name: "another runner", worker: &other, count: 1, unsettled: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newIdleRemoval(t, 1)
			if tc.worker != nil {
				r.workers[0] = *tc.worker
			}
			r.gone[1] = tc.gone
			r.lookup, r.remove = failFor(1, tc.lookupErr), failFor(1, tc.removeErr)
			if tc.hubStatus != 0 {
				r.hubStatus = func(context.Context, string) int { return tc.hubStatus }
			}
			record := registration{RemovalOnly: true, AskedAt: time.Now().Add(-removalSettles), Name: runnerName(1), ID: 1}
			if tc.asked != nil {
				tc.asked(&record)
			}
			if err := r.journal.save(record); err != nil {
				t.Fatal(err)
			}
			if err := r.syncActiveWorkers(t.Context()); err != nil {
				t.Fatalf("the listener would exit: %v", err)
			}
			r.want(t, tc.count, tc.unsettled, tc.steps...)
		})
	}
}

// Ten idle runners, nine wanted. Failed removals may have succeeded, so they
// use up the one that is allowed.
func TestFailedRemovalsStayWithinTheExcess(t *testing.T) {
	for _, reached := range []bool{false, true} { // whether GitHub acted on the failed request
		t.Run(fmt.Sprintf("reached=%v", reached), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newIdleRemoval(t, 10)
				r.remove = func(_ context.Context, id int64) error {
					r.gone[id] = r.gone[id] || reached
					return errGitHub
				}
				r.lookup = func(context.Context, int64) error { return errGitHub }
				r.pass(t, 9)
				r.want(t, 10, 1, "remove 1")
				for range 5 {
					time.Sleep(removalSettles)
					r.pass(t, 9)
					r.want(t, 10, 1, "look up 1")
				}
				// GitHub recovers after demand rose.
				r.restart()
				r.remove, r.lookup = failFor(0, nil), failFor(0, nil)
				if reached {
					r.replaces(t, 10)
					r.want(t, 9, 0, "look up 1", "idle-removed 1")
				} else {
					r.pass(t, 10)
					r.want(t, 10, 0, "look up 1")
				}
			})
		})
	}
}

// Two idle runners, one wanted. The removal of the first times out here, and
// GitHub carries it out after a lookup still found the runner.
func TestLateRemovalIsNotDoubled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newIdleRemoval(t, 2)
		r.remove = failFor(1, context.DeadlineExceeded)
		r.pass(t, 1)
		r.want(t, 2, 1, "remove 1")
		r.pass(t, 1)
		r.want(t, 2, 1, "look up 1")
		time.Sleep(removalSettles / 2)
		r.restart() // must not start the wait or the choice again
		r.pass(t, 1)
		r.want(t, 2, 1, "look up 1")
		r.gone[1] = true
		r.pass(t, 1)
		r.want(t, 1, 0, "look up 1", "idle-removed 1")
		if r.gone[2] {
			t.Error("both runners were removed")
		}
	})
}

// A record without a usable time waits once and then settles.
func TestRemovalWithoutUsableTimeSettles(t *testing.T) {
	for name, at := range map[string]time.Duration{"missing": 0, "future": 1000 * time.Hour} {
		synctest.Test(t, func(t *testing.T) {
			r := newIdleRemoval(t, 1)
			record := registration{RemovalOnly: true, Name: runnerName(1), ID: 1}
			if at != 0 {
				record.AskedAt = time.Now().Add(at)
			}
			if err := r.journal.save(record); err != nil {
				t.Fatal(err)
			}
			r.pass(t, 1)
			time.Sleep(removalSettles - time.Second)
			r.pass(t, 1)
			if r.unsettled() != 1 {
				t.Errorf("%s: settled early", name)
			}
			time.Sleep(time.Second)
			r.pass(t, 1)
			r.want(t, 1, 0, "look up 1")
		})
	}
}

// GitHub removed the runner, but the control plane could not be told. The
// worker is not capacity for a new job, even if GitHub no longer answers.
func TestConfirmedRemovalIsRemembered(t *testing.T) {
	for _, restart := range []bool{false, true} {
		t.Run(fmt.Sprintf("restart=%v", restart), func(t *testing.T) {
			r := newIdleRemoval(t, 1)
			hub := http.StatusServiceUnavailable
			r.hubStatus = func(context.Context, string) int { return hub }
			r.pass(t, 0)
			r.want(t, 0, 1, "remove 1", "idle-removed 1")
			r.lookup = func(context.Context, int64) error { return errGitHub }
			if restart {
				r.restart()
			}
			r.replaces(t, 1)
			r.want(t, 0, 1, "idle-removed 1")
			hub = http.StatusOK
			r.pass(t, 0)
			r.want(t, 0, 0, "idle-removed 1")
		})
	}
}

// The same when a lookup confirmed it, and when the pass has no time left to
// tell the control plane about every such worker.
func TestConfirmedRemovalsAreNotCapacityWithoutTime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newIdleRemoval(t, 10)
		hub := func(context.Context, string) int { return http.StatusServiceUnavailable }
		r.hubStatus = hub
		for id := int64(1); id <= 10; id++ {
			r.gone[id] = true
			r.record(t, id)
		}
		r.replaces(t, 1) // ten lookups
		r.want(t, 0, 10, r.steps...)
		r.lookup = hang
		r.hubStatus = func(ctx context.Context, _ string) int { <-ctx.Done(); return 0 }
		r.restart()
		r.replaces(t, 1)
		r.want(t, 0, 10, "idle-removed 1", "idle-removed 10")
	})
}

// If the confirmation cannot be written, the runner is looked up again.
func TestUnwrittenConfirmationIsLookedUp(t *testing.T) {
	r := newIdleRemoval(t, 1)
	dir := string(r.journal)
	r.remove = func(context.Context, int64) error { return os.Rename(dir, dir+"-away") }
	r.hubStatus = func(context.Context, string) int {
		_ = os.Rename(dir+"-away", dir)
		return http.StatusServiceUnavailable
	}
	r.pass(t, 0)
	r.want(t, 0, 1, "remove 1", "idle-removed 1")
	r.pass(t, 0)
	r.want(t, 0, 1, "look up 1", "idle-removed 1")
	r.pass(t, 0)
	r.want(t, 0, 1, "idle-removed 1")
}

// After a rollback, an older listener must accept the records.
func TestOlderListenerReadsRemovalRecord(t *testing.T) {
	raw, err := json.Marshal(registration{RemovalOnly: true, AskedAt: time.Now(), Gone: true, Removed: true, Name: "a", ID: 1})
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		RemovalOnly bool   `json:"removalOnly,omitempty"`
		Name        string `json:"name"`
		ID          int64  `json:"id"`
	}
	if err := json.Unmarshal(raw, &old); err != nil || !old.RemovalOnly || old.Name != "a" || old.ID != 1 {
		t.Errorf("%s: %+v err=%v", raw, old, err)
	}
}

// Whatever GitHub and the control plane answer, and however late GitHub carries
// out a request, removals never leave fewer runners than there are jobs, and a
// runner known to be gone never counts as capacity.
func TestRemovalsNeverGoBelowDemand(t *testing.T) {
	for seed := range uint64(40) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) { simulateRemovals(t, seed) })
		})
	}
}

func simulateRemovals(t *testing.T, seed uint64) {
	rng := rand.New(rand.NewPCG(seed, 1))
	r := newIdleRemoval(t, 12)
	r.waiting = true
	r.restart()
	healthy, created := false, 12
	fails := func() bool { return !healthy && rng.IntN(3) == 0 }
	late := map[int64]time.Time{} // when GitHub will carry out a failed request
	known := map[int64]bool{}     // runners GitHub told the listener are gone
	carryOut := func() {
		for id, at := range late {
			if !at.After(time.Now()) {
				r.gone[id] = true
				delete(late, id)
			}
		}
	}
	r.lookup = func(_ context.Context, id int64) error {
		if fails() {
			return errGitHub
		}
		if r.gone[id] {
			known[id] = true
		}
		return nil
	}
	r.remove = func(_ context.Context, id int64) error {
		if !fails() {
			known[id] = true
			return nil
		}
		switch rng.IntN(3) {
		case 0:
			r.gone[id] = true // done, but the answer was lost
		case 1:
			late[id] = time.Now().Add(time.Duration(rng.Int64N(int64(removalSettles))))
		}
		return errGitHub
	}
	r.hubStatus = func(context.Context, string) int {
		if fails() {
			return http.StatusServiceUnavailable
		}
		return http.StatusOK
	}
	// Runners that exist and that no request will still remove.
	safe := func() int {
		n := created - len(r.gone)
		for id := range late {
			if !r.gone[id] {
				n--
			}
		}
		return n
	}
	pass := func(jobs int) {
		before := safe()
		_, _ = r.HandleDesiredRunnerCount(t.Context(), jobs) // may ask for a replacement
		if safe() < min(before, jobs) {
			t.Fatalf("seed %d: %d runners left of %d for %d jobs", seed, safe(), before, jobs)
		}
		for id := range known {
			if _, counted := r.names[runnerName(id)]; counted {
				t.Fatalf("seed %d: removed runner %d counts as capacity", seed, id)
			}
		}
	}
	for range 20 {
		time.Sleep(time.Duration(rng.Int64N(int64(removalSettles))))
		carryOut()
		if rng.IntN(4) == 0 {
			r.restart()
		}
		for len(r.workers) < 12 {
			created++
			r.workers = append(r.workers, readyWorker(int64(created)))
		}
		if rng.IntN(4) == 0 {
			r.lastEmptyPoll = time.Now()
		}
		pass(rng.IntN(13))
	}
	healthy = true
	for range 5 {
		time.Sleep(removalSettles)
		carryOut()
		pass(2)
	}
	if len(r.workers) > 2 || r.unsettled() != 0 || r.count() != safe() {
		t.Fatalf("seed %d: %d workers, %d unsettled removals, count %d with %d runners", seed, len(r.workers), r.unsettled(), r.count(), safe())
	}
}

// A GitHub or control plane that does not answer costs a pass a few seconds,
// however many removals are waiting, and every one gets its turn.
func TestIdleRemovalTimeIsLimited(t *testing.T) {
	const limit = 6 * time.Second
	for name, hanging := range map[string]func(*idleRemoval){
		"GitHub": func(r *idleRemoval) { r.lookup, r.remove = hang, hang },
		"control plane": func(r *idleRemoval) {
			for id := int64(1); id <= 100; id++ {
				r.gone[id] = true
			}
			r.hubStatus = func(ctx context.Context, _ string) int { <-ctx.Done(); return 0 }
		},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newIdleRemoval(t, 60)
				hanging(r)
				for id := int64(1); id <= 50; id++ {
					r.record(t, id)
				}
				seen := map[string]bool{}
				timed := func(what string, pass func() error) {
					r.steps = nil
					start := time.Now()
					if err := pass(); err != nil {
						t.Fatalf("%s: %v", what, err)
					}
					if took := time.Since(start); took > limit {
						t.Fatalf("%s took %s", what, took)
					}
					for _, step := range r.steps {
						seen[step] = true
					}
				}
				timed("startup", func() error { return r.syncActiveWorkers(t.Context()) })
				for range 50 {
					timed("pass", func() error { _, err := r.HandleDesiredRunnerCount(t.Context(), 0); return err })
				}
				for id := 1; id <= 50; id++ {
					if !seen[fmt.Sprintf("look up %d", id)] {
						t.Errorf("runner %d never had its turn", id)
					}
				}
			})
		})
	}
}

// A runner whose removal always fails must not keep the others from being
// removed, whichever call fails and however slowly.
func TestFailingRemovalDoesNotStarveOthers(t *testing.T) {
	stuck := func(ctx context.Context, id int64) error {
		if id == 1 {
			return hang(ctx, id)
		}
		return nil
	}
	synctest.Test(t, func(t *testing.T) {
		r := newIdleRemoval(t, 2)
		r.remove = stuck
		r.pass(t, 1)
		time.Sleep(removalSettles)
		r.pass(t, 1) // found again, so now it is the other one's turn
		if !r.gone[2] || r.gone[1] || r.count() != 1 {
			t.Errorf("gone=%v count=%d; want runner 2 removed", r.gone, r.count())
		}
	})
	synctest.Test(t, func(t *testing.T) {
		r := newIdleRemoval(t, 40)
		r.lookup, r.remove = stuck, stuck
		r.record(t, 1)
		r.pass(t, 0)
		if len(r.gone) != 39 || r.count() != 1 {
			t.Errorf("%d runners removed, count=%d; want 39 and 1", len(r.gone), r.count())
		}
	})
}

// A removal that cannot be recorded is not started, as a crash could lose it.
func TestUnrecordedIdleRemovalIsNotStarted(t *testing.T) {
	r := newIdleRemoval(t, 1)
	r.syncWorkers(r.workers)
	r.journal += "/missing"
	r.retireIdleWorkers(t.Context(), r.workers, nil, 1, 0, newRemovalBudget())
	r.want(t, 1, 0)
}

// A stricter network profile replaces idle runners even while demand would keep
// them. GitHub still decides whether a runner is idle.
func TestOutdatedIdleRunnersAreRetired(t *testing.T) {
	r := newIdleRemoval(t, 3)
	busy := readyWorker(4)
	busy.State, busy.JobID = "busy", "job"
	r.workers = append(r.workers, busy)
	r.outdated = []string{"w-1", "w-2", "w-4", "w-unknown"}
	r.remove = failFor(2, scaleset.JobStillRunningError)
	r.pass(t, 3)
	r.want(t, 3, 0, "remove 1", "idle-removed 1", "remove 2")

	// With no demand, an outdated runner is not asked about twice in a pass.
	r = newIdleRemoval(t, 2)
	r.outdated = []string{"w-1"}
	r.pass(t, 0)
	r.want(t, 0, 0, "remove 1", "idle-removed 1", "remove 2", "idle-removed 2")

	// An unknown outcome is settled later and counts as the removal it may be.
	r = newIdleRemoval(t, 2)
	r.outdated = []string{"w-1"}
	r.remove = failFor(1, context.DeadlineExceeded)
	r.pass(t, 1)
	r.want(t, 2, 1, "remove 1")
}

// The control plane names idle runners on hosts that take no new work. They go
// before any other, and only while assigned jobs do not need them.
func TestNamedIdleRunnersAreRetired(t *testing.T) {
	const named2 = `,"retireRunners":[{"workerId":"w-2","githubRunnerId":2}]`
	for _, tc := range []struct {
		name, named   string
		min, jobs     int
		removeErr     error
		count, record int
		steps         []string
	}{
		{"others stay in the reserve", named2, 2, 0, nil, 1, 0, []string{"remove 2", "idle-removed 2"}},
		{"named before older when there are too many", named2, 1, 0, nil, 1, 0, []string{"remove 2", "idle-removed 2"}},
		{"kept while jobs need every runner", named2, 1, 2, nil, 2, 0, nil},
		{"kept if GitHub gave it a job", named2, 2, 0, scaleset.JobStillRunningError, 2, 0, []string{"remove 2"}},
		{"counted until the removal is confirmed", named2, 2, 0, errGitHub, 2, 1, []string{"remove 2"}},
		{"other registration", `,"retireRunners":[{"workerId":"w-2","githubRunnerId":3}]`, 2, 0, nil, 2, 0, nil},
		{"other worker", `,"retireRunners":[{"workerId":"w-1","githubRunnerId":2}]`, 2, 0, nil, 2, 0, nil},
		{"older control plane", "", 2, 0, nil, 2, 0, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// A pass has a time budget, which slow journal writes must not use up.
			synctest.Test(t, func(t *testing.T) {
				r := newIdleRemoval(t, 2)
				r.min = tc.min
				r.health = `{"healthy":true,"warmAllowed":true,"warmSlots":0,"capacityLimit":4,"maxIdleAgeSeconds":1800` + tc.named + `}`
				for i := range r.workers {
					r.workers[i].RegisteredAt = time.Now().Add(time.Duration(i-10) * time.Second)
				}
				r.remove = failFor(2, tc.removeErr)
				r.pass(t, tc.jobs)
				r.want(t, tc.count, tc.record, tc.steps...)
			})
		})
	}
}

// A runner can be named for both reasons, and is then removed once.
func TestOutdatedAndNamedIdleRunners(t *testing.T) {
	r := newIdleRemoval(t, 3)
	r.min = 3
	r.outdated = []string{"w-1"}
	r.health = `{"healthy":true,"warmAllowed":true,"warmSlots":0,"capacityLimit":4,"maxIdleAgeSeconds":1800,"retireRunners":[{"workerId":"w-1","githubRunnerId":1},{"workerId":"w-3","githubRunnerId":3}]}`
	r.pass(t, 0)
	r.want(t, 1, 0, "remove 1", "idle-removed 1", "remove 3", "idle-removed 3")
}

func TestNamedRunnerStillFirstAfterFailedRemoval(t *testing.T) {
	r := newIdleRemoval(t, 2)
	r.min = 1
	r.health = `{"healthy":true,"warmAllowed":true,"warmSlots":0,"capacityLimit":4,"retireRunners":[{"workerId":"w-2","githubRunnerId":2}]}`
	r.tryRemoval(2)
	r.pass(t, 0)
	r.want(t, 1, 0, "remove 2", "idle-removed 2")
}

// A runner that is gone may just have run a job whose messages are waiting. It
// is not capacity, but it is not called idle until those would have arrived.
func TestGoneRunnerIsNotCalledIdleWhileMessagesMayWait(t *testing.T) {
	for _, known := range []string{"refused removal", "lookup"} {
		start := func(t *testing.T) *idleRemoval {
			r := newIdleRemoval(t, 1)
			r.waiting, r.gone[1] = true, true
			r.restart()
			step := "remove 1"
			if known == "lookup" {
				r.record(t, 1)
				step = "look up 1"
			}
			r.pass(t, 0)
			r.want(t, 0, 1, step)
			return r
		}
		for name, check := range map[string]func(*testing.T, *idleRemoval){
			"empty poll": func(t *testing.T, r *idleRemoval) {
				time.Sleep(time.Second)
				r.pass(t, 0)
				r.want(t, 0, 1)
				r.hasAssignedStats, r.lastAssignedJobs = true, 0
				if err := r.Scale(t.Context(), nil); err != nil {
					t.Fatal(err)
				}
				r.want(t, 0, 0, "idle-removed 1")
			},
			"busy pool": func(t *testing.T, r *idleRemoval) {
				time.Sleep(removalSettles - time.Second)
				r.pass(t, 0)
				r.want(t, 0, 1)
				time.Sleep(time.Second)
				r.pass(t, 0)
				r.want(t, 0, 0, "idle-removed 1")
			},
			// The first pass of a new listener comes before its first poll.
			"restart after a long time": func(t *testing.T, r *idleRemoval) {
				time.Sleep(time.Hour)
				r.restart()
				r.lookup = func(context.Context, int64) error { return errGitHub }
				r.pass(t, 0)
				r.want(t, 0, 1)
				time.Sleep(removalSettles)
				r.pass(t, 0)
				r.want(t, 0, 0, "idle-removed 1")
			},
			"job started": func(t *testing.T, r *idleRemoval) {
				r.workers[0].State, r.workers[0].JobID = "busy", "job"
				time.Sleep(time.Hour)
				r.pass(t, 1)
				r.want(t, 1, 0)
			},
			"job completed": func(t *testing.T, r *idleRemoval) {
				r.workers[0].State = "cleanup_pending"
				time.Sleep(time.Hour)
				r.pass(t, 0)
				r.want(t, 0, 0, "remove 1") // already gone, so this only clears the record
			},
			"replacement": func(t *testing.T, r *idleRemoval) {
				r.replaces(t, 1)
				r.want(t, 0, 1)
			},
		} {
			t.Run(known+"/"+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) { check(t, start(t)) })
			})
		}
	}
}

// Removing a runner that is still there proves that it had no job.
func TestRemovedRunnerIsIdleAtOnce(t *testing.T) {
	r := newIdleRemoval(t, 1)
	r.waiting = true
	r.restart()
	r.pass(t, 0)
	r.want(t, 0, 0, "remove 1", "idle-removed 1")
}
