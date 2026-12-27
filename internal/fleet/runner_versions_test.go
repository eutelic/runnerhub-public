package fleet

import (
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/core"
)

var runnerNow = time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)

const oldImage, newImage = "ghcr.io/actions/actions-runner:2.337.0", "ghcr.io/actions/actions-runner:2.339.1"

func runnerPool(id, image string) core.RunnerPool {
	return core.RunnerPool{ID: id, Name: id, Image: image, Isolation: core.IsolationContainerTrusted}
}

// refusedRun is a worker that GitHub refused, already cleaned up.
func refusedRun(pool core.RunnerPool, ago time.Duration) core.Worker {
	return core.Worker{PoolID: pool.ID, Image: pool.Image, Isolation: pool.Isolation, State: core.WorkerDeleted, RefusedRunnerVersion: "2.337.0",
		CreatedAt: runnerNow.Add(-ago - 10*time.Second), FailedAt: runnerNow.Add(-ago)}
}

func TestApplyRunnerRefusal(t *testing.T) {
	held := core.RunnerRefusal{Version: "2.337.0", Refused: 3, LastAt: runnerNow}
	for name, tc := range map[string]struct {
		refusal core.RunnerRefusal
		healthy bool
		limit   int
	}{
		"below the limit": {core.RunnerRefusal{Refused: 2, LastAt: runnerNow}, true, 5},
		"held":            {held, false, 1},
		"retry due":       {core.RunnerRefusal{Refused: 3, LastAt: runnerNow.Add(-core.RunnerRefusalRetry)}, true, 2},
	} {
		h := Health{Healthy: true, CapacityLimit: 5}
		h.ActiveWorkers = 1
		h.ApplyRunnerRefusal(tc.refusal, runnerNow)
		if h.Healthy != tc.healthy || h.CapacityLimit != tc.limit || (len(h.Reasons) == 0) != tc.healthy {
			t.Errorf("%s: %+v", name, h)
		}
	}
}

func day(month time.Month, d int) time.Time { return time.Date(2026, month, d, 0, 0, 0, 0, time.UTC) }

func TestRunnerVersionsSupport(t *testing.T) {
	releases := RunnerReleases{KnownAt: runnerNow, Releases: []RunnerRelease{
		{"2.339.1", day(12, 16)}, {"2.339.0", day(12, 10)}, {"2.338.0", day(10, 6)}, {"2.337.0", day(8, 26)}}}
	enterprise := releases
	enterprise.NoEstimates = true
	scheduled := releases
	scheduled.Schedules = map[string]RunnerSchedule{
		"2.337.0": {KnownAt: runnerNow, EndsAt: runnerNow.Add(RunnerSupportWarning)},
		"2.336.0": {KnownAt: runnerNow, EndsAt: runnerNow},
		"2.338.0": {KnownAt: runnerNow},
		"2.339.0": {TriedAt: runnerNow}, // GitHub did not answer.
	}
	for _, tc := range []struct {
		name, version string
		known         RunnerReleases
		status        string
		ends          time.Time
		estimated     bool
	}{
		{"offline", "2.337.0", RunnerReleases{}, RunnerSupportUnknown, time.Time{}, false},
		{"latest", "2.339.1", releases, RunnerSupportCurrent, time.Time{}, false},
		{"newer than the list", "2.400.0", releases, RunnerSupportCurrent, time.Time{}, false},
		{"estimate far away", "2.339.0", releases, RunnerSupportOutdated, day(12, 16).Add(RunnerSupportWindow), true},
		{"estimate past is no proof", "2.337.0", releases, RunnerSupportEnding, day(10, 6).Add(RunnerSupportWindow), true},
		{"enterprise server", "2.337.0", enterprise, RunnerSupportOutdated, time.Time{}, false},
		{"schedule beats estimate", "2.337.0", scheduled, RunnerSupportEnding, runnerNow.Add(RunnerSupportWarning), false},
		{"schedule past", "2.336.0", scheduled, RunnerSupportEnded, runnerNow, false},
		{"schedule without a date", "2.338.0", scheduled, RunnerSupportOutdated, time.Time{}, false},
		{"failed schedule keeps the estimate", "2.339.0", scheduled, RunnerSupportOutdated, day(12, 16).Add(RunnerSupportWindow), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := runnerPool("a", "ghcr.io/actions/actions-runner:"+tc.version+"@sha256:"+strings.Repeat("a", 64))
			got := RunnerVersions([]core.RunnerPool{pool}, nil, nil, tc.known, runnerNow)
			if len(got) != 1 || got[0].Version != tc.version || got[0].Status != tc.status || !got[0].SupportEndsAt.Equal(tc.ends) || got[0].SupportEndsEstimated != tc.estimated {
				t.Fatalf("got %+v", got)
			}
		})
	}
	got := RunnerVersions([]core.RunnerPool{runnerPool("a", oldImage)}, nil, nil, releases, runnerNow)[0]
	if got.AgeDays != 122 || got.LatestVersion != "2.339.1" {
		t.Fatalf("age=%d latest=%q", got.AgeDays, got.LatestVersion)
	}
}

