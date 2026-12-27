package reconcile

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

type historyPruner struct {
	*store.SQLite
	calls   []store.RetentionOptions
	results []store.HistoryPruneResult
	err     error
}

func (p *historyPruner) PruneRetention(_ context.Context, _ time.Time, opts store.RetentionOptions) (store.RetentionPruneResult, error) {
	p.calls = append(p.calls, opts)
	if opts.HistoryRetention == 0 {
		return store.RetentionPruneResult{}, nil
	}
	next := p.results[0]
	p.results = p.results[1:]
	return store.RetentionPruneResult{History: next}, p.err
}

func TestHistorySweepSchedule(t *testing.T) {
	ctx := t.Context()
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	cursor := store.HistoryCursor{Table: 1, Row: 5}
	const age = 200 * 24 * time.Hour
	p := &historyPruner{SQLite: st, results: []store.HistoryPruneResult{
		{Deleted: map[string]int64{"workers": 12}, Next: cursor},
		{Deleted: map[string]int64{}, Next: cursor},
		{Deleted: map[string]int64{"workers": 3}, Kept: 4},
		{},
	}}
	r := &Reconciler{Store: p, HistoryRetention: age}
	storetest.Listened(t, st, now, store.HistoryListening)
	last := time.Duration(0)
	at := func(after time.Duration, swept bool, from store.HistoryCursor) {
		t.Helper()
		storetest.Listened(t, st, now.Add(after), after-last)
		last, p.calls = after, nil
		r.pruneRetentionIfDue(ctx, now.Add(after))
		if len(p.calls) != 1 {
			t.Fatalf("after %v: %d calls", after, len(p.calls))
		}
		if got := p.calls[0]; (got.HistoryRetention == age) != swept || got.HistoryCursor != from {
			t.Fatalf("after %v: %+v", after, got)
		}
	}
	at(0, false, store.HistoryCursor{}) // Nothing is deleted right after a start.
	at(time.Hour, true, store.HistoryCursor{})
	p.err = errors.New("secret detail")
	at(2*time.Hour, true, cursor)
	p.err = nil
	at(3*time.Hour, true, cursor)
	at(4*time.Hour, false, store.HistoryCursor{})
	at(26*time.Hour, false, store.HistoryCursor{})
	at(27*time.Hour, true, store.HistoryCursor{})

	events, err := st.ListAudit(ctx, 10)
	if err != nil || len(events) != 4 {
		t.Fatalf("%d audit entries, %v", len(events), err)
	}
	for i, want := range []struct{ result, detail string }{
		{"ok", "deleted: nothing"}, {"ok", "deleted: workers: 3. Kept because still needed or unreadable: 4."},
		{"error", "Part of the clean-up failed"}, {"ok", "deleted: workers: 12."},
	} {
		if e := events[i]; e.Action != "prune_history" || e.Result != want.result || !strings.Contains(e.SafeDetail, want.detail) || strings.Contains(e.SafeDetail, "secret") {
			t.Errorf("entry %d: %+v", i, e)
		}
	}
}

func TestHistoryIsKeptWithoutTheSetting(t *testing.T) {
	ctx := t.Context()
	for _, unset := range []time.Duration{0, -1} {
		st, err := store.OpenSQLite(":memory:")
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if err := st.UpsertWorker(ctx, core.Worker{ID: "w", State: core.WorkerDeleted}); err != nil {
			t.Fatal(err)
		}
		p := &historyPruner{SQLite: st}
		r := &Reconciler{Store: p, HistoryRetention: unset}
		now := time.Now()
		for day := range 3 {
			r.pruneRetentionIfDue(ctx, now.AddDate(0, 0, day))
			if p.calls[day].HistoryRetention != 0 {
				t.Fatalf("%v: %+v", unset, p.calls[day])
			}
		}
		if events, err := st.ListAudit(ctx, 10); err != nil || len(events) != 0 {
			t.Fatalf("%v, %v", events, err)
		}
	}
}

// historyClock runs the hourly retention pass with a clock that can be wrong.
type historyClock struct {
	*testing.T
	st  *store.SQLite
	r   *Reconciler
	now time.Time
	log bytes.Buffer
}

// newHistoryClock has a store with 200 workers that finished an hour ago, and a
// control plane that has been running for two days.
func newHistoryClock(t *testing.T) *historyClock {
	st, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	c := &historyClock{T: t, st: st, now: time.Now().UTC()}
	log.SetOutput(&c.log)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	done := c.now.Add(-time.Hour)
	for i := range 200 {
		if err := st.UpsertWorker(t.Context(), core.Worker{ID: fmt.Sprint(i), PoolID: "p", State: core.WorkerDeleted, CleanupOutcome: core.CleanupOutcomeRemoved,
			CreatedAt: done, CompletedAt: done, UpdatedAt: done}); err != nil {
			t.Fatal(err)
		}
	}
	storetest.Listened(t, st, c.now, 48*time.Hour)
	c.start()
	return c
}

