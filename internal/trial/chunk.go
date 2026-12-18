package trial

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gurre/mutest/internal/coverage"
	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/schema"
)

// ChunkRunner builds one test binary carrying several mutants and runs it with one of them in
// force.
//
// Declared here, next to its only caller, so the bench depends on the two operations it needs
// rather than on a toolchain. An implementation must report the package's tests exactly as the go
// command would for a build of that one mutant, since a verdict read from a run is recorded
// against the mutant in force.
type ChunkRunner interface {
	// BuildChunk compiles the test binaries of several packages from the copy as it stands, each to
	// outputDir as the last element of its import path plus ".test". One that does not build is
	// simply absent there; the error says why, and the others are built regardless.
	BuildChunk(ctx context.Context, moduleDir string, packageDirs []string, outputDir string) error
	// RunChunk runs binary in the package's directory with member in force, zero for none, and
	// reports what its tests said. A package the run reached no verdict about is absent.
	RunChunk(ctx context.Context, moduleDir, packageDir, binary string, member int, budget time.Duration) Reports
}

var _ ChunkRunner = Toolchain{}

// confirmEvery is how often a chunk member is also tried on its own: the first member of every
// chunk, and every twentieth after it. A chunk is a rewrite of the source and a build of it; the
// standalone trial of a sample is what would notice that rewrite meaning something other than the
// defect it stands for — a test that inspects function names or counts allocations, say — and it
// costs a twentieth of what the chunk saves.
const confirmEvery = 20

// minimumChunk is the fewest members a chunk must carry to be worth building. A chunk costs a build,
// a run with nothing in force and a confirming standalone trial before it saves anything, so below
// a handful of members it costs more than trying them on their own.
const minimumChunk = 4

// chunkWork is one chunk on its way through a sweep.
type chunkWork struct {
	packageDir string
	// binaryName is what the go command calls the package's test binary: the last element of its
	// import path, which is also why two packages sharing one cannot share a build.
	binaryName string
	files      map[string][]byte
	members    []assignment
	// tests and skipped are what the package's unmutated run said. The chunk's binary with nothing
	// in force must say exactly the same before any member's verdict is read from it.
	tests   []string
	skipped []string
	binary  string
	// remaining counts the members still to run, so the binary is removed after the last.
	remaining atomic.Int64
}

// job is one unit of work a worker takes from the queue.
type job interface{ isJob() }

// batchJob is mutants tried the standalone way, one build for the batch.
type batchJob []assignment

// buildJob builds chunks of several packages in one invocation and, for each that is sound, queues
// a run of each member.
type buildJob []*chunkWork

// memberJob runs a built chunk with one member in force.
type memberJob struct {
	chunk    *chunkWork
	position int
}

func (batchJob) isJob()  {}
func (buildJob) isJob()  {}
func (memberJob) isJob() {}

// guardFacts is what a package's unmutated run said that a chunk of it must say too.
type guardFacts struct {
	tests, skipped []string
}

// layChunks takes the pending trials a chunk can carry out of the standalone path, and adds to it
// the sample of chunk members that is also tried standalone to confirm the chunk.
func (b *Bench) layChunks(pending []assignment, guards map[string]guardFacts) ([]*chunkWork, []assignment) {
	if b.chunkRunner == nil || len(pending) == 0 {
		return nil, pending
	}

	order, grouped := groupAssignments(pending)
	var chunks []*chunkWork
	standalone := make([]assignment, 0, len(pending))

	modulePath, err := coverage.ModulePath(b.source)
	if err != nil {
		return nil, pending
	}

	for _, name := range order {
		group := grouped[name]
		sources, err := packageSources(b.source, name)
		if err != nil {
			standalone = append(standalone, group...)

			continue
		}

		if reason := reachesOutside(sources); reason != "" {
			fmt.Fprintf(b.notes, "  the tests of %s %s, which a shared build cannot show them mutated, so each defect there gets a build of its own\n", name, reason)
			standalone = append(standalone, group...)

			continue
		}

		// Only what the type check is sure compiles may share a build; the rest stay as they were.
		eligible := group[:0:0]
		for _, next := range group {
			if next.compiles {
				eligible = append(eligible, next)
			} else {
				standalone = append(standalone, next)
			}
		}
		group = eligible

		mutants := make([]mutant.Mutant, 0, len(group))
		for _, next := range group {
			mutants = append(mutants, next.mutant)
		}

		layout := schema.Lay(sources, mutants)
		for _, index := range layout.Standalone {
			standalone = append(standalone, group[index])
		}
		for _, laid := range layout.Chunks {
			if len(laid.Members) < minimumChunk {
				for _, index := range laid.Members {
					standalone = append(standalone, group[index])
				}

				continue
			}
			work := &chunkWork{
				packageDir: name,
				binaryName: path.Base(path.Join(modulePath, name)) + ".test",
				files:      laid.Files,
				tests:      guards[name].tests,
				skipped:    guards[name].skipped,
			}
			for _, index := range laid.Members {
				work.members = append(work.members, group[index])
			}
			for position := 0; position < len(work.members); position += confirmEvery {
				sampled := work.members[position]
				sampled.confirming = true
				standalone = append(standalone, sampled)
			}
			chunks = append(chunks, work)
		}
	}

	return chunks, standalone
}

