package trial

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"github.com/gurre/mutest/internal/mutant"
)

// TestATestThatPanicsInAChunkIsAFailureRatherThanNoVerdict covers the one way a test binary run
// directly differs from one run by go test. When a test panics the binary dies before printing its
// own verdict, and it is the go command that adds the package's FAIL line; run through test2json
// alone, the package then has no verdict at all. Read that way a defect a test caught by panicking —
// a nil dereference, an index out of range, which is how a great many defects are caught — comes
// back errored and is scored in neither figure.
func TestATestThatPanicsInAChunkIsAFailureRatherThanNoVerdict(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a test binary")
	}

	root := realModule(t, "subject", map[string]string{
		"subject.go":      "package subject\n\nfunc At(values []int, index int) int {\n\treturn values[index]\n}\n",
		"subject_test.go": "package subject\n\nimport \"testing\"\n\nfunc TestFine(t *testing.T) {}\n\nfunc TestAt(t *testing.T) {\n\tif At([]int{1}, 3) != 1 {\n\t\tt.Fatal(\"the first value is one\")\n\t}\n}\n",
	})
	scratch := t.TempDir()
	tool, err := resolveTestToJSON(root, scratch, Toolchain{}.environment())
	if err != nil {
		t.Fatalf("finding test2json must succeed, got error: %v", err)
	}
	toolchain := Toolchain{TestToJSON: tool}

	output := filepath.Join(scratch, "build")
	if err := toolchain.BuildChunk(context.Background(), root, []string{"subject"}, output); err != nil {
		t.Fatalf("building the test binary must succeed, got error: %v", err)
	}

	reports := toolchain.RunChunk(context.Background(), root, "subject", filepath.Join(output, "subject.test"), 0, time.Minute)

	report, reported := reports["subject"]
	if !reported {
		t.Fatal("a test binary that died on a panic must still be reported, as a failure")
	}
	if report.Passed || !slices.Contains(report.Failed, "TestAt") {
		t.Errorf("the panicking test must be named as the failure, got passed %v failed %v", report.Passed, report.Failed)
	}
	if outcomeOf(report) != "killed" {
		t.Errorf("a panic is a catch, got %s", outcomeOf(report))
	}
}

// conditionMutants are mutants on the one comparison of conditionSource, enough to fill a chunk.
func conditionMutants(compiles bool) []assignment {
	const source = "package subject\n\nfunc F(n int) bool {\n\treturn n > 1\n}\n"
	pending := make([]assignment, 0, minimumChunk)
	for index, replacement := range []string{">=", "<", "<=", "==", "!="}[:minimumChunk] {
		pending = append(pending, assignment{
			index:    index,
			compiles: compiles,
			mutant: mutant.Mutant{
				Site:        mutant.Site{Package: "subject", File: "subject/subject.go", Line: 4, Offset: strings.Index(source, ">"), Length: 1},
				Operator:    "negate-conditional",
				Original:    ">",
				Replacement: replacement,
			},
		})
	}

	return pending
}

// chunkingBench is a bench over a module whose one package holds a comparison and the given test.
func chunkingBench(t *testing.T, test string) (*Bench, *bytes.Buffer) {
	t.Helper()

	root := realModule(t, "subject", map[string]string{
		"subject.go":      "package subject\n\nfunc F(n int) bool {\n\treturn n > 1\n}\n",
		"subject_test.go": test,
	})
	bench := &Bench{source: root, chunkRunner: &scriptedChunkRunner{}}
	notes := &bytes.Buffer{}
	bench.notes = notes

	return bench, notes
}

// TestOnlyWhatCertainlyCompilesSharesABuild covers the one way a shared build compiles what a build
// of the defect alone would not. A chunk keeps the original text beside each mutated one, so a
// mutant that only fails because it leaves a variable or an import unused compiles in a chunk and
// is given a verdict, where on its own it is invalid. Only a mutant the type check is certain
// compiles may join one.
func TestOnlyWhatCertainlyCompilesSharesABuild(t *testing.T) {
	for _, compiles := range []bool{true, false} {
		bench, _ := chunkingBench(t, "package subject\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n")

		chunks, standalone := bench.layChunks(conditionMutants(compiles), map[string]guardFacts{})

		if shared := len(chunks) > 0; shared != compiles {
			t.Errorf("mutants certain to compile %v: shared a build %v, want %v", compiles, shared, compiles)
		}
		if !compiles && len(standalone) != minimumChunk {
			t.Errorf("every mutant not certain to compile must stay standalone, got %d of %d", len(standalone), minimumChunk)
		}
	}
}

