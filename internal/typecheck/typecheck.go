// Package typecheck settles, without running the go command per mutant, which mutants do not
// compile.
//
// A mutant that does not compile proves nothing about the tests, and finding that out through a
// trial costs a whole go command — loading the module, compiling, failing — for an answer the
// type checker gives in milliseconds. About one mutant in ten is like that, and each is a trial
// that only spends compiler time and build-cache disk.
//
// The answer is one-sided by construction, because the expensive mistake is the other way round:
// a mutant wrongly called invalid is dropped from the score and from the findings, which hides a
// survivor. So a mutant is rejected only when its package type-checks cleanly here unmutated and
// does not with the defect in place. Anything this package cannot answer with certainty — a package
// that does not check cleanly as it stands, cgo, a language version newer than the type checker
// this binary was built with, a dependency whose export data will not read — is left to a trial,
// exactly as if this package did not exist.
//
// Only the non-test files of a package are checked. A defect that breaks only the package's tests
// is left for the go command to find.
//
// Only the standard library is imported, and the type checker it uses is the one this binary was
// built with: the dependencies' compiled export data comes from the go command, which is the same
// program that will build the trials.
package typecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gurre/mutest/internal/mutant"
)

// Module answers for the packages of one module.
//
// Its zero value rejects nothing, which is the safe answer.
type Module struct {
	// Dir is the module root the go command is run in. It is only read.
	Dir string
	// Environment is appended to the go command's own, so the export data it compiles lands in
	// the same build cache, under the same flags, as the trials.
	Environment []string
	// Workers is how many packages are checked at once. Below one means one.
	Workers int
	// Notes, when not nil, is told once per package that could not be checked and why, because a
	// package this quietly stopped answering for costs a sweep time and would otherwise say nothing.
	Notes io.Writer
}

// Check answers, for each mutant, whether its package compiles with it applied. The result has one
// answer per mutant, in order, and an answer this package could not give with certainty is
// Unchecked rather than either of the others.
//
// Example:
//
//	answers := typecheck.Module{Dir: root}.Check(ctx, mutants)
//	if rejected, ok := answers[0].(typecheck.Rejected); ok { ... rejected.Reason ... }
func (m Module) Check(ctx context.Context, mutants []mutant.Mutant) []Answer {
	reasons := make([]Answer, len(mutants))
	for index := range reasons {
		reasons[index] = Unchecked{}
	}
	if m.Dir == "" || len(mutants) == 0 {
		return reasons
	}

	byPackage := map[string][]int{}
	var order []string
	for index, candidate := range mutants {
		name := candidate.Site.Package
		if _, seen := byPackage[name]; !seen {
			order = append(order, name)
		}
		byPackage[name] = append(byPackage[name], index)
	}

	listed, err := m.list(ctx, order)
	if err != nil {
		m.note("could not ask the go command for export data, so every mutant goes to a trial: %v", err)

		return reasons
	}

	exports := exportsOf(listed)

	queue := make(chan string)
	var group sync.WaitGroup
	var notes sync.Mutex

	for range max(m.Workers, 1) {
		group.Add(1)

		go func() {
			defer group.Done()

			// One importer per worker: an importer caches what it has read and is not safe to share.
			fileSet, imports := importerFor(exports)

			for name := range queue {
				target, ok := listed.targets[name]
				if !ok {
					notes.Lock()
					m.note("%s is not type-checked in-process, so its mutants all go to a trial: the go command did not list it", name)
					notes.Unlock()

					continue
				}

				checker, refusal := newPackageCheck(fileSet, imports, target)
				if refusal != "" {
					notes.Lock()
					m.note("%s is not type-checked in-process, so its mutants all go to a trial: %s", name, refusal)
					notes.Unlock()

					continue
				}

				for _, index := range byPackage[name] {
					if ctx.Err() != nil {
						return
					}
					reasons[index] = checker.reject(mutants[index])
				}
			}
		}()
	}

	for _, name := range order {
		select {
		case queue <- name:
		case <-ctx.Done():
		}
	}
	close(queue)
	group.Wait()

	return reasons
}

func (m Module) note(format string, arguments ...any) {
	if m.Notes != nil {
		fmt.Fprintf(m.Notes, "  "+format+"\n", arguments...)
	}
}

// listedPackage is the part of `go list -json` read here.
type listedPackage struct {
	ImportPath string
	Dir        string
	Export     string
	GoFiles    []string
	CgoFiles   []string
	Imports    []string
	ImportMap  map[string]string
	Error      *struct{ Err string }
	Module     *struct{ Path, GoVersion string }
}

