//go:build failuretest

package failure

import (
	"math/rand/v2"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

func soakSetting(t *testing.T, name string, fallback int64) int64 {
	t.Helper()
	raw := os.Getenv(name)
	if raw == "" {
		return fallback
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return n
}

func openFiles() int {
	files, _ := os.ReadDir("/proc/self/fd") // Empty where there is no procfs.
	return len(files)
}

// dropOrphans plays GitHub removing offline runners after a day. A listener that
// stops between GitHub creating a registration and the reply cannot remove it,
// and no worker record names it. Any other registration left is a leak, which
// idle reports.
func (f *fleet) dropOrphans() int {
	f.t.Helper()
	left := func() (n int) {
		f.gh.view(func() { n = len(f.gh.runners) })
		return n
	}
	for deadline := time.Now().Add(20 * time.Second); left() > 0 && time.Now().Before(deadline); {
		time.Sleep(100 * time.Millisecond)
	}
	recorded := map[string]bool{}
	for _, w := range f.cp.workers() {
		recorded[w.RunnerName] = true
	}
	n := 0
	f.gh.view(func() {
		for id, r := range f.gh.runners {
			if !r.online && r.job == nil && !recorded[r.name] {
				f.t.Logf("left to GitHub: runner %d %s", id, r.name)
				delete(f.gh.runners, id)
				n++
			}
		}
	})
	return n
}

// Many jobs run while the control plane, agents and listener restart at random,
// hosts lose power, messages arrive twice and replies from GitHub are lost.
// Every job must run once and nothing may be left behind. Only a job that ran on
// a host that lost power may fail. RUNNERHUB_SOAK_JOBS sets the number of jobs
// and RUNNERHUB_SOAK_SEED repeats one order of events; see docs/FAILURE_TESTS.md.
func TestRandomRestartSoak(t *testing.T) {
	total := int(soakSetting(t, "RUNNERHUB_SOAK_JOBS", 0))
	if total == 0 {
		t.Skip("set RUNNERHUB_SOAK_JOBS to run the soak")
	}
	seed := soakSetting(t, "RUNNERHUB_SOAK_SEED", time.Now().UnixNano())
	t.Logf("RUNNERHUB_SOAK_SEED=%d", seed)
	rng := rand.New(rand.NewPCG(uint64(seed), 0)) // #nosec G404 -- repeatable, not secret.
	f := newFleet(t, 8, 8, 8)
	defer func() {
		if t.Failed() {
			t.Log(f.describe())
		}
	}()
	f.gh.view(func() {
		// A dropped reply can leave a session that nobody uses. GitHub's own delay was
		// not measured; this is above the pause between a listener's polls.
		f.gh.expiry = 10 * time.Second
		replies := rand.New(rand.NewPCG(uint64(seed), 1)) // #nosec G404
		f.gh.drop = func(path string) bool {
			// The listener removes a registration whose ID it never learned
			// after half an hour, which this test does not wait for.
			if strings.HasSuffix(path, "/generatejitconfig") {
				return false
			}
			f.gh.mu.Lock()
			defer f.gh.mu.Unlock()
			return replies.IntN(50) == 0
		}
	})

	var jobs []*fakeJob
	events := map[string]int{}
	goroutines, files := 0, 0
	lastDone, progress, nextEvent := 0, time.Now(), time.Now().Add(time.Second)
	began := time.Now()
	for {
		done := f.gh.countJobs(jobs, jobCompleted)
		if done > lastDone {
			lastDone, progress = done, time.Now()
		}
		if done == total {
			break
		}
		if time.Since(progress) > 3*time.Minute {
			t.Fatalf("no job finished for 3 minutes after %d of %d (events %v)\n%s", done, total, events, f.describe())
		}
		if n := min(total-len(jobs), 1+rng.IntN(12)); n > 0 && len(jobs)-done < 48 {
			jobs = append(jobs, f.gh.enqueue(n)...)
		}
		f.gh.failLostJobs()
		var running []*fakeJob
		f.gh.view(func() {
			for _, j := range jobs {
				if j.state == jobRunning {
					running = append(running, j)
				}
			}
		})
		for _, j := range running {
			if rng.IntN(60) == 0 {
				f.gh.finish(j)
			}
		}
		if time.Now().After(nextEvent) {
			nextEvent = time.Now().Add(time.Duration(500+rng.IntN(2500)) * time.Millisecond)
			pause := time.Duration(rng.IntN(800)) * time.Millisecond
			m := f.machines[rng.IntN(len(f.machines))]
			event := []string{"control plane", "listener", "listener killed", "agent", "power", "duplicates"}[rng.IntN(6)]
			events[event]++
			switch event {
			case "control plane":
				f.cp.stop()
				time.Sleep(pause)
				f.cp.start()
			case "listener":
				f.listener.stop(syscall.SIGTERM)
				time.Sleep(pause)
				f.listener.start()
			case "listener killed":
				f.listener.stop(syscall.SIGKILL)
				time.Sleep(pause)
				f.gh.expireSession()
				f.listener.start()
			case "agent":
				m.partition()
				time.Sleep(pause)
				m.startAgent()
			case "power":
				m.powerOff()
				time.Sleep(pause)
				m.startAgent()
			case "duplicates":
				f.gh.view(func() { f.gh.duplicate = !f.gh.duplicate })
			}
		}
		if goroutines == 0 && done >= total/4 {
			goroutines, files = runtime.NumGoroutine(), openFiles()
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Logf("%d jobs in %s, events %v, listener exits %d", total, time.Since(began).Round(time.Second), events, f.listener.unexpectedExits())

	f.gh.view(func() { f.gh.drop, f.gh.duplicate = nil, false })
	orphans := f.dropOrphans()
	if orphans > events["listener"]+events["listener killed"]+f.listener.unexpectedExits() {
		t.Errorf("%d registrations left behind, more than the listener stopped", orphans)
	}
	f.idle()
	failed := 0
	f.gh.view(func() {
		for _, j := range jobs {
			if j.starts != 1 {
				t.Errorf("%s started %d times", j.name, j.starts)
			}
			if j.result == "failed" {
				failed++
			}
		}
	})
	if failed > 0 && events["power"] == 0 {
		t.Errorf("%d jobs failed although no host lost power", failed)
	}
	f.eventually("every host to be online with nothing to clean up", func() bool {
		for _, m := range f.machines {
			if h := f.cp.host(m.hostID()); h.State != core.HostOnline || len(h.PendingLostCleanup) != 0 {
				return false
			}
		}
		return true
	})
	info, err := os.Stat(f.cp.db)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("%d jobs failed with their host, %d registrations left to GitHub, %d workers recorded, database %d KiB, goroutines %d then %d, open files %d then %d",
		failed, orphans, len(f.cp.workers()), info.Size()>>10, goroutines, runtime.NumGoroutine(), files, openFiles())
}