// TestAChunkOfWrapsAndCopiesConfirmsOneOfEach covers the sample that checks a chunk. Wraps and
// copies are written differently, so a chunk carrying both must have a copy confirmed as well as a
// wrap, or a copy standing for something other than its defect would go unnoticed behind samples of
// wraps alone. The confirmations also lead the standalone trials, because a package's shared
// verdicts are held until they land.
func TestAChunkOfWrapsAndCopiesConfirmsOneOfEach(t *testing.T) {
	const source = "package subject\n\nfunc F(n int) bool {\n\tn++\n\tn += 2\n\n\treturn n > 1\n}\n\nvar limit = 3 + 4\n"
	root := realModule(t, "subject", map[string]string{
		"subject.go":      source,
		"subject_test.go": "package subject\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n",
	})
	bench := &Bench{source: root, chunkRunner: &scriptedChunkRunner{}, notes: &bytes.Buffer{}}

	// Four on the comparison, which are wrapped; three on the statements, which are copied; and one
	// at package level, which neither can carry.
	var pending []assignment
	for _, defect := range []struct{ text, replacement string }{
		{">", ">="}, {">", "<"}, {">", "<="}, {">", "=="},
		{"++", "--"}, {"+=", "-="}, {"2", "3"},
		{"3 + 4", "3 - 4"},
	} {
		pending = append(pending, assignment{
			index:    len(pending),
			compiles: true,
			mutant: mutant.Mutant{
				Site:        mutant.Site{Package: "subject", File: "subject/subject.go", Offset: strings.Index(source, defect.text), Length: len(defect.text)},
				Operator:    "arithmetic",
				Original:    defect.text,
				Replacement: defect.replacement,
			},
		})
	}

	chunks, standalone := bench.layChunks(pending, map[string]guardFacts{})

	if len(chunks) != 1 || len(chunks[0].members) != len(pending)-1 {
		t.Fatalf("every defect in the function must share one chunk, got %d chunks", len(chunks))
	}
	var confirmed []int
	for position, next := range standalone {
		if next.confirming {
			if position != len(confirmed) {
				t.Errorf("a confirming trial must come before every other standalone trial, got one at %d", position)
			}
			confirmed = append(confirmed, next.index)
		}
	}
	members := chunks[0].members
	firstCopy := members[minimumChunk].index
	if !slices.Equal(confirmed, []int{members[0].index, firstCopy}) {
		t.Errorf("the first wrap and the first copy must be confirmed, got %v (members %v)", confirmed, members)
	}
	if last := standalone[len(standalone)-1]; last.confirming || last.index != len(pending)-1 {
		t.Errorf("the package-level initialiser must stay standalone, got %+v", last)
	}
}

// TestAPackageWhoseTestsLookPastTheirBinaryDoesNotShareABuild covers tests a shared build cannot
// show a mutant to. The chunk's source is put back before any member runs, so a test that runs the
// go command, parses its package or reads its own file sees the package unmutated, and a defect only
// such a test catches would be reported as a survivor. The package stays standalone, and says why.
func TestAPackageWhoseTestsLookPastTheirBinaryDoesNotShareABuild(t *testing.T) {
	for _, imported := range []string{`"os/exec"`, `"go/parser"`, `"go/build"`} {
		bench, notes := chunkingBench(t, "package subject\n\nimport (\n\t"+imported+"\n\t\"testing\"\n)\n\nfunc TestF(t *testing.T) {}\n")

		chunks, standalone := bench.layChunks(conditionMutants(true), map[string]guardFacts{})

		if len(chunks) != 0 || len(standalone) != minimumChunk {
			t.Errorf("tests importing %s: got %d chunks and %d standalone, want none and all", imported, len(chunks), len(standalone))
		}
		if !strings.Contains(notes.String(), "subject") {
			t.Errorf("tests importing %s: the sweep must say why the package is not shared, got %q", imported, notes.String())
		}
	}
}

// flippingTester passes and fails a package on alternate calls: a flaky suite.
type flippingTester struct {
	mu    sync.Mutex
	calls int
}

