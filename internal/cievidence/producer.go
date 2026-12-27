// Package cievidence computes the dependency receipts that the CI Efficiency
// analyzer reads from RUNNERHUB_CI_EVIDENCE_DIR.
//
// A receipt states that a job could have been skipped, so nothing that a job
// wrote may reach one. The inputs are the control plane's own job ledger and
// git objects, read at the exact commits the ledger names. No code from the
// repository runs, and neither the Go toolchain nor Docker is used.
package cievidence

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eutelic/runnerhub/internal/ciaudit/dockergraph"
	"github.com/eutelic/runnerhub/internal/ciaudit/godeps"
	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
	"github.com/eutelic/runnerhub/internal/core"
	"github.com/eutelic/runnerhub/internal/images"
)

const (
	// maxReceiptBytes is the largest receipt that the analyzer reads.
	maxReceiptBytes = 8 << 20
	// externalStateTTL is how long a passed job counts as proof when its result
	// also depends on content outside the commit. Equivalent validation uses
	// the same limit.
	externalStateTTL = 24 * time.Hour
)

// majorVersion matches the last elements of an import path that "go build"
// skips when it names a program: v2 and up, but not v0 or v1.
var majorVersion = regexp.MustCompile("^v([2-9]|[1-9][0-9]+)$")

var repositoryName = regexp.MustCompile("^[a-z0-9_.-]+/[a-z0-9_.-]+$")

// Ledger is the control plane's record of a repository's successful jobs.
type Ledger struct {
	Repository  string      `json:"repository"`
	WindowStart time.Time   `json:"windowStart"`
	WindowEnd   time.Time   `json:"windowEnd"`
	Executions  []Execution `json:"executions"`
}

// Execution is one successful job with its workflow run and runner context.
type Execution struct {
	RunID        int64              `json:"runId"`
	Attempt      int                `json:"attempt"`
	JobID        int64              `json:"jobId"`
	JobName      string             `json:"jobName"`
	Event        string             `json:"event"`
	WorkflowPath string             `json:"workflowPath"`
	HeadSHA      string             `json:"headSha"`
	HeadTreeSHA  string             `json:"headTreeSha"`
	StartedAt    time.Time          `json:"startedAt"`
	CompletedAt  time.Time          `json:"completedAt"`
	Image        string             `json:"image"`
	Isolation    core.IsolationMode `json:"isolation"`
	RunnerOS     string             `json:"runnerOs"`
	Architecture string             `json:"architecture"`
}

type receipt struct {
	Version     int         `json:"version"`
	HeadSHA     string      `json:"headSha"`
	Replaceable bool        `json:"replaceable"`
	Dependency  *dependency `json:"dependency"`
}

type dependency struct {
	Kind          string   `json:"kind"`
	Target        string   `json:"target"`
	BaseSHA       string   `json:"baseSha"`
	ChangedPaths  []string `json:"changedPaths"`
	SharedInputs  []string `json:"sharedInputs"`
	GraphComplete bool     `json:"graphComplete"`
	ModuleRoot    string   `json:"moduleRoot,omitempty"`
	BaseGraph     string   `json:"baseGraph"`
	HeadGraph     string   `json:"headGraph"`
}

// Summary counts what one pass did.
type Summary struct {
	Written  int
	Existing int
	// Skipped counts the jobs without a receipt by reason.
	Skipped map[string]int
}

// skipError is an ordinary reason to write no receipt for one job.
type skipError struct{ error }

func skip(format string, args ...any) error { return skipError{fmt.Errorf(format, args...)} }

type producer struct {
	git      *gitRepository
	packages goPackages
	trees    map[string]tree
	// entries counts the paths in trees, which bounds the memory they take.
	entries int
	// unlisted holds the commits whose tree git could not list.
	unlisted map[string]error
	// baseImages have been checked by the operator, see Options.
	baseImages map[string]bool // by digest
	executions []Execution
}

// Options names the places and facts that only the operator knows.
type Options struct {
	// GitDir is a clone or mirror of the repository.
	GitDir string
	// EvidenceDir is where the receipts go.
	EvidenceDir string
	// BaseImages are pinned images without ONBUILD instructions. Such an
	// instruction can copy files from the build context, and neither the
	// Dockerfile nor its repository shows that.
	BaseImages []string
}

// maxCachedEntries is how many paths of all remembered commits are kept.
const maxCachedEntries = 1_000_000

