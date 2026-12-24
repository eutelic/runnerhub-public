package docker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	dindStartupDir         = "dind-startup-pending"
	dindStartupLabel       = "io.runnerhub.dind-startup"
	dindCleanupPrefix      = "dind-startup:"
	dindCreateIntentSuffix = ".create"
	dindCleanupTimeout     = 30 * time.Second
)

type dindStartup struct {
	Worker string `json:"worker"`
	Token  string `json:"token"`
	Replay bool   `json:"replay,omitempty"`

	dir        string
	published  bool
	previousID string
}

func (s *dindStartup) filename() string { return safeID(s.Worker) + ".json" }

func (s *dindStartup) cleanupID() string { return dindCleanupPrefix + s.Token + ":" + safeID(s.Worker) }

func (s *dindStartup) publish() error {
	if err := linkRecoveryState(s.dir, s.filename(), s); err != nil {
		return err
	}
	s.published = true
	return syncAggregateDirectory(s.dir)
}

func (s *dindStartup) clear() error {
	if err := os.Remove(filepath.Join(s.dir, s.filename())); err != nil {
		return err
	}
	if err := syncAggregateDirectory(s.dir); err != nil {
		// Keep a visible record if the journal directory could not commit the unlink.
		return errors.Join(err, s.publish())
	}
	return nil
}

func (p *Provider) openDinDStartup(ctx context.Context, create bool) (*os.File, error) {
	return p.openRecoveryDirectory(ctx, dindStartupDir, create, waitForRecoveryLock)
}

