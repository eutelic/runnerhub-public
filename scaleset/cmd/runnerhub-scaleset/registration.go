package main

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
)

// The manager allows eight seconds for shutdown, including five seconds
// reserved for closing the message session.
const registrationCleanupTimeout = 2 * time.Second

// RemovalOnly marks the removal of an admitted, idle runner. AskedAt is when
// GitHub was asked to remove it, Gone that GitHub no longer has it, and Removed
// that it was also idle until then. Older listeners ignore the last three.
type registration struct {
	RemovalOnly bool      `json:"removalOnly,omitempty"`
	AskedAt     time.Time `json:"askedAt,omitzero"`
	Gone        bool      `json:"gone,omitempty"`
	Removed     bool      `json:"removed,omitempty"`
	Name        string    `json:"name"`
	ID          int64     `json:"id"`

	request string // Path of the note made before GitHub was asked.
}

type registrationJournal string

func openRegistrationJournal(c config, setID int) (registrationJournal, error) {
	root := os.Getenv("RUNNERHUB_SCALESET_STATE_DIR")
	if root == "" {
		root = "runnerhub-scaleset-state"
		if err := os.MkdirAll(root, 0700); err != nil {
			return "", err
		}
	}
	scope := fmt.Sprintf("%s\x00%s\x00%d\x00%d", c.RegistrationURL, c.PoolID, c.AppInstallationID, setID)
	base, err := os.OpenRoot(root)
	if err != nil {
		return "", fmt.Errorf("open scale-set state directory: %w", err)
	}
	defer base.Close()
	name := fmt.Sprintf("%x", sha256.Sum256([]byte(scope)))
	if err := base.Mkdir(name, 0700); err != nil && !errors.Is(err, os.ErrExist) {
		return "", err
	}
	info, err := base.Lstat(name)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errors.New("registration journal must be a directory")
	}
	return registrationJournal(filepath.Join(root, name)), nil
}

func (j registrationJournal) path(id int64) string {
	return filepath.Join(string(j), strconv.FormatInt(id, 10)+".json")
}

