package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/actions/scaleset"
)

// A listener can stop, or a request can be interrupted, after GitHub created a
// runner but before its ID and credentials arrive. So the runner's name is
// noted before GitHub is asked, and the note is removed before the credentials
// are passed on. A note that is still there later proves that nobody ever got
// the credentials: such a runner is RunnerHub's own and never started.
const (
	requestNoteSuffix = ".requested"
	// Longer than the SDK keeps trying one request.
	lostRequestAge = 30 * time.Minute
	// GitHub documents that it removes an ephemeral runner after one day
	// without a connection.
	lostRequestExpiry   = 48 * time.Hour
	lostRequestInterval = time.Minute
	maxRequestNotes     = 100
)

// noteRequest returns the path of the note. It is empty if there is no journal
// or GitHub has been failing for so long that enough notes exist already.
func (j registrationJournal) noteRequest(name string, now time.Time) (string, error) {
	if j == "" {
		return "", nil
	}
	notes, err := filepath.Glob(filepath.Join(string(j), "*"+requestNoteSuffix))
	if err != nil || len(notes) >= maxRequestNotes {
		return "", err
	}
	path := filepath.Join(string(j), strconv.FormatInt(now.UnixNano(), 10)+requestNoteSuffix)
	return path, j.write(path, registration{Name: name, AskedAt: now})
}

func (j registrationJournal) forgetRequest(path string) error {
	if path == "" {
		return nil
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return j.sync()
}

// recoverLostRequests removes runners whose credentials were lost, at most one a
// minute. If GitHub or the controller fails, that does not hold up jobs.
// The notes take turns, so one that keeps failing does not hold up the others.
func (s *scaler) recoverLostRequests(ctx context.Context, entries []os.DirEntry, workers []workerResponse, budget removalBudget) error {
	now := time.Now()
	var path, name string
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), requestNoteSuffix) {
			continue
		}
		file := filepath.Join(string(s.journal), entry.Name())
		data, err := os.ReadFile(file)
		if err != nil {
			return err
		}
		var note registration
		valid := json.Unmarshal(data, &note) == nil && note.Name != "" && !note.AskedAt.IsZero()
		age := now.Sub(note.AskedAt)
		if !valid || age > lostRequestExpiry {
			if err := s.journal.forgetRequest(file); err != nil {
				return err
			}
			continue
		}
		// The first one after the note tried last, or else the first of all.
		if age >= lostRequestAge && (path == "" || (path <= s.lastLostLookup && file > s.lastLostLookup)) {
			path, name = file, note.Name
		}
	}
	if path == "" || now.Before(s.nextLostLookup) || !budget.allows(2) {
		return nil
	}
	s.lastLostLookup, s.nextLostLookup = path, now.Add(lostRequestInterval)
	return s.recoverLostRequest(ctx, path, name, workers, budget)
}

// recoverLostRequest keeps the note, for another attempt, unless the runner is
// gone or is not RunnerHub's to remove.
func (s *scaler) recoverLostRequest(ctx context.Context, path, name string, workers []workerResponse, budget removalBudget) error {
	var runner *scaleset.RunnerReference
	err := budget.spend(ctx, func(ctx context.Context) (err error) {
		runner, err = s.github.GetRunnerByName(ctx, name)
		return err
	})
	switch {
	case err != nil:
	case runner == nil:
		return s.journal.forgetRequest(path)
	case runner.ID <= 0 || runner.Name != name || runner.RunnerScaleSetID != s.scaleSetID ||
		slices.ContainsFunc(workers, func(w workerResponse) bool {
			return w.RunnerName == name || w.GitHubRunnerID == int64(runner.ID)
		}):
		s.logger.Warn("left a GitHub runner alone that this listener did not lose", "pool", s.hub.poolID, "runner", name)
		return s.journal.forgetRequest(path)
	default:
		err = budget.spend(ctx, func(ctx context.Context) error {
			if err := s.hub.abandonIfMissing(ctx, registration{Name: name, ID: int64(runner.ID)}); err != nil {
				return err
			}
			return s.removeRegistration(ctx, int64(runner.ID))
		})
	}
	if err != nil {
		s.logger.Warn("could not remove a runner whose request was interrupted; will try again", "pool", s.hub.poolID, "runner", name, "failure", listenerFailureSummary(err))
		return nil
	}
	s.logger.Info("removed a GitHub runner whose request was interrupted", "pool", s.hub.poolID, "runner", name, "githubRunnerID", runner.ID)
	return s.journal.forgetRequest(path)
}
