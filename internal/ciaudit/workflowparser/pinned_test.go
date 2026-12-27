package workflowparser

import (
	"io/fs"
	"slices"
	"strings"
	"testing"
)

const (
	testSHA        = "0123456789012345678901234567890123456789"
	workflowHeader = "on: [pull_request]\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n"
	compositeTest  = "runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n"
)

func TestClassifyPinnedRemoteComposite(t *testing.T) {
	const checkout = "      - uses: actions/checkout@" + testSHA + "\n"
	step := func(uses string) string { return "      - uses: " + uses + "\n" }
	for _, tc := range []struct {
		name, steps string
		pinned      map[string]string
		local       map[string]string
		want        WorkflowPurpose
		reads       int
	}{
		{name: "path", steps: step("Owner/Tools/Test@" + testSHA), pinned: map[string]string{"Owner/Tools:Test/action.yaml": compositeTest}, want: PurposeValidation, reads: 2},
		{name: "repository root", steps: step("owner/tools@" + testSHA), pinned: map[string]string{"owner/tools:action.yml": compositeTest}, want: PurposeValidation, reads: 1},
		{name: "tag", steps: step("owner/tools@v1"), want: PurposeUnknown},
		{name: "short sha", steps: step("owner/tools@0123456"), want: PurposeUnknown},
		{name: "path traversal", steps: step("owner/tools/../x@" + testSHA), want: PurposeUnknown},
		{name: "parent repository", steps: step("owner/..@" + testSHA), want: PurposeUnknown},
		{name: "missing", steps: step("owner/tools@" + testSHA), want: PurposeUnknown, reads: 2},
		{name: "javascript", steps: step("owner/tools@" + testSHA), pinned: map[string]string{"owner/tools:action.yml": "runs:\n  using: node24\n  main: x.js\n"}, want: PurposeUnknown, reads: 1},
		{name: "publishes", steps: step("owner/tools@" + testSHA), pinned: map[string]string{
			"owner/tools:action.yml": strings.Replace(compositeTest, "go test ./...", "docker push example/app:latest", 1)}, want: PurposeDeployment, reads: 1},
		{name: "cycle", steps: step("owner/tools@" + testSHA), pinned: map[string]string{
			"owner/tools:action.yml": "runs:\n  using: composite\n  steps:\n    - uses: owner/tools@" + testSHA + "\n"}, want: PurposeUnknown, reads: 1},
		{name: "modeled action is not read", steps: checkout + "      - run: go test ./...\n", want: PurposeValidation},
		{name: "local action after a checkout inside a composite", steps: checkout + step("owner/tools@"+testSHA) + step("./act"),
			pinned: map[string]string{"owner/tools:action.yml": "runs:\n  using: composite\n  steps:\n    - uses: actions/checkout@" + testSHA + "\n      with:\n        ref: other\n"},
			local:  map[string]string{"act/action.yml": compositeTest}, want: PurposeUnknown, reads: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads []string
			got, err := ClassifyWorkflowWithActions([]byte(workflowHeader+tc.steps), ActionSources{
				Local: func(name string, _ int64) ([]byte, error) {
					if source, ok := tc.local[name]; ok {
						return []byte(source), nil
					}
					return nil, fs.ErrNotExist
				},
				Pinned: func(repository, name, sha string, _ int64) ([]byte, error) {
					reads = append(reads, repository+":"+name)
					if source, ok := tc.pinned[repository+":"+name]; ok && sha == testSHA {
						return []byte(source), nil
					}
					return nil, fs.ErrNotExist
				},
			})
			if err != nil || got.Purpose != tc.want || len(reads) != tc.reads {
				t.Fatalf("classification = %+v, reads = %v, err = %v", got, reads, err)
			}
		})
	}
}

func TestClassifyPinnedReusableWorkflow(t *testing.T) {
	const uses = "owner/tools/.github/workflows/test.yml@" + testSHA
	const callee = "on: workflow_call\njobs:\n  test:\n    runs-on: ubuntu-latest\n    steps:\n      - run: go test ./...\n"
	call := func(uses, extra string) string {
		return "on: [pull_request]\njobs:\n  call:\n    uses: " + uses + "\n" + extra
	}
	for _, tc := range []struct {
		name, source, callee string
		want                 WorkflowPurpose
		reads                int
	}{
		{"pinned", call(uses, ""), callee, PurposeValidation, 1},
		{"branch", call("owner/tools/.github/workflows/test.yml@main", ""), callee, PurposeUnknown, 0},
		{"same repository path", call("./.github/workflows/test.yml", ""), callee, PurposeUnknown, 0},
		{"other directory", call("owner/tools/ci/test.yml@"+testSHA, ""), callee, PurposeUnknown, 0},
		{"inherits secrets", call(uses, "    secrets: inherit\n"), callee, PurposeUnknown, 0},
		{"elevated caller", call(uses, "    permissions: write-all\n"), callee, PurposeUnknown, 1},
		{"elevated callee", call(uses, ""), "permissions: write-all\n" + callee, PurposeUnknown, 1},
		{"not callable", call(uses, ""), strings.Replace(callee, "workflow_call", "push", 1), PurposeUnknown, 1},
		{"nested call", call(uses, ""), call(uses, "")[len("on: [pull_request]\n"):], PurposeUnknown, 1},
		{"unknown step", call(uses, ""), strings.Replace(callee, "go test ./...", "./script", 1), PurposeUnknown, 1},
		{"publishes", call(uses, ""), strings.Replace(callee, "go test ./...", "npm publish", 1), PurposeDeployment, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "nested call" {
				tc.callee = "on: workflow_call\n" + tc.callee
			}
			reads := 0
			got, err := ClassifyWorkflowWithActions([]byte(tc.source), ActionSources{
				Pinned: func(repository, name, sha string, _ int64) ([]byte, error) {
					reads++
					if repository != "owner/tools" || name != ".github/workflows/test.yml" || sha != testSHA {
						t.Fatalf("read %s %s %s", repository, name, sha)
					}
					return []byte(tc.callee), nil
				},
			})
			if err != nil || got.Purpose != tc.want || got.OrdinaryValidation != (tc.want == PurposeValidation) || reads != tc.reads {
				t.Fatalf("classification = %+v, reads = %d, err = %v", got, reads, err)
			}
			if tc.want == PurposeValidation && !slices.Contains(got.Evidence, "workflow expands pinned reusable workflow") {
				t.Fatalf("evidence = %v", got.Evidence)
			}
		})
	}
}

// Without the head commit's checkout, a local action could come from the merge
// commit, which RunnerHub cannot read.
func TestClassifyLocalCompositeRequiresNamedCheckoutRef(t *testing.T) {
	for with, want := range map[string]WorkflowPurpose{
		"ref: ${{ github.event.pull_request.head.sha }}": PurposeValidation,
		"fetch-depth: 0":         PurposeUnknown,
		"ref: ${{ github.sha }}": PurposeUnknown,
		"ref: main":              PurposeUnknown,
		"ref: ${{ github.event.pull_request.head.sha }}\n          repository: other/project": PurposeUnknown,
	} {
		source := workflowHeader + "      - uses: actions/checkout@" + testSHA + "\n        with:\n          " + with + "\n      - uses: ./act\n"
		got, err := ClassifyWorkflowWithActions([]byte(source), ActionSources{
			Local:       func(string, int64) ([]byte, error) { return []byte(compositeTest), nil },
			CheckoutRef: "github.event.pull_request.head.sha",
		})
		if err != nil || got.Purpose != want {
			t.Errorf("%s: classification = %+v, err = %v, want %s", with, got, err, want)
		}
	}
}