// packageSources reads every Go file in a package's directory, keyed by module-relative slash path.
func packageSources(root, packageDir string) (map[string][]byte, error) {
	directory := filepath.Join(root, filepath.FromSlash(packageDir))
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}

	sources := map[string][]byte{}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		// A file of the module under test, named by the go command's own walk of it.
		source, err := os.ReadFile(filepath.Join(directory, entry.Name())) //nolint:gosec
		if err != nil {
			return nil, err
		}
		sources[path.Join(packageDir, entry.Name())] = source
	}

	return sources, nil
}

// dispatch runs jobs across the module copies until every job, including those the jobs themselves
// queue, has finished. It returns early only in the sense that, once ctx is done, jobs still queued
// are taken and dropped rather than run.
func (b *Bench) dispatch(ctx context.Context, initial []job, record func(settledTrial)) {
	// Every job a job can queue is accounted for up front, so a send never blocks a worker: a
	// chunk queues one job per member, either a run or a standalone trial.
	capacity := len(initial)
	for _, next := range initial {
		if typed, ok := next.(buildJob); ok {
			for _, work := range typed {
				capacity += len(work.members)
			}
		}
	}

	queue := make(chan job, capacity)
	var outstanding sync.WaitGroup
	enqueue := func(next job) {
		outstanding.Add(1)
		queue <- next
	}
	for _, next := range initial {
		enqueue(next)
	}
	go func() {
		outstanding.Wait()
		close(queue)
	}()

	var group sync.WaitGroup
	for _, moduleDir := range b.copies {
		group.Add(1)

		go func(moduleDir string) {
			defer group.Done()

			for next := range queue {
				if ctx.Err() == nil {
					// Held for reading, so the trials overlap each other and only the keeper
					// excludes them. Taking it around the whole job is deliberate: what must not
					// overlap an eviction is the whole go command, which resolves a cached archive
					// to a path early and opens it much later.
					b.gate.RLock()
					switch typed := next.(type) {
					case batchJob:
						for _, finished := range b.tryBatch(ctx, moduleDir, typed) {
							record(finished)
						}
					case buildJob:
						b.buildChunks(ctx, moduleDir, typed, enqueue)
					case memberJob:
						record(b.runMember(ctx, moduleDir, typed.chunk, typed.position))
					}
					b.gate.RUnlock()
				}
				outstanding.Done()
			}
		}(moduleDir)
	}
	group.Wait()
}

// buildSequence names each build's output directory uniquely within a process.
var buildSequence atomic.Int64

