package cireconcile

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

// leakyStore fails with text that viewers must not see, and stops the loop
// after its first audit entry.
type leakyStore struct {
	*store.SQLite
	stop    context.CancelFunc
	details []string
}

var errLeaky = errors.New("dial tcp 10.9.8.7:443: open /run/private/control.db")

func (s *leakyStore) ListCIWorkerCandidates(context.Context, time.Time, time.Time) ([]core.Worker, error) {
	return nil, errLeaky
}

func (s *leakyStore) AppendAudit(_ context.Context, e core.AuditEvent) error {
	s.details = append(s.details, e.SafeDetail)
	s.stop()
	return nil
}

func TestFailedLoopKeepsInternalErrorsPrivate(t *testing.T) {
	var logged bytes.Buffer
	previous := log.Writer()
	log.SetOutput(&logged)
	defer log.SetOutput(previous)
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	st := &leakyStore{SQLite: db, stop: cancel}
	_ = (&Reconciler{Store: st, GitHub: noCallGitHub{}}).Run(ctx)
	if len(st.details) != 1 || !strings.Contains(st.details[0], "see the RunnerHub server log") ||
		strings.Contains(st.details[0], "10.9.8.7") || strings.Contains(st.details[0], "/run/private") {
		t.Fatalf("audit: %q", st.details)
	}
	if !strings.Contains(logged.String(), errLeaky.Error()) {
		t.Fatalf("server log lost the error: %s", &logged)
	}
}
