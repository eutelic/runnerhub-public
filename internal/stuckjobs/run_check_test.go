package stuckjobs

import (
	"strings"
	"testing"
)

func TestWorkflowRisk(t *testing.T) {
	runsOn := func(v string) string { return strings.Replace(plainWorkflow, "linux-small", v, 1) }
	job := func(line string) string {
		return strings.Replace(plainWorkflow, "    steps", "    "+line+"\n    steps", 1)
	}
	safe := map[string]string{
		"one label":         plainWorkflow,
		"label list":        runsOn(`[linux-small, "x64"]`),
		"labels in object":  runsOn("{ labels: [linux-small] }"),
		"matrix elsewhere":  job("strategy: { matrix: { go: [1, 2] } }"),
		"ordinary job if":   job("if: github.ref == 'refs/heads/main'"),
		"step may use if":   plainWorkflow + "      - if: always()\n        run: echo ${{ matrix.x }}\n",
		"document marker":   "---\n" + plainWorkflow,
		"expression in env": job(`env: { A: "${{ github.sha }}" }`),
	}
	for name, source := range safe {
		if reason := workflowRisk([]byte(source)); reason != "" {
			t.Errorf("%s: refused: %s", name, reason)
		}
	}
	unsafe := map[string]string{
		"runs-on expression":            runsOn(`${{ matrix.os }}`),
		"runs-on expression in list":    runsOn(`[linux-small, "${{ matrix.extra }}"]`),
		"runs-on interpolated":          runsOn(`"linux-${{ inputs.size }}"`),
		"runs-on labels expression":     runsOn(`{ labels: "${{ vars.TAG }}" }`),
		"runs-on labels with one":       runsOn(`{ labels: [linux-small, "${{ vars.TAG }}"] }`),
		"runs-on unclosed expression":   runsOn(`"linux-${{ x"`),
		"runs-on group":                 runsOn("{ group: big }"),
		"runs-on group and labels":      runsOn("{ group: big, labels: [linux-small] }"),
		"runs-on empty":                 runsOn(""),
		"runs-on empty list":            runsOn("[]"),
		"runs-on empty object":          runsOn("{}"),
		"runs-on through an alias":      strings.Replace(runsOn("*r"), "jobs:", "env: { A: &r \"${{ vars.X }}\" }\njobs:", 1),
		"environment string":            job("environment: production"),
		"environment object":            job("environment: { name: production, url: https://x }"),
		"environment expression":        job(`environment: "${{ inputs.env }}"`),
		"environment object expression": job(`environment: { name: "${{ inputs.env }}" }`),
		"environment empty":             job("environment:"),
		"environment upper case":        job("Environment: production"),
		"workflow concurrency string":   "concurrency: main\n" + plainWorkflow,
		"workflow concurrency object":   "concurrency: { group: \"${{ github.ref }}\", cancel-in-progress: true }\n" + plainWorkflow,
		"workflow concurrency empty":    "concurrency:\n" + plainWorkflow,
		"job concurrency string":        job(`concurrency: "${{ github.ref }}"`),
		"job concurrency object":        job("concurrency: { group: a }"),
		"reusable workflow":             plainWorkflow + "  other:\n    uses: ./.github/workflows/a.yml\n",
		"reusable workflow with matrix": plainWorkflow + "  other:\n    strategy: { matrix: { a: [1] } }\n    uses: o/x/.github/workflows/a.yml@v1\n",
		// GitHub starts these jobs when the run is cancelled.
		"job if always":             job("if: always()"),
		"job if always expression":  job("if: ${{ Always() && github.ref == 'x' }}"),
		"job if cancelled":          job("if: cancelled()"),
		"job if failure":            job("if: failure() || success()"),
		"job if depends on attempt": job("if: github.run_attempt == 1"),
		"merge key":                 strings.Replace(plainWorkflow, "    steps", "    <<: { environment: production }\n    steps", 1),
		"duplicate job key":         job("runs-on: other"),
		"unknown job key":           job("deploy: true"),
		"second document":           plainWorkflow + "---\n" + job("environment: production"),
		"broken second document":    plainWorkflow + "---\n[",
		"truncated":                 plainWorkflow[:len(plainWorkflow)-25],
		"jobs missing":              "on: push\n",
		"empty":                     "",
	}
	for name, source := range unsafe {
		if workflowRisk([]byte(source)) == "" {
			t.Errorf("%s: accepted\n%s", name, source)
		}
	}
}
