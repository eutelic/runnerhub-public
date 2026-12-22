//go:build !localtest

package cireconcile

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

type flakyQuarantineStore struct {
	*store.SQLite
	calls int
}

func (s *flakyQuarantineStore) GetCIWorkflowRunQuarantine(ctx context.Context, repository string, runID int64) (store.CIWorkflowRunQuarantine, error) {
	s.calls++
	if s.calls == 1 {
		return store.CIWorkflowRunQuarantine{}, errors.New("transient store failure")
	}
	return s.SQLite.GetCIWorkflowRunQuarantine(ctx, repository, runID)
}

// A transient quarantine lookup error must not make later workers of the same
// run skip the check and call GitHub despite an active quarantine.
func TestQuarantineLookupErrorFailsClosedForLaterWorkers(t *testing.T) {
	ctx := context.Background()
	sqlite, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer sqlite.Close()
	now := time.Date(2026, 12, 6, 18, 0, 0, 0, time.UTC)
	const repository = "eutelic/runnerhub"
	runs := seedPermissionQuarantines(t, sqlite, now, repository, []int64{701})
	started := now.Add(-time.Hour)
	if err := sqlite.UpsertWorker(ctx, core.Worker{
		ID: "worker-701-b", Repository: repository, WorkflowRunID: 701, WorkflowRunAttempt: 1,
		StartedAt: started, CompletedAt: started.Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	gh := &quarantineTestGitHub{fakeGitHub: fakeGitHub{runs: runs}, runErrors: map[int64]error{}, runCalls: map[int64]int{}}
	rec := &Reconciler{Store: &flakyQuarantineStore{SQLite: sqlite}, GitHub: gh, Lookback: 30 * 24 * time.Hour, Now: func() time.Time { return now }}
	_ = rec.Once(ctx)
	if gh.runCalls[701] != 0 {
		t.Fatalf("GitHub called %d times for a quarantined run after a store error", gh.runCalls[701])
	}
}
