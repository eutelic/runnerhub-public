package main

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/actions/scaleset"
)

type recordingJobAcquirer struct {
	requested []int64
	err       error
	acquired  []int64
	calls     int
}

func (a *recordingJobAcquirer) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	a.calls++
	a.requested = append([]int64(nil), ids...)
	return a.acquired, a.err
}

func TestScaleV05AcquiresAvailableJobs(t *testing.T) {
	acquirer := &recordingJobAcquirer{}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			nil,
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: -1}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 102}},
		},
	}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatal(err)
	}
	if acquirer.calls != 1 || !reflect.DeepEqual(acquirer.requested, []int64{101, 102}) {
		t.Fatalf("acquired %v in %d calls; want 101 and 102 once", acquirer.requested, acquirer.calls)
	}
}

type cancelingJobAcquirer struct {
	cancel context.CancelFunc
}

func (a cancelingJobAcquirer) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	a.cancel()
	return append([]int64(nil), ids...), nil
}

func TestScaleV05DoesNotAcknowledgeCanceledAcquisition(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &scaler{jobs: cancelingJobAcquirer{cancel: cancel}}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(ctx, message); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled acquisition must not acknowledge delivery: %v", err)
	}
}

// Some GitHub adapters report a successful acquisition with a nil ID slice.
// Cancellation still makes the delivery uncertain and must not acknowledge it.
func TestScaleV05DoesNotAcknowledgeCanceledNilResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	acquirer := &cancelingNilResultAcquirer{cancel: cancel}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(ctx, message); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled nil-result acquisition must not acknowledge delivery: %v", err)
	}
}

// A complete explicit GitHub response cannot acknowledge a delivery after its
// context has been canceled; the caller must retain redelivery semantics.
func TestScaleV05DoesNotAcknowledgeCanceledExplicitResult(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &scaler{jobs: cancelingJobAcquirer{cancel: cancel}}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(ctx, message); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled explicit acquisition must not acknowledge delivery: %v", err)
	}
}

type cancelingNilResultAcquirer struct {
	cancel context.CancelFunc
}

func (a *cancelingNilResultAcquirer) AcquireJobs(_ context.Context, _ []int64) ([]int64, error) {
	a.cancel()
	return nil, nil
}

func TestScaleV05RejectsValidDemandWithoutAcquirer(t *testing.T) {
	s := &scaler{}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			nil,
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 0}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(context.Background(), message); err == nil {
		t.Fatal("valid acquisition demand without an acquirer must fail, not acknowledge the delivery")
	}
}

// Repeated notifications in one delivery are one GitHub acquisition request.
// An explicit response containing each unique ID must therefore be complete.
func TestScaleV05AcceptsUniqueAcquisitionForDuplicateNotifications(t *testing.T) {
	acquirer := &recordingJobAcquirer{acquired: []int64{202, 101}}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 202}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 202}},
		},
	}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatalf("unique acquisition must satisfy duplicate notifications: %v", err)
	}
	if acquirer.calls != 1 || !reflect.DeepEqual(acquirer.requested, []int64{101, 202}) {
		t.Fatalf("acquired %v in %d calls; want one acquisition for each unique ID", acquirer.requested, acquirer.calls)
	}
}

// Invalid notifications must not become acquisition requests or make a valid
// explicit GitHub response appear partial.
func TestScaleV05MixedInvalidAndDuplicateNotifications(t *testing.T) {
	acquirer := &recordingJobAcquirer{acquired: []int64{202, 101}}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			nil,
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 0}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: -7}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 202}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatalf("valid unique acquisitions should satisfy mixed delivery: %v", err)
	}
	if acquirer.calls != 1 || !reflect.DeepEqual(acquirer.requested, []int64{101, 202}) {
		t.Fatalf("requested %v in %d calls; want only unique positive IDs in first-seen order", acquirer.requested, acquirer.calls)
	}
}

