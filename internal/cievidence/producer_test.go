package cievidence

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
)

const (
	testRepo  = "acme/app"
	testImage = "ghcr.io/acme/runner:1@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	checkout  = "actions/checkout@3d3c42e5aac5ba805825da76410c181273ba90b1"
	setupGo   = "actions/setup-go@d8cbb8045d7f43706b9177cceb36c1f91a6644d5"
)

func workflowWith(steps ...string) string {
	return "on: push\njobs:\n  check:\n    runs-on: runnerhub\n    steps:\n      - uses: " + checkout + "\n      - " + strings.Join(steps, "\n      - ") + "\n"
}

var module = map[string]string{
	"go.mod":              "module example.com/acme/app\n\ngo 1.26\n\nrequire gopkg.in/yaml.v3 v3.0.1\n",
	"cmd/app/main.go":     "package main\n\nimport \"example.com/acme/app/lib\"\n\nfunc main() { lib.Run() }\n",
	"lib/lib.go":          "package lib\n\nimport \"os\"\n\nfunc Run() { _ = os.Args }\n",
	"lib/lib_test.go":     "package lib\n",
	"lib/lib_windows.go":  "package lib\n\nimport _ \"example.com/acme/app/winonly\"\n",
	"winonly/w.go":        "package winonly\n",
	"other/other.go":      "package other\n",
	"other/other_test.go": "package other\n\nimport (\n\t\"strings\"\n\t\"testing\"\n)\n\nfunc TestX(*testing.T) { _ = strings.ToUpper }\n",
	"docs/README.md":      "hello\n",
	".gitattributes":      "* text=auto\n",
}

type repo struct {
	t   *testing.T
	dir string
}

func newRepo(t *testing.T) *repo {
	t.Helper()
	r := &repo{t: t, dir: t.TempDir()}
	r.git("init", "-q")
	return r
}

