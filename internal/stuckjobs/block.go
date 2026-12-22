package stuckjobs

import (
	"fmt"
	"time"
)

const (
	// changingBlockTTL is how long a run is left alone after GitHub showed a
	// reason that may go away.
	changingBlockTTL = 10 * time.Minute
	// repositoryBlockTTL is how long a missing App permission is remembered.
	repositoryBlockTTL = 30 * time.Minute
)

// block is a reason for not cancelling a run, and how long it holds. It is
// remembered so that a blocked run does not cost GitHub requests every scan.
type block struct {
	reason     string
	ttl        time.Duration
	repository bool // applies to every run in the repository
}

// attemptBlock cannot change for this attempt. It outlasts the 24 hours for
// which GitHub keeps a job queued.
func attemptBlock(reason string) block { return block{reason: reason, ttl: reportedTTL} }

func changingBlock(reason string) block { return block{reason: reason, ttl: changingBlockTTL} }

func repositoryBlock(reason string) block {
	return block{reason: reason, ttl: repositoryBlockTTL, repository: true}
}

type activeBlock struct {
	reason string
	until  time.Time
}

func attemptKey(f Finding) string {
	return fmt.Sprintf("%s/%d/%d", f.Repo, f.Job.RunID, f.Job.Attempt)
}

// blockedReason returns the remembered reason for not cancelling a run, if any.
func (w *Watchdog) blockedReason(f Finding) string {
	for _, key := range []string{f.Repo, attemptKey(f)} {
		if b, ok := w.blocked[key]; ok && w.now().Before(b.until) {
			return b.reason
		}
	}
	return ""
}

func (w *Watchdog) remember(f Finding, b block) {
	for key, old := range w.blocked {
		if !w.now().Before(old.until) {
			delete(w.blocked, key)
		}
	}
	key := attemptKey(f)
	if b.repository {
		key = f.Repo
	}
	w.blocked[key] = activeBlock{reason: b.reason, until: w.now().Add(b.ttl)}
}
