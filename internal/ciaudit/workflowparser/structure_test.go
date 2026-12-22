package workflowparser

import (
	"reflect"
	"strings"
	"testing"

	"github.com/eutelic/runnerhub/internal/ciaudit"
)

const pinnedSHA = "3d3c42e5aac5ba805825da76410c181273ba90b1"

func matrixWorkflow(strategy string) []byte {
	return []byte(`on: [push]
jobs:
  build:
    runs-on: runnerhub
    strategy:
` + strategy + `
    steps:
      - run: echo build
`)
}

func TestMatrixExpansionsFollowsGitHubIncludeExcludeSemantics(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		want     int
		dynamic  bool
	}{
		{name: "cartesian product", want: 6, strategy: `
      matrix:
        os: [linux, darwin, windows]
        arch: [amd64, arm64]`},
		{name: "partial exclude removes every matching combination", want: 4, strategy: `
      matrix:
        os: [linux, darwin, windows]
        arch: [amd64, arm64]
        exclude:
          - os: darwin`},
		{name: "exclude of an absent value removes nothing", want: 6, strategy: `
      matrix:
        os: [linux, darwin, windows]
        arch: [amd64, arm64]
        exclude:
          - os: plan9`},
		{name: "include extending existing combinations adds no job", want: 2, strategy: `
      matrix:
        go: ['1.25', '1.26']
        include:
          - go: '1.26'
            experimental: true
          - race: true`},
		{name: "GitHub documented include example", want: 6, strategy: `
      matrix:
        fruit: [apple, pear]
        animal: [cat, dog]
        include:
          - color: green
          - color: pink
            animal: cat
          - fruit: apple
            shape: circle
          - fruit: banana
          - fruit: banana
            animal: cat`},
		{name: "include-only matrix", want: 2, strategy: `
      matrix:
        include:
          - os: linux
          - os: windows`},
		{name: "max-parallel does not change the matrix size", want: 4, strategy: `
      max-parallel: 1
      matrix:
        a: [1, 2]
        b: [x, y]`},
		{name: "fromJSON matrix is dynamic", dynamic: true, strategy: `
      matrix: ${{ fromJSON(needs.plan.outputs.matrix) }}`},
		{name: "expression row is dynamic", dynamic: true, strategy: `
      matrix:
        os: ${{ fromJSON(vars.OS_LIST) }}`},
		{name: "expression include value is dynamic", dynamic: true, strategy: `
      matrix:
        os: [linux]
        include:
          - os: ${{ vars.EXTRA_OS }}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			structure, err := AnalyzeStructure(matrixWorkflow(tc.strategy))
			if err != nil {
				t.Fatal(err)
			}
			job := structure.Jobs[0]
			if tc.dynamic {
				if job.MatrixExpansions != nil || !job.MatrixDynamic || structure.ExpandedJobs != nil {
					t.Fatalf("dynamic matrix was given a size: %+v expanded=%v", job, structure.ExpandedJobs)
				}
				return
			}
			if job.MatrixExpansions == nil || *job.MatrixExpansions != tc.want {
				t.Fatalf("expansions=%v want %d", job.MatrixExpansions, tc.want)
			}
			if structure.ExpandedJobs == nil || *structure.ExpandedJobs != tc.want {
				t.Fatalf("expanded jobs=%v want %d", structure.ExpandedJobs, tc.want)
			}
		})
	}
}

func TestAnalyzeStructureModelsNeedsGraphAndReusableWorkflows(t *testing.T) {
	cases := []struct {
		name         string
		source       string
		depth        int
		expanded     *int
		reusable     map[string]string
		wantNeeds    map[string][]string
		wantTriggers []string
	}{
		{
			name: "diamond needs graph",
			source: `on: [push, pull_request]
jobs:
  plan: {runs-on: runnerhub, steps: [{run: echo}]}
  unit: {runs-on: runnerhub, needs: plan, steps: [{run: echo}]}
  lint: {runs-on: runnerhub, needs: [plan], steps: [{run: echo}]}
  publish: {runs-on: runnerhub, needs: [unit, lint], steps: [{run: echo}]}
`,
			depth: 3, expanded: intPtr(4),
			wantNeeds:    map[string][]string{"publish": {"lint", "unit"}, "unit": {"plan"}},
			wantTriggers: []string{"pull_request", "push"},
		},
		{
			name: "reusable workflow call makes execution count unknown",
			source: `on: [push]
jobs:
  test: {runs-on: runnerhub, steps: [{run: echo}]}
  deploy:
    needs: test
    uses: acme/shared/.github/workflows/deploy.yml@` + pinnedSHA + `
`,
			depth: 2, expanded: nil,
			reusable:     map[string]string{"deploy": "acme/shared/.github/workflows/deploy.yml@" + pinnedSHA},
			wantTriggers: []string{"push"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			structure, err := AnalyzeStructure([]byte(tc.source))
			if err != nil {
				t.Fatal(err)
			}
			if structure.Version != ciaudit.WorkflowStructureVersion || structure.NeedsDepth != tc.depth {
				t.Fatalf("version=%q depth=%d want %d", structure.Version, structure.NeedsDepth, tc.depth)
			}
			if !reflect.DeepEqual(structure.ExpandedJobs, tc.expanded) {
				t.Fatalf("expanded=%v want %v", structure.ExpandedJobs, tc.expanded)
			}
			if !reflect.DeepEqual(structure.Triggers, tc.wantTriggers) {
				t.Fatalf("triggers=%v want %v", structure.Triggers, tc.wantTriggers)
			}
			for _, job := range structure.Jobs {
				if want, ok := tc.wantNeeds[job.ID]; ok && !reflect.DeepEqual(job.Needs, want) {
					t.Fatalf("job %s needs=%v want %v", job.ID, job.Needs, want)
				}
				if job.ReusableWorkflow != tc.reusable[job.ID] {
					t.Fatalf("job %s reusable=%q want %q", job.ID, job.ReusableWorkflow, tc.reusable[job.ID])
				}
			}
		})
	}
}

func TestAnalyzeStructureConcurrencyAdvisories(t *testing.T) {
	jobs := `
jobs:
  test:
    runs-on: runnerhub
    steps: [{run: go test ./...}]
`
	cases := []struct {
		name   string
		source string
		want   bool
	}{
		{name: "pull request without concurrency", want: true, source: "on: [pull_request]" + jobs},
		{name: "push only is not flagged", source: "on: [push]" + jobs},
		{name: "workflow-level cancel-in-progress", source: `on: [pull_request]
concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: true` + jobs},
		{name: "cancel-in-progress expression counts as configured", source: `on: [pull_request]
concurrency:
  group: ci-${{ github.ref }}
  cancel-in-progress: ${{ github.event_name == 'pull_request' }}` + jobs},
		{name: "group without cancellation is flagged", want: true, source: `on: [pull_request]
concurrency:
  group: ci-${{ github.ref }}` + jobs},
		{name: "every job cancels at job level", source: `on: [pull_request]
jobs:
  test:
    runs-on: runnerhub
    concurrency: {group: "t-${{ github.ref }}", cancel-in-progress: true}
    steps: [{run: go test ./...}]
`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			structure, err := AnalyzeStructure([]byte(tc.source))
			if err != nil {
				t.Fatal(err)
			}
			got := hasAdvisory(structure, ciaudit.AdvisoryConcurrencyMissing, "")
			if got != tc.want {
				t.Fatalf("concurrency advisory=%v want %v: %+v", got, tc.want, structure.Advisories)
			}
		})
	}
}

func TestAnalyzeStructureSetupCacheAdvisories(t *testing.T) {
	step := func(uses, with string) string {
		out := "      - uses: " + uses + "@" + pinnedSHA + "\n"
		if with != "" {
			out += "        with:\n" + with
		}
		return out
	}
	cases := []struct {
		name     string
		steps    string
		detector string
		subject  string
	}{
		{name: "setup-go explicitly disables cache", steps: step("actions/setup-go", "          cache: false\n"),
			detector: ciaudit.AdvisorySetupCacheDisabled, subject: "actions/setup-go"},
		{name: "setup-go default cache is not flagged", steps: step("actions/setup-go", "          go-version: '1.26'\n")},
		{name: "setup-node default is not flagged", steps: step("actions/setup-node", "          node-version: '22'\n")},
		{name: "setup-node disables package manager cache", steps: step("actions/setup-node", "          package-manager-cache: false\n"),
			detector: ciaudit.AdvisorySetupCacheDisabled, subject: "actions/setup-node"},
		{name: "setup-python without cache", steps: step("actions/setup-python", "          python-version: '3.13'\n"),
			detector: ciaudit.AdvisorySetupCacheNotConfigured, subject: "actions/setup-python"},
		{name: "setup-python with cache", steps: step("actions/setup-python", "          cache: pip\n")},
		{name: "setup-java with manual actions/cache", steps: step("actions/setup-java", "") + step("actions/cache", "          path: ~/.m2\n          key: m2\n")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			source := "on: [push]\njobs:\n  build:\n    runs-on: runnerhub\n    steps:\n" + tc.steps
			structure, err := AnalyzeStructure([]byte(source))
			if err != nil {
				t.Fatal(err)
			}
			var cacheAdvisories []ciaudit.WorkflowAdvisory
			for _, advisory := range structure.Advisories {
				if strings.HasPrefix(advisory.DetectorID, "setup-cache") {
					cacheAdvisories = append(cacheAdvisories, advisory)
				}
			}
			if tc.detector == "" {
				if len(cacheAdvisories) != 0 {
					t.Fatalf("unexpected advisories: %+v", cacheAdvisories)
				}
				return
			}
			if len(cacheAdvisories) != 1 || cacheAdvisories[0].DetectorID != tc.detector ||
				cacheAdvisories[0].Subject != tc.subject || cacheAdvisories[0].JobID != "build" ||
				cacheAdvisories[0].Severity != ciaudit.SeverityInfo || len(cacheAdvisories[0].Evidence) == 0 {
				t.Fatalf("advisories=%+v want %s for %s", cacheAdvisories, tc.detector, tc.subject)
			}
		})
	}
}

func TestAnalyzeStructureFailsClosed(t *testing.T) {
	for name, source := range map[string]string{
		"malformed": "on: [push]\njobs: [",
		"no jobs":   "on: [push]\njobs: {}\n",
	} {
		if _, err := AnalyzeStructure([]byte(source)); err == nil {
			t.Fatalf("%s workflow was analyzed", name)
		}
	}
}

func TestExecutionGraphExpandsStaticMatricesOnly(t *testing.T) {
	cases := []struct {
		name     string
		strategy string
		want     int
		wantErr  bool
	}{
		{name: "static matrix", want: 2, strategy: `
      matrix:
        goos: [darwin, windows]`},
		{name: "max-parallel at matrix size", want: 2, strategy: `
      max-parallel: 2
      matrix:
        goos: [darwin, windows]`},
		{name: "throttled matrix", wantErr: true, strategy: `
      max-parallel: 1
      matrix:
        goos: [darwin, windows]`},
		{name: "dynamic matrix", wantErr: true, strategy: `
      matrix: ${{ fromJSON(vars.MATRIX) }}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			graph, err := ExecutionGraph(matrixWorkflow(tc.strategy))
			if tc.wantErr {
				if err == nil {
					t.Fatalf("graph=%+v, want error", graph)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if len(graph) != 1 || graph[0].Expansions != tc.want {
				t.Fatalf("graph=%+v want %d expansions", graph, tc.want)
			}
		})
	}
}

func hasAdvisory(structure ciaudit.WorkflowStructure, detector, subject string) bool {
	for _, advisory := range structure.Advisories {
		if advisory.DetectorID == detector && (subject == "" || advisory.Subject == subject) {
			return true
		}
	}
	return false
}

func intPtr(v int) *int { return &v }
