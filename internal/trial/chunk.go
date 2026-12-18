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
	// fellBack records that the chunk did not build or failed its check, so its members were tried
	// standalone instead.
	fellBack atomic.Bool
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
//
// The confirming trials go first. A package's shared verdicts are held until its confirmations have
// landed, and the standalone path keeps each package's trials in the order given, so behind the
// package's other standalone trials they would hold its verdicts back until near the end.
func (b *Bench) layChunks(pending []assignment, guards map[string]guardFacts) ([]*chunkWork, []assignment) {
	if b.chunkRunner == nil || len(pending) == 0 {
		return nil, pending
	}

	order, grouped := groupAssignments(pending)
	var chunks []*chunkWork
	standalone := make([]assignment, 0, len(pending))
	var confirming []assignment

	modulePath, err := coverage.ModulePath(b.source)
	if err != nil {
		return nil, pending
	}
	// read holds each directory's files once, however many closures it is in.
	read := map[string]map[string][]byte{}

	for _, name := range order {
		group := grouped[name]
		sources, err := packageSources(b.source, name)
		if err != nil {
			standalone = append(standalone, group...)

			continue
		}

		if reason := reachesOutside(sources); reason != "" {
			b.note("  the tests of %s %s, which a shared build cannot show them mutated, so each defect there gets a build of its own\n", name, reason)
			standalone = append(standalone, group...)

			continue
		}

		// The schema judges whether anything the tests run reads function names off the stack, and a
		// helper doing so can sit in any package the test binary links. Those packages' files are
		// handed over to be read, never written; one that cannot be read leaves the package unjudged,
		// so it gets no shared build at all.
		linked, judged := b.linkedSources(name, read)
		if !judged {
			standalone = append(standalone, group...)

			continue
		}
		maps.Copy(sources, linked)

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
		if layout.CopiesRefused != "" {
			b.note("  %s reads function names off the call stack (%s), which a copy of a function would change, so only its conditions share a build\n", name, layout.CopiesRefused)
		}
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
				binaryName: testBinaryName(path.Join(modulePath, name)),
				files:      laid.Files,
				tests:      guards[name].tests,
				skipped:    guards[name].skipped,
			}
			for _, index := range laid.Members {
				work.members = append(work.members, group[index])
			}
			// Wraps come first and copies after, and the two are written differently, so a chunk
			// holding both has its first copy confirmed too: a sample of wraps alone would not notice
			// a copy that stood for something other than its defect.
			firstCopy := len(work.members) - laid.Copies
			for position := range work.members {
				if position%confirmEvery != 0 && position != firstCopy {
					continue
				}
				sampled := work.members[position]
				sampled.confirming = true
				confirming = append(confirming, sampled)
			}
			chunks = append(chunks, work)
		}
	}

	return chunks, append(confirming, standalone...)
}