// buildChunks writes several packages' chunks into a copy, builds them in one invocation, restores
// the copy, and checks each binary with nothing in force runs its package's tests as they ran
// before. A chunk that did not build, or whose check failed, sends its members to the standalone
// path, one trial each, which is slower and always right; the others go ahead.
func (b *Bench) buildChunks(ctx context.Context, moduleDir string, works buildJob, enqueue func(job)) {
	outputDir := filepath.Join(b.chunks, "build-"+strconv.FormatInt(buildSequence.Add(1), 10))
	if err := os.MkdirAll(outputDir, 0o750); err != nil {
		for _, work := range works {
			b.chunkFailed(ctx, work, enqueue, err.Error())
		}

		return
	}

	packageDirs := make([]string, 0, len(works))
	for _, work := range works {
		packageDirs = append(packageDirs, work.packageDir)
	}

	built := b.withChunksWritten(moduleDir, works, func() error {
		return b.chunkRunner.BuildChunk(ctx, moduleDir, packageDirs, outputDir)
	})

	for _, work := range works {
		binary := filepath.Join(outputDir, work.binaryName)
		if _, err := os.Stat(binary); err != nil {
			reason := "the go command wrote no test binary"
			if built != nil {
				reason = built.Error()
			}
			b.chunkFailed(ctx, work, enqueue, "it did not build: "+reason)

			continue
		}

		budget := time.Duration(0)
		for _, member := range work.members {
			budget = max(budget, member.budget)
		}

		guard, reported := b.chunkRunner.RunChunk(ctx, moduleDir, work.packageDir, binary, 0, budget)[work.packageDir]
		if !reported || !guard.Passed || !slices.Equal(guard.Tests, work.tests) || !slices.Equal(guard.Skipped, work.skipped) {
			removeBinary(binary)
			b.chunkFailed(ctx, work, enqueue, "with nothing in force its tests did not run as they did unmutated")

			continue
		}

		work.binary = binary
		work.remaining.Store(int64(len(work.members)))
		for position := range work.members {
			enqueue(memberJob{chunk: work, position: position})
		}
	}

	// Empty once every chunk in it has failed or finished; until then this does nothing.
	_ = os.Remove(outputDir)
}

// removeBinary removes a chunk's binary, and its build directory once nothing else is left in it.
func removeBinary(binary string) {
	_ = os.Remove(binary)
	_ = os.Remove(filepath.Dir(binary))
}

// withChunksWritten writes chunks' files into a copy, runs build, and puts the copy back however
// build ended. Putting it back is not optional, for the same reason tryBatch restores: the next job
// in this copy would otherwise carry every mutant in every chunk.
func (b *Bench) withChunksWritten(moduleDir string, works buildJob, build func() error) error {
	restore := map[string][]byte{}
	var created []string

	defer func() {
		for target, original := range restore {
			if err := os.WriteFile(target, original, 0o600); err != nil {
				panic(fmt.Sprintf("could not restore %s after a chunk build, the bench copy is now corrupt: %v", target, err))
			}
		}
		for _, target := range created {
			if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
				panic(fmt.Sprintf("could not remove %s after a chunk build, the bench copy is now corrupt: %v", target, err))
			}
		}
	}()

	for _, work := range works {
		for name, content := range work.files {
			target := filepath.Join(moduleDir, filepath.FromSlash(name))
			// A path the schema chose inside this bench's own copy: a file the module already has,
			// or a name it checked the module does not use.
			original, err := os.ReadFile(target) //nolint:gosec
			switch {
			case err == nil:
				restore[target] = original
			case errors.Is(err, fs.ErrNotExist):
				created = append(created, target)
			default:
				return err
			}
			if err := os.WriteFile(target, content, 0o600); err != nil { //nolint:gosec
				return err
			}
		}
	}

	return build()
}

// buildGroups deals chunks into builds of up to size, no two of one package and no two whose test
// binaries the go command would give the same name. Chunks of one package go to different builds,
// so their members can run side by side as soon as any of them is built.
func buildGroups(chunks []*chunkWork, size int) []buildJob {
	size = max(size, 1)
	var groups []buildJob

	for _, work := range chunks {
		placed := false
		for index, group := range groups {
			if len(group) >= size {
				continue
			}
			clash := false
			for _, other := range group {
				if other.packageDir == work.packageDir || other.binaryName == work.binaryName {
					clash = true

					break
				}
			}
			if !clash {
				groups[index] = append(group, work)
				placed = true

				break
			}
		}
		if !placed {
			groups = append(groups, buildJob{work})
		}
	}

	return groups
}

// chunkFailed sends a chunk's members to the standalone path and says why, once per chunk. Nothing
// is said when the sweep is ending, since the reason is then the interruption.
func (b *Bench) chunkFailed(ctx context.Context, work *chunkWork, enqueue func(job), reason string) {
	if ctx.Err() != nil {
		return
	}

	fmt.Fprintf(b.notes, "  %d mutants of %s could not share a build (%s); each is tried on its own\n",
		len(work.members), work.packageDir, firstLine(reason))

	for _, member := range work.members {
		enqueue(batchJob{member})
	}
}