func readDinDStartup(dir, name string) (*dindStartup, error) {
	data, err := os.ReadFile(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	s := &dindStartup{dir: dir}
	if err := json.Unmarshal(data, s); err != nil || strings.TrimSpace(s.Worker) == "" ||
		!systemdTokenPattern.MatchString(s.Token) || s.filename() != name {
		return nil, errors.New("invalid DinD startup cleanup record")
	}
	return s, nil
}

func (p *Provider) beginDinDStartup(ctx context.Context, dir *os.File, worker string) (*dindStartup, error) {
	s := &dindStartup{Worker: worker, dir: dir.Name()}
	pending, err := readDinDStartup(s.dir, s.filename())
	if err == nil {
		if pending.Worker != worker {
			return nil, errors.New("DinD startup cleanup is pending for another worker with the same Docker name")
		}
		rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
		defer cancel()
		if err := p.cleanupDinDStartup(rollback, pending); err != nil {
			return pending, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	rollback, cancel := context.WithTimeout(context.WithoutCancel(ctx), dindCleanupTimeout)
	defer cancel()
	if err := p.recoverDinDCreateIntents(rollback, s.dir, worker); err != nil {
		return nil, err
	}
	id, err := os.ReadFile(filepath.Join(p.workerStateDir(safeID(worker)), "provider-id"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if detachedContainerIDPattern.MatchString(string(id)) {
		s.Replay, s.previousID = true, string(id)
	}
	var token [16]byte
	if _, err := rand.Read(token[:]); err != nil {
		return nil, err
	}
	s.Token = hex.EncodeToString(token[:])
	return s, nil
}

func (p *Provider) startDinDContainer(ctx context.Context, s *dindStartup, name, role, parent string, runArgs []string) (string, error) {
	intent := dindCreateIntent{Worker: s.Worker, Token: s.Token, Role: role}
	if err := publishSystemdState(s.dir, intent.filename(), intent); err != nil {
		return "", err
	}
	// Separate create and start. If a canceled create reaches the daemon late,
	// it cannot independently start a container after recovery has run.
	createArgs := append([]string{"create"}, runArgs[2:]...)
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, createArgs...)
	if err == nil {
		// A successful response confirms publication. The startup record
		// still owns the container until the worker startup commits.
		if clearErr := intent.clear(s.dir); clearErr != nil {
			return "", errors.Join(ctx.Err(), clearErr)
		}
	}
	if ctx.Err() != nil {
		return "", errors.Join(ctx.Err(), err)
	}
	var id string
	if err == nil {
		id = detachedContainerIDFromOutput(out)
		if id == "" {
			container, lookupErr := p.inspectDinDStartupContainer(ctx, name, s.Worker, role)
			if lookupErr != nil {
				return "", lookupErr
			}
			if container.token != s.Token {
				return "", fmt.Errorf("cannot resolve owned DinD %s container %q", role, name)
			}
			id = container.id
		}
	} else if s.Replay {
		existing, lookupErr := p.inspectDinDStartupContainer(ctx, name, s.Worker, role)
		if lookupErr == nil && existing.id != "" &&
			(role == "runner" && existing.id == s.previousID || role == "dind" && existing.parent == parent && parent == s.previousID) {
			return existing.id, nil
		}
	}
	if err != nil {
		return "", err
	}
	if err := p.egress.startAllowed(s.Worker); err != nil {
		return "", err
	}
	_, err = p.run.Run(ctx, p.cfg.DockerBinary, "start", id)
	return id, errors.Join(err, ctx.Err())
}

func detachedContainerIDFromOutput(out string) string {
	lines := strings.Split(out, "\n")
	var candidates []string
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if detachedContainerIDPattern.MatchString(line) {
			candidates = append(candidates, line)
		}
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	return ""
}

type dindStartupContainer struct {
	id, token, parent string
}

func (p *Provider) inspectDinDStartupContainer(ctx context.Context, name, worker, role string) (dindStartupContainer, error) {
	const format = `{{.Id}}|{{index .Config.Labels "io.runnerhub.role"}}|{{index .Config.Labels "io.runnerhub.worker"}}|{{index .Config.Labels "io.runnerhub.dind-startup"}}|{{index .Config.Labels "io.runnerhub.parent"}}`
	out, err := p.run.Run(ctx, p.cfg.DockerBinary, "inspect", "--type", "container", "--format", format, name)
	if isNoSuchContainer(err) {
		return dindStartupContainer{}, nil
	}
	if err != nil {
		return dindStartupContainer{}, fmt.Errorf("inspect %s for DinD startup: %w", name, err)
	}
	fields := strings.Split(strings.TrimSpace(out), "|")
	if len(fields) != 5 || !detachedContainerIDPattern.MatchString(fields[0]) {
		return dindStartupContainer{}, fmt.Errorf("unexpected Docker inspect output for %s", name)
	}
	if fields[1] != role || fields[2] != worker {
		return dindStartupContainer{}, nil
	}
	return dindStartupContainer{id: fields[0], token: fields[3], parent: fields[4]}, nil
}

func (p *Provider) cleanupDinDStartup(ctx context.Context, s *dindStartup) error {
	return p.cleanupDinDStartupWith(ctx, s, p.releaseEgress)
}

func (p *Provider) cleanupDinDStartupWith(ctx context.Context, s *dindStartup, releaseEgress func(context.Context, string) error) error {
	stateWorker := safeID(s.Worker)
	var result error
	for _, role := range []string{"dind", "runner"} {
		intent := dindCreateIntent{Worker: s.Worker, Token: s.Token, Role: role}
		err := p.removeDinDCreateContainers(ctx, s.dir, intent)
		result = errors.Join(result, err)
	}
	if result != nil {
		return result
	}
	if !s.Replay {
		if err := p.cleanupWorkerAggregate(ctx, s.Worker, stateWorker, false, false); err != nil {
			return err
		}
		if err := releaseEgress(ctx, p.workerStateDir(stateWorker)); err != nil {
			return err
		}
		if err := os.RemoveAll(p.workerStateDir(stateWorker)); err != nil {
			return err
		}
		if err := syncAggregateDirectory(filepath.Dir(p.workerStateDir(stateWorker))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return s.clear()
}

func (p *Provider) commitDinDStartup(ctx context.Context, dir, id string) error {
	if err := writeDinDStartupFile(filepath.Join(dir, "dind-mode"), p.cfg.DinDImage, 0o600); err != nil {
		return err
	}
	if err := writeDinDStartupFile(filepath.Join(dir, "provider-id"), id, 0o600); err != nil {
		return err
	}
	// Persist the handle before discarding the cleanup record.
	if err := errors.Join(syncAggregateDirectory(dir),
		syncAggregateDirectory(filepath.Dir(dir)), syncAggregateDirectory(p.cfg.StateDir)); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	// The runner checks socket readiness under its own UID/GID after release.
	if err := writeDinDStartupFile(filepath.Join(dir, "dind-run", "ready"), "ready\n", 0o644); err != nil {
		return fmt.Errorf("release Docker-in-Docker runner gate: %w", err)
	}
	return errors.Join(ctx.Err(), syncAggregateDirectory(filepath.Join(dir, "dind-run")))
}

func writeDinDStartupFile(path, contents string, mode os.FileMode) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.WriteString(contents)
	return errors.Join(err, f.Sync(), f.Close())
}

func (p *Provider) deleteDinDStartup(ctx context.Context, id string) error {
	token, worker, ok := strings.Cut(id, ":")
	if !ok || !systemdTokenPattern.MatchString(token) || safeID(worker) != worker {
		return errors.New("invalid DinD startup cleanup handle")
	}
	dir, err := p.openDinDStartup(ctx, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	s, err := readDinDStartup(dir.Name(), worker+".json")
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if s.Token != token {
		return nil
	}
	cleanup, cancel := context.WithTimeout(ctx, dindCleanupTimeout)
	defer cancel()
	return p.cleanupDinDStartup(cleanup, s)
}

func (p *Provider) retryDinDStartupCleanup(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, dindCleanupTimeout)
	defer cancel()
	if err := p.recoverDinDStartups(ctx); err != nil && ctx.Err() == nil {
		log.Printf("docker: DinD startup cleanup pending: %s", sanitizeDiagnostics(err.Error()))
	}
}

func (p *Provider) recoverDinDStartups(ctx context.Context) error {
	// Capabilities runs on every heartbeat. A live create owns the journal
	// until startup finishes, so leave recovery for the next heartbeat.
	dir, err := p.openRecoveryDirectory(ctx, dindStartupDir, false, tryRecoveryLock)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, errRecoveryBusy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	files, err := os.ReadDir(dir.Name())
	if err != nil {
		return err
	}
	var result error
	for _, file := range files {
		if ctx.Err() != nil {
			return errors.Join(result, ctx.Err())
		}
		if !strings.HasSuffix(file.Name(), ".json") {
			continue
		}
		s, err := readDinDStartup(dir.Name(), file.Name())
		if err == nil {
			err = p.cleanupDinDStartupWith(ctx, s, p.releaseEgressLater)
		}
		if errors.Is(err, errEgressBusy) {
			continue // The record stays for the next heartbeat.
		}
		result = errors.Join(result, err)
	}
	return errors.Join(result, p.recoverDinDCreateIntents(ctx, dir.Name(), ""))
}
