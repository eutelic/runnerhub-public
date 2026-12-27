package agent

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
)

// HostSuspender suspends the machine that the agent runs on.
type HostSuspender interface {
	// Ready returns why the machine cannot or must not be suspended, or nil.
	Ready(context.Context) error
	Suspend(context.Context) error
}

// LocalWorkerCounter is implemented by providers that can tell how many workers
// are left on this machine without asking the control plane.
type LocalWorkerCounter interface {
	CountLocalWorkers(context.Context) (int, error)
}

// SleepConfig is the machine operator's permission to suspend the machine.
type SleepConfig struct {
	Suspender HostSuspender
	// Workers is nil if the provider cannot count its workers. The machine is
	// then never suspended.
	Workers LocalWorkerCounter
	// Status is reported to the control plane: core.IdleSleepAllowed, or why
	// this machine cannot be suspended.
	Status string

	now func() time.Time // nil is the wall clock
}

const (
	sleepCheckTimeout = 15 * time.Second
	// sleepConfirmTimeout bounds the wait for the control plane's permission. It
	// keeps new work away for longer than all the steps after it can take.
	sleepConfirmTimeout = 10 * time.Second
	suspendTimeout      = 15 * time.Second
	// permissionLifetime is how old the control plane's permission may be, by the
	// wall clock. The timeouts above stand still while the machine is suspended.
	permissionLifetime = 30 * time.Second
)

// wallClock has no monotonic reading, which would stand still during a suspend.
func (c *SleepConfig) wallClock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now().Round(0)
}

// NewSleepConfig checks once whether this machine can be suspended at all.
func NewSleepConfig(ctx context.Context, suspender HostSuspender, workers LocalWorkerCounter) *SleepConfig {
	c := &SleepConfig{Suspender: suspender, Workers: workers, Status: core.IdleSleepAllowed}
	ctx, cancel := context.WithTimeout(ctx, sleepCheckTimeout)
	defer cancel()
	if workers == nil {
		c.Status = "not supported with this provider"
	} else if err := suspender.Ready(ctx); err != nil {
		c.Status = safe(err)
	}
	return c
}

// refusal checks everything that can be known without the control plane.
func (c *SleepConfig) refusal(ctx context.Context) error {
	if c == nil || c.Suspender == nil {
		return errors.New("this agent was not started with RUNNERHUB_ALLOW_IDLE_SLEEP=true")
	}
	if c.Workers == nil {
		return errors.New("not supported with this provider")
	}
	ctx, cancel := context.WithTimeout(ctx, sleepCheckTimeout)
	defer cancel()
	if err := c.Suspender.Ready(ctx); err != nil {
		return err
	}
	n, err := c.Workers.CountLocalWorkers(ctx)
	switch {
	case err != nil:
		return fmt.Errorf("the workers on this machine could not be counted: %w", err)
	case n > 0:
		return fmt.Errorf("%d workers are still on this machine", n)
	}
	return nil
}

// capabilities adds the operator's permission to suspend the machine.
func (c *Client) capabilities(ctx context.Context, p provider.Provider) (provider.Capabilities, error) {
	cap, err := p.Capabilities(ctx)
	if err != nil || c.cfg.Sleep == nil {
		return cap, err
	}
	labels := map[string]string{core.IdleSleepTag: c.cfg.Sleep.Status}
	for k, v := range cap.Labels {
		if k != core.IdleSleepTag {
			labels[k] = v
		}
	}
	cap.Labels = labels
	return cap, nil
}

// runSleepHost suspends the machine only if the control plane confirms, after
// this agent has looked for workers, that it still wants that. Any other
// answer, and no answer, leaves the machine awake. The confirmation is asked
// for once: a repeated request could be answered after the first one was used.
func (c *Client) runSleepHost(ctx context.Context, cmd Command) error {
	if renewed, err := c.renewCommandLease(ctx, cmd); err != nil || !renewed {
		return err
	}
	r := CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, At: time.Now().UTC()}
	refusal := c.cfg.Sleep.refusal(ctx)
	if c.cfg.Provider != cmd.Provider {
		refusal = errors.New("sleep command does not match this enrolled provider")
	}
	if refusal != nil {
		r.SafeError = safe(refusal)
		return c.postResult(ctx, r)
	}
	r.OK = true
	asked := c.cfg.Sleep.wallClock()
	confirmCtx, cancel := context.WithTimeout(ctx, sleepConfirmTimeout)
	err := c.doAuth(confirmCtx, http.MethodPost, "/api/v1/agent/results", r, nil)
	cancel()
	if err != nil {
		return fmt.Errorf("this machine stays awake: %w", err)
	}
	if err := c.cfg.Sleep.refusal(ctx); err != nil {
		return fmt.Errorf("this machine stays awake: %w", err)
	}
	if age := c.cfg.Sleep.wallClock().Sub(asked); age < 0 || age > permissionLifetime {
		return errors.New("this machine stays awake: the control plane's permission is too old")
	}
	log.Printf("suspending this machine because it is idle")
	ctx, cancel = context.WithTimeout(ctx, suspendTimeout)
	defer cancel()
	return c.cfg.Sleep.Suspender.Suspend(ctx)
}
