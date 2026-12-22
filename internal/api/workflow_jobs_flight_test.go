package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/githubrunner"
)

// A caller that goes away must not cancel the shared lookup other callers wait on.
func TestWorkflowJobsFlightSurvivesLeaderCancellation(t *testing.T) {
	s := &Service{}
	release := make(chan struct{})
	started := make(chan struct{})
	fetch := func(ctx context.Context) ([]githubrunner.WorkflowJob, error) {
		close(started)
		select {
		case <-release:
			return []githubrunner.WorkflowJob{{ID: 7}}, nil
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderErr := make(chan error, 1)
	go func() {
		_, err := s.cachedWorkflowJobsWithFetch(leaderCtx, "k", fetch)
		leaderErr <- err
	}()
	<-started
	waiter := make(chan []githubrunner.WorkflowJob, 1)
	go func() {
		jobs, err := s.cachedWorkflowJobsWithFetch(context.Background(), "k", func(context.Context) ([]githubrunner.WorkflowJob, error) {
			t.Error("waiter must join the existing flight, not start a new fetch")
			return nil, nil
		})
		if err != nil {
			t.Errorf("waiter error: %v", err)
		}
		waiter <- jobs
	}()
	cancelLeader()
	if err := <-leaderErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("leader error = %v, want context.Canceled", err)
	}
	close(release)
	select {
	case jobs := <-waiter:
		if len(jobs) != 1 || jobs[0].ID != 7 {
			t.Fatalf("waiter jobs = %+v", jobs)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waiter did not receive the shared result")
	}
	// The completed flight populates the cache for later callers.
	jobs, err := s.cachedWorkflowJobsWithFetch(context.Background(), "k", func(context.Context) ([]githubrunner.WorkflowJob, error) {
		return nil, errors.New("should be served from cache")
	})
	if err != nil || len(jobs) != 1 {
		t.Fatalf("cached read = %+v, %v", jobs, err)
	}
}