// listing is every package the targets need, and the targets themselves by directory.
type listing struct {
	all     []listedPackage
	targets map[string]listedPackage
}

// list asks the go command for the targets, and for export data compiled for everything they
// import. Every target is named in one invocation, for the same reason trials share one.
//
// It is two invocations rather than one `-export -deps` over the targets, because that would
// compile every target package as well, and nothing reads a target's own export data: no trial
// ever builds a target unmutated and uninstrumented, so that compile would be paid for nothing on
// every package of the sweep. A target another target imports is still compiled, as its importer
// needs it.
func (m Module) list(ctx context.Context, packages []string) (listing, error) {
	arguments := []string{"list", "-e", "-json=ImportPath,Dir,GoFiles,CgoFiles,Imports,ImportMap,Error,Module"}
	for _, name := range packages {
		arguments = append(arguments, "./"+filepath.ToSlash(name))
	}

	targets, err := m.goList(ctx, arguments)
	if err != nil {
		return listing{}, err
	}

	found := listing{targets: map[string]listedPackage{}}
	imported := map[string]bool{}
	for _, next := range targets {
		found.all = append(found.all, next)
		for _, path := range next.Imports {
			if path != "C" && path != "unsafe" {
				imported[path] = true
			}
		}

		// Keyed by the import path relative to the module path rather than by directory: the go
		// command reports directories with symbolic links resolved, and a module under one — every
		// temporary directory on macOS — would otherwise match nothing.
		if next.Module == nil {
			continue
		}
		switch {
		case next.ImportPath == next.Module.Path:
			found.targets["."] = next
		case strings.HasPrefix(next.ImportPath, next.Module.Path+"/"):
			found.targets[strings.TrimPrefix(next.ImportPath, next.Module.Path+"/")] = next
		}
	}
	if len(imported) == 0 {
		return found, nil
	}

	arguments = []string{"list", "-e", "-export", "-deps", "-json=ImportPath,Export,ImportMap"}
	arguments = append(arguments, sortedKeys(imported)...)
	dependencies, err := m.goList(ctx, arguments)
	if err != nil {
		return listing{}, err
	}
	found.all = append(found.all, dependencies...)

	return found, nil
}

// goList runs one `go list -json` and decodes what it printed.
func (m Module) goList(ctx context.Context, arguments []string) ([]listedPackage, error) {
	// The go command is what this package exists to consult; the package names come from the
	// enumerator's own walk of the module, and the import paths from the go command itself.
	command := exec.CommandContext(ctx, "go", arguments...) //nolint:gosec
	command.Dir = m.Dir
	command.Env = append(os.Environ(), m.Environment...)

	var out, problems bytes.Buffer
	command.Stdout = &out
	command.Stderr = &problems

	if err := command.Run(); err != nil {
		return nil, fmt.Errorf("%w: %s", err, firstLine(problems.String()))
	}

	var listed []listedPackage
	decoder := json.NewDecoder(&out)
	for {
		var next listedPackage
		if err := decoder.Decode(&next); err != nil {
			if errors.Is(err, io.EOF) {
				return listed, nil
			}

			return nil, fmt.Errorf("reading the go command's listing: %w", err)
		}
		listed = append(listed, next)
	}
}

// sortedKeys renders a set as a sorted slice, so the go command is asked the same way every time.
func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	slices.Sort(keys)

	return keys
}

// exportsOf maps every import path a target's source may name to the export data compiled for it.
func exportsOf(listed listing) map[string]string {
	exports := map[string]string{}
	for _, next := range listed.all {
		if next.Export != "" {
			exports[next.ImportPath] = next.Export
		}
	}
	// A vendored import is written one way in the source and listed another; the import map is
	// what joins them.
	for _, next := range listed.all {
		for written, resolved := range next.ImportMap {
			if export, ok := exports[resolved]; ok {
				if _, taken := exports[written]; !taken {
					exports[written] = export
				}
			}
		}
	}

	return exports
}

// packageCheck is one package parsed once and known to check cleanly as it stands.
type packageCheck struct {
	fileSet *token.FileSet
	imports types.Importer
	path    string
	version string
	dir     string
	// files is the package's parsed source, in the order the go command listed it, and sources
	// the bytes each was parsed from, keyed by absolute path.
	files   []*ast.File
	names   []string
	sources map[string][]byte
}

