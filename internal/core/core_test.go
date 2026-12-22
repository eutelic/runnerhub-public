package core

import "testing"

func TestWorkerHappyPath(t *testing.T) {
	path := []WorkerState{WorkerRequested, WorkerProvisioning, WorkerStarting, WorkerRegistering, WorkerReady, WorkerBusy, WorkerCompleted, WorkerDeleting, WorkerDeleted}
	for i := 0; i < len(path)-1; i++ {
		if !CanTransitionWorker(path[i], path[i+1]) {
			t.Fatalf("expected transition %s -> %s", path[i], path[i+1])
		}
	}
}
func TestWorkerCannotLeaveDeleted(t *testing.T) {
	if CanTransitionWorker(WorkerDeleted, WorkerRequested) {
		t.Fatal("deleted worker must be terminal")
	}
}
func validPool() RunnerPool {
	return RunnerPool{Name: "linux-small", Scope: GitHubScope{Kind: ScopeRepository, Owner: "eutelic", Repository: "runnerhub"}, Labels: []string{"linux-small"}, Isolation: IsolationContainerTrusted, MaxConcurrency: 4, RunnerGroupID: 1}
}
func TestValidateRunnerPool(t *testing.T) {
	if err := ValidateRunnerPool(validPool()); err != nil {
		t.Fatalf("expected valid pool, got %v", err)
	}
}
func TestValidateRunnerPoolAllowsContainerDinDShape(t *testing.T) {
	p := validPool()
	p.Isolation = IsolationContainerDinD
	if err := ValidateRunnerPool(p); err != nil {
		t.Fatalf("expected container-dind to be a valid core isolation mode, got %v", err)
	}
}
func TestValidateRunnerPoolRejectsUnsafeShape(t *testing.T) {
	p := validPool()
	p.Name = "Linux Small"
	if ValidateRunnerPool(p) == nil {
		t.Fatal("expected invalid pool name")
	}
}
func TestValidateRunnerPoolRejectsDuplicateLabels(t *testing.T) {
	p := validPool()
	p.Labels = []string{"GPU", "gpu"}
	if ValidateRunnerPool(p) == nil {
		t.Fatal("expected duplicate labels")
	}
}
func TestValidateRunnerPoolRequiresGroup(t *testing.T) {
	p := validPool()
	p.RunnerGroupID = 0
	if ValidateRunnerPool(p) == nil {
		t.Fatal("expected runner group requirement")
	}
}

func TestRunnerPoolWarmSettingsValidation(t *testing.T) {
	for _, tc := range []struct {
		name            string
		minIdle, maxAge int
		valid           bool
	}{
		{"defaults", 0, 0, true},
		{"maximum warm reserve", 2, 300, true},
		{"negative warm reserve", -1, 0, false},
		{"negative idle age", 1, -1, false},
		{"rapid rotation", 1, 59, false},
		{"long idle age", 1, 86401, false},
		{"default idle age", 1, 0, true},
		{"above warm reserve cap", 3, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := validPool()
			pool.MaxConcurrency = 8
			pool.MinIdle, pool.MaxIdleAgeSeconds = tc.minIdle, tc.maxAge
			if err := ValidateRunnerPool(pool); (err == nil) != tc.valid {
				t.Fatalf("ValidateRunnerPool() = %v, valid = %t", err, tc.valid)
			}
		})
	}
	pool := validPool()
	pool.MaxConcurrency, pool.MinIdle = 1, 2
	if err := ValidateRunnerPool(pool); err == nil {
		t.Fatal("expected minIdle above maxConcurrency to fail validation")
	}
}

func TestLegacyWarmSettingsAreBoundedBeforeAdmission(t *testing.T) {
	p := RunnerPool{MinIdle: 4, MaxConcurrency: 8, MaxIdleAgeSeconds: 999999}
	if p.WarmLimit() != 2 || p.IdleLifetimeSeconds() != 86400 {
		t.Fatalf("effective reserve=%d lifetime=%d", p.WarmLimit(), p.IdleLifetimeSeconds())
	}
	p.MaxConcurrency = 1
	p.MaxIdleAgeSeconds = 0
	if p.WarmLimit() != 1 || p.IdleLifetimeSeconds() != 1800 {
		t.Fatalf("effective reserve=%d lifetime=%d", p.WarmLimit(), p.IdleLifetimeSeconds())
	}
	p.MinIdle = 0
	if p.WarmLimit() != 0 || p.IdleLifetimeSeconds() != 0 {
		t.Fatal("disabled pool has a warm reserve or default age")
	}
}

func TestValidateRunnerPoolUpdateAllowsUnchangedLegacyWarmSettings(t *testing.T) {
	legacy := validPool()
	legacy.MaxConcurrency = 8
	legacy.MinIdle = 4
	legacy.MaxIdleAgeSeconds = 30
	if ValidateRunnerPool(legacy) == nil {
		t.Fatal("expected ValidateRunnerPool to reject legacy warm settings on new config")
	}
	edited := legacy
	edited.Image = "ghcr.io/actions/runner:2.323.0"
	edited.Resources.CPUMillis = 2000
	if err := ValidateRunnerPoolUpdate(legacy, edited); err != nil {
		t.Fatalf("unrelated pool edit rejected: %v", err)
	}
	changedIdle := legacy
	changedIdle.MinIdle = 3
	if ValidateRunnerPoolUpdate(legacy, changedIdle) == nil {
		t.Fatal("expected changing minIdle to out-of-range 3 to fail")
	}
	changedAge := legacy
	changedAge.MaxIdleAgeSeconds = 45
	if ValidateRunnerPoolUpdate(legacy, changedAge) == nil {
		t.Fatal("expected changing maxIdleAgeSeconds to out-of-range 45 to fail")
	}
	belowIdle := legacy
	belowIdle.MaxConcurrency = 3
	if ValidateRunnerPoolUpdate(legacy, belowIdle) == nil {
		t.Fatal("expected maxConcurrency below minIdle to fail")
	}
}
