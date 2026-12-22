package reconcile

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/githubrunner"
	"github.com/eutelic/runnerhub/internal/readiness"
	"github.com/eutelic/runnerhub/internal/store"
)

// Every GitHub call hangs until its 30s client timeout. The tick takes far
// longer than the stall limit, yet the control plane must stay ready.
func TestGitHubOutageDoesNotStallReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := context.Background()
		st, _, _ := newTestHub(t)
		now := time.Now().UTC()
		for i := range 40 {
			w := core.Worker{ID: fmt.Sprintf("w%d", i), PoolID: "p", State: core.WorkerReady, GitHubRunnerID: int64(i + 1), CreatedAt: now}
			if err := st.UpsertWorker(ctx, w); err != nil {
				t.Fatal(err)
			}
		}
		ready := readiness.New(st.ProbeReadWrite)
		calls := 0
		gh := runnerPollHook{Backend: missingGH{}, getRunner: func() (githubrunner.Runner, error) {
			calls++
			time.Sleep(30 * time.Second)
			if got := ready.Check(ctx); got != readiness.Ready {
				t.Errorf("call %d: control plane is %s during a GitHub outage", calls, got)
			}
			return githubrunner.Runner{}, errors.New("dial tcp: i/o timeout")
		}}
		r := &Reconciler{Store: st, GitHub: gh, Progress: ready.Loop("reconciler", 5*time.Minute)}
		_ = r.Once(ctx)
		if calls != 40 {
			t.Fatalf("polled %d runners, want 40", calls)
		}
	})
}

type unreadableWorkersStore struct{ *store.SQLite }

func (unreadableWorkersStore) ListNonDeletedWorkers(context.Context) ([]core.Worker, error) {
	return nil, errors.New("disk I/O error")
}

func TestReconcilerMakesNoProgressWithoutDatabase(t *testing.T) {
	st, _, _ := newTestHub(t)
	r := &Reconciler{Store: unreadableWorkersStore{st}, Progress: func() { t.Error("reported progress without reading workers") }}
	if err := r.Once(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
}
