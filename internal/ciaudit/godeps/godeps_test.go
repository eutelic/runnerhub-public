package godeps

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunnerHubWebAssetsOnlyAffectControlGoTarget(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	graph, err := Load(context.Background(), root, map[string][]string{
		"control":  {"./cmd/runnerhubd"},
		"agent":    {"./cmd/runnerhub-agent"},
		"deployer": {"./cmd/runnerhub-deployer"},
	})
	if err != nil {
		t.Fatal(err)
	}
	affected := graph.Affected([]string{"web/app.js"})
	if !affected["control"] {
		t.Fatal("embedded web/app.js must affect control")
	}
	if affected["agent"] || affected["deployer"] {
		t.Fatalf("UI-only input leaked into unrelated Go targets: %+v", affected)
	}
}

func TestGraphIncludesModuleAndTestInputs(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	graph, err := Load(context.Background(), root, map[string][]string{"agent": {"./cmd/runnerhub-agent"}})
	if err != nil {
		t.Fatal(err)
	}
	affected := graph.Affected([]string{"go.mod"})
	if !affected["agent"] {
		t.Fatal("go.mod must affect every root-module target")
	}
	if len(graph.Inputs("agent")) == 0 {
		t.Fatal("expected deterministic input evidence")
	}
}

func TestSnapshotDependencyInputs(t *testing.T) {
	const snapshot = `
{"Dir":"/repo/cmd/app","GoFiles":["main.go"],"Module":{"GoMod":"ci.mod"}}
{"Dir":"/repo/vendor/example.org/math","CgoFiles":["bindings.go"],"FFiles":["solve.f90"]}
{"Dir":"/repo/lib","GoFiles":["/repo/lib/lib.go"],"Module":{"Replace":{"GoMod":"/repo/lib/go.mod"}}}
{"Dir":"/repo/cmd/app","GoFiles":["/cache/go-build/testmain-d"]}
{"Dir":"/sdk/src/runtime","GoFiles":["runtime.go"]}`
	graph, err := ParseTarget("/repo", "app", strings.NewReader(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"cmd/app/main.go", "vendor/example.org/math/solve.f90", "vendor/modules.txt",
		"go.work", "go.work.sum", "ci.mod", "ci.sum", "lib/go.mod", "lib/go.sum", "lib/lib.go",
	} {
		if !graph.Affected([]string{path})["app"] {
			t.Errorf("missing dependency %s", path)
		}
	}
	for _, path := range []string{"cmd/app/cache/go-build/testmain-d", "runtime.go", "lib/other.go"} {
		if graph.Affected([]string{path})["app"] {
			t.Errorf("unexpected dependency %s", path)
		}
	}
}

func TestInsufficientSnapshots(t *testing.T) {
	for _, snapshot := range []string{
		``,
		`{"Dir":"/repo","GoFiles":["/cache/go-build/testmain-d"]}`,
		`{"Dir":"/repo","Module":{"GoMod":"/repo/lib/go.mod"}}`,
		`{"Dir":"/repo","GoFiles":["main.go"],"Module":{"Error":{"Err":"invalid module"}}}`,
		`{"Dir":"/repo","GoFiles":["main.go","../outside.go"]}`,
	} {
		if _, err := ParseTarget("/repo", "app", strings.NewReader(snapshot)); err == nil {
			t.Errorf("accepted insufficient graph %s", snapshot)
		}
	}
}

func TestOfflineVendoredFortranDependency(t *testing.T) {
	t.Setenv("GOWORK", "off")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOFLAGS", "-mod=vendor")
	t.Setenv("CGO_ENABLED", "1")
	root := t.TempDir()
	for name, content := range map[string]string{
		"go.mod":                              "module example.org/app\n\ngo 1.22\n\nrequire example.org/math v1.0.0\n",
		"main.go":                             "package main\nimport _ \"example.org/math\"\nfunc main() {}\n",
		"vendor/modules.txt":                  "# example.org/math v1.0.0\n## explicit; go 1.22\nexample.org/math\n",
		"vendor/example.org/math/bindings.go": "package math\nimport \"C\"\n",
		"vendor/example.org/math/solve.f90":   "subroutine solve()\nend subroutine solve\n",
	} {
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	graph, err := Load(t.Context(), root, map[string][]string{"app": {"."}})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"main.go", "vendor/modules.txt", "vendor/example.org/math/solve.f90"} {
		if !graph.Affected([]string{path})["app"] {
			t.Errorf("missing %s in %v", path, graph.Inputs("app"))
		}
	}
}

func TestAffectedPreservesTrailingSpaceInEmbeddedFilename(t *testing.T) {
	const snapshot = `{"Dir":"/repo","GoFiles":["app.go"],"EmbedFiles":["asset.txt "]}`
	graph, err := ParseTarget("/repo", "app", strings.NewReader(snapshot))
	if err != nil {
		t.Fatal(err)
	}
	if !graph.Affected([]string{"asset.txt "})["app"] {
		t.Fatalf("missed embedded file with trailing space in inputs %q", graph.Inputs("app"))
	}
	if graph.Affected([]string{"asset.txt"})["app"] {
		t.Fatal("matched a different filename")
	}
}
