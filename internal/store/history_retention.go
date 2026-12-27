package store

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

const (
	// MinHistoryRetention is the shortest age at which finished records may be
	// deleted. CI Efficiency reads furthest back: 90 days, plus the 31 days in
	// which a run can still be repeated. The rest is margin.
	MinHistoryRetention = 150 * 24 * time.Hour
	// KeptPoolWorkers is how many of each pool's newest workers are kept at any
	// age. Pool health and recommendations read that many.
	KeptPoolWorkers = 50

	// HistoryListening is how long the control plane must have been listening
	// without a break before it deletes history, or audit entries by age. A
	// changed clock is such a break. So a clock that is suddenly far ahead does
	// not make recent records look old before there was most of a day to notice it. It is less than a day, so that
	// a stop every night does not prevent the deletion for good.
	HistoryListening = 20 * time.Hour

	historyBatchSize = 100
	historyMaxRows   = 10000
)

// CheckHistoryRetention refuses an age that would delete records RunnerHub
// still reads. Zero and negative ages turn the deletion off.
func CheckHistoryRetention(age time.Duration) error {
	if age > 0 && age < MinHistoryRetention {
		return fmt.Errorf("history must be kept for at least %d days, because RunnerHub reads up to that far back; use 0 to keep it forever", days(MinHistoryRetention))
	}
	return nil
}

func days(age time.Duration) int { return int(age / (24 * time.Hour)) }

// HistoryCursor is where the next part of a history sweep starts. The zero
// value starts a new sweep.
type HistoryCursor struct {
	Table int
	Row   int64
}

// HistoryPruneResult reports one part of a history sweep.
type HistoryPruneResult struct {
	// Deleted counts deleted rows by what they record.
	Deleted map[string]int64
	// Kept counts rows past the age limit that are still needed, or whose age or
	// content can't be read.
	Kept int64
	// Next is where to continue. It is zero when the sweep is complete.
	Next HistoryCursor
}

// Summary describes the result in counts only.
func (r HistoryPruneResult) Summary(age time.Duration) string {
	counts := make([]string, 0, len(r.Deleted))
	for what, n := range r.Deleted {
		if n > 0 {
			counts = append(counts, fmt.Sprintf("%s: %d", what, n))
		}
	}
	slices.Sort(counts)
	deleted := "nothing"
	if len(counts) > 0 {
		deleted = strings.Join(counts, ", ")
	}
	text := fmt.Sprintf("Older than %d days, deleted: %s. Kept because still needed or unreadable: %d.", days(age), deleted, r.Kept)
	if r.Next != (HistoryCursor{}) {
		text += " The sweep continues later."
	}
	return text
}