func TestRunnerVersionsUseWorkersOfCustomImages(t *testing.T) {
	custom := runnerPool("a", "example.com/runner:7.1.2")
	disabled := runnerPool("off", oldImage)
	disabled.ScaleSetDisabled = true
	pools := []core.RunnerPool{custom, runnerPool("b", custom.Image), disabled}
	if got := RunnerVersions(pools, nil, nil, RunnerReleases{}, runnerNow); len(got) != 1 || got[0].Version != "" || strings.Join(got[0].Pools, ",") != "a,b" {
		t.Fatalf("a custom tag is not a runner version: %+v", got)
	}
	workers := []core.Worker{
		{PoolID: "a", Image: custom.Image, Isolation: custom.Isolation, GitHubRunnerVersion: "2.339.1", CreatedAt: runnerNow.Add(-time.Hour)},
		{PoolID: "b", Image: custom.Image, Isolation: custom.Isolation, GitHubRunnerVersion: "2.336.0", CreatedAt: runnerNow.Add(-2 * time.Hour)},
	}
	if got := RunnerVersions(pools, nil, workers, RunnerReleases{}, runnerNow); got[0].Version != "2.339.1" {
		t.Fatalf("version=%q, want the newest worker's", got[0].Version)
	}
	workers = append(workers, refusedRun(custom, time.Minute))
	if got := RunnerVersions(pools, nil, workers, RunnerReleases{}, runnerNow); got[0].Version != "2.337.0" || got[0].Status != RunnerSupportRefused {
		t.Fatalf("got %+v, want refused", got)
	}
}

// Hosts that supply the runner can have different versions.
func TestRunnerVersionsListEachHostRunner(t *testing.T) {
	pool := core.RunnerPool{ID: "n", Name: "native", Isolation: core.IsolationHostPersistent}
	unused := core.RunnerPool{ID: "u", Name: "unused", Isolation: core.IsolationHostPersistent}
	hosts := []core.Host{{ID: "h1", Name: "good"}, {ID: "h2", Name: "old"}, {ID: "h3", Name: "gone", State: core.HostArchived}}
	run := func(host, version string) core.Worker {
		return core.Worker{PoolID: "n", HostID: host, Isolation: pool.Isolation, State: core.WorkerDeleted, GitHubRunnerVersion: version, CreatedAt: runnerNow.Add(-time.Hour)}
	}
	refused := refusedRun(pool, time.Minute)
	refused.HostID = "h2"
	got := RunnerVersions([]core.RunnerPool{pool, unused}, hosts, []core.Worker{run("h1", "2.339.1"), refused, run("h3", "2.330.0")}, RunnerReleases{}, runnerNow)
	if len(got) != 3 || got[0].Host != "good" || got[0].Version != "2.339.1" || got[0].Status == RunnerSupportRefused ||
		got[1].Host != "old" || got[1].Version != "2.337.0" || got[1].Status != RunnerSupportRefused ||
		got[2].Host != "" || got[2].Version != "" || got[2].Pools[0] != "unused" {
		t.Fatalf("got %+v", got)
	}
}

func TestCompareRunnerVersions(t *testing.T) {
	if CompareRunnerVersions("2.100.0", "2.99.9") <= 0 || CompareRunnerVersions("2.339.0", "2.339.1") >= 0 || CompareRunnerVersions("2.1.0", "2.1.0") != 0 {
		t.Fatal("versions are not compared by number")
	}
}

func TestRuntimeHealthNamesTheRefusedRunner(t *testing.T) {
	pool := runnerPool("a", oldImage)
	w := refusedRun(pool, time.Minute)
	w.FailureReason = core.DeprecatedRunnerDetail("2.337.0")
	got := PoolRuntimeHealth(pool.ID, []core.Worker{w}, runnerNow)
	if got.State != "degraded" || got.RefusedRunnerVersion != "2.337.0" || got.LastFailureReason != w.FailureReason {
		t.Fatalf("health=%+v", got)
	}
}
