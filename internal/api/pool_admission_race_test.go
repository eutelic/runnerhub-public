package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/policy"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

// serialCreateStore reports reservations that overlap. Host selection and its
// reservation share one lock, so a second create cannot begin before the first
// is committed; if it could, both may have chosen the same free room. Counting
// overbooked machines alone would find that only now and then.
type serialCreateStore struct {
	*store.SQLite
	creating, overlapped atomic.Int64
}

func (s *serialCreateStore) CreateWorkerWithCommand(ctx context.Context, worker core.Worker, command agent.Command) error {
	if s.creating.Add(1) > 1 {
		s.overlapped.Add(1)
	}
	defer s.creating.Add(-1)
	time.Sleep(5 * time.Millisecond) // long enough for another create to arrive
	return s.SQLite.CreateWorkerWithCommand(ctx, worker, command)
}

// Listeners for every pool, two per pool as during a restart handover, send
// preflights and creates at the same time while finished workers are cleaned
// up. A separate reader checks each committed snapshot: the two agents of the
// shared machine must never reserve more than that machine has.
func TestConcurrentListenersStayWithinSharedMachine(t *testing.T) {
	for _, fairness := range []bool{false, true} {
		t.Run(fmt.Sprintf("fairness=%v", fairness), func(t *testing.T) {
			t.Parallel()
			ctx := t.Context()
			db, err := store.OpenSQLite(":memory:")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			creates := &serialCreateStore{SQLite: db}
			hub, err := agenthub.New(creates, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
			if err != nil {
				t.Fatal(err)
			}
			fleet, simPools := admissionSimFleet()
			// checked maps enrolled hosts back to the simulated fleet, whose
			// IDs admissionSimViolation knows.
			checked := map[string]string{}
			for _, h := range fleet[:2] {
				modes := []core.IsolationMode{}
				for _, mode := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD, core.IsolationHostPersistent} {
					if h.Tags["isolation."+string(mode)] == "true" {
						modes = append(modes, mode)
					}
				}
				enrolled, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
					Name: h.Name, Provider: h.Provider, PlacementDomainID: h.PlacementDomainID,
					Capabilities: provider.Capabilities{Provider: h.Provider, Capacity: h.Capacity, IsolationModes: modes, Labels: h.Tags},
				})
				if err != nil {
					t.Fatal(err)
				}
				checked[enrolled.HostID] = h.ID
			}
			pools := map[string]core.RunnerPool{}
			for _, p := range simPools {
				if err := db.UpsertPool(ctx, p.RunnerPool); err != nil {
					t.Fatal(err)
				}
				pools[p.ID] = p.RunnerPool
			}
			svc := &Service{
				Store: db, Hub: hub, Catalog: apiFakeCatalog{}, Scheduler: scheduler.Scheduler{Store: db},
				Policy: policy.Engine{AllowPrivileged: true}, AdmissionFairness: fairness,
			}
			handler := svc.Handler()
			post := func(pool, route, body string) *httptest.ResponseRecorder {
				w := httptest.NewRecorder()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/"+pool+"/"+route, strings.NewReader(body)))
				return w
			}

			// Built up front: the JIT helper may only fail the test goroutine.
			const attempts = 10
			type registration struct{ pool, body string }
			var plans [][]registration
			runnerID := int64(0)
			for _, p := range simPools {
				for listener := range 2 {
					var plan []registration
					for n := range attempts {
						runnerID++
						name := fmt.Sprintf("%s-%d-%d", p.ID, listener, n)
						plan = append(plan, registration{p.ID, fmt.Sprintf(`{"runnerName":%q,"githubRunnerId":%d,"jitConfig":%q,"requireDemand":%v}`,
							name, runnerID, encodeTestScaleJITConfig(t, runnerID, name, 1, "https://github.com/acme/"+p.ID), fairness)})
					}
					plans = append(plans, plan)
				}
			}

			var listeners, observers sync.WaitGroup
			var admitted, refused atomic.Int64
			done, start, full := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			for _, plan := range plans {
				listeners.Add(1)
				go func() {
					defer listeners.Done()
					<-start
					for _, r := range plan {
						if w := post(r.pool, "scale-admission", `{"target":30}`); w.Code != http.StatusOK {
							t.Errorf("%s preflight: %d %s", r.pool, w.Code, w.Body)
							return
						}
						switch w := post(r.pool, "scale-workers", r.body); w.Code {
						case http.StatusAccepted:
							admitted.Add(1)
							var worker core.Worker
							if err := json.Unmarshal(w.Body.Bytes(), &worker); err != nil || checked[worker.HostID] == "" || r.pool == "oversized" {
								t.Errorf("%s: unexpected worker %+v: %v", r.pool, worker, err)
							}
						case http.StatusConflict:
							refused.Add(1)
							if r.pool != "oversized" {
								once.Do(func() { close(full) })
							}
						default:
							t.Errorf("%s create: %d %s", r.pool, w.Code, w.Body)
						}
					}
				}()
			}
			snapshot := func() error {
				hosts, workers, err := db.PlacementSnapshot(ctx)
				if err != nil {
					return err
				}
				for i := range hosts {
					hosts[i].ID = checked[hosts[i].ID]
				}
				for i := range workers {
					workers[i].HostID = checked[workers[i].HostID]
				}
				return admissionSimViolation(hosts, pools, workers)
			}
			observers.Add(2)
			go func() { // capacity observer
				defer observers.Done()
				for {
					if err := snapshot(); err != nil {
						t.Error(err)
						return
					}
					select {
					case <-done:
						return
					case <-time.After(5 * time.Millisecond):
					}
				}
			}()
			go func() { // agents: accept each create, finish it, then clean up
				defer observers.Done()
				// Nothing finishes before a job was refused for lack of room, so
				// every run has contention.
				select {
				case <-full:
				case <-done:
				}
				for {
					for hostID := range checked {
						for _, command := range hub.Next(hostID) {
							worker, err := db.GetWorker(ctx, command.WorkerID)
							if err != nil {
								t.Error(err)
								return
							}
							err = db.AckCommand(ctx, command.ID, time.Now())
							for _, state := range []core.WorkerState{core.WorkerBusy, core.WorkerCleanupPending, core.WorkerDeleted} {
								worker.State, worker.ProviderHandle = state, "container-"+worker.ID
								err = errors.Join(err, db.UpsertWorker(ctx, worker))
							}
							if err != nil {
								t.Error(err)
								return
							}
						}
					}
					select {
					case <-done:
						return
					case <-time.After(5 * time.Millisecond):
					}
				}
			}()
			close(start)
			listeners.Wait()
			close(done)
			observers.Wait()
			t.Logf("%d workers admitted, %d creates refused", admitted.Load(), refused.Load())
			if n := creates.overlapped.Load(); n > 0 {
				t.Errorf("%d reservations began before the previous one was committed", n)
			}
			// The oversized pool alone accounts for 2*attempts refusals.
			if admitted.Load() == 0 || refused.Load() <= 2*attempts {
				t.Fatalf("no contention: %d admitted, %d refused", admitted.Load(), refused.Load())
			}
		})
	}
}