func (f *flippingTester) Test(_ context.Context, _ string, packages []string) Reports {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.calls++
	reports := Reports{}
	for _, name := range packages {
		reports[name] = Report{Passed: f.calls%2 == 0, Failed: []string{}, Tests: []string{"TestF"}, Skipped: []string{}}
	}

	return reports
}

// TestAChunkThatFellBackIsNotConfirmedAgainstItself covers a false alarm. A chunk that did not
// build sends every member to a standalone trial, its confirmed member included, so that member is
// tried standalone twice; with a flaky suite the two can differ, and reading that as a shared build
// that lied would print a bug report and try the whole package again for nothing.
func TestAChunkThatFellBackIsNotConfirmedAgainstItself(t *testing.T) {
	scenario := drawChunkScenarioFor("p0", "build")
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example\n\ngo 1.23\n"), 0o600); err != nil {
		t.Fatalf("writing go.mod must succeed, got error: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "p0"), 0o750); err != nil {
		t.Fatalf("creating the package must succeed, got error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "p0", "source.go"), []byte(runSource("p0")), 0o600); err != nil {
		t.Fatalf("writing the source must succeed, got error: %v", err)
	}

	bench, err := NewBench(context.Background(), Options{
		Source:      root,
		Scratch:     t.TempDir(),
		Width:       1,
		Tester:      &flippingTester{},
		Prober:      &scriptedProber{baselines: scenario.baselines, asked: map[string]int{}},
		Typechecker: &scriptedTypechecker{},
		ChunkRunner: &scriptedChunkRunner{scenario: scenario},
	})
	if err != nil {
		t.Fatalf("preparing the bench must succeed, got error: %v", err)
	}
	defer bench.Close()
	notes := &bytes.Buffer{}
	bench.notes = notes

	bench.Run(context.Background(), scenario.mutants, nil)

	if strings.Contains(notes.String(), "in a shared build and") {
		t.Errorf("a chunk that never ran must not be reported as disagreeing, got:\n%s", notes.String())
	}
}

// drawChunkScenarioFor is a fixed chunk scenario: one healthy package, a full chunk of mutants on
// its comparison, and the given fault.
func drawChunkScenarioFor(name, fault string) runScenario {
	source := runSource(name)
	scenario := runScenario{
		packages:   []string{name},
		baselines:  map[string]Baseline{name: {Report: Report{Passed: true, Tests: []string{"TestF"}}}},
		reports:    map[string]Report{name: {Passed: true}},
		chunked:    true,
		chunkFault: map[string]string{name: fault},
	}
	for index, replacement := range []string{">=", "<", "<=", "==", "!="} {
		scenario.mutants = append(scenario.mutants, mutant.Mutant{
			Site:        mutant.Site{Package: name, File: name + "/source.go", Line: 4, Column: index + 1, Offset: strings.Index(source, ">"), Length: 1},
			Operator:    "generated",
			Replacement: replacement,
		})
	}

	return scenario
}

// TestTheJobQueueRunsMembersFirstAndEndsOnlyWhenIdle covers the queue every sweep is dispatched
// through. Every job pushed is handed out exactly once; a queued member run is always handed out
// before anything else, which is what bounds the chunk binaries on disk; and the queue ends only
// when nothing is queued and nothing handed out is still running, since a running job may push
// more. Driven from one goroutine with the pushes, pops and completions drawn in any order a
// worker could produce.
func TestTheJobQueueRunsMembersFirstAndEndsOnlyWhenIdle(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		queue := newJobQueue()
		pushed, popped := map[int]bool{}, map[int]bool{}
		running := 0
		queuedMembers, queuedOthers := 0, 0
		next := 0

		push := func(member bool) {
			next++
			pushed[next] = true
			if member {
				queue.push(memberJob{position: next})
				queuedMembers++
			} else {
				queue.push(batchJob{{index: next}})
				queuedOthers++
			}
		}

		for range rapid.IntRange(1, 4).Draw(t, "initial") {
			push(rapid.Bool().Draw(t, "initial member"))
		}

		for steps := 0; steps < 200; steps++ {
			if queuedMembers+queuedOthers == 0 {
				if running == 0 {
					break
				}
				// Nothing queued: a running job may push more or finish.
				if rapid.Bool().Draw(t, "running job pushes") {
					push(rapid.Bool().Draw(t, "pushed member"))
				} else {
					queue.done()
					running--
				}

				continue
			}

			switch rapid.SampledFrom([]string{"pop", "push", "done"}).Draw(t, "step") {
			case "push":
				if running > 0 {
					push(rapid.Bool().Draw(t, "pushed member"))
				}
			case "done":
				if running > 0 {
					queue.done()
					running--
				}
			case "pop":
				got, ok := queue.pop()
				if !ok {
					t.Fatalf("the queue ended with %d queued and %d running", queuedMembers+queuedOthers, running)
				}
				identity := 0
				switch typed := got.(type) {
				case memberJob:
					identity = typed.position
					queuedMembers--
				case batchJob:
					if queuedMembers > 0 {
						t.Fatalf("another job was handed out while %d member runs were queued", queuedMembers)
					}
					identity = typed[0].index
					queuedOthers--
				}
				if popped[identity] {
					t.Fatalf("job %d was handed out twice", identity)
				}
				popped[identity] = true
				running++
			}
		}

		// Drain what is left the way workers would, then the queue must end.
		for queuedMembers+queuedOthers > 0 || running > 0 {
			if queuedMembers+queuedOthers > 0 {
				got, _ := queue.pop()
				if typed, member := got.(memberJob); member {
					popped[typed.position] = true
					queuedMembers--
				} else {
					popped[got.(batchJob)[0].index] = true
					queuedOthers--
				}
				running++
			}
			queue.done()
			running--
		}
		if _, ok := queue.pop(); ok {
			t.Fatal("an idle queue must end")
		}
		if len(popped) != len(pushed) {
			t.Fatalf("%d jobs pushed, %d handed out", len(pushed), len(popped))
		}
	})
}

