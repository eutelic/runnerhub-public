package ciaudit

import (
	"reflect"
	"testing"
)

func TestAnalyzeCriticalPathSeparatesLatencySavings(t *testing.T) {
	jobs := []CriticalJob{
		{ID: "plan", DurationSeconds: 10},
		{ID: "test", Needs: []string{"plan"}, DurationSeconds: 100},
		{ID: "duplicate", Needs: []string{"plan"}, DurationSeconds: 80},
		{ID: "publish", Needs: []string{"test", "duplicate"}, DurationSeconds: 40},
	}
	got, err := AnalyzeCriticalPath(jobs, map[string]bool{"test": true})
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalSeconds != 150 {
		t.Fatalf("total=%v path=%v", got.TotalSeconds, got.Path)
	}
	if !reflect.DeepEqual(got.Path, []string{"plan", "test", "publish"}) {
		t.Fatalf("path=%v", got.Path)
	}
	if got.OptimizedSeconds != 130 || got.PotentialSavingsSeconds != 20 {
		t.Fatalf("optimized=%v savings=%v", got.OptimizedSeconds, got.PotentialSavingsSeconds)
	}
}

func TestAnalyzeCriticalPathRejectsCycles(t *testing.T) {
	_, err := AnalyzeCriticalPath([]CriticalJob{{ID: "a", Needs: []string{"b"}}, {ID: "b", Needs: []string{"a"}}}, nil)
	if err == nil {
		t.Fatal("expected cycle error")
	}
}

func TestAnalyzeCriticalPathIncludesZeroDurationGates(t *testing.T) {
	for _, seconds := range []float64{45, 0} {
		jobs := []CriticalJob{
			{ID: "verify", Needs: []string{"test", "build"}},
			{ID: "test", Needs: []string{"plan"}, DurationSeconds: seconds},
			{ID: "build", Needs: []string{"plan"}, DurationSeconds: seconds},
			{ID: "plan"},
		}
		got, err := AnalyzeCriticalPath(jobs, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"plan", "build", "verify"}
		if !reflect.DeepEqual(got.Path, want) || got.TotalSeconds != seconds || got.OptimizedSeconds != seconds {
			t.Errorf("duration %v: got %+v, want complete path %v", seconds, got, want)
		}
	}
}

func TestLongestPathRemovedJoinUsesStableTiebreak(t *testing.T) {
	jobs := map[string]CriticalJob{
		"test":    {ID: "test", DurationSeconds: 30},
		"build":   {ID: "build", DurationSeconds: 30},
		"gate":    {ID: "gate", Needs: []string{"test", "build"}, DurationSeconds: 5},
		"publish": {ID: "publish", Needs: []string{"gate"}, DurationSeconds: 10},
	}
	total, path, err := longestPath(jobs, map[string]bool{"gate": true})
	if err != nil {
		t.Fatal(err)
	}
	if total != 40 || !reflect.DeepEqual(path, []string{"build", "publish"}) {
		t.Fatalf("total=%v path=%v", total, path)
	}
}

func TestMatchExecutionGraphRejectsNegativeExpansionDuration(t *testing.T) {
	graph := []WorkflowTimingJob{{ID: "test", Name: "Test", Expansions: 2}}
	durations := map[string]float64{"Test (linux)": 12, "Test (windows)": -1}
	if jobs, _, ok := MatchExecutionGraph(graph, durations); ok {
		t.Fatalf("accepted negative expansion duration: %+v", jobs)
	}
}
