package cireconcile

import (
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/store"
)

func TestNxWorkspaceInputsSuppressUnaffectedFinding(t *testing.T) {
	// The workspace files are owned by another project, so unknown-path
	// handling alone cannot prevent an incorrect finding for app.
	const graph = `{"graph":{"nodes":{"app":{"data":{"root":"workspace/app"}},"tools":{"data":{"root":"workspace/tools"}}},"dependencies":{"app":[],"tools":[]}}}`
	job := ciaudit.JobExecution{ID: "job", StartedAt: time.Unix(1, 0), CompletedAt: time.Unix(2, 0)}
	run := store.CIWorkflowRun{HeadSHA: strings.Repeat("a", 40)}
	for _, name := range []string{
		"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock",
		"pnpm-lock.yaml", "pnpm-workspace.yaml", "bun.lock", "bun.lockb",
		"nx.json", ".npmrc", ".yarnrc.yml", ".nxignore", "workspace.json", "angular.json",
		"project.json", "tsconfig.base.json", "tsconfig.json",
		"src/index.ts",
	} {
		t.Run(name, func(t *testing.T) {
			finding, coverage := dependencyAnalysis(job, run, &dependencyReceipt{
				Kind: "nx", Target: "app", BaseSHA: strings.Repeat("b", 40),
				GraphComplete: true, BaseGraph: graph, HeadGraph: graph,
				ChangedPaths: []string{"workspace/tools/" + name},
			})
			want := ""
			if name == "src/index.ts" {
				want = "dependency-unaffected"
			}
			if coverage != core.CIOptimizerNx || finding.DetectorID != want {
				t.Fatalf("coverage = %v, detector = %q, want Nx coverage and %q", coverage, finding.DetectorID, want)
			}
		})
	}
}