// TestATestBinaryIsNamedAsTheGoCommandNamesIt covers finding what a chunk build wrote. The go
// command names a test binary after the last element of the import path, skipping a major version
// suffix; a chunk looking for v2.test where the go command wrote m.test falls back every time, and
// two packages it would name alike cannot share one output directory.
func TestATestBinaryIsNamedAsTheGoCommandNamesIt(t *testing.T) {
	for importPath, want := range map[string]string{
		"example.com/m":       "m.test",
		"example.com/m/v2":    "m.test",
		"example.com/m/a/v10": "a.test",
		"example.com/m/v1":    "v1.test",
		"example.com/m/v0":    "v0.test",
		"example.com/m/vx":    "vx.test",
		"v2":                  "v2.test",
	} {
		if got := testBinaryName(importPath); got != want {
			t.Errorf("testBinaryName(%q) = %q, want %q", importPath, got, want)
		}
	}

	if testing.Short() {
		return
	}

	// And against the go command itself, for the case that matters.
	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":         "module example.com/m/v2\n\ngo 1.23\n",
		"m.go":           "package m\n",
		"m_test.go":      "package m\n\nimport \"testing\"\n\nfunc TestM(t *testing.T) {}\n",
		"a/v3/a.go":      "package a\n",
		"a/v3/a_test.go": "package a\n\nimport \"testing\"\n\nfunc TestA(t *testing.T) {}\n",
	} {
		full := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("creating %s must succeed, got error: %v", name, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("writing %s must succeed, got error: %v", name, err)
		}
	}
	output := filepath.Join(t.TempDir(), "build")
	if err := (Toolchain{}).BuildChunk(context.Background(), root, []string{".", "a/v3"}, output); err != nil {
		t.Fatalf("building must succeed, got error: %v", err)
	}
	for _, importPath := range []string{"example.com/m/v2", "example.com/m/v2/a/v3"} {
		if _, err := os.Stat(filepath.Join(output, testBinaryName(importPath))); err != nil {
			t.Errorf("the go command did not write %s for %s", testBinaryName(importPath), importPath)
		}
	}
}

// TestTheTestFlagsInGOFLAGSReachAChunksRun covers a chunk running under the same test flags as the
// probe and the standalone trials. go test forwards these from GOFLAGS to the test binary; a chunk
// that did not would run every test where the others ran under -short, and read a different suite.
func TestTheTestFlagsInGOFLAGSReachAChunksRun(t *testing.T) {
	got := testFlagsFromGOFLAGS("-trimpath -short -tags=integration -run=^TestFast -count=1 --parallel=2 -test.skip=Slow")
	want := []string{"-test.short", "-test.run=^TestFast", "-test.parallel=2", "-test.skip=Slow"}
	if !slices.Equal(got, want) {
		t.Errorf("testFlagsFromGOFLAGS = %v, want %v", got, want)
	}
}

