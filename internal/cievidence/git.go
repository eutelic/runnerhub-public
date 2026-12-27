package cievidence

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxBlobBytes  = 4 << 20
	maxBatchBytes = 256 << 20
	// A few small tree objects can name each other so often that they expand to
	// millions of paths, or to none at all after endless work. The limits on
	// size and on time cover both.
	maxTreeBytes    = 32 << 20
	maxTreeEntries  = 200_000
	treeListTimeout = time.Minute
)

var errOutputTooLarge = errors.New("git returned more output than allowed")

// outputLimit bounds the output of one git command. Zero records means that
// only bytes count.
type outputLimit struct{ bytes, records int }

// limitedBuffer fails the first write above the limit, which closes the pipe.
type limitedBuffer struct {
	buffer   bytes.Buffer
	limit    outputLimit
	records  int
	exceeded context.CancelFunc
	full     bool
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if b.limit.records > 0 {
		b.records += bytes.Count(data, []byte{0})
	}
	if b.buffer.Len()+len(data) > b.limit.bytes || b.records > b.limit.records && b.limit.records > 0 {
		b.full = true
		b.exceeded()
		return 0, errOutputTooLarge
	}
	return b.buffer.Write(data)
}

var objectID = regexp.MustCompile("^[0-9a-f]{40}$")

// treeEntry is one tracked path of a commit.
type treeEntry struct {
	mode string
	oid  string
	size int64
}

func (e treeEntry) regular() bool { return e.mode == "100644" || e.mode == "100755" }
func (e treeEntry) symlink() bool { return e.mode == "120000" }

type tree map[string]treeEntry

// gitRepository reads commit objects. It never reads the working tree or the
// index, so local changes in a checkout cannot reach a receipt.
type gitRepository struct {
	dir string
	git string
	// tree and timeout bound the listing of one commit.
	tree    outputLimit
	timeout time.Duration
}

func openGit(dir string) (*gitRepository, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	git, err := exec.LookPath("git")
	if err != nil {
		return nil, fmt.Errorf("the evidence producer needs git: %w", err)
	}
	return &gitRepository{dir: dir, git: git, tree: outputLimit{maxTreeBytes, maxTreeEntries}, timeout: treeListTimeout}, nil
}

// run executes one git plumbing command. The commands used here do not run
// hooks, filters, text conversions or aliases. The environment also stops git
// from reading other configuration, replacing objects or fetching missing ones.
// Git is stopped as soon as its output passes the limit.
func (g *gitRepository) run(ctx context.Context, stdin []byte, limit outputLimit, args ...string) ([]byte, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	args = append([]string{"-C", g.dir, "-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "protocol.allow=never"}, args...)
	// #nosec G204 -- fixed plumbing commands; object IDs are checked first.
	cmd := exec.CommandContext(ctx, g.git, args...)
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + os.DevNull, "LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_ATTR_NOSYSTEM=1",
		"GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0",
	}
	cmd.Stdin = bytes.NewReader(stdin)
	var stderr bytes.Buffer
	stdout := limitedBuffer{limit: limit, exceeded: stop}
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if stdout.full {
		return nil, errOutputTooLarge
	}
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", args[8], err, strings.TrimSpace(stderr.String()))
	}
	return stdout.buffer.Bytes(), nil
}

var errCommitMissing = errors.New("the commit is not in the local repository")

// treeID returns the root tree of a commit.
func (g *gitRepository) treeID(ctx context.Context, commit string) (string, error) {
	if !objectID.MatchString(commit) {
		return "", fmt.Errorf("invalid commit ID %q", commit)
	}
	out, err := g.run(ctx, []byte(commit+"^{tree}\n"), outputLimit{bytes: 4 << 10}, "cat-file", "--batch-check")
	if err != nil {
		return "", err
	}
	fields := strings.Fields(string(out))
	if len(fields) != 3 || fields[1] != "tree" {
		return "", errCommitMissing
	}
	return fields[0], nil
}

func (g *gitRepository) readTree(ctx context.Context, id string) (tree, error) {
	ctx, stop := context.WithTimeout(ctx, g.timeout)
	defer stop()
	out, err := g.run(ctx, nil, g.tree, "ls-tree", "-r", "-l", "-z", "--full-tree", id)
	if err != nil {
		return nil, err
	}
	entries := tree{}
	for record := range strings.SplitSeq(string(out), "\x00") {
		if record == "" {
			continue
		}
		meta, name, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 4 {
			return nil, errors.New("unexpected git ls-tree output")
		}
		// Submodules have no size.
		size, _ := strconv.ParseInt(fields[3], 10, 64)
		entries[name] = treeEntry{mode: fields[0], oid: fields[2], size: size}
	}
	return entries, nil
}

// blobs reads several files at once and returns their contents by object ID.
func (g *gitRepository) blobs(ctx context.Context, entries []treeEntry) (map[string][]byte, error) {
	var request bytes.Buffer
	seen := map[string]bool{}
	var total int64
	for _, entry := range entries {
		if !entry.regular() || entry.size > maxBlobBytes {
			return nil, errors.New("a required file is not regular or is too large")
		}
		if !seen[entry.oid] {
			seen[entry.oid] = true
			total += entry.size
			request.WriteString(entry.oid + "\n")
		}
	}
	if total > maxBatchBytes {
		return nil, errors.New("the required files are too large")
	}
	out, err := g.run(ctx, request.Bytes(), outputLimit{bytes: int(total) + 128*len(seen) + 1}, "cat-file", "--batch")
	if err != nil {
		return nil, err
	}
	result := make(map[string][]byte, len(seen))
	for len(out) > 0 {
		header, rest, ok := bytes.Cut(out, []byte("\n"))
		fields := strings.Fields(string(header))
		if !ok || len(fields) != 3 || fields[1] != "blob" {
			return nil, errors.New("a required file is not in the local repository")
		}
		size, err := strconv.Atoi(fields[2])
		if err != nil || size < 0 || size+1 > len(rest) {
			return nil, errors.New("unexpected git cat-file output")
		}
		result[fields[0]] = rest[:size]
		out = rest[size+1:]
	}
	if len(result) != len(seen) {
		return nil, errors.New("a required file is not in the local repository")
	}
	return result, nil
}

func (g *gitRepository) file(ctx context.Context, files tree, name string) ([]byte, error) {
	entry, ok := files[name]
	if !ok {
		return nil, fmt.Errorf("%s is missing", name)
	}
	contents, err := g.blobs(ctx, []treeEntry{entry})
	return contents[entry.oid], err
}

// changedPaths lists every path that differs in content, mode or existence. A
// rename therefore gives both of its paths.
func changedPaths(base, head tree) []string {
	changed := []string{}
	for name, entry := range head {
		if previous, ok := base[name]; !ok || previous != entry {
			changed = append(changed, name)
		}
	}
	for name := range base {
		if _, ok := head[name]; !ok {
			changed = append(changed, name)
		}
	}
	slices.Sort(changed)
	return changed
}
