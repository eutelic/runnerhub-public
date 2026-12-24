package workflowparser

import (
	"io/fs"
	"strings"
	"testing"
)

const localActionWorkflow = `name: Validate
on: [push]
jobs:
  validate:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@0123456789012345678901234567890123456789
      - uses: ./.github/actions/test
`

func TestClassifyLocalComposite(t *testing.T) {
	const action = "runs:\n  using: composite\n  steps:\n"
	const testRun = "    - run: go test ./...\n      shell: bash\n"
	for _, tc := range []struct {
		name  string
		files map[string]string
		want  WorkflowPurpose
	}{
		{"resolved", map[string]string{".github/actions/test/action.yaml": action + testRun}, PurposeValidation},
		{"nested", map[string]string{
			".github/actions/test/action.yml": action + "    - uses: ./inner\n",
			"inner/action.yml":                action + testRun,
		}, PurposeValidation},
		{"beyond depth limit", map[string]string{
			".github/actions/test/action.yml": action + "    - uses: ./one\n",
			"one/action.yml":                  action + "    - uses: ./two\n",
			"two/action.yml":                  action + "    - uses: ./three\n",
			"three/action.yml":                action + "    - uses: ./four\n",
			"four/action.yml":                 action + testRun,
		}, PurposeUnknown},
		{"cycle", map[string]string{
			".github/actions/test/action.yml": action + "    - uses: ./.github/actions/test\n",
		}, PurposeUnknown},
		{"missing", nil, PurposeUnknown},
		{"oversized", map[string]string{".github/actions/test/action.yml": action + testRun + strings.Repeat("\n", maxCompositeBytes)}, PurposeUnknown},
		{"remote opaque", map[string]string{
			".github/actions/test/action.yml": action + "    - uses: owner/remote@0123456789012345678901234567890123456789\n" + testRun,
		}, PurposeUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ClassifyWorkflowWithLocalActions([]byte(localActionWorkflow), func(name string, limit int64) ([]byte, error) {
				if limit != maxCompositeBytes {
					t.Fatalf("read limit = %d", limit)
				}
				if source, ok := tc.files[name]; ok {
					return []byte(source), nil
				}
				return nil, fs.ErrNotExist
			})
			if err != nil || got.Purpose != tc.want || got.OrdinaryValidation != (tc.want == PurposeValidation) {
				t.Fatalf("classification = %+v, err = %v, want %s", got, err, tc.want)
			}
		})
	}
}

func TestClassifyLocalCompositeRequiresDefaultCheckout(t *testing.T) {
	source := strings.Replace(localActionWorkflow, "      - uses: ./.github/actions/test", "        with:\n          ref: main\n      - uses: ./.github/actions/test", 1)
	got, err := ClassifyWorkflowWithLocalActions([]byte(source), func(string, int64) ([]byte, error) {
		t.Fatal("resolved action for an unverified checkout")
		return nil, fs.ErrNotExist
	})
	if err != nil || got.Purpose != PurposeUnknown {
		t.Fatalf("classification = %+v, err = %v", got, err)
	}
}

func TestDeploymentEvidenceSurvivesOpaqueComposite(t *testing.T) {
	workflow := `on: [push]
jobs:
  release:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@0123456789012345678901234567890123456789
      - uses: ./.github/actions/missing
      - uses: docker/build-push-action@0123456789012345678901234567890123456789
        with:
          push: true
          tags: ghcr.io/example/app:latest
`
	got, err := ClassifyWorkflowWithLocalActions([]byte(workflow), func(string, int64) ([]byte, error) { return nil, fs.ErrNotExist })
	if err != nil || got.Purpose != PurposeDeployment || !got.MutableSnapshotPublish || got.OrdinaryValidation {
		t.Fatalf("classification = %+v, err = %v", got, err)
	}
}

func TestCompositeImagePublishWithExpressions(t *testing.T) {
	for _, tc := range []struct {
		name, push, tags string
		want             WorkflowPurpose
		mutable          bool
	}{
		{"dynamic context", "true", "ghcr.io/example/app:latest", PurposeDeployment, true},
		{"dynamic tags", "true", "${{ steps.meta.outputs.tags }}", PurposeDeployment, false},
		{"dynamic push", "${{ inputs.publish }}", "ghcr.io/example/app:latest", PurposeUnknown, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			action := `runs:
  using: composite
  steps:
    - run: go test ./...
      shell: bash
    - uses: docker/build-push-action@0123456789012345678901234567890123456789
      with:
        context: ${{ inputs.context }}
        push: ` + tc.push + `
        tags: ` + tc.tags + "\n"
			got, err := ClassifyWorkflowWithLocalActions([]byte(localActionWorkflow), func(string, int64) ([]byte, error) {
				return []byte(action), nil
			})
			if err != nil || got.Purpose != tc.want || got.MutableSnapshotPublish != tc.mutable || got.OrdinaryValidation {
				t.Fatalf("classification = %+v, err = %v", got, err)
			}
		})
	}
}

