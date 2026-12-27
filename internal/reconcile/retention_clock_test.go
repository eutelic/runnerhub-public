package reconcile

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/store/storetest"
)

// ageClock counts what the default clean-up deletes.
type ageClock struct {
	*historyClock
	*store.SQLite
	deleted store.RetentionPruneResult
}

func (c *ageClock) PruneRetention(ctx context.Context, now time.Time, opts store.RetentionOptions) (store.RetentionPruneResult, error) {
	res, err := c.SQLite.PruneRetention(ctx, now, opts)
	c.deleted.AuditEventsDeleted += res.AuditEventsDeleted
	c.deleted.ProviderDeleteResultsDeleted += res.ProviderDeleteResultsDeleted
	c.deleted.JobDiagnosticsCleared += res.JobDiagnosticsCleared
	return res, err
}

// newAgeClock has 20 fresh records of every kind that the default clean-up
// deletes by age, and a control plane that has been running for two days.
func newAgeClock(t *testing.T) *ageClock {
	c := &ageClock{historyClock: newHistoryClock(t)}
	c.SQLite = c.st
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(c.st.UpsertHost(ctx, core.Host{ID: "h", Provider: "docker"}))
	for i := range 20 {
		id := fmt.Sprint("job", i)
		w := core.Worker{ID: id, HostID: "h", ProviderID: "docker", ProviderHandle: id, State: core.WorkerCleanupPending}
		must(c.st.UpsertWorker(ctx, w))
		must(c.st.EnqueueCommand(ctx, "h", agent.Command{ID: id, WorkerID: id, Type: agent.CommandDelete, Provider: "docker", Handle: &provider.WorkerHandle{HostID: "h", ProviderID: id}, CreatedAt: c.now}))
		if ok, err := c.st.RecordProviderDeleteResult(ctx, id, "h", id, core.AuditEvent{Action: "provider_delete_result", ResourceType: "worker", ResourceID: id, CreatedAt: c.now}); err != nil || !ok {
			t.Fatal(ok, err)
		}
		must(c.st.AckCommand(ctx, id, c.now))
		w.State, w.JobDiagnostics = core.WorkerDeleted, &core.JobDiagnostics{RunnerLog: "tail", CapturedAt: c.now}
		must(c.st.UpsertWorker(ctx, w))
		must(c.st.AppendAudit(ctx, core.AuditEvent{Action: "test", ResourceType: "pool", ResourceID: "p", CreatedAt: c.now}))
	}
	c.restart()
	return c
}

func (c *ageClock) restart() {
	c.r = &Reconciler{Store: c}
}

func (c *ageClock) wantDeleted(audit, results, diagnostics int64, heldBack int) {
	c.Helper()
	got := strings.Count(c.log.String(), "everything by age yet")
	if want := (store.RetentionPruneResult{AuditEventsDeleted: audit, ProviderDeleteResultsDeleted: results, JobDiagnosticsCleared: diagnostics}); fmt.Sprint(c.deleted) != fmt.Sprint(want) || got != heldBack {
		c.Fatalf("deleted %+v, want %+v; held back %d times, want %d\n%s", c.deleted, want, got, heldBack, c.log.String())
	}
}

func TestWrongClockDeletesNothingByAge(t *testing.T) {
	for _, running := range []bool{false, true} {
		c := newAgeClock(t)
		if running {
			c.r.pruneRetentionIfDue(t.Context(), c.now)
			c.run(3)
		}
		right := c.now
		c.now = right.AddDate(1, 0, 0)
		c.r.pruneRetentionIfDue(t.Context(), c.now) // before the API has recorded that it is listening
		storetest.Listened(t, c.st, c.now, 0)
		c.run(5)
		c.wantDeleted(0, 0, 0, 1)
		// Correcting the clock saves everything.
		c.now = right.Add(5 * time.Hour)
		storetest.Listened(t, c.st, c.now, 0)
		c.restart()
		c.run(24)
		c.wantDeleted(0, 0, 0, 2)
		// Only a clock that stays wrong gets past this.
		c.now = c.now.AddDate(1, 0, 0)
		storetest.Listened(t, c.st, c.now, 0)
		c.restart()
		c.run(6)
		c.wantDeleted(20, 20, 20, 3)
		c.run(13)
		c.wantDeleted(20, 20, 20, 3)
		c.run(1)
		c.wantDeleted(40, 20, 20, 3)
	}
}

// A machine that only runs during the day still deletes old records, except for
// general audit entries: those are left to their row limit.
func TestAgeLimitsApplyDespiteNightlyStops(t *testing.T) {
	c := newAgeClock(t)
	c.now = c.now.AddDate(0, 0, 100).Add(16 * time.Hour)
	storetest.Listened(t, c.st, c.now, 0)
	c.r.pruneRetentionIfDue(t.Context(), c.now)
	c.run(5)
	c.wantDeleted(0, 0, 0, 1)
	c.run(3)
	c.wantDeleted(20, 20, 20, 1)
	c.r.AuditMaxRows = 5
	c.run(1)
	c.wantDeleted(35, 20, 20, 1)
}

// The row limits bound the database while the clock is not trusted.
func TestRowLimitsApplyWithoutTrustedClock(t *testing.T) {
	c := newAgeClock(t)
	c.now = c.now.AddDate(1, 0, 0)
	c.r.AuditMaxRows, c.r.DeleteResultMaxRows = 5, 8
	c.r.pruneRetentionIfDue(t.Context(), c.now)
	c.wantDeleted(15, 12, 0, 1)
}

func TestAgeLimitsNeedAListeningTime(t *testing.T) {
	c := newAgeClock(t)
	c.now = c.now.AddDate(1, 0, 0)
	storetest.Listened(t, c.st, c.now, 48*time.Hour)
	c.r.Store = struct {
		unreadableListening
		store.RetentionPruner
	}{unreadableListening{c.st}, c}
	c.r.pruneRetentionIfDue(t.Context(), c.now)
	c.wantDeleted(0, 0, 0, 1)
	c.restart()
	c.r.pruneRetentionIfDue(t.Context(), c.now)
	c.wantDeleted(40, 20, 20, 1)
}
