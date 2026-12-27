package workflowparser

import (
	"reflect"
	"strings"
	"testing"
)

const (
	planCheckout = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"
	planSetupGo  = "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5"
	planBuild    = "docker/build-push-action@d8cbb8045d7f43706b9177cceb36c1f91a6644d5"
)

func planWorkflow(job string, steps ...string) []byte {
	return []byte("on: push\njobs:\n  check:\n    runs-on: runnerhub\n" + job + "    steps:\n      - uses: " + planCheckout + "\n      - " + strings.Join(steps, "\n      - ") + "\n")
}

func TestPlanJob(t *testing.T) {
	for _, tc := range []struct {
		name  string
		steps []string
		want  JobPlan
	}{
		{"go commands", []string{"uses: " + planSetupGo + "\n        with: {go-version-file: ./go.mod}", "run: |\n          go vet\n          go test -run TestX -race ./a/... ./b"},
			JobPlan{JobID: "check", ExternalState: true, InputFiles: []string{"go.mod"}, Go: []GoCommand{{Verb: "vet", Patterns: []string{"."}}, {Verb: "test", Patterns: []string{"./a/...", "./b"}}}}},
		{"toolchain in the image", []string{"run: go build -o bin/app ./cmd/app"}, JobPlan{JobID: "check", Outputs: []string{"bin"}, Go: []GoCommand{{Verb: "build", Patterns: []string{"./cmd/app"}, Output: true}}}},
		{"docker command", []string{"run: docker build --target=app -f deploy/Dockerfile -t x --build-arg A=1 ."},
			JobPlan{JobID: "check", ExternalState: true, Docker: &DockerBuild{Dockerfile: "deploy/Dockerfile", Target: "app"}}},
		{"docker action", []string{"uses: " + planBuild + "\n        with:\n          context: .\n          tags: x:${{ github.sha }}\n          build-args: |\n            A=1\n            B="},
			JobPlan{JobID: "check", ExternalState: true, Docker: &DockerBuild{Dockerfile: "Dockerfile"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := PlanJob(planWorkflow("", tc.steps...), "check")
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, %v, want %+v", got, err, tc.want)
			}
		})
	}
}

func TestPlanJobRefusesUnmodelledWork(t *testing.T) {
	const goTest = "run: go test ./..."
	for _, tc := range []struct {
		name, job string
		steps     []string
	}{
		{"condition", "    if: github.ref == 'refs/heads/main'\n", []string{goTest}},
		{"outputs", "    outputs: {x: y}\n", []string{goTest}},
		{"matrix", "    strategy: {matrix: {go: [1, 2]}}\n", []string{goTest}},
		{"job directory", "    defaults: {run: {working-directory: sub}}\n", []string{goTest}},
		{"step directory", "", []string{goTest + "\n        working-directory: sub"}},
		{"step condition", "", []string{goTest + "\n        if: always()"}},
		{"ignored failure", "", []string{goTest + "\n        continue-on-error: true"}},
		{"runner expression", "", []string{"uses: " + planSetupGo + "\n        with: {go-version: '${{ vars.GO }}'}", goTest}},
		{"unknown input", "", []string{"uses: " + planSetupGo + "\n        with: {token: x}", goTest}},
		{"cache", "", []string{"uses: actions/cache@d8cbb8045d7f43706b9177cceb36c1f91a6644d5\n        with: {path: x, key: y}", goTest}},
		{"second checkout", "", []string{"uses: " + planCheckout, goTest}},
		{"another tool", "", []string{goTest, "run: gofmt -d ."}},
		{"other modules", "", []string{"run: go test -mod=mod ./..."}},
		{"flag with code", "", []string{"run: go test -exec ./x ./..."}},
		{"nothing to compare", "", []string{"run: govulncheck ./..."}},
		{"two images", "", []string{"run: docker build .", "run: docker build -f other ."}},
		{"sub context", "", []string{"run: docker build sub"}},
		{"git context", "", []string{"uses: " + planBuild}},
		{"build secret", "", []string{"uses: " + planBuild + "\n        with: {context: ., secret-files: x}"}},
		{"build argument from the environment", "", []string{"run: docker build --build-arg TOKEN ."}},
		{"action argument from the environment", "", []string{"uses: " + planBuild + "\n        with: {context: ., build-args: GITHUB_SHA}"}},
		{"second action argument from the environment", "", []string{"uses: " + planBuild + "\n        with:\n          context: .\n          build-args: |\n            A=1\n            GITHUB_SHA"}},
		{"quoted action arguments", "", []string{"uses: " + planBuild + "\n        with: {context: ., build-args: 'A=\"1'}"}},
		{"replaced frontend", "", []string{"run: docker build --build-arg BUILDKIT_SYNTAX=x/y ."}},
		{"replaced frontend in the action", "", []string{"uses: " + planBuild + "\n        with: {context: ., build-args: BUILDKIT_SYNTAX=x/y}"}},
		{"version file outside", "", []string{"uses: " + planSetupGo + "\n        with: {go-version-file: conf/../go.mod}", goTest}},
		{"shell pattern", "", []string{"run: go test -run Test* ./..."}},
		{"shell pattern in a build", "", []string{"run: docker build --build-arg A=* ."}},
		{"output read by a later command", "", []string{"run: go build -o assets/app ./cmd/app", goTest}},
		{"output in the root", "", []string{"run: go build -o ./ ./cmd/app"}},
		{"kept test program", "", []string{"run: go test -c ./a"}},
		{"build argument expression", "", []string{"uses: " + planBuild + "\n        with: {context: ., build-args: 'A=${{ github.sha }}'}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, err := PlanJob(planWorkflow(tc.job, tc.steps...), "check"); err == nil {
				t.Fatalf("got %+v", got)
			}
		})
	}
}
