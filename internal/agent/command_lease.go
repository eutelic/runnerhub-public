package agent

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/eutelic/runnerhub/internal/provider"
)

const (
	commandRenewInterval = 15 * time.Second
	commandRenewTimeout  = 10 * time.Second
	// Docker gives a container ten seconds to stop by default.
	commandReleaseTimeout = 3 * time.Second
)

func (c *Client) runCommand(ctx context.Context, p provider.Provider, cmd Command, cap provider.Capabilities) error {
	if cmd.Type == CommandSleepHost {
		return c.runSleepHost(ctx, cmd)
	}
	// Single-host restarts can overlap even when an old provider invocation
	// takes time to honor cancellation. Hold the lock through result delivery.
	release, err := c.lockWorkerMutation(ctx, cmd)
	if err != nil {
		return err
	}
	defer release()

	execCtx := ctx
	if cmd.LeaseAttempt > 0 {
		renewed, err := c.renewCommandLease(ctx, cmd)
		if err != nil || !renewed {
			return err
		}
		var cancel context.CancelFunc
		execCtx, cancel = context.WithCancel(ctx)
		defer cancel()
		done := make(chan struct{})
		ticker := time.NewTicker(commandRenewInterval)
		defer ticker.Stop()
		go c.keepCommandLease(execCtx, cancel, cmd, ticker.C, done)
		defer func() {
			cancel()
			<-done
		}()
	}

	result, err := c.runProviderCommand(execCtx, p, cmd, cap)
	if err != nil {
		return err
	}
	if execCtx.Err() != nil {
		// Preserve an observed create handle for late-result cleanup.
		if ctx.Err() == nil && result.Handle != nil && cmd.Type == CommandCreate {
			return c.postResult(ctx, result)
		}
		return execCtx.Err()
	}
	if err := c.postResult(execCtx, result); err != nil {
		return err
	}
	c.noteDeliveredJobDiagnostics(cmd, result)
	return nil
}

func (c *Client) runProviderCommand(ctx context.Context, p provider.Provider, cmd Command, cap provider.Capabilities) (CommandResult, error) {
	if cmd.Type == CommandHostDiagnostics {
		if cap.Provider == "" {
			var err error
			cap, err = p.Capabilities(ctx)
			if err != nil {
				return CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, At: time.Now().UTC(), SafeError: safe(err)}, nil
			}
		}
		return c.executeHostDiagnostics(ctx, cmd, cap), nil
	}
	if c.cfg.CredentialFile != "" && cmd.Type == CommandCreate {
		_, err := os.Stat(c.workerCleanupRecord(cmd.WorkerID))
		switch {
		case err == nil:
			return CommandResult{CommandID: cmd.ID, WorkerID: cmd.WorkerID, At: time.Now().UTC(),
				SafeError: "worker has already been cleaned up"}, nil
		case !errors.Is(err, os.ErrNotExist):
			return CommandResult{}, fmt.Errorf("read worker cleanup record: %w", err)
		}
	}
	result := c.execute(ctx, p, cmd)
	if c.cfg.CredentialFile != "" && cmd.Type == CommandDelete && result.OK {
		if err := c.recordWorkerCleanup(cmd.WorkerID); err != nil {
			return result, fmt.Errorf("record worker cleanup: %w", err)
		}
	}
	return result, nil
}

// Keep the terminal worker identity beside the credential across restarts.
// Hash the ID so command data never becomes a filesystem path.
func (c *Client) workerCleanupRecord(workerID string) string {
	return filepath.Join(c.cfg.CredentialFile+".cleaned-workers", fmt.Sprintf("%x", sha256.Sum256([]byte(workerID))))
}

func (c *Client) recordWorkerCleanup(workerID string) error {
	path := c.workerCleanupRecord(workerID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	return os.WriteFile(path, nil, 0o600)
}

func (c *Client) renewCommandLease(ctx context.Context, cmd Command) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, commandRenewTimeout)
	defer cancel()
	hostID, _ := c.credentials()
	var renewed bool
	in := CommandLeaseRenewal{HostID: hostID, CommandID: cmd.ID, Attempt: cmd.LeaseAttempt}
	err := c.doAuth(ctx, http.MethodPost, "/api/v1/agent/commands/renew", in, &renewed)
	return renewed, err
}

// handBackCommand lets the next agent on this host run a command at once that
// this stopping agent did not finish. Call it only when the provider has
// returned. If it fails, for example because the control plane is older, the
// lease runs out within a minute.
func (c *Client) handBackCommand(ctx context.Context, cmd Command) {
	if cmd.LeaseAttempt == 0 || !c.canHandBack(cmd.Type) {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), commandReleaseTimeout)
	defer cancel()
	hostID, _ := c.credentials()
	in := CommandLeaseRenewal{HostID: hostID, CommandID: cmd.ID, Attempt: cmd.LeaseAttempt}
	_ = c.doAuth(ctx, http.MethodPost, "/api/v1/agent/commands/release", in, nil)
}

// canHandBack excludes commands that must not run twice in a row, such as
// putting the host to sleep, and Proxmox and TrueNAS, where the server goes on
// with a create after the agent stopped waiting for it.
func (c *Client) canHandBack(t CommandType) bool {
	switch t {
	case CommandCreate, CommandDelete, CommandInspect:
		return c.cfg.Provider != "proxmox" && c.cfg.Provider != "truenas"
	}
	return false
}

func (c *Client) keepCommandLease(ctx context.Context, cancel context.CancelFunc, cmd Command, ticks <-chan time.Time, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticks:
			renewed, err := c.renewCommandLease(ctx, cmd)
			if err != nil || !renewed {
				cancel()
				return
			}
		}
	}
}

func (c *Client) lockWorkerMutation(ctx context.Context, cmd Command) (func(), error) {
	if c.cfg.CredentialFile == "" || (cmd.Type != CommandCreate && cmd.Type != CommandDelete) {
		return func() {}, nil
	}
	release, err := lockCommandExecution(ctx, c.cfg.CredentialFile+".commands.lock")
	if err != nil {
		return nil, errors.Join(errors.New("lock worker command execution"), err)
	}
	return release, nil
}