func (j registrationJournal) sync() error {
	dir, err := os.Open(string(j))
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// Only persist the runner identity. Never write the JIT payload to disk.
func (j registrationJournal) save(r registration) error {
	if j == "" {
		return nil
	}
	return j.write(j.path(r.ID), r)
}

func (j registrationJournal) write(path string, r registration) error {
	file, err := os.CreateTemp(string(j), ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = json.NewEncoder(file).Encode(r)
	if err == nil {
		err = file.Sync()
	}
	if err = errors.Join(err, file.Close()); err != nil {
		return err
	}
	if err = os.Rename(file.Name(), path); err != nil {
		return err
	}
	return j.sync()
}

func (j registrationJournal) clear(id int64) error {
	if j == "" {
		return nil
	}
	if err := os.Remove(j.path(id)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return j.sync()
}

// A generic SDK 404 can come from token refresh. Only a response to this
// runner's own GET or DELETE confirms that the registration is absent.
type registrationRemovalKey struct{}
type registrationRemoval struct {
	id     int64
	absent bool
}

func observeRegistrationRemoval(ctx context.Context, resp *http.Response) {
	a, ok := ctx.Value(registrationRemovalKey{}).(*registrationRemoval)
	if !ok {
		return
	}
	a.absent = resp != nil && resp.StatusCode == http.StatusNotFound && resp.Request != nil &&
		(resp.Request.Method == http.MethodDelete || resp.Request.Method == http.MethodGet) && resp.Request.URL != nil &&
		strings.HasSuffix(resp.Request.URL.Path, "/_apis/distributedtask/pools/0/agents/"+strconv.FormatInt(a.id, 10))
}

// confirms reports whether err means that the registration is gone.
func (a *registrationRemoval) confirms(err error) bool {
	return errors.Is(err, scaleset.RunnerNotFoundError) || (a.absent && errors.Is(err, scaleset.NotFoundError))
}

func (s *scaler) removeRegistration(ctx context.Context, id int64) error {
	_, err := s.removeRunner(ctx, id)
	return err
}

// removeRunner also reports whether GitHub no longer had the runner.
func (s *scaler) removeRunner(ctx context.Context, id int64) (wasGone bool, err error) {
	evidence := &registrationRemoval{id: id}
	cleanup, cancel := context.WithTimeout(context.WithValue(ctx, registrationRemovalKey{}, evidence), registrationCleanupTimeout)
	defer cancel()
	err = s.github.RemoveRunner(cleanup, id)
	if evidence.confirms(err) {
		return true, nil
	}
	return false, err
}

// registrationExists asks GitHub about a runner without changing anything.
func (s *scaler) registrationExists(ctx context.Context, r registration) (bool, error) {
	evidence := &registrationRemoval{id: r.ID}
	runner, err := s.github.GetRunner(context.WithValue(ctx, registrationRemovalKey{}, evidence), int(r.ID))
	switch {
	case evidence.confirms(err):
		return false, nil
	case err != nil:
		return false, err
	case runner == nil || int64(runner.ID) != r.ID || runner.Name != r.Name:
		return false, errors.New("github returned a different runner")
	}
	return true, nil
}

func (s *scaler) finishRemoval(ctx context.Context, id int64) error {
	if err := s.removeRegistration(ctx, id); err != nil {
		return err
	}
	return s.journal.clear(id)
}

// Reconcile only while holding the GitHub session for this pool. A failed
// controller lookup must leave the registration intact and block replacement.
func (s *scaler) recoverRegistrations(ctx context.Context, workers []workerResponse, budget removalBudget) error {
	if s.journal == "" {
		return nil
	}
	entries, err := os.ReadDir(string(s.journal))
	if err != nil {
		return err
	}
	var removals []registration
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(string(s.journal), entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var r registration
		if json.Unmarshal(data, &r) != nil || r.ID <= 0 || r.Name == "" || s.journal.path(r.ID) != path {
			return errors.New("invalid pending GitHub registration record")
		}
		if r.RemovalOnly {
			removals = append(removals, r)
			continue
		}
		if err := s.reconcileRegistration(ctx, r, workers); err != nil {
			return fmt.Errorf("recover GitHub runner %d: %w", r.ID, err)
		}
	}
	s.settleRemovals(ctx, removals, workers, budget)
	if err := s.recoverLostRequests(ctx, entries, workers, budget); err != nil {
		return fmt.Errorf("recover interrupted GitHub runner request: %w", err)
	}
	return nil
}

func (s *scaler) reconcileRegistration(ctx context.Context, r registration, workers []workerResponse) error {
	for _, w := range workers {
		if w.GitHubRunnerID != r.ID && w.RunnerName != r.Name {
			continue
		}
		if !s.hub.matchesWorker(w, r.Name, r.ID) {
			return errors.New("pending registration conflicts with controller worker")
		}
		if activeState(w.State) {
			return s.journal.clear(r.ID)
		}
		switch w.State {
		case "failed", "completed", "cleanup_pending", "deleting", "deleted":
			return s.finishRemoval(ctx, r.ID)
		default:
			return errors.New("unknown registration owner state")
		}
	}
	if err := s.hub.abandonIfMissing(ctx, r); err != nil {
		return err
	}
	return s.finishRemoval(ctx, r.ID)
}

func (s *scaler) admitRegistration(ctx context.Context, r registration, jit string, requireDemand, warm bool) (workerResponse, error) {
	if err := s.journal.save(r); err != nil {
		return workerResponse{}, errors.Join(fmt.Errorf("journal generated registration: %w", err), s.removeRegistration(context.WithoutCancel(ctx), r.ID))
	}
	// A note left behind would make the runner look unused once it is admitted.
	if err := s.journal.forgetRequest(r.request); err != nil {
		return workerResponse{}, errors.Join(fmt.Errorf("clear runner request note: %w", err), s.finishRemoval(context.WithoutCancel(ctx), r.ID))
	}
	if strings.TrimSpace(jit) == "" {
		return workerResponse{}, errors.Join(errors.New("github returned incomplete scale-set jit configuration"), s.finishRemoval(context.WithoutCancel(ctx), r.ID))
	}
	worker, err := s.hub.createWithRecovery(ctx, r.Name, jit, r.ID, requireDemand, warm)
	if err == nil {
		if clearErr := s.journal.clear(r.ID); clearErr != nil {
			return workerResponse{}, fmt.Errorf("clear admitted registration: %w", clearErr)
		}
		return worker, nil
	}
	if errors.Is(err, errScaleAdmissionUnconfirmed) {
		return workerResponse{}, fmt.Errorf("provision GitHub runner %d: %w", r.ID, err)
	}
	if cleanupErr := s.finishRemoval(context.WithoutCancel(ctx), r.ID); cleanupErr != nil {
		return workerResponse{}, fmt.Errorf("provision RunnerHub worker: %v; cleanup generated GitHub runner %d: %w", err, r.ID, cleanupErr)
	}
	return workerResponse{}, err
}

// Require explicit confirmation from a controller that serializes recovery
// with admission. An older controller will reject the new request and the
// listener retains the registration rather than acting on a stale snapshot.
func (c runnerHubClient) abandonIfMissing(ctx context.Context, r registration) error {
	var out struct {
		PoolID         string `json:"poolId"`
		RunnerName     string `json:"runnerName"`
		GitHubRunnerID int64  `json:"githubRunnerId"`
		Abandoned      bool   `json:"abandoned"`
	}
	request := map[string]any{"runnerName": r.Name, "githubRunnerId": r.ID, "abandonIfMissing": true}
	if err := c.do(ctx, http.MethodPost, "/api/v1/pools/"+c.poolID+"/scale-workers", request, &out); err != nil {
		return err
	}
	if !out.Abandoned || out.PoolID != c.poolID || out.RunnerName != r.Name || out.GitHubRunnerID != r.ID {
		return errors.New("controller did not confirm abandoned registration")
	}
	return nil
}
