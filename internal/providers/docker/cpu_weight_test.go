package docker

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
	"github.com/eutelic/runnerhub/internal/provider"
)

func TestCPUSharesNeverExceedTheDefaultWeight(t *testing.T) {
	for weight, want := range map[int]string{-1: "", 0: "", 1: "--cpu-shares 10", 50: "--cpu-shares 512", 100: "--cpu-shares 1024", 101: ""} {
		if got := strings.Join(cpuSharesArgs(weight), " "); got != want {
			t.Errorf("weight %d: %q, want %q", weight, got, want)
		}
	}
}

func containerRuns(t *testing.T, isolation core.IsolationMode, weight int) (runner, dind string) {
	t.Helper()
	f := &fakeRunner{fn: func(_ string, a ...string) (string, error) {
		joined := strings.Join(a, " ")
		switch {
		case a[0] == "run" && strings.Contains(joined, "--entrypoint /bin/bash"):
			return "1001:1001:123", nil
		case strings.Contains(joined, "--name runnerhub-w1-dind"):
			dind = joined
			return strings.Repeat("d", 64), nil
		case strings.Contains(joined, "--name runnerhub-w1 "):
			runner = joined
			return strings.Repeat("b", 64), nil
		}
		return "", nil
	}}
	p, err := newWithRunner(Config{StateDir: t.TempDir(), AllowedImages: []string{"img"}, DinDImage: images.DefaultDinDImage, AllowPrivilegedWorkers: true}, f)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Create(context.Background(), provider.WorkerSpec{WorkerID: "w1", PoolID: "p1", RunnerName: "r1", JITConfig: "jit", Image: "img",
		Isolation: isolation, Resources: core.Resources{CPUMillis: 5000, MemoryBytes: 1 << 30}, CPUWeight: weight}); err != nil {
		t.Fatal(err)
	}
	return runner, dind
}

func TestStandaloneContainersGetCPUSharesAndKeepTheirLimit(t *testing.T) {
	for _, isolation := range []core.IsolationMode{core.IsolationContainerTrusted, core.IsolationContainerDinD} {
		runner, dind := containerRuns(t, isolation, 50)
		runs := []string{runner}
		if isolation == core.IsolationContainerDinD {
			runs = append(runs, dind)
		}
		for _, run := range runs {
			if !strings.Contains(run, "--cpu-shares 512 ") || !strings.Contains(run, "--cpus 5.000") {
				t.Errorf("%s: %s", isolation, run)
			}
		}
		runner, dind = containerRuns(t, isolation, 0)
		if strings.Contains(runner+dind, "--cpu-shares") {
			t.Errorf("%s: shares set without overcommit", isolation)
		}
	}
}

func TestBudgetContainerCarriesTheWorkerWeight(t *testing.T) {
	d := newBudgetDocker(t)
	p := newBudgetProvider(t, d)
	enableBudgetMode(p)
	spec := budgetSpec()
	spec.CPUWeight = 50
	if _, err := p.Create(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	weighted := slices.DeleteFunc(slices.Clone(d.runs), func(run string) bool { return !strings.Contains(run, "--cpu-shares") })
	if len(weighted) != 1 || !strings.Contains(weighted[0], "--cpu-shares 512 ") || !strings.Contains(weighted[0], "-budget") {
		t.Fatalf("want shares on the budget container only: %v", weighted)
	}
}

func TestCgroupFSGroupWritesWeightOnlyWhenSet(t *testing.T) {
	for weight, want := range map[int]string{0: "", 50: "50", 500: ""} {
		root := t.TempDir()
		for _, dir := range []string{"", "runnerhub", "runnerhub/worker-w1"} {
			path := filepath.Join(root, dir)
			if err := os.MkdirAll(path, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "cgroup.controllers"), []byte("cpu memory"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
		p := &Provider{cfg: Config{CgroupRoot: root}}
		group, err := p.prepareCgroupFSGroup("w1", core.Resources{CPUMillis: 5000, MemoryBytes: 1 << 30}, weight)
		if err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(filepath.Join(root, group.RelativePath, "cpu.weight"))
		quota, _ := os.ReadFile(filepath.Join(root, group.RelativePath, "cpu.max"))
		if string(got) != want || string(quota) != "500000 100000" {
			t.Errorf("weight %d: cpu.weight=%q cpu.max=%q", weight, got, quota)
		}
	}
}