// A job cancelled between the offer and the acquisition is missing from GitHub's
// response every time. Refusing the delivery would redeliver it forever.
func TestScaleV05AcknowledgesPartialAcquisition(t *testing.T) {
	for _, tc := range []struct {
		name      string
		responses [][]int64
		requests  [][]int64
	}{
		{"cancelled job", [][]int64{{101}, {}}, [][]int64{{101, 102}, {102}}},
		{"already acquired redelivery", [][]int64{{}, {}}, [][]int64{{101, 102}, {101, 102}}},
		{"temporary omission", [][]int64{{102}, {101}}, [][]int64{{101, 102}, {101}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			acquirer := &scriptedJobAcquirer{responses: tc.responses}
			s := &scaler{jobs: acquirer, logger: slog.New(slog.DiscardHandler)}
			if err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
				JobAvailableMessages: []*scaleset.JobAvailable{
					{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
					{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 102}},
				},
			}); err != nil {
				t.Fatalf("delivery was not acknowledged: %v", err)
			}
			if !reflect.DeepEqual(acquirer.requests, tc.requests) {
				t.Fatalf("requests = %v, want %v", acquirer.requests, tc.requests)
			}
		})
	}
}

type scriptedJobAcquirer struct{ responses, requests [][]int64 }

func (a *scriptedJobAcquirer) AcquireJobs(_ context.Context, ids []int64) ([]int64, error) {
	a.requests = append(a.requests, ids)
	next := a.responses[0]
	a.responses = a.responses[1:]
	return next, nil
}

func TestScaleV05RejectsUnexpectedAcquisitionID(t *testing.T) {
	acquirer := &recordingJobAcquirer{acquired: []int64{101, 999}}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(context.Background(), message); err == nil {
		t.Fatal("unexpected acquired job ID must not acknowledge the delivery")
	}
}

func TestScaleV05RejectsDuplicateAcquisitionID(t *testing.T) {
	acquirer := &recordingJobAcquirer{acquired: []int64{101, 101, 102}}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 102}},
		},
	}
	if err := s.Scale(context.Background(), message); err == nil {
		t.Fatal("duplicate acquired job ID must not acknowledge the delivery")
	}
	acquirer.acquired = []int64{101, 102}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatalf("redelivery with unique acquired IDs should succeed: %v", err)
	}
	if acquirer.calls != 2 {
		t.Fatalf("expected two acquisition attempts, got %d", acquirer.calls)
	}
}

func TestScaleV05AcceptsCompleteAcquisitionInDifferentOrder(t *testing.T) {
	acquirer := &recordingJobAcquirer{acquired: []int64{102, 101}}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 102}},
		},
	}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatalf("complete GitHub acquisition is order-independent: %v", err)
	}
	if acquirer.calls != 1 || !reflect.DeepEqual(acquirer.requested, []int64{101, 102}) {
		t.Fatalf("requested %v in %d calls; want first-seen order", acquirer.requested, acquirer.calls)
	}
}

func TestScaleV05AcquisitionErrorOverridesReturnedIDs(t *testing.T) {
	failed := errors.New("GitHub acquisition failed after partial response")
	acquirer := &recordingJobAcquirer{acquired: []int64{101}, err: failed}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(context.Background(), message); !errors.Is(err, failed) {
		t.Fatalf("GitHub error must prevent acknowledgment even with matching IDs: %v", err)
	}
}

func TestScaleV05AcquiresAgainOnSeparateDelivery(t *testing.T) {
	acquirer := &recordingJobAcquirer{}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 102}},
		},
	}
	for delivery := 1; delivery <= 2; delivery++ {
		if err := s.Scale(context.Background(), message); err != nil {
			t.Fatal(err)
		}
		if acquirer.calls != delivery || !reflect.DeepEqual(acquirer.requested, []int64{101, 102}) {
			t.Fatalf("delivery %d: acquired %v in %d calls; want one ordered acquisition per delivery", delivery, acquirer.requested, acquirer.calls)
		}
	}
}

func TestScaleV05SkipsInvalidIDsWithoutAcquirer(t *testing.T) {
	s := &scaler{}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			nil,
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 0}},
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: -1}},
		},
	}
	if err := s.Scale(context.Background(), message); err != nil {
		t.Fatalf("invalid-only delivery should not require an acquirer: %v", err)
	}
}