func (c *historyClock) start() {
	c.r = &Reconciler{Store: c.st, HistoryRetention: 200 * 24 * time.Hour}
}

// run lets the control plane run for the given number of hours.
func (c *historyClock) run(hours int) {
	c.Helper()
	for range hours {
		c.now = c.now.Add(time.Hour)
		storetest.Listened(c, c.st, c.now, time.Hour)
		c.r.pruneRetentionIfDue(c.Context(), c.now)
	}
}

func (c *historyClock) want(workers, heldBack int) {
	c.Helper()
	left, err := c.st.ListWorkers(c.Context())
	if err != nil {
		c.Fatal(err)
	}
	if got := strings.Count(c.log.String(), "deleting nothing yet"); len(left) != workers || got != heldBack {
		c.Fatalf("%d workers left, want %d; held back %d times, want %d\n%s", len(left), workers, got, heldBack, c.log.String())
	}
}

func TestWrongClockAtStartDeletesNoRecentHistory(t *testing.T) {
	c := newHistoryClock(t)
	c.now = c.now.AddDate(1, 0, 0)
	c.r.pruneRetentionIfDue(t.Context(), c.now) // before the API has recorded that it is listening
	storetest.Listened(t, c.st, c.now, 0)
	c.run(19)
	c.want(200, 1)
	// Correcting the clock within 20 hours saves everything.
	corrected := c.now.AddDate(-1, 0, 0)
	wrong := c.now
	c.now = corrected
	storetest.Listened(t, c.st, c.now, 0)
	c.start()
	c.run(48)
	c.want(200, 2)
	// Only a clock that stays wrong gets past this.
	c.now = wrong.AddDate(1, 0, 0)
	storetest.Listened(t, c.st, c.now, 0)
	c.start()
	c.run(21)
	c.want(50, 3)
}

func TestClockJumpWhileRunningDeletesNoRecentHistory(t *testing.T) {
	for _, before := range []int{1, 2, 24, 25, 26} { // The sweeps are due after 1 and 25 hours.
		c := newHistoryClock(t)
		c.r.pruneRetentionIfDue(t.Context(), c.now)
		c.run(before)
		c.want(200, 0)
		c.now = c.now.AddDate(1, 0, 0)
		c.r.pruneRetentionIfDue(t.Context(), c.now)
		storetest.Listened(t, c.st, c.now, 0)
		c.run(19)
		c.want(200, 1)
	}
}

func TestHistorySweepNeedsTimeWithoutABreak(t *testing.T) {
	for away, sweeps := range map[time.Duration][3]int{
		core.ListeningGap:               {1, 1, 1},
		core.ListeningGap + time.Second: {0, 0, 1},
	} {
		c := newHistoryClock(t)
		c.now = c.now.Add(away)
		storetest.Listened(t, c.st, c.now, 0)
		c.start()
		c.r.pruneRetentionIfDue(t.Context(), c.now)
		for i, hours := range []int{1, 18, 1} {
			c.run(hours)
			if got := strings.Count(c.log.String(), "Older than 200 days"); got != sweeps[i] {
				t.Fatalf("away for %v, part %d: %d sweeps, want %d\n%s", away, i, got, sweeps[i], c.log.String())
			}
		}
	}
}

// Without a known listening time, the clock can't be judged.
func TestHistoryIsKeptWithoutListeningTime(t *testing.T) {
	c := newHistoryClock(t)
	for i, st := range []store.Store{unreadableListening{c.st}, struct {
		store.Store
		store.RetentionPruner
	}{c.st, c.st}} {
		c.start()
		c.r.Store = st
		c.now = c.now.AddDate(1, 0, 0)
		storetest.Listened(t, c.st, c.now, 48*time.Hour)
		c.r.pruneRetentionIfDue(t.Context(), c.now)
		c.run(3)
		c.want(200, i+1)
	}
	if got := strings.Count(c.log.String(), "the clock is not trusted"); got != 8 {
		t.Fatalf("%d log lines\n%s", got, c.log.String())
	}
}

// A control plane that stops every night still deletes old history.
func TestHistorySweepRunsDespiteNightlyStops(t *testing.T) {
	c := newHistoryClock(t)
	c.now = c.now.AddDate(0, 0, 250) // Now the workers really are old.
	for range 2 {
		c.now = c.now.Add(6 * time.Minute)
		storetest.Listened(t, c.st, c.now, 0)
		c.start()
		c.r.pruneRetentionIfDue(t.Context(), c.now)
		c.run(23)
	}
	c.want(50, 2)
}