func TestCompositeRecursionPath(t *testing.T) {
	const header = "runs:\n  using: composite\n  steps:\n"
	for _, tc := range []struct {
		name, outer, inner string
		want               WorkflowPurpose
		reads              int
	}{
		{"cycle", "    - uses: ./inner\n", "    - uses: ./.github/actions/test\n", PurposeUnknown, 2},
		{"siblings", "    - uses: ./inner\n    - uses: ./inner\n", "    - run: go test ./...\n      shell: bash\n", PurposeValidation, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			files := map[string]string{".github/actions/test/action.yml": header + tc.outer, "inner/action.yml": header + tc.inner}
			var reads []string
			got, err := ClassifyWorkflowWithLocalActions([]byte(localActionWorkflow), func(name string, _ int64) ([]byte, error) {
				reads = append(reads, name)
				return []byte(files[name]), nil
			})
			if err != nil || got.Purpose != tc.want || len(reads) != tc.reads {
				t.Fatalf("classification = %+v, reads = %v, err = %v", got, reads, err)
			}
		})
	}
}

func TestCompositeForwardsExpressionToLocalAction(t *testing.T) {
	const outer = `runs:
  using: composite
  steps:
    - uses: ./inner
      with:
        target: ${{ inputs.target }}
`
	for _, tc := range []struct {
		command string
		want    WorkflowPurpose
	}{
		{"go test ./...", PurposeUnknown},
		{"docker push ghcr.io/example/app:latest", PurposeDeployment},
	} {
		got, err := ClassifyWorkflowWithLocalActions([]byte(localActionWorkflow), func(name string, _ int64) ([]byte, error) {
			switch name {
			case ".github/actions/test/action.yml":
				return []byte(outer), nil
			case "inner/action.yml":
				return []byte("runs:\n  using: composite\n  steps:\n    - shell: bash\n      run: " + tc.command + "\n"), nil
			default:
				return nil, fs.ErrNotExist
			}
		})
		if err != nil || got.Purpose != tc.want || got.OrdinaryValidation {
			t.Fatalf("%s: classification = %+v, err = %v", tc.command, got, err)
		}
	}
}

func TestCompositeStepEnvironmentCannotInjectCode(t *testing.T) {
	for name, env := range map[string]string{
		"node options":     "NODE_OPTIONS: --require ./x.js",
		"goflags":          "GOFLAGS: -toolexec=./x",
		"value flag":       "EXTRA: --loader ./x.mjs",
		"unlisted key":     "CUSTOM_VAR: hello",
		"node_env invalid": "NODE_ENV: staging",
		"benign":           "CI: true",
		"node_env test":    "NODE_ENV: test",
	} {
		t.Run(name, func(t *testing.T) {
			action := "runs:\n  using: composite\n  steps:\n    - run: go test ./...\n      shell: bash\n      env:\n        " + env + "\n"
			got, err := ClassifyWorkflowWithLocalActions([]byte(localActionWorkflow), func(string, int64) ([]byte, error) {
				return []byte(action), nil
			})
			want := PurposeUnknown
			if name == "benign" || name == "node_env test" {
				want = PurposeValidation
			}
			if err != nil || got.Purpose != want {
				t.Fatalf("classification = %+v, err = %v, want %s", got, err, want)
			}
		})
	}
}

// GitHub's contents lookup trims the requested path, so a padded directory
// would read a different action than the one the step names.
func TestCompositeRejectsPaddedActionDirectory(t *testing.T) {
	for _, dir := range []string{" foo", "foo ", "\tfoo"} {
		source := strings.Replace(localActionWorkflow, "uses: ./.github/actions/test", `uses: "./`+strings.ReplaceAll(dir, "\t", `\t`)+`"`, 1)
		got, err := ClassifyWorkflowWithLocalActions([]byte(source), func(name string, _ int64) ([]byte, error) {
			t.Errorf("%q: read %q", dir, name)
			return nil, fs.ErrNotExist
		})
		if err != nil || got.Purpose != PurposeUnknown {
			t.Errorf("%q: classification = %+v, err = %v", dir, got, err)
		}
	}
}