// Produce writes a receipt for every job in the ledger that has exact
// evidence and no receipt yet.
func Produce(ctx context.Context, ledger Ledger, options Options) (Summary, error) {
	summary := Summary{Skipped: map[string]int{}}
	repository := strings.ToLower(strings.TrimSpace(ledger.Repository))
	if !repositoryName.MatchString(repository) || !fs.ValidPath(repository) {
		return summary, fmt.Errorf("invalid repository %q", ledger.Repository)
	}
	git, err := openGit(options.GitDir)
	if err != nil {
		return summary, err
	}
	// Fail once here instead of once per job when the directory is wrong.
	if _, err := git.run(ctx, nil, outputLimit{bytes: 64 << 10}, "rev-parse", "--git-dir"); err != nil {
		return summary, err
	}
	root, err := os.OpenRoot(options.EvidenceDir)
	if err != nil {
		return summary, err
	}
	defer root.Close()

	p := &producer{git: git, packages: goPackages{git: git, parsed: map[string]goFile{}}, trees: map[string]tree{},
		unlisted: map[string]error{}, baseImages: map[string]bool{}, executions: slices.Clone(ledger.Executions)}
	for _, image := range options.BaseImages {
		if err := images.ValidatePinned(image); err != nil {
			return summary, fmt.Errorf("base image %q: %w", image, err)
		}
		_, digest, _ := strings.Cut(strings.TrimSpace(image), "@")
		p.baseImages[digest] = true
	}
	slices.SortFunc(p.executions, func(a, b Execution) int {
		return cmp.Or(a.CompletedAt.Compare(b.CompletedAt), cmp.Compare(a.JobID, b.JobID))
	})
	for _, execution := range p.executions {
		if execution.RunID <= 0 || execution.Attempt <= 0 || execution.JobID <= 0 {
			summary.Skipped["the job has no GitHub run or job ID"]++
			continue
		}
		name := fmt.Sprintf("%s/jobs/%d/%d/%d.json", repository, execution.RunID, execution.Attempt, execution.JobID)
		if _, err := root.Lstat(name); err == nil {
			summary.Existing++
			continue
		} else if !errors.Is(err, fs.ErrNotExist) {
			return summary, err
		}
		data, err := p.receipt(ctx, execution)
		if ctx.Err() != nil {
			return summary, ctx.Err()
		}
		var reason skipError
		if errors.As(err, &reason) {
			summary.Skipped[reason.Error()]++
			continue
		}
		if err != nil {
			return summary, fmt.Errorf("job %d: %w", execution.JobID, err)
		}
		if err := writeAtomic(root, name, data); err != nil {
			return summary, err
		}
		summary.Written++
	}
	return summary, nil
}

func writeAtomic(root *os.Root, name string, data []byte) error {
	// The control plane usually runs as another user.
	if err := root.MkdirAll(path.Dir(name), 0o755); err != nil {
		return err
	}
	// Two containers can have the same process ID, so the name is random.
	partial := name + "." + rand.Text() + ".partial"
	file, err := root.OpenFile(partial, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err := errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, root.Remove(partial))
	}
	if err := root.Rename(partial, name); err != nil {
		return errors.Join(err, root.Remove(partial))
	}
	return nil
}

func (p *producer) receipt(ctx context.Context, job Execution) ([]byte, error) {
	if job.Event != "push" {
		// Other events can check out a merge commit, exist to get a fresh
		// result, or were asked for by a person.
		return nil, skip("the job did not run for a push")
	}
	if err := runnerContext(job); err != nil {
		return nil, err
	}
	head, err := p.tree(ctx, job)
	if err != nil {
		return nil, err
	}
	source, err := p.git.file(ctx, head, job.WorkflowPath)
	if err != nil {
		return nil, skip("the workflow file cannot be read at the job's commit")
	}
	plan, err := workflowparser.PlanJob(source, job.JobName)
	if err != nil {
		return nil, skip("the workflow job is not modelled: %w", err)
	}
	previous, err := p.lastPassed(job, plan.ExternalState)
	if err != nil {
		return nil, err
	}
	base, err := p.tree(ctx, previous)
	if err != nil {
		return nil, err
	}
	evidence := &dependency{BaseSHA: previous.HeadSHA, ChangedPaths: changedPaths(base, head), GraphComplete: true}
	if len(evidence.ChangedPaths) == 0 {
		return nil, skip("the job ran on the same tree as its last pass")
	}
	// The runner opens these files itself and follows links that a change to
	// the named path does not show.
	for _, name := range plan.InputFiles {
		if !base[name].regular() || !head[name].regular() {
			return nil, skip("a file read by a setup action is missing or is a symbolic link")
		}
	}
	evidence.SharedInputs = sharedInputs(base, head, plan)
	if plan.Docker != nil {
		err = p.docker(ctx, evidence, *plan.Docker, base, head)
	} else {
		err = p.golang(ctx, evidence, plan.Go, base, head)
	}
	if err != nil {
		return nil, err
	}
	for _, name := range slices.Concat(evidence.ChangedPaths, evidence.SharedInputs) {
		if !readablePath(name) {
			return nil, skip("a path has a character that the analyzer rejects")
		}
	}
	data, err := json.Marshal(receipt{Version: 1, HeadSHA: job.HeadSHA, Replaceable: true, Dependency: evidence})
	if err != nil {
		return nil, err
	}
	if len(data) > maxReceiptBytes {
		return nil, skip("the receipt is larger than the analyzer accepts")
	}
	return data, nil
}

