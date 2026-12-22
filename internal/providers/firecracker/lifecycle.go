package firecracker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/providers/process/pidfile"
)

// Do not let a concurrent retry reuse a directory between stop and teardown.
func (p *Provider) beginMutation(key string) error {
	if key == "" {
		return errors.New("firecracker handle required")
	}
	if _, busy := p.mutating.LoadOrStore(key, struct{}{}); busy {
		return errors.New("firecracker worker operation in progress; retry later")
	}
	return nil
}

func (p *Provider) Stop(ctx context.Context, h provider.WorkerHandle) error {
	key := safe(h.ProviderID)
	if err := p.beginMutation(key); err != nil {
		return err
	}
	defer p.mutating.Delete(key)
	return p.stop(ctx, key)
}

func (p *Provider) stop(ctx context.Context, key string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if active, ok := p.activeRuns.Load(key); ok {
		return active.(*vmRun).stop(ctx)
	}
	proc, err := pidfile.Open(filepath.Join(p.cfg.StateDir, key), filepath.Join(p.cfg.StateDir, key, "vm.json"))
	if os.IsNotExist(err) {
		return nil
	}
	if proc == nil {
		return err
	}
	defer proc.Release()
	return (&vmRun{proc: proc}).stop(ctx)
}

func (run *vmRun) stop(ctx context.Context) error {
	// Both signals use the same child or verified pidfd. Even if Wait has
	// already reaped our child, we must wait for its exit-code write.
	if err := run.proc.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		return err
	}
	grace := time.NewTimer(5 * time.Second)
	defer grace.Stop()
	var poll <-chan time.Time
	if run.done == nil {
		// After restart we have no waiter. Poll the pinned process for exit.
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		poll = ticker.C
	}
	for {
		select {
		case <-run.done:
			return nil
		case <-poll:
			if exited, err := pidfile.Exited(run.proc); err != nil || exited {
				return err
			}
		case <-grace.C:
			if err := run.proc.Kill(); err != nil && !errors.Is(err, os.ErrProcessDone) {
				return err
			}
		case <-ctx.Done():
			return fmt.Errorf("firecracker exit unconfirmed; retaining worker state: %w", ctx.Err())
		}
	}
}

func (p *Provider) Delete(ctx context.Context, h provider.WorkerHandle) error {
	key := safe(h.ProviderID)
	if err := p.beginMutation(key); err != nil {
		return err
	}
	defer p.mutating.Delete(key)
	// A cancelled job still needs a bounded opportunity to terminate its VM.
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	if err := p.stop(cleanup, key); err != nil {
		return err
	}
	p.teardownTap(cleanup, key)
	if err := os.RemoveAll(filepath.Join(p.cfg.StateDir, key)); err != nil {
		return err
	}
	p.activeRuns.Delete(key)
	return nil
}