// TestABuildForAnotherMachineDoesNotShareBuilds covers when a test binary cannot simply be run: a
// GOOS or GOARCH other than this machine's, or an -exec wrapper, which go test would run it
// through. Each chunk would build and then fail its check; saying so once and not trying is cheaper
// than failing every chunk.
func TestABuildForAnotherMachineDoesNotShareBuilds(t *testing.T) {
	host := goEnvironment{GOOS: "linux", GOARCH: "amd64", GOHOSTOS: "linux", GOHOSTARCH: "amd64", GOFLAGS: "-trimpath"}
	if reason := crossBuild(host); reason != "" {
		t.Errorf("a build for this machine must share builds, got %q", reason)
	}

	for name, environment := range map[string]goEnvironment{
		"another GOOS":   {GOOS: "plan9", GOARCH: "amd64", GOHOSTOS: "linux", GOHOSTARCH: "amd64"},
		"another GOARCH": {GOOS: "linux", GOARCH: "arm", GOHOSTOS: "linux", GOHOSTARCH: "amd64"},
		"an -exec":       {GOOS: "linux", GOARCH: "amd64", GOHOSTOS: "linux", GOHOSTARCH: "amd64", GOFLAGS: "-trimpath -exec=qemu"},
	} {
		if crossBuild(environment) == "" {
			t.Errorf("%s must turn shared builds off", name)
		}
	}
}

// TestWhatGoEnvWroteReachesEveryGoCommand covers a setting made with `go env -w`, which the go
// command reads from a file and this process does not. Building GOFLAGS from the process
// environment alone replaced such a setting in every probe and trial, -tags included, and a chunk
// would not have seen a -short the go command applied everywhere else.
func TestWhatGoEnvWroteReachesEveryGoCommand(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the go command")
	}

	settings := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(settings, []byte("GOFLAGS=-tags=fromfile -short\n"), 0o600); err != nil {
		t.Fatalf("writing the go env file must succeed, got error: %v", err)
	}
	t.Setenv("GOENV", settings)
	t.Setenv("GOFLAGS", "")

	environment, err := readGoEnvironment(t.TempDir())
	if err != nil {
		t.Fatalf("reading the go environment must succeed, got error: %v", err)
	}
	if environment.GOFLAGS != "-tags=fromfile -short" {
		t.Fatalf("the go env file's GOFLAGS must be read, got %q", environment.GOFLAGS)
	}

	toolchain := Toolchain{GOFLAGS: environment.GOFLAGS}
	if !slices.Contains(toolchain.environment(), "GOFLAGS=-tags=fromfile -short -trimpath") {
		t.Errorf("every go command must extend what go env wrote, got %v", goflagsIn(toolchain.environment()))
	}
	if got := testFlagsFromGOFLAGS(toolchain.goflags()); !slices.Equal(got, []string{"-test.short"}) {
		t.Errorf("a chunk's run must be given the -short go test would forward, got %v", got)
	}
}

// stubReacher answers Reaches from a fixed map, and knows nothing else.
type stubReacher map[string][]string

func (s stubReacher) Reaches(packageDir string) ([]string, bool) {
	closure, known := s[packageDir]

	return closure, known
}