// runMember runs a built chunk with one member in force and reads its verdict exactly as a
// standalone trial's is read.
func (b *Bench) runMember(ctx context.Context, moduleDir string, work *chunkWork, position int) settledTrial {
	member := work.members[position]

	reports := b.chunkRunner.RunChunk(ctx, moduleDir, work.packageDir, work.binary, position+1, member.budget)
	result := b.verdict(member.mutant, work.packageDir, []string{work.packageDir}, reports)

	if work.remaining.Add(-1) == 0 {
		removeBinary(work.binary)
	}

	return settledTrial{index: member.index, result: result}
}

// reconcile compares each confirmed chunk member with its standalone trial. A disagreement means a
// chunk of that package stood for something other than its defects, so the standalone verdict is
// kept and every other chunk verdict of the package is returned to be tried again on its own.
func (b *Bench) reconcile(chunks []*chunkWork, confirmations map[int]mutant.Result, results []mutant.Result) []assignment {
	distrusted := map[string]bool{}
	for index, standalone := range confirmations {
		if results[index].Outcome == standalone.Outcome {
			continue
		}

		fmt.Fprintf(b.notes, "  %s was %s in a shared build and %s on its own; every shared verdict in %s is tried again on its own, and this is a bug worth reporting\n",
			standalone.Mutant, results[index].Outcome, standalone.Outcome, standalone.Mutant.Site.Package)
		results[index] = standalone
		distrusted[standalone.Mutant.Site.Package] = true
	}

	var again []assignment
	for _, work := range chunks {
		if !distrusted[work.packageDir] {
			continue
		}
		for _, member := range work.members {
			if _, confirmed := confirmations[member.index]; !confirmed {
				again = append(again, member)
			}
		}
	}

	return again
}

// BuildChunk compiles several packages' test binaries with one `go test -c`, into outputDir.
//
// Example:
//
//	err := toolchain.BuildChunk(ctx, moduleDir, []string{"mutation", "scorecard"}, "/scratch/build-1")
func (t Toolchain) BuildChunk(ctx context.Context, moduleDir string, packageDirs []string, outputDir string) error {
	// The trailing separator is what tells the go command the output is a directory, which it
	// requires when it builds more than one package's binary.
	arguments := []string{"test", "-c", "-vet=off", "-o", outputDir + string(filepath.Separator)}
	if t.Parallelism > 0 {
		arguments = append(arguments, "-p", strconv.Itoa(t.Parallelism))
	}
	for _, packageDir := range packageDirs {
		arguments = append(arguments, "./"+packageDir)
	}

	// Running the go toolchain is what this package is for; the package directories come from
	// walking the module under test.
	command := exec.CommandContext(ctx, "go", arguments...) //nolint:gosec
	command.Dir = moduleDir
	command.Env = t.environment()

	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, firstLine(strings.TrimSpace(string(output))))
	}

	return nil
}

// RunChunk runs a chunk's test binary through test2json, from the package's directory as go test
// would, with member in force.
//
// Example:
//
//	reports := toolchain.RunChunk(ctx, moduleDir, "mutation", binary, 3, 30*time.Second)
func (t Toolchain) RunChunk(ctx context.Context, moduleDir, packageDir, binary string, member int, budget time.Duration) Reports {
	if budget <= 0 {
		budget = t.Budget
	}
	if budget <= 0 {
		budget = 2 * time.Minute
	}

	// The test binary's own -test.timeout panics with the line the classifier recognises; the
	// context is the backstop for a binary that ignores it.
	ctx, cancel := context.WithTimeout(ctx, budget+30*time.Second)
	defer cancel()

	modulePath := t.modulePath(moduleDir)
	importPath := modulePath
	if packageDir != "." {
		importPath = modulePath + "/" + packageDir
	}

	// The flags go test passes a test binary under -json, and nothing else: a run that differs from
	// the standalone trial in anything but the mutant in force is measuring something else.
	command := exec.CommandContext(ctx, t.TestToJSON, "-t", "-p", importPath, binary, //nolint:gosec // the toolchain's own tool and a binary this sweep built
		"-test.v=test2json", "-test.paniconexit0", "-test.count=1", "-test.timeout="+budget.String())
	command.Dir = filepath.Join(moduleDir, filepath.FromSlash(packageDir))
	command.Env = append(t.environment(), schema.Variable+"="+schema.Selecting(packageDir, member))

	stream := streams.Get().(*bytes.Buffer)
	stream.Reset()
	defer streams.Put(stream)

	command.Stdout = stream
	command.Stderr = stream

	ran := command.Run()

	// Held before classify reads the buffer, in case it has to be read again with a line added.
	raw := stream.Bytes()
	reports, _ := classify(stream, modulePath)

	// A test binary that dies — a test panicked, the process ran out of memory — never prints its
	// own verdict, and under go test it is the go command that adds the package's FAIL line. Here
	// nothing does, so the same line is added the same way, and only then: a binary that exited
	// non-zero on its own, with no verdict printed, and not because this sweep stopped it.
	var exited *exec.ExitError
	if _, reported := reports[packageDir]; !reported && errors.As(ran, &exited) && ctx.Err() == nil {
		verdict := fmt.Sprintf("\n{\"Action\":\"fail\",\"Package\":%q}\n", importPath)
		reports, _ = classify(bytes.NewBuffer(append(raw[:len(raw):len(raw)], verdict...)), modulePath)
	}

	// As for a standalone trial: only the deadline makes an unfinished run a hang, never a
	// cancellation.
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		if _, reported := reports[packageDir]; !reported {
			reports[packageDir] = Report{TimedOut: true, Failed: []string{}, Tests: []string{}, Skipped: []string{}}
		}
	}

	return reports
}

