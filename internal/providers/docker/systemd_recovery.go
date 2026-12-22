package docker

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

type recoveryLockMode int

const (
	waitForRecoveryLock recoveryLockMode = iota
	tryRecoveryLock
)

var errRecoveryBusy = errors.New("recovery directory is busy")

const systemdRecoveryDir = "systemd-aggregate-pending"

var (
	errSystemdCleanupPending = errors.New("systemd aggregate cleanup is pending")
	systemdTokenPattern      = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// A private record reserves a fresh identifier before either host unit can
// exist. Unit names are derived from it, never accepted from a recovery file.
// Worker is the local worker directory name. An empty value denotes a probe.
type pendingSystemdGroup struct {
	Token  string `json:"token"`
	Worker string `json:"worker"`
}

func (r pendingSystemdGroup) filename() string { return r.unitID() + ".json" }
func (r pendingSystemdGroup) helper() string   { return "runnerhub-systemd-" + r.unitID() }

func (r pendingSystemdGroup) unitID() string {
	// Bind the unit to its scope as well as its unpredictable allocation ID.
	workerHash := sha256.Sum256([]byte(r.Worker))
	return r.Token + fmt.Sprintf("%x", workerHash[:8])
}

func (r pendingSystemdGroup) group() aggregateGroup {
	stem := "runnerhubwj" + r.unitID()
	return aggregateGroup{
		Driver: "systemd", Parent: stem + ".slice", RelativePath: stem + ".slice",
		KeeperUnit: stem + "keeper.service", Worker: r.Worker, SystemdToken: r.Token,
	}
}

func (p *Provider) openSystemdRecovery(ctx context.Context, create bool) (*os.File, error) {
	return p.openRecoveryDirectory(ctx, systemdRecoveryDir, create, waitForRecoveryLock)
}

func (p *Provider) openRecoveryDirectory(ctx context.Context, name string, create bool, mode recoveryLockMode) (*os.File, error) {
	path := filepath.Join(p.cfg.StateDir, name)
	if create {
		if err := os.MkdirAll(path, 0o700); err != nil {
			return nil, err
		}
		// Commit the journal directory before any record can authorize a
		// host command. StateDir itself may have just been created.
		if err := errors.Join(syncAggregateDirectory(p.cfg.StateDir), syncAggregateDirectory(filepath.Dir(p.cfg.StateDir))); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() || info.Mode().Perm() != 0o700 {
		return nil, errors.New("recovery directory must be a private directory")
	}
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err := lockSystemdRecovery(ctx, dir, mode); err != nil {
		dir.Close()
		return nil, err
	}
	return dir, nil
}

func syncAggregateDirectory(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func publishSystemdState(dir, name string, value any) error {
	if err := linkRecoveryState(dir, name, value); err != nil {
		return err
	}
	return syncAggregateDirectory(dir)
}

func linkRecoveryState(dir, name string, value any) error {
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil {
		return err
	}
	return os.Link(f.Name(), filepath.Join(dir, name))
}

func removePendingSystemdGroup(dir *os.File, record pendingSystemdGroup) error {
	if err := os.Remove(filepath.Join(dir.Name(), record.filename())); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return dir.Sync()
}

func readPendingSystemdGroup(dir *os.File, name string) (pendingSystemdGroup, error) {
	path := filepath.Join(dir.Name(), name)
	info, err := os.Lstat(path)
	if err != nil {
		return pendingSystemdGroup{}, err
	}
	var record pendingSystemdGroup
	if !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 || info.Size() > 256 {
		return record, errors.New("invalid systemd aggregate recovery file")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return record, err
	}
	if !json.Valid(data) {
		return record, errors.New("invalid systemd aggregate recovery JSON")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&record); err != nil {
		return record, err
	}
	if !systemdTokenPattern.MatchString(record.Token) || name != record.filename() ||
		(record.Worker != "" && !workerStateNamePattern.MatchString(record.Worker)) {
		return record, errors.New("invalid systemd aggregate recovery identity")
	}
	return record, nil
}

func (p *Provider) recoverSystemdGroups(ctx context.Context, worker string) error {
	dir, err := p.openSystemdRecovery(ctx, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	return p.reconcileSystemdGroups(ctx, dir, worker)
}

func (p *Provider) reconcileSystemdGroups(ctx context.Context, dir *os.File, worker string) error {
	entries, err := os.ReadDir(dir.Name())
	if err != nil {
		return err
	}
	var result error
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		record, err := readPendingSystemdGroup(dir, entry.Name())
		if err != nil {
			// A malformed record authorizes no host actions. Still try the
			// independently valid records in this directory.
			if worker == "" {
				result = errors.Join(result, fmt.Errorf("read systemd aggregate recovery record: %w", err))
			}
			continue
		}
		if worker != "" && record.Worker != worker {
			continue
		}
		if err := p.reconcileSystemdGroup(ctx, dir, record); err != nil {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (p *Provider) reconcileSystemdGroup(ctx context.Context, dir *os.File, record pendingSystemdGroup) error {
	if record.Worker != "" {
		workerDir := p.workerStateDir(record.Worker)
		group, err := readAggregateMarker(workerDir)
		if err == nil && group == record.group() {
			// A surviving pending record means the handoff was interrupted.
			// Check for worker containers before changing either state file or
			// stopping anything, in case the state was restored from backup.
			runnerName := workerContainerPrefix + record.Worker
			for _, name := range []string{runnerName, runnerName + "-dind"} {
				if _, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", name, "--format", "{{.Id}}"); !isNoSuchContainer(err) {
					if err != nil {
						return fmt.Errorf("check worker before systemd recovery: %w", err)
					}
					if err := syncAggregateDirectory(workerDir); err != nil {
						return fmt.Errorf("sync active worker aggregate marker before recovery handoff: %w", err)
					}
					return removePendingSystemdGroup(dir, record)
				}
			}
			if err := p.stopPendingSystemdGroup(ctx, record); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(workerDir, aggregateMarkerName)); err != nil {
				return err
			}
			if err := syncAggregateDirectory(workerDir); err != nil {
				return err
			}
			return removePendingSystemdGroup(dir, record)
		}
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("verify worker marker before systemd recovery: %w", err)
			}
			// A previous recovery may have unlinked the marker and exited
			// before syncing. Commit that removal before discarding the journal.
			if err := syncAggregateDirectory(workerDir); err != nil && !errors.Is(err, os.ErrNotExist) {
				return fmt.Errorf("sync worker marker removal before systemd recovery: %w", err)
			}
		}
	}
	return p.cleanupPendingSystemdGroup(ctx, dir, record)
}

func (p *Provider) prepareSystemdGroup(ctx context.Context, dir *os.File, worker string, resources core.Resources, weight int) (pendingSystemdGroup, error) {
	var token [16]byte
	rand.Read(token[:])
	record := pendingSystemdGroup{Token: fmt.Sprintf("%x", token), Worker: worker}
	if err := publishSystemdState(dir.Name(), record.filename(), record); err != nil {
		return pendingSystemdGroup{}, &aggregateParentError{stage: "record systemd slice", err: err}
	}
	if err := p.createSystemdGroup(ctx, record, resources, weight); err != nil {
		return pendingSystemdGroup{}, systemdRollbackError(err, p.cleanupPendingSystemdGroup(context.Background(), dir, record))
	}
	return record, nil
}

func (p *Provider) prepareWorkerSystemdGroup(ctx context.Context, stateWorker, workerDir string, resources core.Resources, weight int) (aggregateGroup, error) {
	dir, err := p.openSystemdRecovery(ctx, true)
	if err != nil {
		return aggregateGroup{}, &aggregateParentError{stage: "open systemd recovery state", err: err}
	}
	defer dir.Close()
	if err := p.reconcileSystemdGroups(ctx, dir, stateWorker); err != nil {
		return aggregateGroup{}, errors.Join(errSystemdCleanupPending, fmt.Errorf("reconcile worker systemd aggregate group: %w", err))
	}
	if group, err := readAggregateMarker(workerDir); !errors.Is(err, os.ErrNotExist) {
		if err == nil && group.validWorkerSystemdGroup(stateWorker) {
			group.recovered = true
			return group, p.verifyAggregateLimits(ctx, group, resources)
		}
		return aggregateGroup{}, errors.New("worker already has an incompatible aggregate marker")
	}
	record, err := p.prepareSystemdGroup(ctx, dir, stateWorker, resources, weight)
	if err != nil {
		return aggregateGroup{}, err
	}
	group := record.group()
	if err := p.verifyAggregateLimits(ctx, group, resources); err != nil {
		return aggregateGroup{}, systemdRollbackError(err, p.cleanupPendingSystemdGroup(context.Background(), dir, record))
	}
	// Sync the worker path and marker before handing ownership to Delete.
	if err := errors.Join(syncAggregateDirectory(filepath.Dir(workerDir)), syncAggregateDirectory(p.cfg.StateDir)); err != nil {
		return aggregateGroup{}, systemdRollbackError(err, p.cleanupPendingSystemdGroup(context.Background(), dir, record))
	}
	if err := linkRecoveryState(workerDir, aggregateMarkerName, group); err != nil {
		return aggregateGroup{}, systemdRollbackError(err, p.cleanupPendingSystemdGroup(context.Background(), dir, record))
	}
	if err := syncAggregateDirectory(workerDir); err != nil {
		// Both records may now be visible. Recovery must reconcile them
		// together before discarding the journal entry.
		return aggregateGroup{}, errors.Join(errSystemdCleanupPending, fmt.Errorf("sync worker systemd aggregate marker: %w", err))
	}
	if err := removePendingSystemdGroup(dir, record); err != nil {
		// The worker marker is durable. Return the group with the error so
		// Create retains it and returns a Delete handle.
		group.recovered = true
		return group, fmt.Errorf("commit systemd recovery handoff: %w", err)
	}
	return group, nil
}

func systemdRollbackError(cause, cleanupErr error) error {
	if cleanupErr == nil {
		return cause
	}
	return errors.Join(cause, errSystemdCleanupPending, cleanupErr)
}

func (p *Provider) cleanupPendingSystemdGroup(ctx context.Context, dir *os.File, record pendingSystemdGroup) error {
	if err := p.stopPendingSystemdGroup(ctx, record); err != nil {
		return err
	}
	return removePendingSystemdGroup(dir, record)
}

func (p *Provider) stopPendingSystemdGroup(ctx context.Context, record pendingSystemdGroup) error {
	// A timed-out Docker CLI may have left the systemd-run helper running.
	// Fence it before stopping units. Any late Docker create is inert because
	// start always uses the immutable ID returned by a successful create.
	if err := p.removeSystemdCreator(ctx, record); err != nil {
		return err
	}
	return p.cleanupAggregateGroup(ctx, record.group())
}

func (p *Provider) removeSystemdCreator(ctx context.Context, record pendingSystemdGroup) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	const format = `{{.Id}}|{{index .Config.Labels "io.runnerhub.systemd-creator"}}`
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", record.helper(), "--format", format)
	if isNoSuchContainer(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect systemd creator before cleanup: %w", err)
	}
	id, token, ok := strings.Cut(strings.TrimSpace(out), "|")
	if !ok || token != record.Token || !containerIDPattern.MatchString(id) {
		return errors.New("systemd creator ownership could not be verified")
	}
	if err := p.removeWorkerContainer(ctx, id); err != nil {
		return fmt.Errorf("remove systemd creator before cleanup: %w", err)
	}
	return nil
}

func (g aggregateGroup) validWorkerSystemdGroup(stateWorker string) bool {
	if g.Driver != "systemd" || g.RelativePath != g.Parent {
		return false
	}
	if g.SystemdToken != "" {
		record := pendingSystemdGroup{Token: g.SystemdToken, Worker: stateWorker}
		return systemdTokenPattern.MatchString(record.Token) && g == record.group()
	}
	stem := "runnerhubw" + strings.ReplaceAll(stateWorker, "-", "")
	return g.Parent == stem+".slice" && (g.KeeperUnit == "" || g.KeeperUnit == stem+"keeper.service")
}

func (p *Provider) systemdUnitAbsent(ctx context.Context, unit string) bool {
	// systemctl can exit nonzero for an absent unit even when it returns the
	// unit's state. Require all three properties, even on that exit path.
	out, _ := p.hostSystemd(ctx, "systemctl", "show", "--property=Id,LoadState,ActiveState", unit)
	properties := make(map[string]string)
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		key, value, ok := strings.Cut(line, "=")
		if ok {
			properties[key] = value
		}
	}
	return ctx.Err() == nil && properties["Id"] == unit && properties["LoadState"] == "not-found" && properties["ActiveState"] == "inactive"
}
