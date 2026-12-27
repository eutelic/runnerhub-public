package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"path/filepath"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
	"github.com/eutelic/runnerhub/internal/telemetry"
)

// Sizing reads only part of a pool's history, which must never change the size.
func TestSizingHistoryDecidesLikeFullHistory(t *testing.T) {
	ctx, now := context.Background(), time.Now().UTC()
	const day = 24 * time.Hour
	type add func(end time.Duration, samples uint64, memory int64, change ...func(*core.Worker))
	updated := func(ago time.Duration) func(*core.Worker) {
		return func(w *core.Worker) { w.UpdatedAt = now.Add(-ago) }
	}
	random := func(seed uint64) func(add) {
		return func(add add) {
			rng := rand.New(rand.NewPCG(seed, 0)) // #nosec G404
			for range 1500 {
				end := time.Duration(rng.Int64N(int64(110 * day)))
				add(end, uint64(rng.IntN(4)), int64(1+rng.IntN(12))<<30, func(w *core.Worker) {
					w.UpdatedAt = w.CompletedAt.Add(time.Duration(rng.Int64N(int64(end))))
					w.Usage.PeakCPUMillis = int64(500 + rng.IntN(3500))
					w.ProviderOOMKilled = rng.IntN(100) == 0
					w.JobResult = []string{"succeeded", "succeeded", "failed", ""}[rng.IntN(4)]
					if rng.IntN(20) == 0 {
						w.Usage.PeakMemoryBytes = 64 << 30 // impossible, so rejected
					}
				})
			}
		}
	}
	for name, test := range map[string]struct {
		history func(add)
		memory  int64 // GiB; 0 compares only
		most    int   // workers read for sizing; 0 means any number
	}{
		"long jobs behind short ones": {memory: 16, history: func(add add) {
			for d := range 20 {
				start := time.Duration(d)*day + time.Hour
				for i := range 300 {
					add(start+time.Duration(i)*time.Minute, 1, 1<<30)
				}
				for i := range 4 {
					memory := int64(2 << 30)
					if d == 10 && i == 0 {
						memory = 12 << 30
					}
					add(start+time.Duration(i)*time.Hour, 8, memory)
				}
			}
		}},
		"old jobs updated again recently": {memory: 16, history: func(add add) {
			// The heavy job ended among the latest 50 but was updated before them.
			for i := range 60 {
				add(50*day+time.Duration(i)*time.Hour, 8, 1<<30, updated(time.Duration(i)*time.Minute))
			}
			add(20*day, 8, 12<<30, updated(20*day))
		}},
		"rare jobs": {memory: 16, history: func(add add) {
			for i := range 30 {
				add(time.Duration(i)*2*day, 8, 2<<30)
			}
			add(80*day, 8, 12<<30)
		}},
		"steady jobs": {most: 200, history: func(add add) {
			for i := range 3000 {
				add(time.Duration(i)*30*time.Minute, 8, 2<<30)
			}
		}},
		"random 1": {history: random(1)}, "random 2": {history: random(2)}, "random 3": {history: random(3)}, "random 4": {history: random(4)},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "runnerhub.db")
			st, err := store.OpenSQLite(path)
			if err != nil {
				t.Fatal(err)
			}
			defer st.Close()
			pool := core.RunnerPool{ID: "mixed", Name: "mixed", ScaleSetName: "mixed", GitHubInstallationID: 1, RunnerGroupID: 1, Labels: []string{"runnerhub"},
				Scope: core.GitHubScope{Kind: core.ScopeRepository, Owner: "acme", Repository: "app"}, Isolation: core.IsolationContainerTrusted,
				MaxConcurrency: 4, AutoTuneResources: true, Resources: core.Resources{CPUMillis: 4000, MemoryBytes: 16 << 30}}
			if err := st.UpsertPool(ctx, pool); err != nil {
				t.Fatal(err)
			}
			if err := st.UpsertHost(ctx, core.Host{ID: "host", Name: "host", Provider: "docker", State: core.HostOnline, LastSeenAt: now,
				Tags: map[string]string{"isolation.container-trusted": "true"}, Capacity: core.Resources{CPUMillis: 64000, MemoryBytes: 128 << 30, DiskBytes: 1000 << 30}}); err != nil {
				t.Fatal(err)
			}
			// The store stamps rows with the current time, so write them directly.
			db, err := sql.Open("sqlite", path+"?_pragma=busy_timeout(5000)&_pragma=synchronous(0)")
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			tx, err := db.Begin()
			if err != nil {
				t.Fatal(err)
			}
			n := 0
			test.history(func(end time.Duration, samples uint64, memory int64, change ...func(*core.Worker)) {
				n++
				at := now.Add(-end)
				w := core.Worker{ID: fmt.Sprintf("w-%05d", n), HostID: "host", PoolID: pool.ID, State: core.WorkerDeleted, JobResult: "succeeded", Resources: pool.Resources,
					CreatedAt: at.Add(-time.Minute), StartedAt: at.Add(-time.Minute), CompletedAt: at, UpdatedAt: at}
				w.Usage.Samples, w.Usage.PeakCPUMillis, w.Usage.PeakMemoryBytes, w.Usage.UpdatedAt = samples, 3000, memory, at
				for _, apply := range change {
					apply(&w)
				}
				data, err := json.Marshal(w)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec("INSERT INTO workers(id,data,updated_at) VALUES(?,?,?)", w.ID, data, w.UpdatedAt.Format(time.RFC3339Nano)); err != nil {
					t.Fatal(err)
				}
			})
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}

			all, err := st.ListWorkers(ctx)
			if err != nil {
				t.Fatal(err)
			}
			svc := &Service{Store: st}
			some, err := svc.listSizingHistory(ctx, pool)
			if err != nil {
				t.Fatal(err)
			}
			want, got := telemetry.RecommendResources(pool, all), telemetry.RecommendResources(pool, some)
			if test.memory != 0 && want.Recommended.MemoryBytes != test.memory<<30 {
				t.Fatalf("the full history recommends %d MiB, so this case shows nothing", want.Recommended.MemoryBytes>>20)
			}
			if test.most != 0 && len(some) > test.most {
				t.Errorf("kept %d of %d workers, want at most %d", len(some), len(all), test.most)
			}
			// Only the counts of ignored jobs, also part of Reason, cover less.
			for _, rec := range []*telemetry.ResourceRecommendation{&want, &got} {
				rec.StaleJobs, rec.RejectedJobs, rec.Reason = 0, 0, ""
			}
			if got != want {
				t.Errorf("with %d of %d workers:\ngot  %+v\nwant %+v", len(some), len(all), got, want)
			}

			hosts, err := st.ListHosts(ctx)
			if err != nil {
				t.Fatal(err)
			}
			saved := cappedResourceRecommendation(pool, all, hosts).Recommended
			if err := svc.maybeAutoTunePool(ctx, pool.ID); err != nil {
				t.Fatal(err)
			}
			if after, err := st.GetPool(ctx, pool.ID); err != nil || after.Resources != saved {
				t.Errorf("automatic sizing saved %+v, want %+v (%v)", after.Resources, saved, err)
			}
		})
	}
}