// resolveTestToJSON finds the toolchain's test2json and copies it into the scratch directory, so
// the build cache it may live in can be trimmed during the sweep without taking it away.
func resolveTestToJSON(scratch string, environment []string) (string, error) {
	command := exec.Command("go", "tool", "-n", "test2json")
	command.Env = environment

	var out, problems bytes.Buffer
	command.Stdout, command.Stderr = &out, &problems
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("%w: %s", err, firstLine(problems.String()))
	}

	source := strings.TrimSpace(out.String())
	destination := filepath.Join(scratch, "test2json")

	in, err := os.Open(source) //nolint:gosec // the path the go command printed for its own tool
	if err != nil {
		return "", err
	}
	defer in.Close()

	outFile, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o700) //nolint:gosec
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(outFile, in); err != nil {
		_ = outFile.Close()

		return "", err
	}

	return destination, outFile.Close()
}

// prepareChunks makes the directory chunk binaries are written to, and gives the real toolchain,
// when that is what runs them, the test2json it needs. A toolchain whose test2json cannot be found
// turns chunks off and says so, rather than failing every chunk one at a time.
func (b *Bench) prepareChunks(scratch string, toolchain *Toolchain) error {
	directory, err := filepath.Abs(filepath.Join(scratch, "chunks"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(directory, 0o750); err != nil {
		return fmt.Errorf("preparing the chunk directory: %w", err)
	}
	b.chunks = directory
	b.made = append(b.made, directory)

	if _, real := b.chunkRunner.(Toolchain); !real {
		return nil
	}

	tool, err := resolveTestToJSON(directory, toolchain.environment())
	if err != nil {
		fmt.Fprintf(b.notes, "could not find the toolchain's test2json, so every mutant gets a build of its own: %v\n", err)
		b.chunkRunner = nil

		return nil
	}
	toolchain.TestToJSON = tool
	b.chunkRunner = *toolchain

	return nil
}

// reachesOutside says how a package's tests look past their own test binary, or "" when they do
// not appear to. A shared build is written into a copy, built and put back before any member runs,
// so a test that runs the go command over the package, parses its source, or finds its own file
// through the call stack sees the package unmutated — where a build of that one defect would have
// shown it the defect. Judged by what the test files import and call, which errs towards keeping a
// package out of shared builds: that costs speed, and the other way costs a verdict.
func reachesOutside(sources map[string][]byte) string {
	signs := []struct{ text, says string }{
		{`"os/exec"`, "start other programs"},
		{`"go/parser"`, "parse Go source"},
		{`"go/build"`, "read Go packages from disk"},
		{`"golang.org/x/tools/go/packages"`, "load Go packages from disk"},
		{"runtime.Caller", "find their own files through the call stack"},
	}

	for _, name := range slices.Sorted(maps.Keys(sources)) {
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		for _, sign := range signs {
			if bytes.Contains(sources[name], []byte(sign.text)) {
				return sign.says
			}
		}
	}

	return ""
}
