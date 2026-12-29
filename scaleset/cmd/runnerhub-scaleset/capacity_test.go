package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

type capacityUpdates struct {
	mu     sync.Mutex
	values []int
	signal chan int
}

func (c *capacityUpdates) SetMaxRunners(n int) {
	c.mu.Lock()
	c.values = append(c.values, n)
	c.mu.Unlock()
	select {
	case c.signal <- n:
	default:
	}
}

func TestAdvertisedCapacityRequiresControllerEvidence(t *testing.T) {
	var response atomic.Value
	response.Store(`{"healthy":true,"capacityLimit":2}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/pools/other/health" {
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprint(w, response.Load().(string))
	}))
	defer srv.Close()
	hub := runnerHubClient{base: srv.URL, poolID: "other", http: srv.Client()}

	got, err := hub.advertisedCapacity(context.Background(), 10)
	if err != nil || got != 2 {
		t.Fatalf("physical cap=%d, err=%v", got, err)
	}
	got, err = hub.advertisedCapacity(context.Background(), 1)
	if err != nil || got != 1 {
		t.Fatalf("pool cap=%d, err=%v", got, err)
	}
	response.Store(`{"healthy":false,"capacityLimit":0}`)
	got, err = hub.advertisedCapacity(context.Background(), 10)
	if err != nil || got != 0 {
		t.Fatalf("zero-capacity host=%d, err=%v", got, err)
	}
	response.Store(`{"healthy":true}`)
	if _, err := hub.advertisedCapacity(context.Background(), 10); err == nil ||
		!strings.Contains(err.Error(), "update the control plane") {
		t.Fatalf("missing capacity field should fail closed: %v", err)
	}
	response.Store(`{"healthy":true,"capacityLimit":-1}`)
	if _, err := hub.advertisedCapacity(context.Background(), 10); err == nil ||
		!strings.Contains(err.Error(), "negative") {
		t.Fatalf("negative capacity should fail closed: %v", err)
	}
}

func TestCapacityRefreshUpdatesWithoutSessionRestart(t *testing.T) {
	var current atomic.Int64
	current.Store(1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprintf(w, `{"healthy":true,"capacityLimit":%d}`, current.Load())
	}))
	defer srv.Close()
	hub := runnerHubClient{base: srv.URL, poolID: "pool", http: srv.Client()}
	updates := &capacityUpdates{signal: make(chan int, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshAdvertisedCapacity(ctx, hub, 4, updates, 1, 5*time.Millisecond)
	}()

	current.Store(3)
	select {
	case observed := <-updates.signal:
		if observed != 3 {
			t.Fatalf("refreshed capacity=%d, want 3", observed)
		}
	case <-time.After(time.Second):
		t.Fatal("listener did not raise capacity after host became available")
	}
	current.Store(0)
	select {
	case observed := <-updates.signal:
		if observed != 0 {
			t.Fatalf("reduced capacity=%d, want 0", observed)
		}
	case <-time.After(time.Second):
		t.Fatal("listener did not remove unavailable capacity")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("capacity reconciliation did not stop on cancellation")
	}
}

func TestCapacityRefreshFailsClosedAndRecovers(t *testing.T) {
	var unavailable atomic.Bool
	unavailable.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if unavailable.Load() {
			http.Error(w, "temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprint(w, `{"healthy":true,"capacityLimit":3}`)
	}))
	defer srv.Close()
	hub := runnerHubClient{base: srv.URL, poolID: "pool", http: srv.Client()}
	updates := &capacityUpdates{signal: make(chan int, 8)}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		refreshAdvertisedCapacity(ctx, hub, 5, updates, 2, 5*time.Millisecond)
	}()

	select {
	case observed := <-updates.signal:
		if observed != 0 {
			t.Fatalf("unavailable control plane retained capacity %d, want zero", observed)
		}
	case <-time.After(time.Second):
		t.Fatal("failed capacity refresh did not withdraw stale advertised capacity")
	}

	unavailable.Store(false)
	select {
	case observed := <-updates.signal:
		if observed != 3 {
			t.Fatalf("recovered capacity=%d, want 3", observed)
		}
	case <-time.After(time.Second):
		t.Fatal("fresh controller evidence did not restore advertised capacity")
	}

	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("capacity reconciliation did not stop on cancellation")
	}
}

func TestCapacityRefreshReplacesStaleCeilingsAcrossPartialSnapshots(t *testing.T) {
	// A pool with no spare slots can still have reserved workers. The
	// controller's explicit limit remains authoritative even when unhealthy.
	snapshots := []string{
		`{"healthy":true,"capacityLimit":9}`, // already capped at four
		`{"healthy":false,"capacityLimit":2}`,
		`{"healthy":true}`,
		`{"healthy":true,"capacityLimit":null}`,
		`{"capacityLimit":8}`,
		`{"capacityLimit":1,"healthy":"invalid"}`, // decode error after reading the limit
		`{"healthy":true,"capacityLimit":1}`,
		`{"healthy":true,"capacityLimit":-1}`,
		`{"healthy":true,"capacityLimit":6}`,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(requests.Add(1)) - 1
		if i >= len(snapshots) {
			// The next poll proves the last snapshot has been applied.
			cancel()
			return
		}
		_, _ = fmt.Fprint(w, snapshots[i])
	}))
	defer srv.Close()

	hub := runnerHubClient{base: srv.URL, poolID: "pool", http: srv.Client()}
	updates := &capacityUpdates{}
	refreshAdvertisedCapacity(ctx, hub, 4, updates, 4, time.Millisecond)
	if ctx.Err() != context.Canceled {
		t.Fatalf("timed out after %d health requests", requests.Load())
	}
	if want := []int{2, 0, 4, 0, 1, 0, 4}; !slices.Equal(updates.values, want) {
		t.Fatalf("capacity updates = %v, want %v", updates.values, want)
	}
}

func TestCapacityChangeDuringBrokerPoll(t *testing.T) {
	for _, tc := range []struct {
		kind     string
		assigned int
	}{{"repoll", 0}, {"repoll", 1}, {"delivery", 0}, {"failure", 1}, {"shutdown", 0}} {
		kind, assigned := tc.kind, tc.assigned
		t.Run(fmt.Sprintf("%s with %d assigned", kind, assigned), func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			next := &scaleset.RunnerScaleSetMessage{MessageID: 23}
			failure := errors.New("broker error")
			calls := 0
			p := &capacityPoller{assigned: func() int { return assigned }, capacity: assigned}
			p.Client = testPoll{get: func(poll context.Context, id, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
				calls++
				if id != 22 || calls > 2 || capacity != assigned+calls-1 {
					t.Fatalf("poll %d: cursor=%d capacity=%d", calls, id, capacity)
				}
				if calls == 2 {
					return next, nil
				}
				p.SetMaxRunners(assigned)
				if poll.Err() != nil {
					t.Fatal("unchanged capacity interrupted poll")
				}
				p.SetMaxRunners(assigned + 1)
				if poll.Err() == nil {
					t.Fatal("old poll still active")
				}
				switch kind {
				case "delivery":
					return next, nil
				case "failure":
					return nil, failure
				case "shutdown":
					stop()
				}
				return nil, poll.Err()
			}}
			msg, err := p.GetMessage(ctx, 22, 3)
			switch kind {
			case "failure":
				if err != failure || calls != 1 {
					t.Fatalf("polls=%d error=%v", calls, err)
				}
			case "shutdown":
				if !errors.Is(err, context.Canceled) || calls != 1 {
					t.Fatalf("polls=%d error=%v", calls, err)
				}
			default:
				if msg != next || err != nil || (calls == 2) != (kind == "repoll") {
					t.Fatalf("polls=%d delivery=%v error=%v", calls, msg, err)
				}
			}
		})
	}
}

func TestCapacityRiseLeavesPollWithFreeSlotOpen(t *testing.T) {
	p := &capacityPoller{assigned: func() int { return 1 }, capacity: 2}
	p.Client = testPoll{get: func(poll context.Context, _, capacity int) (*scaleset.RunnerScaleSetMessage, error) {
		p.SetMaxRunners(3)
		if capacity != 2 || poll.Err() != nil {
			t.Errorf("capacity=%d poll error=%v", capacity, poll.Err())
		}
		return nil, nil
	}}
	if _, err := p.GetMessage(t.Context(), 22, 3); err != nil {
		t.Fatal(err)
	}
}
