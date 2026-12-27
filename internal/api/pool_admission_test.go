package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/agent"
	"github.com/eutelic/runnerhub/internal/agenthub"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/provider"
	"github.com/eutelic/runnerhub/internal/scheduler"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestScaleAdmissionHonorsTurnsAndMaintenance(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenSQLite(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	hub, err := agenthub.New(db, "0123456789abcdef", "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	resources := core.Resources{CPUMillis: 1000, MemoryBytes: 1 << 30}
	host, err := hub.Enroll(ctx, "0123456789abcdef", agent.EnrollRequest{
		Name: "compute", Provider: "docker", Capabilities: provider.Capabilities{
			Provider: "docker", Capacity: resources,
			IsolationModes: []core.IsolationMode{core.IsolationContainerTrusted},
			Labels:         map[string]string{"isolation.container-trusted": "true"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"a", "b"} {
		pool := core.RunnerPool{
			ID: id, Name: id, Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: id},
			Isolation: core.IsolationContainerTrusted, Resources: resources, MaxConcurrency: 2,
		}
		if err := db.UpsertPool(ctx, pool); err != nil {
			t.Fatal(err)
		}
	}
	svc := &Service{
		Store: db, Hub: hub, Catalog: apiFakeCatalog{}, Scheduler: scheduler.Scheduler{Store: db},
		AdmissionFairness: true,
	}
	handler := svc.Handler()
	post := func(pool, route, body string, want int) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/pools/"+pool+"/"+route, strings.NewReader(body)))
		if w.Code != want {
			t.Fatalf("%s %s: status=%d want=%d body=%s", pool, route, w.Code, want, w.Body.String())
		}
		return w
	}
	preflight := func(pool, body string, healthy bool, reason string) {
		t.Helper()
		w := post(pool, "scale-admission", body, http.StatusOK)
		var out scaleAdmissionResponse
		if err := json.NewDecoder(w.Body).Decode(&out); err != nil || !out.Enabled || out.Healthy != healthy ||
			!strings.Contains(strings.Join(out.Reasons, " "), reason) {
			t.Fatalf("pool %s: preflight=%+v error=%v, want healthy=%v reason=%q", pool, out, err, healthy, reason)
		}
	}
	const activeDemand = `{"target":2}`
	runnerA := `{"runnerName":"jit-a","githubRunnerId":11,"jitConfig":"` + encodeTestScaleJITConfig(t, 11, "jit-a", 1, "https://github.com/acme/a") + `","requireDemand":true}`
	runnerB := `{"runnerName":"jit-b","githubRunnerId":12,"jitConfig":"` + encodeTestScaleJITConfig(t, 12, "jit-b", 1, "https://github.com/acme/b") + `","requireDemand":true}`
	preflight("a", activeDemand, true, "")
	preflight("b", activeDemand, false, "older pool")
	conflict := post("b", "scale-workers", runnerB, http.StatusConflict)
	if !strings.Contains(conflict.Body.String(), "older pool") {
		t.Fatalf("missing deferral reason: %s", conflict.Body.String())
	}
	// A canceled intent releases the turn even when an older listener has
	// already passed preflight. Re-reporting places it behind the waiter.
	preflight("a", `{"target":0}`, false, "")
	post("a", "scale-workers", runnerA, http.StatusConflict)
	preflight("a", activeDemand, false, "older pool")
	preflight("b", activeDemand, true, "")

	if err := db.SetMaintenance(ctx, store.MaintenanceState{Paused: true}); err != nil {
		t.Fatal(err)
	}
	preflight("b", activeDemand, false, "paused")
	post("b", "scale-workers", runnerB, http.StatusConflict)
	if err := db.SetMaintenance(ctx, store.MaintenanceState{}); err != nil {
		t.Fatal(err)
	}
	w := post("b", "scale-workers", runnerB, http.StatusAccepted)
	var worker core.Worker
	if err := json.NewDecoder(w.Body).Decode(&worker); err != nil || worker.HostID != host.HostID {
		t.Fatalf("worker=%+v err=%v", worker, err)
	}
	got := hub.Next(host.HostID)
	if len(got) != 1 || got[0].WorkerID != worker.ID {
		t.Fatalf("commands=%+v, want one worker create", got)
	}
	preflight("a", activeDemand, false, "cpu exhausted")
	worker.State = core.WorkerDeleted
	if err := db.UpsertWorker(ctx, worker); err != nil {
		t.Fatal(err)
	}
	// Logical deletion does not prove a leased create never ran.
	preflight("a", activeDemand, false, "cpu exhausted")
	if err := db.AckCommand(ctx, got[0].ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	// The committed worker advances B's turn. It cannot replenish ahead of A.
	preflight("b", activeDemand, false, "older pool")
	preflight("a", activeDemand, true, "")
	post("a", "scale-workers", runnerA, http.StatusAccepted)
}

func TestAdmissionIntentExpirationAndRefresh(t *testing.T) {
	svc := &Service{}
	now := time.Now()
	svc.recordAdmissionIntent("p", 2, now)
	svc.recordAdmissionIntent("p", 3, now.Add(time.Minute))
	got := svc.admissionIntents["p"]
	if !got.WaitingSince.Equal(now) || !got.expires.Equal(now.Add(time.Minute+admissionDemandTTL)) || got.Target != 3 {
		t.Fatalf("refreshed intent=%+v", got)
	}
	svc.recordAdmissionIntent("p", 2, got.expires)
	if refreshed := svc.admissionIntents["p"]; !refreshed.WaitingSince.Equal(got.expires) {
		t.Fatalf("expired intent kept its previous priority: %+v", refreshed)
	}
}

// One slot, two pools that always want another worker.
func TestAdmissionWeightGivesProportionalTurns(t *testing.T) {
	for _, tc := range []struct {
		name    string
		weights [2]int
		want    string
	}{
		{"default", [2]int{0, 0}, "abababab"},
		{"three to one", [2]int{3, 1}, "aaabaaab"},
		{"one to two", [2]int{1, 2}, "abbabbab"},
		{"stored value above the range", [2]int{99, 1}, "aaaaaaaaaab"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, pools := singleSlotAdmissionService(t)
			ctx, now := t.Context(), time.Now()
			for i := range pools {
				pools[i].AdmissionWeight = tc.weights[i]
				if err := svc.Store.UpsertPool(ctx, pools[i]); err != nil {
					t.Fatal(err)
				}
			}
			got := ""
			for range tc.want {
				now = now.Add(time.Millisecond)
				for _, pool := range pools {
					svc.recordAdmissionIntent(pool.ID, 1, now)
				}
				admitted := 0
				// Ask in reverse, so that request order cannot explain the result.
				for _, pool := range []core.RunnerPool{pools[1], pools[0]} {
					if _, err := svc.selectAdmissionHost(ctx, pool, true, now); err != nil {
						continue
					}
					admitted++
					got += strings.TrimPrefix(pool.ID, "pool-")
					// Later than the demand above, as a real create is.
					now = now.Add(time.Millisecond)
					svc.advanceAdmissionTurn(pool, now)
					break
				}
				if admitted != 1 {
					t.Fatalf("after %q nobody was admitted", got)
				}
			}
			if got != tc.want {
				t.Fatalf("turns %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAdmissionTurnRestartsWithNewDemand(t *testing.T) {
	svc, now := &Service{AdmissionFairness: true}, time.Now()
	pool := core.RunnerPool{ID: "p", AdmissionWeight: 2}
	svc.advanceAdmissionTurn(pool, now) // no demand: nothing to count
	svc.recordAdmissionIntent("p", 5, now)
	svc.advanceAdmissionTurn(pool, now.Add(time.Second))
	if got := svc.admissionIntents["p"]; got.admitted != 1 || !got.WaitingSince.Equal(now) {
		t.Fatalf("mid-turn intent=%+v", got)
	}
	expired := now.Add(admissionDemandTTL)
	svc.recordAdmissionIntent("p", 5, expired)
	if got := svc.admissionIntents["p"]; got.admitted != 0 || !got.WaitingSince.Equal(expired) {
		t.Fatalf("intent after expiry=%+v", got)
	}
}
