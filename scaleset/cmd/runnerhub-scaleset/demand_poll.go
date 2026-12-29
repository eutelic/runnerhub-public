package main

import (
	"context"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

const (
	assignedDemandRetryInterval  = 10 * time.Second
	assignedDemandAttemptTimeout = 30 * time.Second
)

// The SDK runs GetMessage between serialized Scale callbacks, after the
// previous delivery has been acknowledged. Keep one broker poll in flight
// while the same listener goroutine retries unmet assigned demand. No extra
// GitHub polls, synthetic deliveries or acknowledgements are needed.
type demandPoller struct {
	listener.Client
	scaler *scaler
}

func (p *demandPoller) waitingForCapacity() bool {
	s := p.scaler
	return s.hasAssignedStats && s.count() < desiredRunnerTarget(0, s.max, s.lastAssignedJobs)
}

// A worker counted at the last delivery can disappear before its job
// starts. Check again until GitHub reports all assignments running.
func (p *demandPoller) shouldCheckWorkers() bool {
	s := p.scaler
	return s.hasAssignedStats && (s.lastAssignedJobs > s.lastRunningJobs || p.waitingForCapacity())
}

func (p *demandPoller) GetMessage(ctx context.Context, lastMessageID, maxCapacity int) (*scaleset.RunnerScaleSetMessage, error) {
	if !p.shouldCheckWorkers() {
		return p.Client.GetMessage(ctx, lastMessageID, maxCapacity)
	}
	type result struct {
		message *scaleset.RunnerScaleSetMessage
		err     error
	}
	preflight, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan result, 1)
	go func() {
		msg, err := p.Client.GetMessage(ctx, lastMessageID, maxCapacity)
		stop()
		done <- result{msg, err}
	}()

	retryDone := make(chan error, 1)
	retryInFlight := false
	timer := time.NewTimer(assignedDemandRetryInterval)
	defer timer.Stop()
	for {
		select {
		case r := <-done:
			if retryInFlight {
				<-retryDone
			}
			return r.message, r.err
		case err := <-retryDone:
			retryInFlight = false
			if err != nil && preflight.Err() == nil {
				p.scaler.logger.Warn("retry assigned demand during long poll", "pool", p.scaler.hub.poolID, "failure", listenerFailureSummary(err))
			}
			// Always join the poll before returning ownership to the SDK,
			// including during shutdown.
			if preflight.Err() == nil && p.shouldCheckWorkers() {
				timer.Reset(assignedDemandRetryInterval)
			}
		case <-timer.C:
			// Cancellation can precede broker cleanup. Join the poll
			// without starting another controller request.
			if preflight.Err() != nil || retryInFlight {
				continue
			}
			retryInFlight = true
			go func() {
				retryDone <- p.retry(ctx, preflight)
			}()
		}
	}
}

// Retry only assigned work. Warm provisioning and retirement wait for the
// normal SDK callback. Re-read controller ownership before every attempt.
func (p *demandPoller) retry(ctx, preflight context.Context) error {
	attemptCtx, cancelAttempt := context.WithTimeout(preflight, assignedDemandAttemptTimeout)
	defer cancelAttempt()
	s := p.scaler
	if err := s.syncActiveWorkers(attemptCtx); err != nil {
		return err
	}
	if !p.waitingForCapacity() {
		s.clearAdmissionDemand(ctx)
		return nil
	}
	health, err := s.hub.poolHealth(attemptCtx)
	if err != nil {
		return err
	}
	target := desiredRunnerTarget(0, s.max, s.lastAssignedJobs)
	_, err = s.provisionRunners(ctx, attemptCtx, health, target, target)
	return err
}