// newPackageCheck parses a package and checks it unmutated. A refusal says why it cannot be
// answered for, and is the end of it: nothing in that package is rejected.
func newPackageCheck(fileSet *token.FileSet, imports types.Importer, target listedPackage) (*packageCheck, string) {
	switch {
	case target.Error != nil:
		return nil, "the go command could not load it: " + firstLine(target.Error.Err)
	case len(target.CgoFiles) > 0:
		return nil, "it uses cgo"
	case len(target.GoFiles) == 0:
		return nil, "it has no Go files in this build"
	}

	check := &packageCheck{
		fileSet: fileSet,
		imports: imports,
		path:    target.ImportPath,
		dir:     target.Dir,
		sources: map[string][]byte{},
	}
	if target.Module != nil && target.Module.GoVersion != "" {
		check.version = "go" + target.Module.GoVersion
	}

	for _, name := range target.GoFiles {
		full := filepath.Join(target.Dir, name)
		source, err := os.ReadFile(full) //nolint:gosec // a file the go command listed in the module
		if err != nil {
			return nil, err.Error()
		}
		file, err := parser.ParseFile(fileSet, full, source, parser.ParseComments|parser.SkipObjectResolution)
		if err != nil {
			return nil, "it does not parse: " + firstLine(err.Error())
		}
		check.files = append(check.files, file)
		check.names = append(check.names, full)
		check.sources[full] = source
	}

	if problem := check.typeCheck(check.files); problem != "" {
		return nil, "it does not type-check as it stands: " + problem
	}

	return check, ""
}

// reject checks the package with one mutant applied.
func (c *packageCheck) reject(candidate mutant.Mutant) Answer {
	// A mutant's file is always in its package's directory, which is where the go command read it.
	full := filepath.Join(c.dir, filepath.Base(filepath.FromSlash(candidate.Site.File)))
	original, ok := c.sources[full]
	if !ok {
		// A file the go command did not list for this build; the enumerator should not have
		// produced it, and a trial is the safe answer.
		return Unchecked{}
	}

	mutated, err := candidate.Apply(original)
	if err != nil {
		return Unchecked{}
	}

	files := make([]*ast.File, len(c.files))
	copy(files, c.files)

	parsed, err := parser.ParseFile(c.fileSet, full, mutated, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		// The unmutated file parsed, so the defect is what does not.
		return Rejected{Reason: firstLine(err.Error())}
	}
	for index, name := range c.names {
		if name == full {
			files[index] = parsed
		}
	}

	if problem := c.typeCheck(files); problem != "" {
		return Rejected{Reason: problem}
	}

	return Compiles{}
}

// typeCheck returns the first type error, or "" when there is none.
func (c *packageCheck) typeCheck(files []*ast.File) string {
	var first string
	config := types.Config{
		Importer:  c.imports,
		GoVersion: c.version,
		Error: func(err error) {
			if first == "" {
				first = err.Error()
			}
		},
	}

	// The error is the first one Error was told about, already recorded.
	_, _ = config.Check(c.path, c.fileSet, files, nil)

	return first
}

func firstLine(text string) string {
	if cut := strings.IndexByte(text, '\n'); cut >= 0 {
		return text[:cut]
	}

	return text
}

// importerFor reads dependencies from the export data the go command compiled for them.
func importerFor(exports map[string]string) (*token.FileSet, types.Importer) {
	fileSet := token.NewFileSet()

	return fileSet, importer.ForCompiler(fileSet, "gc", func(path string) (io.ReadCloser, error) {
		export, ok := exports[path]
		if !ok {
			return nil, fmt.Errorf("no export data for %s", path)
		}

		return os.Open(export) //nolint:gosec // a path the go command named in the build cache
	})
}

// Answer is what the type check says about one mutant: Compiles, Rejected or Unchecked.
type Answer interface{ answer() }

// Compiles means the package type-checks with the mutant applied. It is as certain as a rejection,
// and is what lets a mutant share a build with others: a chunk carries the original text beside the
// mutated one, so a mutant that only fails because it left something unused would compile there.
type Compiles struct{}

// Rejected means the package type-checks unmutated and not with the mutant applied.
type Rejected struct {
	// Reason is the first type error.
	Reason string
}

// Unchecked means this package could not answer: the package itself did not check cleanly, or
// uses cgo, or the go command could not be asked. The mutant is left to a trial of its own.
type Unchecked struct{}

func (Compiles) answer()  {}
func (Rejected) answer()  {}
func (Unchecked) answer() {}