func TestScaleV05PreservesRedeliveryWhenAcquireFails(t *testing.T) {
	failed := errors.New("temporary GitHub assignment failure")
	s := &scaler{jobs: &recordingJobAcquirer{err: failed}}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 77}},
		},
	}
	if err := s.Scale(context.Background(), message); !errors.Is(err, failed) {
		t.Fatalf("Scale must return acquisition errors to prevent message acknowledgment: %v", err)
	}
}

func TestScaleV05DoesNotCallAcquirerWhenAlreadyCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	acquirer := &recordingJobAcquirer{}
	s := &scaler{jobs: acquirer}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}
	if err := s.Scale(ctx, message); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delivery must fail without acknowledgment: %v", err)
	}
	if acquirer.calls != 0 {
		t.Fatalf("canceled delivery called GitHub acquisition %d times", acquirer.calls)
	}
}

func TestScaleV05DoesNotAcknowledgeJobsWithoutClient(t *testing.T) {
	s := &scaler{}
	message := &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 8}},
		},
	}
	if err := s.Scale(context.Background(), message); err == nil {
		t.Fatal("jobs must not be acknowledged when no acquisition client is configured")
	}
}

func TestScaleV05IgnoresEmptyPollAndDoesNotAcquireEmptyJobs(t *testing.T) {
	acquirer := &recordingJobAcquirer{}
	s := &scaler{jobs: acquirer}
	if err := s.Scale(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		JobAvailableMessages: []*scaleset.JobAvailable{nil},
	}); err != nil {
		t.Fatal(err)
	}
	if acquirer.calls != 0 {
		t.Fatalf("unexpected acquisition on empty messages: %d", acquirer.calls)
	}
}

func TestScaleRetriesAssignedDemandOnEmptyPollAfterCapacityReturns(t *testing.T) {
	const pool = "pool-docker"
	var capacity, controllerUnavailable atomic.Bool
	var active atomic.Pointer[workerResponse]
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/workers":
			if controllerUnavailable.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			var workers []workerResponse
			if existing := active.Load(); existing != nil {
				workers = append(workers, *existing)
			}
			_ = json.NewEncoder(w).Encode(workers)
		case "/api/v1/pools/" + pool + "/scale-admission":
			_ = json.NewEncoder(w).Encode(scaleAdmissionResponse{Verified: true})
		case "/api/v1/pools/" + pool + "/health":
			_ = json.NewEncoder(w).Encode(poolHealthResponse{Healthy: capacity.Load()})
		case "/api/v1/pools/" + pool + "/scale-workers":
			var request workerResponse
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			request.ID, request.PoolID, request.State = "worker-1", pool, "provisioning"
			active.Store(&request)
			_ = json.NewEncoder(w).Encode(request)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	gh := &fakeScaleSetRunnerClient{jit: &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner: &scaleset.RunnerReference{ID: 123}, EncodedJITConfig: "jit",
	}}
	s := &scaler{max: 1, github: gh, logger: slog.Default(), hub: runnerHubClient{
		base: srv.URL, poolID: pool, http: srv.Client(),
	}}
	scale := func(message *scaleset.RunnerScaleSetMessage, wantJITCalls int) {
		t.Helper()
		if err := s.Scale(context.Background(), message); err != nil {
			t.Fatal(err)
		}
		if gh.generateCalls != wantJITCalls {
			t.Fatalf("generated %d JIT runners, want %d", gh.generateCalls, wantJITCalls)
		}
	}
	demand := &scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1}}
	scale(demand, 0)
	controllerUnavailable.Store(true)
	scale(nil, 0) // No message to acknowledge, so a temporary error leaves the session open.
	controllerUnavailable.Store(false)
	capacity.Store(true)
	scale(nil, 1)
	scale(nil, 1) // The stored worker already covers the assigned job.
	s = &scaler{max: 1, github: gh, logger: slog.Default(), hub: s.hub}
	scale(demand, 1) // Redelivery after restart must see the same provisioning reservation.
	scale(&scaleset.RunnerScaleSetMessage{Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 0}}, 1)
	active.Store(nil)
	scale(nil, 1)    // GitHub's cancellation or requeue clears demand before the slot is free.
	scale(demand, 2) // GitHub can assign work again after the slot becomes free.
	active.Store(nil)
	scale(&scaleset.RunnerScaleSetMessage{}, 2)
	scale(nil, 2) // A newer message without counts invalidates the previous demand.
}