// TestAHelperElsewhereThatReadsNamesTurnsCopiesOff covers the one way a copy hides a survivor that
// nothing in its own package shows: a helper in another package of the module that names its caller
// off the stack. The copy's name differs from the original's, so a test asserting the name kills
// every copied defect that its own build leaves alive. The packages a test binary links are judged
// with it, and one whose links cannot be told gets no shared build at all.
func TestAHelperElsewhereThatReadsNamesTurnsCopiesOff(t *testing.T) {
	const source = "package subject\n\nimport \"example/where\"\n\nfunc Foo(x int) (string, int) {\n\ts := where.Name()\n\tx += 1\n\n\treturn s, x\n}\n"
	root := realModule(t, "subject", map[string]string{"subject.go": source})
	if err := os.MkdirAll(filepath.Join(root, "where"), 0o750); err != nil {
		t.Fatalf("creating the helper must succeed, got error: %v", err)
	}
	helper := "package where\n\nimport \"runtime\"\n\nfunc Name() string {\n\tpc, _, _, _ := runtime.Caller(1)\n\n\treturn runtime.FuncForPC(pc).Name()\n}\n"
	if err := os.WriteFile(filepath.Join(root, "where", "where.go"), []byte(helper), 0o600); err != nil {
		t.Fatalf("writing the helper must succeed, got error: %v", err)
	}
	pending := func() []assignment {
		var all []assignment
		for _, replacement := range []string{"-=", "*=", "/=", "%="} {
			all = append(all, assignment{
				index:    len(all),
				compiles: true,
				mutant: mutant.Mutant{
					Site:        mutant.Site{Package: "subject", File: "subject/subject.go", Offset: strings.Index(source, "+="), Length: 2},
					Operator:    "arithmetic",
					Original:    "+=",
					Replacement: replacement,
				},
			})
		}

		return all
	}

	for _, next := range []struct {
		name    string
		reacher Reacher
		shared  bool
	}{
		{"linking the helper", stubReacher{"subject": {"subject", "where"}}, false},
		{"links unknown", stubReacher{}, false},
		{"linking nothing else", stubReacher{"subject": {"subject"}}, true},
	} {
		notes := &bytes.Buffer{}
		bench := &Bench{source: root, chunkRunner: &scriptedChunkRunner{}, notes: notes, reacher: next.reacher}

		chunks, standalone := bench.layChunks(pending(), map[string]guardFacts{})

		if shared := len(chunks) > 0; shared != next.shared {
			t.Errorf("%s: shared a build %v, want %v (standalone %d, notes %q)", next.name, shared, next.shared, len(standalone), notes.String())
		}
	}
}

// TestAPackageIsCheckedOnEveryConfirmationAndRetriedOnlyOnADisagreement covers the check that stands
// between a shared build and a reported verdict. Every confirmed member is compared, not only the
// first: the first copy of a chunk is confirmed after its wraps, and a copy that stands for
// something other than its defect must be caught even when every wrap agrees. And a package whose
// confirmations all agree costs nothing more, where one that disagrees has every unconfirmed member
// tried again on its own, with nothing sent before the check.
func TestAPackageIsCheckedOnEveryConfirmationAndRetriedOnlyOnADisagreement(t *testing.T) {
	for _, disagrees := range []bool{false, true} {
		work := &chunkWork{packageDir: "p"}
		for index := range 5 {
			work.members = append(work.members, assignment{index: index, mutant: mutant.Mutant{Site: mutant.Site{Package: "p", Offset: index}}})
		}
		confirming := []assignment{work.members[0], work.members[3]}
		for position := range confirming {
			confirming[position].confirming = true
		}
		checks := newPackageChecks([]*chunkWork{work}, confirming)
		results := make([]mutant.Result, 5)

		var last landing
		for _, member := range work.members {
			last = checks.land(settledTrial{index: member.index, result: mutant.Result{Mutant: member.mutant, Outcome: mutant.Killed}}, results, false)
			if len(last.final) != 0 {
				t.Fatalf("disagrees %v: a shared verdict was sent before its package was checked", disagrees)
			}
		}
		last = checks.land(settledTrial{index: 0, confirming: true, result: mutant.Result{Mutant: work.members[0].mutant, Outcome: mutant.Killed}}, results, false)
		if len(last.final) != 0 {
			t.Fatalf("disagrees %v: verdicts were sent with a confirmation still to land", disagrees)
		}
		later := mutant.Killed
		if disagrees {
			later = mutant.Survived
		}
		last = checks.land(settledTrial{index: 3, confirming: true, result: mutant.Result{Mutant: work.members[3].mutant, Outcome: later}}, results, false)

		var again []int
		for _, member := range last.again {
			again = append(again, member.index)
		}
		switch {
		case !disagrees && (len(last.final) != 5 || len(again) != 0 || len(last.notes) != 0):
			t.Errorf("agreeing confirmations must send all five and retry none, got %d sent, retries %v, notes %q", len(last.final), again, last.notes)
		case disagrees && (!slices.Equal(again, []int{1, 2, 4}) || len(last.final) != 2 || results[3].Outcome != mutant.Survived || len(last.notes) != 1):
			t.Errorf("a later disagreement must keep the confirmed verdicts and retry the rest, got %d sent, retries %v, member 3 %s, notes %q", len(last.final), again, results[3].Outcome, last.notes)
		}
	}
}