// runnerContext accepts jobs that started from a known, clean runner.
func runnerContext(job Execution) error {
	if job.Isolation != core.IsolationContainerTrusted && job.Isolation != core.IsolationContainerDinD {
		return skip("the runner is not a fresh container")
	}
	if images.ValidatePinned(job.Image) != nil {
		return skip("the runner image is not pinned by digest")
	}
	if job.RunnerOS == "" || job.Architecture == "" {
		return skip("the runner platform is not recorded")
	}
	return nil
}

// tree reads the job's commit and checks it against the tree GitHub reported.
func (p *producer) tree(ctx context.Context, job Execution) (tree, error) {
	if files, ok := p.trees[job.HeadSHA]; ok {
		return files, nil
	}
	if err := p.unlisted[job.HeadSHA]; err != nil {
		return nil, err
	}
	if !objectID.MatchString(job.HeadSHA) || !objectID.MatchString(job.HeadTreeSHA) {
		return nil, skip("the job's commit is not recorded")
	}
	id, err := p.git.treeID(ctx, job.HeadSHA)
	if errors.Is(err, errCommitMissing) {
		return nil, skipError{err}
	}
	if err != nil {
		return nil, skip("git cannot read the job's commit")
	}
	if id != job.HeadTreeSHA {
		return nil, skip("the local commit has another tree than GitHub reported")
	}
	files, err := p.git.readTree(ctx, id)
	if err != nil {
		// Not a reason to stop: one bad commit must not hide all later jobs.
		reason := skip("git cannot list the files of a commit")
		if errors.Is(err, errOutputTooLarge) {
			reason = skip("a commit has too many files")
		}
		p.unlisted[job.HeadSHA] = reason
		return nil, reason
	}
	// Jobs are handled in time order, so older commits are rarely read again.
	if len(p.trees) >= 32 || p.entries+len(files) > maxCachedEntries {
		clear(p.trees)
		p.entries = 0
	}
	p.trees[job.HeadSHA] = files
	p.entries += len(files)
	return files, nil
}

// lastPassed finds the newest earlier pass of the same job on another commit in
// the same runner context. Its commit is the base of the comparison, so an
// unaffected target is known to have passed with the inputs it has now.
func (p *producer) lastPassed(job Execution, externalState bool) (Execution, error) {
	for _, previous := range slices.Backward(p.executions) {
		if previous.Event != "push" || previous.WorkflowPath != job.WorkflowPath || previous.JobName != job.JobName ||
			previous.HeadSHA == job.HeadSHA || !previous.CompletedAt.Before(job.StartedAt) ||
			previous.Image != job.Image || previous.Isolation != job.Isolation ||
			previous.RunnerOS != job.RunnerOS || previous.Architecture != job.Architecture {
			continue
		}
		if externalState && job.StartedAt.Sub(previous.CompletedAt) > externalStateTTL {
			return Execution{}, skip("the last pass of the job is older than 24 hours and used content outside the commit")
		}
		return previous, nil
	}
	return Execution{}, skip("no earlier pass of the job in the same runner context")
}

// sharedInputs lists files that can change a result without being in a graph.
// The analyzer adds the module files, .dockerignore and .github itself.
func sharedInputs(base, head tree, plan workflowparser.JobPlan) []string {
	shared := slices.Concat(plan.InputFiles, plan.Outputs)
	if plan.Docker != nil {
		shared = append(shared, plan.Docker.Dockerfile, plan.Docker.Dockerfile+".dockerignore")
	}
	for _, files := range []tree{base, head} {
		for name := range files {
			// Attributes decide how git writes every other file.
			if base := path.Base(name); base == ".gitattributes" || base == ".gitmodules" {
				shared = append(shared, name)
			}
		}
	}
	slices.Sort(shared)
	return slices.Compact(shared)
}

