package workflowparser

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestFingerprintJobNormalizesFormattingAndIgnoresOtherJobs(t *testing.T) {
	first := []byte(`name: ci
on: [push, pull_request]
permissions:
  contents: read
jobs:
  core:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - run: go test ./...
  other:
    runs-on: runnerhub
    steps:
      - run: echo old
`)
	second := []byte(`# formatting and unrelated job change
name: ci
on:
  push:
  pull_request:
permissions: {contents: read}
jobs:
  other:
    runs-on: runnerhub
    steps:
      - run: echo changed
  core:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - run: "go test ./..."
`)
	a, err := FingerprintJob(first, "core")
	if err != nil {
		t.Fatal(err)
	}
	b, err := FingerprintJob(second, "core")
	if err != nil {
		t.Fatal(err)
	}
	if a.DefinitionHash != b.DefinitionHash {
		t.Fatalf("formatting/unrelated job changed definition hash: %s != %s", a.DefinitionHash, b.DefinitionHash)
	}

	changed := []byte(`name: ci
on: [push, pull_request]
permissions:
  contents: read
jobs:
  core:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - run: go test -race ./...
`)
	c, err := FingerprintJob(changed, "core")
	if err != nil {
		t.Fatal(err)
	}
	if a.DefinitionHash == c.DefinitionHash {
		t.Fatal("semantic job change did not change definition hash")
	}
}

func TestFingerprintJobExtractsExpressionContexts(t *testing.T) {
	source := []byte(`name: ci
on: [push]
jobs:
  build:
    runs-on: runnerhub
    strategy:
      matrix:
        goos: [darwin, windows]
    if: ${{ github.event_name == 'push' }}
    steps:
      - run: echo "${{ github.sha }} ${{ matrix.goos }} ${{ github['ref'] }}"
`)
	got, err := FingerprintJob(source, "build (darwin)")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"github.event_name", "github.ref", "github.sha", "matrix.goos"}
	if len(got.ContextReferences) != len(want) {
		t.Fatalf("refs=%v want=%v", got.ContextReferences, want)
	}
	for i := range want {
		if got.ContextReferences[i] != want[i] {
			t.Fatalf("refs=%v want=%v", got.ContextReferences, want)
		}
	}
}

func TestFingerprintJobFailsClosedForRuntimeEnvironmentAndMutableAction(t *testing.T) {
	source := []byte(`name: ci
on: [push]
jobs:
  build:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@v6
      - run: echo "$GITHUB_SHA $RUNNER_TEMP"
`)
	got, err := FingerprintJob(source, "build")
	if err != nil {
		t.Fatal(err)
	}
	if !got.UsesRuntimeEnvironment {
		t.Fatal("expected direct runner/GitHub environment use to be detected")
	}
	if !got.HasMutableAction {
		t.Fatal("expected mutable action reference to be detected")
	}
}

func TestFingerprintJobDetectsExternalFreshness(t *testing.T) {
	source := []byte(`name: ci
on: [push]
jobs:
  security:
    runs-on: runnerhub
    steps:
      - run: go run golang.org/x/vuln/cmd/govulncheck@v1.6.0 ./...
`)
	got, err := FingerprintJob(source, "security")
	if err != nil {
		t.Fatal(err)
	}
	if !got.ExternalState {
		t.Fatal("expected vulnerability database dependency to use external freshness")
	}
}