func (r *repo) git(args ...string) string {
	r.t.Helper()
	cmd := exec.Command("git", append([]string{"-C", r.dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit applies the changes, where an empty value deletes the file and a
// value starting with "->" makes a symbolic link.
func (r *repo) commit(changes map[string]string) (commit, tree string) {
	r.t.Helper()
	for name, content := range changes {
		file := filepath.Join(r.dir, filepath.FromSlash(name))
		_ = os.Remove(file)
		if content == "" {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			r.t.Fatal(err)
		}
		var err error
		if link, ok := strings.CutPrefix(content, "->"); ok {
			err = os.Symlink(link, file)
		} else {
			err = os.WriteFile(file, []byte(content), 0o600)
		}
		if err != nil {
			r.t.Fatal(err)
		}
	}
	r.git("add", "-A")
	r.git("commit", "-q", "--allow-empty", "-m", "change")
	return r.git("rev-parse", "HEAD"), r.git("rev-parse", "HEAD^{tree}")
}

func with(files map[string]string, changes map[string]string) map[string]string {
	out := maps.Clone(files)
	maps.Copy(out, changes)
	return out
}

// twoRuns records one passing push run on each commit, an hour apart.
func twoRuns(r *repo, base, change map[string]string) Ledger {
	ledger := Ledger{Repository: "Acme/App"}
	start := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	for i, files := range []map[string]string{base, change} {
		commit, tree := r.commit(files)
		at := start.Add(time.Duration(i) * time.Hour)
		ledger.Executions = append(ledger.Executions, Execution{
			RunID: int64(i + 1), Attempt: 1, JobID: int64(i + 11), JobName: "check", Event: "push",
			WorkflowPath: ".github/workflows/ci.yml", HeadSHA: commit, HeadTreeSHA: tree,
			StartedAt: at, CompletedAt: at.Add(time.Minute), Image: testImage,
			Isolation: core.IsolationContainerTrusted, RunnerOS: "linux", Architecture: "amd64",
		})
	}
	return ledger
}

func produce(t *testing.T, r *repo, ledger Ledger) (*receipt, Summary) {
	t.Helper()
	out := t.TempDir()
	summary, err := Produce(context.Background(), ledger, Options{GitDir: r.dir, EvidenceDir: out,
		BaseImages: []string{"docker.io/library/" + pinned}})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(out, testRepo, "jobs", "2", "1", "12.json"))
	if os.IsNotExist(err) {
		return nil, summary
	}
	if err != nil {
		t.Fatal(err)
	}
	var got receipt
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	return &got, summary
}

// pinned is the base image that produce lists as free of ONBUILD instructions.
const pinned = "alpine@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func skippedFor(summary Summary, text string) bool {
	return slices.ContainsFunc(slices.Collect(maps.Keys(summary.Skipped)), func(reason string) bool { return strings.Contains(reason, text) })
}

func TestGoReceiptNamesExactInputs(t *testing.T) {
	r := newRepo(t)
	base := with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app")})
	ledger := twoRuns(r, base, map[string]string{"other/other.go": "package other\n\nvar X = 1\n", "docs/README.md": "", "docs/moved.md": "hello\n"})
	got, summary := produce(t, r, ledger)
	if got == nil {
		t.Fatalf("no receipt: %+v", summary)
	}
	dep := got.Dependency
	if !got.Replaceable || got.HeadSHA != ledger.Executions[1].HeadSHA || dep.BaseSHA != ledger.Executions[0].HeadSHA {
		t.Errorf("receipt = %+v", got)
	}
	if want := []string{"docs/README.md", "docs/moved.md", "other/other.go"}; !slices.Equal(dep.ChangedPaths, want) {
		t.Errorf("changed paths = %v, want both sides of the rename in %v", dep.ChangedPaths, want)
	}
	// The build writes "app" and fails when something else has that name.
	if !slices.Equal(dep.SharedInputs, []string{".gitattributes", "app", "app.exe"}) {
		t.Errorf("shared inputs = %v", dep.SharedInputs)
	}
	// Files for another platform are inputs, tests of a built package are not.
	for text, want := range map[string]bool{"lib_windows.go": true, "/src/winonly": true, "lib_test.go": false, "/src/other": false} {
		if strings.Contains(dep.HeadGraph, text) != want {
			t.Errorf("graph contains %s = %v, want %v:\n%s", text, !want, want, dep.HeadGraph)
		}
	}
}

func TestBuildOfADirectoryWithTestsOnly(t *testing.T) {
	r := newRepo(t)
	files := with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./..."), "it/it_test.go": "package it_test\n"})
	if got, summary := produce(t, r, twoRuns(r, files, map[string]string{"docs/README.md": "x\n"})); got == nil {
		t.Fatalf("no receipt: %+v", summary)
	}
}

func TestReceiptIgnoresTheWorkingTree(t *testing.T) {
	r := newRepo(t)
	base := with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app")})
	ledger := twoRuns(r, base, map[string]string{"docs/README.md": "changed\n"})
	want, _ := produce(t, r, ledger)
	// Uncommitted files, and the state of the index, must not matter.
	for name, content := range map[string]string{"cmd/app/main.go": "package main\n", "go.mod": "module evil\n", ".github/workflows/ci.yml": "on: push\n"} {
		if err := os.WriteFile(filepath.Join(r.dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	r.git("add", "-A")
	got, _ := produce(t, r, ledger)
	if want == nil || got == nil || got.Dependency.HeadGraph != want.Dependency.HeadGraph || !slices.Equal(got.Dependency.ChangedPaths, want.Dependency.ChangedPaths) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestRepositoryCodeNeverRuns(t *testing.T) {
	r := newRepo(t)
	marker := filepath.Join(t.TempDir(), "ran")
	script := "#!/bin/sh\ntouch " + marker + "\n"
	base := with(module, map[string]string{
		".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app"),
		".gitattributes":           "* filter=evil diff=evil\n",
	})
	ledger := twoRuns(r, base, map[string]string{"docs/README.md": "changed\n"})
	// Settings that make git start programs, as a hostile clone could hold.
	hook := filepath.Join(r.dir, ".git", "evil.sh")
	if err := os.WriteFile(hook, []byte(script), 0o700); err != nil { // #nosec G306 -- must be executable.
		t.Fatal(err)
	}
	for _, setting := range []string{"filter.evil.smudge", "filter.evil.clean", "diff.evil.textconv", "diff.evil.command", "diff.external", "core.fsmonitor", "core.pager"} {
		r.git("config", setting, hook)
	}
	got, summary := produce(t, r, ledger)
	if got == nil {
		t.Fatalf("no receipt: %+v", summary)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("a program configured in the clone ran")
	}
}

func TestGoTestsThatCanReadFiles(t *testing.T) {
	workflow := map[string]string{".github/workflows/ci.yml": workflowWith("run: go test ./...")}
	for _, tc := range []struct {
		name   string
		files  map[string]string
		change map[string]string
		reason string
		shared bool
	}{
		// Package lib imports os, so its tests could read docs.
		{name: "unaffected graph proves nothing", files: with(module, workflow), change: map[string]string{"docs/README.md": "x\n"}, reason: "outside the Go package graph"},
		{name: "affected graph is proof", files: with(module, workflow), change: map[string]string{"lib/lib.go": "package lib\n\nfunc Run() {}\n"}, shared: true},
		{name: "confined tests", files: with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go test ./other")}), change: map[string]string{"docs/README.md": "x\n"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			got, summary := produce(t, r, twoRuns(r, tc.files, tc.change))
			if tc.reason != "" {
				if got != nil || !skippedFor(summary, tc.reason) {
					t.Fatalf("receipt = %+v, summary = %+v", got, summary)
				}
				return
			}
			if got == nil {
				t.Fatalf("no receipt: %+v", summary)
			}
			if slices.Contains(got.Dependency.SharedInputs, "docs") != tc.shared {
				t.Errorf("shared inputs = %v", got.Dependency.SharedInputs)
			}
		})
	}
}

func TestDockerReceipt(t *testing.T) {
	const dockerfile = "FROM " + pinned + " AS build\nCOPY src/ /src/\nRUN make\nFROM scratch AS final\nCOPY --from=build /out /out\n"
	files := map[string]string{
		".github/workflows/ci.yml": workflowWith("run: docker build -f deploy/Dockerfile -t app ."),
		"deploy/Dockerfile":        dockerfile, "src/main.c": "int main;\n", "docs/a.md": "a\n",
	}
	for _, tc := range []struct {
		name          string
		files, change map[string]string
		reason        string
	}{
		{name: "exact"},
		{name: "unpinned base", files: map[string]string{"deploy/Dockerfile": strings.ReplaceAll(dockerfile, pinned, "alpine:3")}, reason: "not pinned"},
		{name: "unchecked base", files: map[string]string{"deploy/Dockerfile": strings.ReplaceAll(dockerfile, "@sha256:0", "@sha256:f")}, reason: "ONBUILD"},
		{name: "linked ignore file", files: map[string]string{".dockerignore": "->docs/a.md"}, reason: "ignore file"},
		{name: "unmodelled instruction", files: map[string]string{"deploy/Dockerfile": dockerfile + "ADD x /x\n"}, reason: "not modelled"},
		{name: "linked source", files: map[string]string{"src/main.c": "", "real/main.c": "int main;\n", "src": "->real"}, reason: "symbolic link"},
		{name: "git data", files: map[string]string{"deploy/Dockerfile": strings.Replace(dockerfile, "src/ /src/", ".git/HEAD /src/", 1)}, reason: "git data"},
		{name: "unknown target", files: map[string]string{".github/workflows/ci.yml": workflowWith("run: docker build -f deploy/Dockerfile --target nope .")}, reason: "no stage"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			ledger := twoRuns(r, with(files, tc.files), map[string]string{"docs/a.md": "b\n"})
			got, summary := produce(t, r, ledger)
			if tc.reason != "" {
				if got != nil || !skippedFor(summary, tc.reason) {
					t.Fatalf("receipt = %+v, summary = %+v", got, summary)
				}
				return
			}
			if got == nil {
				t.Fatalf("no receipt: %+v", summary)
			}
			dep := got.Dependency
			if dep.Kind != "docker" || dep.Target != "final" || dep.HeadGraph != dockerfile ||
				!slices.Equal(dep.SharedInputs, []string{"deploy/Dockerfile", "deploy/Dockerfile.dockerignore"}) {
				t.Errorf("dependency = %+v", dep)
			}
		})
	}
}

// Every case is a job that must not get a receipt.
func TestNoReceiptWithoutExactEvidence(t *testing.T) {
	build := workflowWith("run: go build ./cmd/app")
	for _, tc := range []struct {
		name   string
		files  map[string]string
		change map[string]string
		edit   func(*Ledger)
		reason string
	}{
		{name: "pull request", edit: func(l *Ledger) { l.Executions[1].Event = "pull_request" }, reason: "did not run for a push"},
		{name: "schedule", edit: func(l *Ledger) { l.Executions[1].Event = "schedule" }, reason: "did not run for a push"},
		{name: "first pass", edit: func(l *Ledger) { l.Executions = l.Executions[1:] }, reason: "no earlier pass"},
		{name: "overlapping base", edit: func(l *Ledger) { l.Executions[0].CompletedAt = l.Executions[1].StartedAt }, reason: "no earlier pass"},
		{name: "other architecture", edit: func(l *Ledger) { l.Executions[0].Architecture = "arm64" }, reason: "no earlier pass"},
		{name: "persistent host", edit: func(l *Ledger) { l.Executions[1].Isolation = core.IsolationHostPersistent }, reason: "not a fresh container"},
		{name: "mutable runner image", edit: func(l *Ledger) { l.Executions[1].Image = "runner:latest" }, reason: "runner image"},
		{name: "other tree", edit: func(l *Ledger) { l.Executions[1].HeadTreeSHA = l.Executions[0].HeadTreeSHA }, reason: "another tree"},
		{name: "unknown commit", edit: func(l *Ledger) { l.Executions[1].HeadSHA = strings.Repeat("a", 40) }, reason: "not in the local repository"},
		{name: "old external state", files: map[string]string{".github/workflows/ci.yml": workflowWith("uses: "+setupGo+"\n        with: {go-version: '1.26'}", "run: go build ./cmd/app")},
			edit: func(l *Ledger) { l.Executions[0].CompletedAt = l.Executions[1].StartedAt.Add(-25 * time.Hour) }, reason: "older than 24 hours"},
		{name: "same tree", change: map[string]string{}, reason: "same tree"},
		{name: "upload", files: map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app", "uses: actions/upload-artifact@3d3c42e5aac5ba805825da76410c181273ba90b1")}, reason: "not modelled"},
		{name: "script", files: map[string]string{".github/workflows/ci.yml": workflowWith("run: npm test")}, reason: "not modelled"},
		{name: "publish", files: map[string]string{".github/workflows/ci.yml": workflowWith("run: docker push app")}, reason: "not classified"},
		{name: "local replace", files: map[string]string{"go.mod": "module example.com/acme/app\n\nreplace x.org/y => ./y\n"}, reason: "local directory"},
		{name: "sibling module", files: map[string]string{"go.mod": "module example.com/acme/app\n\nrequire example.com/acme/shared v1.0.0\n"}, reason: "import this module back"},
		{name: "import cycle", files: map[string]string{"go.sum": "example.com/acme/app v0.1.0/go.mod h1:x=\n"}, reason: "requires this module back"},
		{name: "workspace", files: map[string]string{"go.work": "go 1.26\n"}, reason: "workspaces"},
		{name: "vendored", files: map[string]string{"vendor/modules.txt": "# x\n"}, reason: "vendored"},
		{name: "cgo", files: map[string]string{"lib/c.go": "package lib\n\nimport \"C\"\n"}, reason: "cgo"},
		{name: "assembly", files: map[string]string{"lib/a.s": "#include \"../x.h\"\n"}, reason: "assembly"},
		{name: "linked source", files: map[string]string{"lib/l.go": "->../other/other.go"}, reason: "not a regular file"},
		{name: "broken header in an unused test", change: map[string]string{"lib/lib_test.go": "broken\n"}, reason: "cannot be parsed"},
		{name: "unused test of another package", change: map[string]string{"lib/lib_test.go": "package other\n"}, reason: "names another package"},
		{name: "linked unused test", files: map[string]string{"lib/lib_test.go": "->../other/other_test.go"}, reason: "not a regular file"},
		{name: "missing package", files: map[string]string{"lib/m.go": "package lib\n\nimport _ \"example.com/acme/app/gone\"\n"}, reason: "not a package of this module"},
		{name: "nested module", files: map[string]string{"winonly/go.mod": "module example.com/acme/app/winonly\n"}, reason: "not a package of this module"},
		{name: "path with a backslash", change: map[string]string{`docs/a\b.md`: "x\n"}, reason: "analyzer rejects"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRepo(t)
			change := tc.change
			if change == nil {
				change = map[string]string{"docs/README.md": "changed\n"}
			}
			ledger := twoRuns(r, with(with(module, map[string]string{".github/workflows/ci.yml": build}), tc.files), change)
			if tc.edit != nil {
				tc.edit(&ledger)
			}
			got, summary := produce(t, r, ledger)
			if got != nil || !skippedFor(summary, tc.reason) {
				t.Fatalf("receipt = %+v, summary = %+v, want reason %q", got, summary, tc.reason)
			}
		})
	}
}

func TestEmbeddedFilesAreInputs(t *testing.T) {
	r := newRepo(t)
	files := with(module, map[string]string{
		".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app"),
		"lib/embed.go":             "package lib\n\nimport \"embed\"\n\n//go:embed assets\nvar Assets embed.FS\n",
		"lib/assets/deep/a.txt":    "a\n",
	})
	got, summary := produce(t, r, twoRuns(r, files, map[string]string{"lib/assets/deep/a.txt": "b\n"}))
	if got == nil || !strings.Contains(got.Dependency.HeadGraph, "assets/deep/a.txt") {
		t.Fatalf("receipt = %+v, summary = %+v", got, summary)
	}
}

func TestReceiptsAreKeptAndStayInsideTheDirectory(t *testing.T) {
	r := newRepo(t)
	files := with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app")})
	ledger := twoRuns(r, files, map[string]string{"docs/README.md": "x\n"})
	out := t.TempDir()
	for i, want := range []Summary{{Written: 1}, {Existing: 1}} {
		got, err := Produce(context.Background(), ledger, Options{GitDir: r.dir, EvidenceDir: out})
		if err != nil || got.Written != want.Written || got.Existing != want.Existing {
			t.Fatalf("pass %d = %+v, %v", i+1, got, err)
		}
	}
	var names []string
	if err := filepath.WalkDir(out, func(name string, entry fs.DirEntry, err error) error {
		if err == nil && !entry.IsDir() {
			names = append(names, name)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(names) != 1 {
		t.Errorf("files = %v, want one receipt and no partial file", names)
	}

	for _, name := range []string{"../app", "acme/..", "acme/app/x", ""} {
		ledger.Repository = name
		if _, err := Produce(context.Background(), ledger, Options{GitDir: r.dir, EvidenceDir: out}); err == nil {
			t.Errorf("repository %q was accepted", name)
		}
	}
	// A link planted in the evidence directory must not redirect a write.
	outside, planted := t.TempDir(), t.TempDir()
	if err := os.Symlink(outside, filepath.Join(planted, "acme")); err != nil {
		t.Fatal(err)
	}
	ledger.Repository = testRepo
	if _, err := Produce(context.Background(), ledger, Options{GitDir: r.dir, EvidenceDir: planted}); err == nil {
		t.Error("the producer wrote through a link out of its directory")
	}
	if entries, _ := os.ReadDir(outside); len(entries) != 0 {
		t.Errorf("outside directory has %v", entries)
	}
}

func TestProduceFailsForAnUnusableClone(t *testing.T) {
	ledger := Ledger{Repository: testRepo}
	if _, err := Produce(context.Background(), ledger, Options{GitDir: t.TempDir(), EvidenceDir: t.TempDir()}); err == nil {
		t.Fatal(fmt.Errorf("a directory without a git repository was accepted"))
	}
	if _, err := Produce(context.Background(), ledger, Options{GitDir: newRepo(t).dir, EvidenceDir: t.TempDir(), BaseImages: []string{"alpine:latest"}}); err == nil {
		t.Error("a base image without a digest was accepted")
	}
}

// deepTree returns a tree of nested directories where each names the one below
// it ten times, so a few objects stand for a huge number of paths.
func (r *repo) deepTree(leaf string, levels int) string {
	r.t.Helper()
	for range levels {
		var entries strings.Builder
		for i := range 10 {
			fmt.Fprintf(&entries, "040000 tree %s\t%d\n", leaf, i)
		}
		leaf = r.mktree(entries.String())
	}
	return leaf
}

func (r *repo) mktree(entries string) string {
	r.t.Helper()
	cmd := exec.Command("git", "-C", r.dir, "mktree")
	cmd.Stdin = strings.NewReader(entries)
	out, err := cmd.Output()
	if err != nil {
		r.t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestDefaultOutputNames(t *testing.T) {
	for pattern, want := range map[string]string{
		"./cmd/app": "app", ".": "y", "./cmd/v0": "v0", "./cmd/v1": "v1", "./cmd/app/v2": "app", "./cmd/app/v10": "app", "./cmd/v2x": "v2x",
	} {
		got := defaultOutputs(workflowparser.GoCommand{Verb: "build", Patterns: []string{pattern}}, "example.com/x/y")
		if !slices.Equal(got, []string{want, want + ".exe"}) {
			t.Errorf("%s: %v, want %s", pattern, got, want)
		}
	}
}

// A package can have tens of thousands of files, so the work per file must not
// grow with their number.
func TestLargePackageIsReadQuickly(t *testing.T) {
	scan := &goScan{files: tree{}, dirs: map[string][]string{}, module: "example.com/x", records: map[string]*goPackageRecord{}}
	p := &goPackages{parsed: map[string]goFile{
		"a": {name: "a", imports: []string{}}, "b": {name: "b", imports: []string{}}}}
	// The one file with the package of the tests comes last.
	for i := range 40_000 {
		scan.addTestFile(fmt.Sprintf("a%d.go", i), "a")
		scan.addTestFile(fmt.Sprintf("b%d_test.go", i), "b")
	}
	scan.addTestFile("z.go", "b")
	started := time.Now()
	if _, err := p.visit(t.Context(), scan, []goPackageRef{{dir: "p"}}, map[goPackageRef]bool{}); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(started); took > 5*time.Second || len(scan.records["p"].GoFiles) != 40_001 {
		t.Errorf("%d files in %s", len(scan.records["p"].GoFiles), took)
	}
}

func (s *goScan) addTestFile(name, oid string) {
	s.files["p/"+name] = treeEntry{mode: "100644", oid: oid}
	s.dirs["p"] = append(s.dirs["p"], name)
}

func TestTreeListingIsBounded(t *testing.T) {
	r := newRepo(t)
	_, leaf := r.commit(map[string]string{"a.txt": "a\n"})
	empty := r.git("mktree", "--missing")
	git, err := openGit(r.dir)
	if err != nil {
		t.Fatal(err)
	}
	// One hundred thousand paths fit, one million do not.
	if files, err := git.readTree(t.Context(), r.deepTree(leaf, 5)); err != nil || len(files) != 100_000 {
		t.Errorf("%d files, %v", len(files), err)
	}
	if _, err := git.readTree(t.Context(), r.deepTree(leaf, 6)); !errors.Is(err, errOutputTooLarge) {
		t.Errorf("too many entries: %v", err)
	}
	// The limit on entries is exact, and it applies before the one on bytes.
	five := r.deepTree(leaf, 5)
	full := fmt.Sprintf("040000 tree %s\ta\n040000 tree %s\tb\n", five, five)
	if files, err := git.readTree(t.Context(), r.mktree(full)); err != nil || len(files) != maxTreeEntries {
		t.Errorf("%d files at the limit, %v", len(files), err)
	}
	if _, err := git.readTree(t.Context(), r.mktree(full+fmt.Sprintf("100644 blob %s\tc\n", r.git("rev-parse", "HEAD:a.txt")))); !errors.Is(err, errOutputTooLarge) {
		t.Errorf("one file above the limit: %v", err)
	}
	git.tree.bytes = 1 << 20
	if _, err := git.readTree(t.Context(), r.deepTree(leaf, 5)); !errors.Is(err, errOutputTooLarge) {
		t.Errorf("too many bytes: %v", err)
	}
	// Empty directories print nothing, so only the time limit stops git here.
	git.timeout = 200 * time.Millisecond
	started := time.Now()
	if _, err := git.readTree(t.Context(), r.deepTree(empty, 30)); err == nil || time.Since(started) > 20*time.Second {
		t.Errorf("endless listing: %v after %s", err, time.Since(started))
	}
}

func TestOneUnreadableCommitDoesNotStopTheOthers(t *testing.T) {
	r := newRepo(t)
	files := with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app")})
	ledger := twoRuns(r, files, map[string]string{"docs/README.md": "x\n"})
	// A directory object that is gone, and a commit with a million paths.
	commit, tree := r.commit(map[string]string{"lost/a.txt": "lost\n"})
	lost := r.git("rev-parse", "HEAD:lost")
	if err := os.Remove(filepath.Join(r.dir, ".git", "objects", lost[:2], lost[2:])); err != nil {
		t.Fatal(err)
	}
	huge := r.deepTree(r.git("rev-parse", "HEAD~1:docs"), 6)
	broken := []Execution{ledger.Executions[0], ledger.Executions[0], ledger.Executions[0]}
	broken[0].HeadSHA, broken[0].HeadTreeSHA = commit, tree
	broken[1].HeadSHA, broken[1].HeadTreeSHA = commit, tree
	broken[2].HeadSHA, broken[2].HeadTreeSHA = r.git("commit-tree", "-m", "huge", huge), huge
	for i := range broken {
		broken[i].JobID, broken[i].JobName = int64(i+1), "other"
	}
	ledger.Executions = append(broken, ledger.Executions...)
	got, summary := produce(t, r, ledger)
	if got == nil || summary.Skipped["git cannot list the files of a commit"] != 2 || summary.Skipped["a commit has too many files"] != 1 {
		t.Fatalf("receipt = %+v, summary = %+v", got, summary)
	}
}

func TestPartialFileOfAnotherContainerIsLeftAlone(t *testing.T) {
	r := newRepo(t)
	files := with(module, map[string]string{".github/workflows/ci.yml": workflowWith("run: go build ./cmd/app")})
	ledger := twoRuns(r, files, map[string]string{"docs/README.md": "x\n"})
	out := t.TempDir()
	dir := filepath.Join(out, testRepo, "jobs", "2", "1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The other container has the same process ID.
	other := filepath.Join(dir, fmt.Sprintf("12.json.%d.partial", os.Getpid()))
	if err := os.WriteFile(other, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	if summary, err := Produce(context.Background(), ledger, Options{GitDir: r.dir, EvidenceDir: out}); err != nil || summary.Written != 1 {
		t.Fatalf("summary = %+v, %v", summary, err)
	}
	if data, err := os.ReadFile(other); err != nil || string(data) != "half" {
		t.Errorf("the other file = %q, %v", data, err)
	}
}