// linkedSources reads the files of every other package of the module that a package's test binary
// links, keyed as packageSources keys them, and reports false when they cannot all be read. With no
// reacher it has nothing to add; with one that does not know the package, nothing can be judged.
func (b *Bench) linkedSources(packageDir string, read map[string]map[string][]byte) (map[string][]byte, bool) {
	linked := map[string][]byte{}
	if b.reacher == nil {
		return linked, true
	}
	closure, known := b.reacher.Reaches(packageDir)
	if !known {
		return linked, false
	}
	for _, other := range closure {
		if other == packageDir {
			continue
		}
		files, seen := read[other]
		if !seen {
			var err error
			if files, err = packageSources(b.source, other); err != nil {
				return linked, false
			}
			read[other] = files
		}
		maps.Copy(linked, files)
	}

	return linked, true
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
// queue, has finished. Once ctx is done, jobs still queued are taken and dropped rather than run.
// record is handed the queue as well as each finished trial, so a verdict can send more work.
func (b *Bench) dispatch(ctx context.Context, initial []job, record func(settledTrial, func(job))) {
	queue := newJobQueue()
	for _, next := range initial {
		queue.push(next)
	}

	var group sync.WaitGroup
	for _, moduleDir := range b.copies {
		group.Add(1)

		go func(moduleDir string) {
			defer group.Done()

			for {
				next, ok := queue.pop()
				if !ok {
					return
				}
				if ctx.Err() == nil {
					// Held for reading, so the trials overlap each other and only the keeper
					// excludes them. Taking it around the whole job is deliberate: what must not
					// overlap an eviction is the whole go command, which resolves a cached archive
					// to a path early and opens it much later.
					b.gate.RLock()
					switch typed := next.(type) {
					case batchJob:
						for _, finished := range b.tryBatch(ctx, moduleDir, typed) {
							record(finished, queue.push)
						}
					case buildJob:
						b.buildChunks(ctx, moduleDir, typed, queue.push)
					case memberJob:
						record(b.runMember(ctx, moduleDir, typed.chunk, typed.position), queue.push)
					}
					b.gate.RUnlock()
				}
				queue.done()
			}
		}(moduleDir)
	}
	group.Wait()
}

// jobQueue hands out member runs before anything else waiting, and ends when nothing is queued or
// running.
//
// The order is about disk rather than time. A built chunk's binary is tens of megabytes and is
// removed after its last member runs; queued behind every standalone trial, every package's binary
// would exist at once, which on a large module is gigabytes of scratch. Running members first keeps
// the binaries on disk to about the number of workers.
type jobQueue struct {
	mu    sync.Mutex
	ready *sync.Cond
	// members are the runs of built chunks, others everything else, each first in first out.
	members []job
	others  []job
	// outstanding counts jobs pushed and not yet done, running ones included: a running job can
	// still push more, so the queue is only finished when this reaches zero.
	outstanding int
}

func newJobQueue() *jobQueue {
	queue := &jobQueue{}
	queue.ready = sync.NewCond(&queue.mu)

	return queue
}

// push queues a job. It is called by the dispatcher and by running jobs, never after the job that
// would push has been marked done, so outstanding cannot have reached zero underneath it.
func (q *jobQueue) push(next job) {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.outstanding++
	if _, member := next.(memberJob); member {
		q.members = append(q.members, next)
	} else {
		q.others = append(q.others, next)
	}
	q.ready.Signal()
}

// pop waits for a job, and reports false once there is nothing queued and nothing running.
func (q *jobQueue) pop() (job, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()

	for len(q.members) == 0 && len(q.others) == 0 {
		if q.outstanding == 0 {
			return nil, false
		}
		q.ready.Wait()
	}

	if len(q.members) > 0 {
		next := q.members[0]
		q.members = q.members[1:]

		return next, true
	}
	next := q.others[0]
	q.others = q.others[1:]

	return next, true
}

// done marks a popped job finished, and wakes every waiting worker once nothing is left, so each
// can see that and return.
func (q *jobQueue) done() {
	q.mu.Lock()
	defer q.mu.Unlock()

	q.outstanding--
	if q.outstanding == 0 {
		q.ready.Broadcast()
	}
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
	work.fellBack.Store(true)

	if ctx.Err() != nil {
		return
	}

	b.note("  %d mutants of %s could not share a build (%s); each is tried on its own\n",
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

// packageChecks holds the verdicts of shared builds until each package can be checked.
//
// A package is checked once every member of its chunks and every confirming trial of them has
// landed, because a confirmation and the member it confirms finish in no particular order. Until
// then its members' verdicts are written into the results but sent nowhere. Checking a package at a
// time, rather than the whole sweep at the end, is what lets a sweep stopped by -limit keep the
// packages it finished: a verdict only becomes final, and visible, once nothing can overturn it.
type packageChecks struct {
	mu sync.Mutex
	// chunks are each package's chunks, and outstanding the member runs and confirming trials of
	// that package still to land.
	chunks      map[string][]*chunkWork
	outstanding map[string]int
	// provisional are the chunk members whose verdict has not been sent, and retrying those of them
	// sent back to be tried on their own, whose next verdict is final.
	provisional   map[int]bool
	retrying      map[int]bool
	confirmations map[int]mutant.Result
}

// newPackageChecks counts, for each package, what has to land before it can be checked: one
// verdict per chunk member, however it is reached, and one per confirming trial in pending.
func newPackageChecks(chunks []*chunkWork, pending []assignment) *packageChecks {
	checks := &packageChecks{
		chunks:        map[string][]*chunkWork{},
		outstanding:   map[string]int{},
		provisional:   map[int]bool{},
		retrying:      map[int]bool{},
		confirmations: map[int]mutant.Result{},
	}
	for _, work := range chunks {
		checks.chunks[work.packageDir] = append(checks.chunks[work.packageDir], work)
		checks.outstanding[work.packageDir] += len(work.members)
		for _, member := range work.members {
			checks.provisional[member.index] = true
		}
	}
	for _, next := range pending {
		if next.confirming {
			checks.outstanding[next.mutant.Site.Package]++
		}
	}

	return checks
}

// landing is what one finished trial settled: verdicts now final, to be sent on; members to try
// again on their own because their package's check failed; and notes to print. The notes are handed
// back rather than written under the lock, so a slow or blocked writer never holds up the workers.
type landing struct {
	final []mutant.Result
	again []assignment
	notes []string
}

// land takes one finished trial. Once the sweep is stopping, nothing is checked: a trial killed by
// the stop proves nothing, and comparing it with its shared build would report a disagreement that
// is only the interruption. What was not checked stays provisional, for abandon to mark.
func (c *packageChecks) land(finished settledTrial, results []mutant.Result, stopping bool) landing {
	c.mu.Lock()
	defer c.mu.Unlock()

	index, result := finished.index, finished.result
	pkg := result.Mutant.Site.Package

	switch {
	case finished.confirming:
		c.confirmations[index] = result
	case c.retrying[index]:
		if stopping {
			return landing{}
		}
		delete(c.retrying, index)
		delete(c.provisional, index)
		results[index] = result

		return landing{final: []mutant.Result{result}}
	case c.provisional[index]:
		results[index] = result
	default:
		results[index] = result

		return landing{final: []mutant.Result{result}}
	}

	c.outstanding[pkg]--
	switch {
	case c.outstanding[pkg] > 0 || stopping:
		return landing{}
	case c.outstanding[pkg] < 0:
		panic(fmt.Sprintf("%s had more shared-build verdicts land than it was given", pkg))
	}

	return c.check(pkg, results)
}

// check compares each confirmed member of a package's chunks with its standalone trial. A
// disagreement means a chunk of that package stood for something other than its defects, so the
// standalone verdict is kept, and every other member of the package's chunks is sent back to be
// tried on its own.
//
// A chunk that fell back is left out: its members were all tried standalone already, and comparing
// one of them with a second standalone trial of itself would read a flaky test as a broken chunk.
func (c *packageChecks) check(pkg string, results []mutant.Result) landing {
	var settled landing
	distrusted := false
	for _, work := range c.chunks[pkg] {
		if work.fellBack.Load() {
			continue
		}
		for _, member := range work.members {
			standalone, confirmed := c.confirmations[member.index]
			if !confirmed || results[member.index].Outcome == standalone.Outcome {
				continue
			}
			settled.notes = append(settled.notes, fmt.Sprintf("  %s was %s in a shared build and %s on its own; every shared verdict in %s is tried again on its own, and this is a bug worth reporting\n",
				standalone.Mutant, results[member.index].Outcome, standalone.Outcome, pkg))
			results[member.index] = standalone
			distrusted = true
		}
	}

	for _, work := range c.chunks[pkg] {
		for _, member := range work.members {
			_, confirmed := c.confirmations[member.index]
			if distrusted && !confirmed && !work.fellBack.Load() {
				c.retrying[member.index] = true
				settled.again = append(settled.again, member)

				continue
			}
			delete(c.provisional, member.index)
			settled.final = append(settled.final, results[member.index])
		}
	}

	return settled
}

// abandon marks every verdict that was never checked, so an interrupted sweep reports it as not
// established rather than as a finding.
func (c *packageChecks) abandon(mutants []mutant.Mutant, results []mutant.Result) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for index := range c.provisional {
		detail := "the sweep ended before this defect's shared build was checked against a build of its own"
		if c.retrying[index] {
			detail = "the sweep ended before this defect was tried again on its own"
		}
		results[index] = mutant.Result{Mutant: mutants[index], Outcome: mutant.Errored, Detail: detail}
	}
}

// finished asserts that a sweep that ran to the end checked every package. A verdict left
// provisional here would be reported without ever having been sent on or checked.
func (c *packageChecks) finished() {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.provisional) > 0 {
		panic(fmt.Sprintf("a sweep finished with %d shared-build verdicts never checked", len(c.provisional)))
	}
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

	// The flags go test passes a test binary under -json, and the test flags it would forward from
	// GOFLAGS: a run that differs from the standalone trial in anything but the mutant in force is
	// measuring something else.
	arguments := []string{"-t", "-p", importPath, binary,
		"-test.v=test2json", "-test.paniconexit0", "-test.count=1", "-test.timeout=" + budget.String()}
	arguments = append(arguments, testFlagsFromGOFLAGS(t.goflags())...)
	command := exec.CommandContext(ctx, t.TestToJSON, arguments...) //nolint:gosec // the toolchain's own tool and a binary this sweep built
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
func resolveTestToJSON(moduleDir, scratch string, environment []string) (string, error) {
	command := exec.Command("go", "tool", "-n", "test2json")
	// In the module, so a toolchain line in its go.mod picks the same go command as its trials.
	command.Dir = moduleDir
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

	tool, err := resolveTestToJSON(b.source, directory, toolchain.environment())
	if err != nil {
		b.note("could not find the toolchain's test2json, so every mutant gets a build of its own: %v\n", err)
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
		{`"go/format"`, "format Go source"},
		{`"go/scanner"`, "scan Go source"},
		{`"golang.org/x/tools/go/analysis/analysistest"`, "run analyzers over Go source"},
		{`"github.com/rogpeppe/go-internal/testscript"`, "run test scripts"},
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

// testBinaryName is what `go test -c -o dir/` calls a package's test binary: the last element of
// its import path, or the one before it when the last is a major version, as in example.com/m/v2.
// The same rule as the go command's own, which a chunk has to match to find what it built and to
// keep two packages the go command would name alike out of one build.
func testBinaryName(importPath string) string {
	_, last := path.Split(importPath)
	if last != importPath && majorVersion(last) {
		_, last = path.Split(path.Dir(importPath))
	}

	return last + ".test"
}

// majorVersion reports whether a path element is a major version suffix, v2 and upwards.
func majorVersion(element string) bool {
	if len(element) < 2 || element[0] != 'v' || element[1] == '0' || (element[1] == '1' && len(element) == 2) {
		return false
	}
	for _, character := range element[1:] {
		if character < '0' || character > '9' {
			return false
		}
	}

	return true
}

// forwardedTestFlags are the test flags in GOFLAGS that change which tests run or how, which go
// test passes to a test binary and a chunk's run therefore has to pass too. Without them a probe
// and a standalone trial would run under -short while the chunk ran everything.
var forwardedTestFlags = []string{"short", "run", "skip", "parallel", "cpu", "shuffle", "failfast"}

// testFlagsFromGOFLAGS turns the test flags in a GOFLAGS value into the binary's own spelling.
func testFlagsFromGOFLAGS(goflags string) []string {
	var flags []string
	for _, field := range strings.Fields(goflags) {
		// GOFLAGS accepts a test flag spelled either way, -short or -test.short.
		name, value, valued := strings.Cut(strings.TrimPrefix(strings.TrimLeft(field, "-"), "test."), "=")
		if !slices.Contains(forwardedTestFlags, name) {
			continue
		}
		flag := "-test." + name
		if valued {
			flag += "=" + value
		}
		flags = append(flags, flag)
	}

	return flags
}

// crossBuild reports why a test binary built here could not be run directly, or "" when it can:
// a GOOS or GOARCH other than this machine's, or an -exec wrapper, which go test would run it
// through and a chunk's run does not.
func crossBuild(environment goEnvironment) string {
	if environment.GOOS != environment.GOHOSTOS {
		return "GOOS is " + environment.GOOS
	}
	if environment.GOARCH != environment.GOHOSTARCH {
		return "GOARCH is " + environment.GOARCH
	}
	for _, field := range strings.Fields(environment.GOFLAGS) {
		if field == "-exec" || strings.HasPrefix(field, "-exec=") {
			return "GOFLAGS runs tests through -exec"
		}
	}

	return ""
}