func TestFingerprintJobModelsPinnedToolchainActionsWithExternalFreshness(t *testing.T) {
	source := []byte(`name: ci
on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - uses: actions/setup-node@60edb5dd545a775178f52524783378180af0d1f8
        with:
          node-version: 22.12.0
      - uses: actions/setup-dotnet@d23441a48e516b6c34aea4fa41551a30e30af803
        with:
          dotnet-version: 8.0.x
      - run: npm test
`)
	got, err := FingerprintJob(source, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got.HasMutableAction || got.HasOpaqueAction {
		t.Fatalf("pinned supported toolchain action should be modeled: %+v", got)
	}
	if !got.ExternalState {
		t.Fatal("downloaded toolchain should require external freshness")
	}

	unknown := []byte(`name: ci
on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: example/custom-action@d23441a48e516b6c34aea4fa41551a30e30af803
`)
	unknownFingerprint, err := FingerprintJob(unknown, "test")
	if err != nil {
		t.Fatal(err)
	}
	if !unknownFingerprint.HasOpaqueAction {
		t.Fatal("unknown pinned action must remain opaque")
	}
}

func TestFingerprintJobCheckoutExternalInputsRequireExternalFreshness(t *testing.T) {
	for _, input := range []string{
		"submodules: true",
		"lfs: true",
		"repository: other/project",
		"ref: refs/heads/release",
	} {
		t.Run(strings.ReplaceAll(input, " ", "-"), func(t *testing.T) {
			source := []byte("name: ci\non: [push]\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803\n        with:\n          " + input + "\n")
			got, err := FingerprintJob(source, "test")
			if err != nil {
				t.Fatal(err)
			}
			if !got.ExternalState {
				t.Fatalf("checkout input %q must require external freshness", input)
			}
		})
	}
	source := []byte(`name: ci
on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
        with:
          submodules: false
          lfs: false
`)
	got, err := FingerprintJob(source, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got.ExternalState {
		t.Fatal("explicitly disabled submodules and LFS must not require external freshness")
	}
}

func TestFingerprintJobMovableCheckout(t *testing.T) {
	const sha = "d23441a48e516b6c34aea4fa41551a30e30af803"
	for with, want := range map[string]bool{
		"fetch-depth: 0":                       false,
		"ref: ''":                              false,
		"ref: " + sha:                          false,
		"ref: ${{ github.sha }}":               false,
		"repository: ${{ github.repository }}": false,
		"{repository: other/project, ref: " + sha + "}": false,
		"ref: main":    true,
		"ref: d23441a": true,
		"ref: 0１１１１１１１１１１１１１":                                        true,
		"ref: ${{ github.ref }}":                                     true,
		"ref: ${{ github.sha }}-x":                                   true,
		"repository: other/project":                                  true,
		"{repository: other/project, ref: v1}":                       true,
		"{repository: other/project, ref: '${{ github.sha }}'}":      true,
		"{repository: '${{ inputs.repository }}', ref: " + sha + "}": true,
	} {
		source := "on: [push]\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n      - uses: Actions/Checkout@" + sha + "\n        with:\n          " + with + "\n"
		got, err := FingerprintJob([]byte(source), "test")
		if err != nil || got.HasMovableCheckout != want {
			t.Errorf("%s: movable = %t, err = %v, want %t", with, got.HasMovableCheckout, err, want)
		}
	}
}

func TestFingerprintJobMovableCheckoutWithPaddedUses(t *testing.T) {
	const source = "on: [push]\njobs:\n  test:\n    runs-on: runnerhub\n    steps:\n      - uses: ' actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803'\n        with:\n          ref: main\n"
	got, err := FingerprintJob([]byte(source), "test")
	if err != nil || !got.HasMovableCheckout {
		t.Fatalf("fingerprint = %+v, err = %v", got, err)
	}
}

func TestFingerprintJobRefusesNamesOfOtherJobs(t *testing.T) {
	const plain = "on: [push]\njobs:\n  test:\n    name: %s\n    runs-on: runnerhub\n    steps:\n      - run: go test ./...\n"
	const call = "  other:\n    name: %s\n    uses: owner/tools/.github/workflows/t.yml@d23441a48e516b6c34aea4fa41551a30e30af803\n"
	const matrix = "  other:\n    name: %s\n    runs-on: runnerhub\n    strategy:\n      matrix:\n        os: [linux]\n    steps:\n      - run: go vet ./...\n"
	for _, tc := range []struct {
		plain, other, otherName, job string
		found                        bool
	}{
		{"test", call, "test (shared)", "test (shared) / unit", false},
		{"test", call, "test (${{ matrix.os }})", "test (linux) / unit", false},
		{"call / unit", call, "call", "call / unit", false},
		{"test", call, "shared", "test", true},
		{"build / test", matrix, "vet", "build / test", true},
		{"test", matrix, "test (${{ matrix.os }})", "test (linux)", false},
		{"test", matrix, "test (${{ matrix.os }})", "test", true},
		{"test", matrix, "vet ${{ matrix.os }}", "test (linux)", true},
		{"test", matrix, "vet ${{ matrix.os }}", "test", true},
		{"test", matrix, "${{ matrix.os }}", "test", false},
		{"test", matrix, "test${{ matrix.os }}", "test", false},
		{"test", matrix, "test ${{ matrix.os }}", "test", false},
	} {
		source := fmt.Sprintf(plain, tc.plain) + fmt.Sprintf(tc.other, tc.otherName)
		if _, err := FingerprintJob([]byte(source), tc.job); (err == nil) != tc.found {
			t.Errorf("job %q beside %q: err = %v, want found %t", tc.job, tc.otherName, err, tc.found)
		}
	}
}

func TestContextHashFailsClosedOnMissingReferencedContext(t *testing.T) {
	if _, err := ContextHash([]string{"github.sha"}, map[string]string{}, "core", "linux"); err == nil {
		t.Fatal("expected missing context value to fail")
	}
	first, err := ContextHash([]string{"github.sha"}, map[string]string{"github.sha": "abc"}, "core", "linux")
	if err != nil {
		t.Fatal(err)
	}
	second, err := ContextHash([]string{"github.sha"}, map[string]string{"github.sha": "def"}, "core", "linux")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("context change did not change hash")
	}
}

func TestFingerprintJobRejectsMalformedWorkflow(t *testing.T) {
	if _, err := FingerprintJob([]byte("jobs: ["), "core"); err == nil {
		t.Fatal("expected malformed workflow to fail closed")
	}
}

func TestJobDependenciesUsesParsedNeedsGraph(t *testing.T) {
	source := []byte(`name: test
on: [push]
jobs:
  plan:
    runs-on: runnerhub
    steps:
      - run: echo plan
  test:
    needs: plan
    runs-on: runnerhub
    steps:
      - run: echo test
  publish:
    needs: [plan, test]
    runs-on: runnerhub
    steps:
      - run: echo publish
`)
	got, err := JobDependencies(source)
	if err != nil {
		t.Fatal(err)
	}
	if len(got["plan"]) != 0 {
		t.Fatalf("plan needs=%v", got["plan"])
	}
	if want := []string{"plan"}; !reflect.DeepEqual(got["test"], want) {
		t.Fatalf("test needs=%v want=%v", got["test"], want)
	}
	if want := []string{"plan", "test"}; !reflect.DeepEqual(got["publish"], want) {
		t.Fatalf("publish needs=%v want=%v", got["publish"], want)
	}
}

func TestFingerprintJobModelsPinnedCacheActionsAsExternalState(t *testing.T) {
	for _, action := range []string{"actions/cache", "actions/cache/restore", "actions/cache/save"} {
		t.Run(strings.ReplaceAll(action, "/", "-"), func(t *testing.T) {
			source := []byte(`name: ci
on: [push]
jobs:
  test:
    runs-on: runnerhub
    steps:
      - uses: actions/checkout@d23441a48e516b6c34aea4fa41551a30e30af803
      - uses: ` + action + `@60edb5dd545a775178f52524783378180af0d1f8
        with:
          path: ~/.cache
          key: dependencies-v1
      - run: npm test
`)
			got, err := FingerprintJob(source, "test")
			if err != nil {
				t.Fatal(err)
			}
			if got.HasMutableAction || got.HasOpaqueAction {
				t.Fatalf("pinned cache action should be modeled: %+v", got)
			}
			if !got.ExternalState {
				t.Fatal("cache contents must require external freshness")
			}
		})
	}
}

func TestFingerprintJobImplicitConditions(t *testing.T) {
	source := []byte(`on: push
jobs:
  build:
    if: github.ref == 'refs/heads/main'
    runs-on: ubuntu-latest
    steps:
      - if: github['event_name'] == 'push'
        run: echo ok
`)
	got, err := FingerprintJob(source, "build")
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"github.event_name", "github.ref"}
	if !reflect.DeepEqual(got.ContextReferences, want) {
		t.Fatalf("refs=%v want=%v", got.ContextReferences, want)
	}
}
