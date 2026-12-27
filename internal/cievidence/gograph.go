package cievidence

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/eutelic/runnerhub/internal/ciaudit/workflowparser"
)

// goModuleRoot is the made-up absolute module directory in Go snapshots.
const goModuleRoot = "/src"

// escapingNames are T.Chdir and the ways to reach it through reflection. White
// space or a comment can stand between the dot and the name.
var escapingNames = regexp.MustCompile(`\b(Chdir|Method|Methods|MethodByName)\b`)

var modulePath = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._~/-]*$`)

// goPackageRecord uses the field names of "go list -json", which the analyzer
// reads. It holds a superset of the inputs that the go command would report.
type goPackageRecord struct {
	Dir     string
	GoFiles []string `json:",omitempty"`
	// EmbedFiles also holds profiles and fuzz seeds, which "go list" omits.
	EmbedFiles []string `json:",omitempty"`
}

type goFile struct {
	name    string // of the package
	imports []string
	embeds  bool
	fuzzes  bool
	escapes bool
}

// goSnapshot is the package graph of one commit.
type goSnapshot struct {
	graph string
	// confined reports that no test that runs can open a file, start a program
	// or use the network, so the graph holds everything the tests can read.
	confined bool
	module   string
}

// goPackages finds the packages behind Go commands from the source text alone.
//
// The go command is not used. "go list" does not run repository code, but it
// needs the module cache, so it would download what go.mod names, and go.mod
// can also select another toolchain. Reading import clauses needs neither.
// Build constraints are ignored: files for every platform count as inputs. That
// can only make a target look affected when it is not, never the reverse.
type goPackages struct {
	git    *gitRepository
	parsed map[string]goFile // by object ID
}

type goScan struct {
	files    tree
	dirs     map[string][]string // directory to its files
	module   string
	records  map[string]*goPackageRecord
	confined bool
	// rootEmbeds reports that a package in the repository root embeds files.
	rootEmbeds bool
}

type goPackageRef struct {
	dir   string
	tests bool
}

func (p *goPackages) snapshot(ctx context.Context, files tree, commands []workflowparser.GoCommand) (goSnapshot, error) {
	module, err := p.module(ctx, files)
	if err != nil {
		return goSnapshot{}, err
	}
	scan := &goScan{files: files, dirs: map[string][]string{}, module: module, records: map[string]*goPackageRecord{}, confined: true}
	for name := range files {
		dir := path.Dir(name)
		scan.dirs[dir] = append(scan.dirs[dir], path.Base(name))
	}
	runsTests := false
	queue := []goPackageRef{}
	for _, command := range commands {
		runsTests = runsTests || command.Verb == "test"
		for _, pattern := range command.Patterns {
			dirs, err := scan.match(pattern)
			if err != nil {
				return goSnapshot{}, err
			}
			for _, dir := range dirs {
				queue = append(queue, goPackageRef{dir: dir, tests: command.Verb != "build"})
			}
		}
	}
	visited := map[goPackageRef]bool{}
	for len(queue) > 0 {
		if queue, err = p.visit(ctx, scan, queue, visited); err != nil {
			return goSnapshot{}, err
		}
	}
	if scan.rootEmbeds && slices.ContainsFunc(commands[:len(commands)-1], func(c workflowparser.GoCommand) bool { return c.Verb == "build" }) {
		return goSnapshot{}, errors.New("a program built in the repository root could be embedded by a later command")
	}
	var graph bytes.Buffer
	encoder := json.NewEncoder(&graph)
	for _, dir := range slices.Sorted(maps.Keys(scan.records)) {
		record := scan.records[dir]
		slices.Sort(record.GoFiles)
		record.GoFiles = slices.Compact(record.GoFiles)
		slices.Sort(record.EmbedFiles)
		record.EmbedFiles = slices.Compact(record.EmbedFiles)
		if err := encoder.Encode(record); err != nil {
			return goSnapshot{}, err
		}
	}
	return goSnapshot{graph: graph.String(), confined: !runsTests || scan.confined, module: module}, nil
}

// visit reads one level of the import graph and returns the next one.
func (p *goPackages) visit(ctx context.Context, scan *goScan, level []goPackageRef, visited map[goPackageRef]bool) ([]goPackageRef, error) {
	names := map[goPackageRef][]string{}
	var unread []treeEntry
	for _, ref := range level {
		if visited[ref] {
			continue
		}
		visited[ref] = true
		sources, err := scan.sources(ref)
		if err != nil {
			return nil, err
		}
		names[ref] = sources
		headers, err := scan.unusedTests(ref)
		if err != nil {
			return nil, err
		}
		for _, name := range slices.Concat(sources, headers) {
			if entry := scan.files[name]; p.parsed[entry.oid].imports == nil {
				unread = append(unread, entry)
			}
		}
	}
	if err := p.parse(ctx, unread); err != nil {
		return nil, err
	}
	var next []goPackageRef
	for ref, sources := range names {
		if err := p.checkTestNames(scan, ref, sources); err != nil {
			return nil, err
		}
		record := scan.records[ref.dir]
		if record == nil {
			record = &goPackageRecord{Dir: path.Join(goModuleRoot, ref.dir)}
			scan.records[ref.dir] = record
			if err := scan.addProfile(record, ref.dir); err != nil {
				return nil, err
			}
		}
		embeds, fuzzes := false, false
		for _, name := range sources {
			record.GoFiles = append(record.GoFiles, path.Base(name))
			file := p.parsed[scan.files[name].oid]
			embeds, fuzzes = embeds || file.embeds, fuzzes || file.fuzzes
			scan.confined = scan.confined && !file.escapes
			dirs, err := scan.resolve(file.imports)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", name, err)
			}
			for _, dir := range dirs {
				next = append(next, goPackageRef{dir: dir})
			}
		}
		if embeds {
			// An embed pattern cannot leave the directory of its package.
			if err := scan.addBelow(record, ref.dir, ""); err != nil {
				return nil, err
			}
			scan.rootEmbeds = scan.rootEmbeds || ref.dir == "."
		}
		if fuzzes && ref.tests {
			if err := scan.addBelow(record, ref.dir, "testdata/fuzz"); err != nil {
				return nil, err
			}
		}
	}
	return next, nil
}

func (p *goPackages) parse(ctx context.Context, entries []treeEntry) error {
	if len(entries) == 0 {
		return nil
	}
	contents, err := p.git.blobs(ctx, entries)
	if err != nil {
		return err
	}
	for oid, source := range contents {
		syntax, err := parser.ParseFile(token.NewFileSet(), "", source, parser.ImportsOnly)
		if err != nil {
			return errors.New("a Go file cannot be parsed")
		}
		// An empty, non-nil list marks the file as read.
		file := goFile{
			name:    syntax.Name.Name,
			imports: []string{},
			embeds:  bytes.Contains(source, []byte("//go:embed")),
			// "go test" runs the seeds in testdata/fuzz of every fuzz test, and
			// their names must start with Fuzz.
			fuzzes: bytes.Contains(source, []byte("Fuzz")),
			// T.Chdir shows which directories exist. Reflection can call it.
			escapes: escapingNames.Match(source),
		}
		for _, spec := range syntax.Imports {
			name, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return errors.New("a Go file cannot be parsed")
			}
			file.imports = append(file.imports, name)
		}
		p.parsed[oid] = file
	}
	return nil
}

// module checks that the root module is the only source of local packages and
// returns its path.
func (p *goPackages) module(ctx context.Context, files tree) (string, error) {
	for name := range files {
		// Any vendor directory turns vendoring on, even one without modules.txt.
		if name == "go.work" || name == "vendor" || strings.HasPrefix(name, "vendor/") {
			return "", errors.New("workspaces and vendored modules are not modelled")
		}
	}
	source, err := p.git.file(ctx, files, "go.mod")
	if err != nil {
		return "", err
	}
	module, required, err := parseGoMod(string(source))
	if err != nil {
		return "", err
	}
	// A required module could import this module back and so reach packages
	// that no local import names. Only modules that know this one can do that.
	owner := strings.Join(strings.SplitN(module, "/", 3)[:min(2, strings.Count(module, "/")+1)], "/")
	for _, name := range required {
		if strings.Contains(module, "/") && (name == owner || strings.HasPrefix(name, owner+"/")) {
			return "", fmt.Errorf("go.mod requires %s, which could import this module back", name)
		}
	}
	// "go mod tidy" records this module's own go.mod when a dependency requires it.
	if _, ok := files["go.sum"]; ok {
		sums, err := p.git.file(ctx, files, "go.sum")
		if err != nil {
			return "", err
		}
		for line := range strings.Lines(string(sums)) {
			if strings.HasPrefix(line, module+" ") {
				return "", errors.New("a dependency requires this module back")
			}
		}
	}
	return module, nil
}

// parseGoMod reads the module path and the required module paths. It accepts
// only the plain layout that the go command writes.
func parseGoMod(source string) (module string, required []string, err error) {
	block := ""
	for line := range strings.Lines(source) {
		line, _, _ = strings.Cut(line, "//")
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if strings.ContainsAny(line, "\"`") || strings.Contains(line, "/*") {
			return "", nil, errors.New("go.mod has a quoted value")
		}
		if fields[0] == ")" {
			block = ""
			continue
		}
		directive := block
		if directive == "" {
			directive, fields = fields[0], fields[1:]
			if len(fields) == 1 && fields[0] == "(" {
				block = directive
				continue
			}
		}
		if len(fields) == 0 {
			return "", nil, errors.New("go.mod has an incomplete line")
		}
		switch directive {
		case "module":
			module = fields[0]
		case "require":
			required = append(required, fields[0])
		case "replace":
			arrow := slices.Index(fields, "=>")
			if arrow < 0 || arrow+1 >= len(fields) || strings.HasPrefix(fields[arrow+1], ".") || strings.HasPrefix(fields[arrow+1], "/") {
				return "", nil, errors.New("go.mod replaces a module with a local directory")
			}
			required = append(required, fields[arrow+1])
		}
	}
	if !modulePath.MatchString(module) {
		return "", nil, errors.New("go.mod has no plain module path")
	}
	return module, required, nil
}

// match returns the package directories named by one command-line pattern.
func (s *goScan) match(pattern string) ([]string, error) {
	if pattern != "." && !strings.HasPrefix(pattern, "./") {
		return nil, fmt.Errorf("package pattern %q is not a path in the repository", pattern)
	}
	root, recursive := strings.CutSuffix(pattern, "/...")
	root = path.Clean(root)
	if strings.Contains(root, "...") || strings.HasSuffix(root, ".go") {
		return nil, fmt.Errorf("package pattern %q is not modelled", pattern)
	}
	if !recursive {
		if !s.hasGo(root) || s.nested(root) {
			return nil, fmt.Errorf("package pattern %q has no package", pattern)
		}
		return []string{root}, nil
	}
	var dirs []string
	for dir := range s.dirs {
		if (root == "." || dir == root || strings.HasPrefix(dir, root+"/")) && s.hasGo(dir) && !s.nested(dir) && !ignoredBelow(root, dir) {
			dirs = append(dirs, dir)
		}
	}
	if len(dirs) == 0 {
		return nil, fmt.Errorf("package pattern %q has no package", pattern)
	}
	return dirs, nil
}

// ignoredBelow applies the directory names that "..." never matches.
func ignoredBelow(root, dir string) bool {
	if dir == root {
		return false
	}
	below := dir
	if root != "." {
		below = strings.TrimPrefix(dir, root+"/")
	}
	for element := range strings.SplitSeq(below, "/") {
		if element == "testdata" || strings.HasPrefix(element, "_") || strings.HasPrefix(element, ".") {
			return true
		}
	}
	return false
}

func (s *goScan) hasGo(dir string) bool {
	return slices.ContainsFunc(s.dirs[dir], func(name string) bool { return goSource(name) })
}

func goSource(name string) bool {
	return strings.HasSuffix(name, ".go") && !strings.HasPrefix(name, "_") && !strings.HasPrefix(name, ".")
}

// nested reports whether the directory belongs to another module.
func (s *goScan) nested(dir string) bool {
	for ; dir != "."; dir = path.Dir(dir) {
		if _, ok := s.files[dir+"/go.mod"]; ok {
			return true
		}
	}
	return false
}

// nativeExtensions are compiled or included by the go command. Their own
// includes are not read here.
var nativeExtensions = []string{".c", ".cc", ".cpp", ".cxx", ".m", ".h", ".hh", ".hpp", ".hxx",
	".f", ".F", ".for", ".f90", ".s", ".S", ".sx", ".swig", ".swigcxx", ".syso"}

func (s *goScan) sources(ref goPackageRef) ([]string, error) {
	var out []string
	for _, base := range s.dirs[ref.dir] {
		if slices.Contains(nativeExtensions, path.Ext(base)) {
			return nil, fmt.Errorf("package %s has C or assembly files", ref.dir)
		}
		if !goSource(base) || (!ref.tests && strings.HasSuffix(base, "_test.go")) {
			continue
		}
		name := path.Join(ref.dir, base)
		if !s.files[name].regular() {
			return nil, fmt.Errorf("%s is not a regular file", name)
		}
		out = append(out, name)
	}
	return out, nil
}

// unusedTests lists the test files of a package that is built but not tested.
func (s *goScan) unusedTests(ref goPackageRef) ([]string, error) {
	if ref.tests {
		return nil, nil
	}
	var out []string
	for _, base := range s.dirs[ref.dir] {
		if !goSource(base) || !strings.HasSuffix(base, "_test.go") {
			continue
		}
		name := path.Join(ref.dir, base)
		if !s.files[name].regular() {
			return nil, fmt.Errorf("%s is not a regular file", name)
		}
		out = append(out, name)
	}
	return out, nil
}

// checkTestNames makes sure that test files cannot matter to "go build". It
// ignores their code, but reads the package clause and the imports and fails
// when they do not parse or name another package.
func (p *goPackages) checkTestNames(scan *goScan, ref goPackageRef, sources []string) error {
	tests, err := scan.unusedTests(ref)
	if err != nil {
		return err
	}
	if len(sources) == 0 {
		// A directory with tests only: they must agree with each other.
		sources = tests
	}
	packageName := func(file string) string { return strings.TrimSuffix(p.parsed[scan.files[file].oid].name, "_test") }
	names := map[string]bool{}
	for _, source := range sources {
		names[packageName(source)] = true
	}
	for _, test := range tests {
		if !names[packageName(test)] {
			return fmt.Errorf("%s names another package", test)
		}
	}
	return nil
}

// addProfile records the profile that "go build" applies to a main package.
func (s *goScan) addProfile(record *goPackageRecord, dir string) error {
	const profile = "default.pgo"
	entry, ok := s.files[path.Join(dir, profile)]
	if !ok {
		return nil
	}
	if !entry.regular() {
		return fmt.Errorf("the profile of package %s is not a regular file", dir)
	}
	record.EmbedFiles = append(record.EmbedFiles, profile)
	return nil
}

// addBelow records every file under a directory of a package. An empty sub
// means the whole package directory.
func (s *goScan) addBelow(record *goPackageRecord, dir, sub string) error {
	for name, entry := range s.files {
		if dir != "." {
			var ok bool
			if name, ok = strings.CutPrefix(name, dir+"/"); !ok {
				continue
			}
		}
		inside := sub == "" || name == sub || strings.HasPrefix(name, sub+"/")
		if entry.symlink() && (inside || strings.HasPrefix(sub, name+"/")) {
			return fmt.Errorf("package %s reads files in a directory with a symbolic link", dir)
		}
		if inside {
			record.EmbedFiles = append(record.EmbedFiles, name)
		}
	}
	return nil
}

func (s *goScan) resolve(imports []string) ([]string, error) {
	var dirs []string
	for _, name := range imports {
		if name == "C" {
			return nil, errors.New("cgo is not modelled")
		}
		if strings.HasPrefix(name, ".") {
			return nil, errors.New("relative imports are not modelled")
		}
		dir, local := strings.CutPrefix(name, s.module+"/")
		if name == s.module {
			dir, local = ".", true
		}
		if !local {
			s.confined = s.confined && confinedImports[name]
			continue
		}
		if !s.hasGo(dir) || s.nested(dir) {
			return nil, fmt.Errorf("import %s is not a package of this module", name)
		}
		dirs = append(dirs, dir)
	}
	return dirs, nil
}

// confinedImports are standard library packages that give a test no way to
// open a file by name, start a program, use the network or read the
// environment. Anything else, including every external module, can.
var confinedImports = func() map[string]bool {
	out := map[string]bool{}
	for _, name := range strings.Fields(`
		bufio bytes cmp container/heap container/list container/ring context
		crypto/hmac crypto/md5 crypto/sha1 crypto/sha256 crypto/sha512 crypto/subtle
		embed encoding/base32 encoding/base64 encoding/binary encoding/csv encoding/hex
		encoding/json encoding/xml errors fmt hash hash/adler32 hash/crc32 hash/crc64
		hash/fnv hash/maphash html io iter maps math math/big math/bits math/cmplx
		math/rand math/rand/v2 net/netip net/url path reflect regexp regexp/syntax
		slices sort strconv strings sync sync/atomic testing testing/iotest
		testing/quick unicode unicode/utf16 unicode/utf8 unique`) {
		out[name] = true
	}
	return out
}()
