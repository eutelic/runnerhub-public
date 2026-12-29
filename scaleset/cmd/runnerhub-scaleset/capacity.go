package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"
)

// The listener advertises an upper bound, never the pool's theoretical
// concurrency when there is no verified physical host capacity.
func (c runnerHubClient) advertisedCapacity(ctx context.Context, configuredMax int) (int, error) {
	health, err := c.poolHealth(ctx)
	if err != nil {
		return 0, err
	}
	if health.CapacityLimit == nil {
		return 0, errors.New("RunnerHub controller has no capacityLimit field; update the control plane first")
	}
	if *health.CapacityLimit < 0 {
		return 0, fmt.Errorf("invalid negative capacityLimit for pool %q", c.poolID)
	}
	if configuredMax < 0 {
		return 0, errors.New("configured max runners must not be negative")
	}
	return min(*health.CapacityLimit, configuredMax), nil
}

type runnerCapacitySetter interface {
	SetMaxRunners(int)
}

// Check capacity independently of GitHub demand messages so a returning
// host can raise the advertised capacity without restarting the session.
// A failed refresh drops the advertised bound to zero until fresh controller
// evidence returns; an unreachable controller cannot keep stale capacity open.
func refreshAdvertisedCapacity(ctx context.Context, hub runnerHubClient, max int,
	listener runnerCapacitySetter, initial int, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	last := initial
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			current, err := hub.advertisedCapacity(ctx, max)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				slog.Warn("refresh scale-set capacity", "pool", hub.poolID, "error", err)
				current = 0
			}
			if current != last {
				listener.SetMaxRunners(current)
				slog.Info("updated GitHub scale-set capacity", "pool", hub.poolID,
					"previous", last, "current", current)
				last = current
			}
		}
	}
}

// Updating the SDK's maximum only affects the next request. If every job
// slot GitHub knows about is taken, interrupt the open poll when capacity
// rises and use the same session and cursor again. With a free slot GitHub
// can already hand out the next job, so that poll is left alone. A real
// delivery or error racing the update still wins.
type capacityPoller struct {
	listener.Client
	// assigned returns the job count from GitHub's last message. It is only
	// called by GetMessage.
	assigned   func() int
	mu         sync.Mutex
	capacity   int
	advertised int
	cancelFull context.CancelFunc
}

func (p *capacityPoller) SetMaxRunners(n int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.capacity = n
	if n > p.advertised && p.cancelFull != nil {
		p.cancelFull()
	}
}

func (p *capacityPoller) GetMessage(ctx context.Context, lastID, maximum int) (*scaleset.RunnerScaleSetMessage, error) {
	assigned := p.assigned()
	for {
		p.mu.Lock()
		capacity := min(maximum, p.capacity)
		if capacity > assigned || capacity >= maximum {
			p.mu.Unlock()
			return p.Client.GetMessage(ctx, lastID, capacity)
		}
		poll, cancel := context.WithCancel(ctx)
		p.advertised, p.cancelFull = capacity, cancel
		p.mu.Unlock()

		msg, err := p.Client.GetMessage(poll, lastID, capacity)
		p.mu.Lock()
		p.cancelFull = nil
		p.mu.Unlock()
		interrupted := poll.Err() != nil && ctx.Err() == nil && errors.Is(err, context.Canceled)
		cancel()
		if !interrupted {
			return msg, err
		}
	}
}