func readablePath(name string) bool {
	return fs.ValidPath(name) && name != "." && utf8.ValidString(name) &&
		strings.TrimSpace(name) == name && !strings.Contains(name, "\\")
}

func (p *producer) golang(ctx context.Context, evidence *dependency, commands []workflowparser.GoCommand, base, head tree) error {
	before, err := p.packages.snapshot(ctx, base, commands)
	if err != nil {
		return skip("the Go package graph is incomplete: %w", err)
	}
	after, err := p.packages.snapshot(ctx, head, commands)
	if err != nil {
		return skip("the Go package graph is incomplete: %w", err)
	}
	var names []string
	for _, command := range commands {
		names = append(names, "go "+command.Verb+" "+strings.Join(command.Patterns, " "))
	}
	evidence.Kind, evidence.Target, evidence.ModuleRoot = "go", strings.Join(names, "; "), goModuleRoot
	evidence.BaseGraph, evidence.HeadGraph = before.graph, after.graph
	for _, command := range commands {
		evidence.SharedInputs = append(evidence.SharedInputs, defaultOutputs(command, before.module)...)
	}
	if before.confined && after.confined {
		return nil
	}
	// These tests can open any repository file, so the whole repository is
	// their input. That still proves that a change to the packages reached
	// them. It never proves that they were unaffected.
	affected := false
	for _, graph := range []string{before.graph, after.graph} {
		parsed, err := godeps.ParseTarget(goModuleRoot, evidence.Target, strings.NewReader(graph))
		if err != nil {
			return skip("the Go package graph cannot be read back")
		}
		affected = affected || parsed.Affected(evidence.ChangedPaths)[evidence.Target]
	}
	if !affected {
		return skip("the tests can read files outside the Go package graph")
	}
	for _, files := range []tree{base, head} {
		for name := range files {
			top, _, _ := strings.Cut(name, "/")
			evidence.SharedInputs = append(evidence.SharedInputs, top)
		}
	}
	slices.Sort(evidence.SharedInputs)
	evidence.SharedInputs = slices.Compact(evidence.SharedInputs)
	return nil
}

// defaultOutputs names the program that "go build" leaves in the repository
// root. The command fails when a directory or another file has that name.
func defaultOutputs(command workflowparser.GoCommand, module string) []string {
	if command.Verb != "build" || command.Output || len(command.Patterns) != 1 || strings.HasSuffix(command.Patterns[0], "...") {
		return nil
	}
	name := path.Join(module, command.Patterns[0])
	if majorVersion.MatchString(path.Base(name)) {
		name = path.Dir(name)
	}
	return []string{path.Base(name), path.Base(name) + ".exe"}
}

func (p *producer) docker(ctx context.Context, evidence *dependency, build workflowparser.DockerBuild, base, head tree) error {
	var texts [2]string
	target := build.Target
	for i, files := range []tree{base, head} {
		source, err := p.git.file(ctx, files, build.Dockerfile)
		if err != nil {
			return skip("the Dockerfile cannot be read at both commits")
		}
		graph, err := dockergraph.ParseRestricted(string(source))
		if err != nil {
			return skip("the Dockerfile has instructions that are not modelled")
		}
		if target == "" {
			target = graph.LastStage()
		}
		if err := p.dockerInputs(graph, target, build.Dockerfile, files); err != nil {
			return err
		}
		texts[i] = string(source)
	}
	evidence.Kind, evidence.Target = "docker", target
	evidence.BaseGraph, evidence.HeadGraph = texts[0], texts[1]
	return nil
}

func (p *producer) dockerInputs(graph dockergraph.Graph, target, dockerfile string, files tree) error {
	if !graph.HasStage(target) {
		return skip("the Dockerfile has no stage with the target's name")
	}
	for _, image := range graph.ExternalImages() {
		if images.ValidatePinned(image) != nil {
			return skip("a base image is not pinned by digest")
		}
		if _, digest, _ := strings.Cut(image, "@"); !p.baseImages[digest] {
			return skip("a base image is not listed with -base-image as free of ONBUILD instructions")
		}
	}
	for _, name := range []string{".dockerignore", dockerfile + ".dockerignore"} {
		if entry, ok := files[name]; ok && !entry.regular() {
			return skip("an ignore file is not a regular file")
		}
	}
	for _, source := range graph.ContextSources() {
		if source == ".git" || strings.HasPrefix(source, ".git/") {
			return skip("the image copies git data")
		}
		for name := source; name != "."; name = path.Dir(name) {
			if files[name].symlink() {
				return skip("the image copies through a symbolic link")
			}
		}
	}
	return nil
}
