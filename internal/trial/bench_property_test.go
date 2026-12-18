package trial

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/gurre/mutest/internal/coverage"
	"github.com/gurre/mutest/internal/mutant"
)

// runPackageNames are the packages a generated sweep spreads its mutants over.
var runPackageNames = []string{"p0", "p1", "p2", "p3", "p4"}

// runSource is the one file each generated package holds. Five lines, so a coverage block can
// leave some of them unreached.
func runSource(name string) string {
	return "package " + name + "\n\nfunc F() int {\n\treturn 1\n}\n"
}

// scriptedTester answers each package with a stated report, and checks on every invocation what
// the bench promised about the copy it was handed: every package named carries exactly one of its
// own mutants, every package not named is untouched, and no two named packages are linked.
type scriptedTester struct {
	mu         sync.Mutex
	reports    map[string]Report
	original   map[string]string
	allowed    map[string]map[string]bool
	grouping   Grouper
	cancelAt   int
	cancel     context.CancelFunc
	calls      int
	violations []string
}

func (s *scriptedTester) Test(_ context.Context, moduleDir string, packages []string) Reports {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.calls++

	named := map[string]bool{}
	for position, name := range packages {
		if named[name] {
			s.violations = append(s.violations, fmt.Sprintf("invocation %d names %s twice", s.calls, name))
		}
		named[name] = true
		for _, other := range packages[:position] {
			if s.grouping == nil || !s.grouping.Independent(other, name) {
				s.violations = append(s.violations, fmt.Sprintf("invocation %d holds %s and %s, which may not share one", s.calls, other, name))
			}
		}
	}

	for name, original := range s.original {
		body, err := os.ReadFile(filepath.Join(moduleDir, name, "source.go"))
		if err != nil {
			s.violations = append(s.violations, fmt.Sprintf("reading %s mid-trial: %v", name, err))

			continue
		}
		switch {
		case named[name] && !s.allowed[name][string(body)]:
			s.violations = append(s.violations, fmt.Sprintf("invocation %d tested %s without one of its own mutants applied:\n%s", s.calls, name, body))
		case !named[name] && string(body) != original:
			s.violations = append(s.violations, fmt.Sprintf("invocation %d left %s mutated though it was not tested:\n%s", s.calls, name, body))
		}
	}

	if s.calls == s.cancelAt && s.cancel != nil {
		s.cancel()
	}

	reports := Reports{}
	for _, name := range packages {
		if report, ok := s.reports[name]; ok {
			reports[name] = report
		}
	}

	return reports
}

// scriptedProber answers each package with a stated baseline and counts how often it was asked.
type scriptedProber struct {
	mu        sync.Mutex
	baselines map[string]Baseline
	asked     map[string]int
	// largest is the most requests one call carried.
	largest int
}

func (s *scriptedProber) Probe(_ context.Context, _ string, requests []ProbeRequest) []Baseline {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.largest = max(s.largest, len(requests))
	baselines := make([]Baseline, 0, len(requests))
	for _, request := range requests {
		s.asked[request.TestPackage]++
		baselines = append(baselines, s.baselines[request.TestPackage])
	}

	return baselines
}

// scriptedTypechecker rejects a stated set of mutants and records what it was asked about.
type scriptedTypechecker struct {
	rejected map[mutant.Mutant]bool
	asked    []mutant.Mutant
}

func (s *scriptedTypechecker) Reject(_ context.Context, mutants []mutant.Mutant) []string {
	s.asked = append(s.asked, mutants...)
	reasons := make([]string, len(mutants))
	for index, candidate := range mutants {
		if s.rejected[candidate] {
			reasons[index] = "stated"
		}
	}

	return reasons
}

// runScenario is one generated sweep.
type runScenario struct {
	packages   []string
	mutants    []mutant.Mutant
	baselines  map[string]Baseline
	reports    map[string]Report
	width      int
	batch      int
	probeBatch int
	grouping   Grouper
	cancelAt   int
	rejected   map[mutant.Mutant]bool
}

// drawRunScenario draws packages, mutants that may or may not fit their file, a baseline and a
// trial report per package, a width, a batch size, a linking mode and whether to interrupt.
func drawRunScenario(t *rapid.T) runScenario {
	scenario := runScenario{
		packages:   rapid.SliceOfNDistinct(rapid.SampledFrom(runPackageNames), 1, len(runPackageNames), rapid.ID[string]).Draw(t, "packages"),
		baselines:  map[string]Baseline{},
		reports:    map[string]Report{},
		width:      rapid.IntRange(1, 3).Draw(t, "width"),
		batch:      rapid.IntRange(1, 4).Draw(t, "batch"),
		probeBatch: rapid.IntRange(1, 4).Draw(t, "probe batch"),
		cancelAt:   rapid.IntRange(0, 6).Draw(t, "cancel at invocation"),
		rejected:   map[mutant.Mutant]bool{},
	}

	for _, name := range scenario.packages {
		source := runSource(name)
		for index := range rapid.IntRange(0, 4).Draw(t, name+" mutants") {
			label := fmt.Sprintf("%s mutant %d", name, index)
			// Up to three bytes past the end, so some mutants cannot be applied at all.
			offset := rapid.IntRange(0, len(source)+3).Draw(t, label+" offset")
			length := rapid.IntRange(0, 3).Draw(t, label+" length")
			scenario.mutants = append(scenario.mutants, mutant.Mutant{
				Site: mutant.Site{
					Package: name,
					File:    name + "/source.go",
					Line:    1 + strings.Count(source[:min(offset, len(source))], "\n"),
					Column:  1,
					Offset:  offset,
					Length:  length,
				},
				Operator:    "generated",
				Replacement: rapid.SampledFrom([]string{"", "X", "YZ"}).Draw(t, label+" replacement"),
			})
			if rapid.IntRange(0, 3).Draw(t, label+" rejected") == 0 {
				scenario.rejected[scenario.mutants[len(scenario.mutants)-1]] = true
			}
		}

		baseline := Baseline{Report: drawReport(t)}
		baseline.Failed = nil
		if rapid.Bool().Draw(t, name+" refused") {
			baseline.ToolchainFailure = "go: refused"
		}
		if rapid.Bool().Draw(t, name+" partly unreached") {
			first := rapid.IntRange(1, 5).Draw(t, name+" unreached from")
			profile, err := coverage.Parse(strings.NewReader(fmt.Sprintf("mode: set\nexample/%s/source.go:%d.1,%d.1 1 0\n", name, first, first+1)), "example")
			if err != nil {
				t.Fatalf("parsing the profile must succeed, got error: %v", err)
			}
			baseline.Coverage = profile
		}
		scenario.baselines[name] = baseline

		// Some packages the invocation reaches no verdict about at all.
		if rapid.IntRange(0, 4).Draw(t, name+" unreported") > 0 {
			report := drawReport(t)
			report.FailedBuild = ""
			scenario.reports[name] = report
		}
	}

	switch rapid.SampledFrom([]string{"none", "nothing linked", "random"}).Draw(t, "linking") {
	case "nothing linked":
		scenario.grouping = nothingLinked
	case "random":
		links := map[string]map[string]bool{}
		for _, from := range runPackageNames {
			links[from] = map[string]bool{}
			for _, to := range runPackageNames {
				links[from][to] = rapid.Bool().Draw(t, "link "+from+"->"+to)
			}
		}
		scenario.grouping = statedGrouper{links: links}
	}

	return scenario
}

// expected is the result a mutant must get, read from the rules each one has its own test for: the
// baseline first, then whether the edit fits the file, then the package's own report.
func (s runScenario) expected(candidate mutant.Mutant) mutant.Outcome {
	if outcome, _, decided := verdictFromBaseline(s.baselines[candidate.Site.Package], candidate); decided {
		return outcome
	}
	if s.rejected[candidate] {
		return mutant.Invalid
	}
	if candidate.Site.Offset+candidate.Site.Length > len(runSource(candidate.Site.Package)) {
		return mutant.Errored
	}
	report, reported := s.reports[candidate.Site.Package]
	if !reported {
		return mutant.Errored
	}

	return outcomeOf(report)
}

// sameTree reports the first file under copied that differs from source, or "" when none does.
func sameTree(source, copied string) string {
	difference := ""
	_ = filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() || difference != "" {
			return err
		}
		relative, _ := filepath.Rel(source, path)
		want, _ := os.ReadFile(path)
		got, readErr := os.ReadFile(filepath.Join(copied, relative))
		if readErr != nil || !bytes.Equal(want, got) {
			difference = relative
		}

		return nil
	})

	return difference
}

// TestARunSettlesEveryMutantByTheRulesAndLeavesEveryCopyAsItFoundIt covers Run end to end without a
// toolchain: everything a speed-up of the dispatch could get wrong. For random packages, mutants,
// baselines, reports, widths, batch sizes, link graphs and interruptions it checks that every
// mutant gets exactly one result in the order given, that the result follows the baseline and then
// its own package's report, that each invocation sees exactly its own mutants applied and nothing
// else, that no linked packages share one, that every module copy ends byte-identical to the
// source, and that an interrupted sweep says so instead of leaving a result empty.
func TestARunSettlesEveryMutantByTheRulesAndLeavesEveryCopyAsItFoundIt(t *testing.T) {
	outer := t

	rapid.Check(t, func(t *rapid.T) {
		scenario := drawRunScenario(t)

		root := outer.TempDir()
		if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example\n\ngo 1.23\n"), 0o600); err != nil {
			t.Fatalf("writing go.mod must succeed, got error: %v", err)
		}
		tester := &scriptedTester{
			reports:  scenario.reports,
			original: map[string]string{},
			allowed:  map[string]map[string]bool{},
			grouping: scenario.grouping,
			cancelAt: scenario.cancelAt,
		}
		for _, name := range scenario.packages {
			if err := os.MkdirAll(filepath.Join(root, name), 0o750); err != nil {
				t.Fatalf("creating %s must succeed, got error: %v", name, err)
			}
			if err := os.WriteFile(filepath.Join(root, name, "source.go"), []byte(runSource(name)), 0o600); err != nil {
				t.Fatalf("writing %s must succeed, got error: %v", name, err)
			}
			tester.original[name] = runSource(name)
			tester.allowed[name] = map[string]bool{}
		}
		for _, candidate := range scenario.mutants {
			if mutated, err := candidate.Apply([]byte(runSource(candidate.Site.Package))); err == nil {
				tester.allowed[candidate.Site.Package][string(mutated)] = true
			}
		}
		prober := &scriptedProber{baselines: scenario.baselines, asked: map[string]int{}}
		typechecker := &scriptedTypechecker{rejected: scenario.rejected}

		bench, err := NewBench(context.Background(), Options{
			Source:      root,
			Scratch:     outer.TempDir(),
			Width:       scenario.width,
			Tester:      tester,
			Prober:      prober,
			Typechecker: typechecker,
		})
		if err != nil {
			t.Fatalf("preparing the bench must succeed, got error: %v", err)
		}
		defer bench.Close()
		bench.batch, bench.grouping, bench.probeBatch = scenario.batch, scenario.grouping, scenario.probeBatch

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		tester.cancel = cancel

		var observed struct {
			sync.Mutex
			done  map[int]bool
			wrong []string
		}
		observed.done = map[int]bool{}
		results, summaries := bench.Run(ctx, scenario.mutants, func(done, total int, _ mutant.Result) {
			observed.Lock()
			defer observed.Unlock()
			if total != len(scenario.mutants) || observed.done[done] {
				observed.wrong = append(observed.wrong, fmt.Sprintf("observer told %d of %d, twice or against the wrong total", done, total))
			}
			observed.done[done] = true
		})

		for _, wrong := range observed.wrong {
			t.Fatalf("%s", wrong)
		}
		for _, violation := range tester.violations {
			t.Fatalf("%s", violation)
		}
		for _, copied := range bench.copies {
			if differs := sameTree(root, copied); differs != "" {
				t.Fatalf("the copy at %s still differs from the source in %s after the sweep", copied, differs)
			}
		}
		// A sweep knows a package only through its mutants, so one with none is neither probed nor
		// summarised.
		mutated := map[string]bool{}
		for _, candidate := range scenario.mutants {
			mutated[candidate.Site.Package] = true
		}
		for _, name := range scenario.packages {
			if want := map[bool]int{true: 1}[mutated[name]]; prober.asked[name] != want {
				t.Fatalf("%s was probed %d times, want %d", name, prober.asked[name], want)
			}
		}
		for _, asked := range typechecker.asked {
			if _, _, decided := verdictFromBaseline(scenario.baselines[asked.Site.Package], asked); decided {
				t.Fatalf("the typechecker was asked about %v, which the baseline had already settled", asked)
			}
		}
		if prober.largest > scenario.probeBatch {
			t.Fatalf("a probe carried %d packages, more than the probe batch of %d", prober.largest, scenario.probeBatch)
		}
		if len(summaries) != len(mutated) {
			t.Fatalf("got %d package summaries for %d mutated packages", len(summaries), len(mutated))
		}
		if len(results) != len(scenario.mutants) {
			t.Fatalf("got %d results for %d mutants", len(results), len(scenario.mutants))
		}

		interrupted := ctx.Err() != nil
		for index, result := range results {
			candidate := scenario.mutants[index]
			if result.Mutant != candidate {
				t.Fatalf("result %d belongs to %v, want %v", index, result.Mutant, candidate)
			}
			want := scenario.expected(candidate)
			switch {
			case result.Outcome == want:
			case interrupted && result.Outcome == mutant.Errored:
				// Never tried, or tried while the sweep was being torn down.
			default:
				t.Fatalf("mutant %d at offset %s got %s, want %s (interrupted %v)", index, strconv.Itoa(candidate.Site.Offset), result.Outcome, want, interrupted)
			}
		}

		if interrupted != (bench.Fault() != nil) {
			t.Fatalf("interrupted %v but fault %v", interrupted, bench.Fault())
		}
		if !interrupted && len(observed.done) != len(scenario.mutants) {
			t.Fatalf("observer heard about %d of %d settled mutants", len(observed.done), len(scenario.mutants))
		}
		if invocations := tester.calls; invocations > len(scenario.mutants) {
			t.Fatalf("%d invocations for %d mutants: more than one per mutant", invocations, len(scenario.mutants))
		}
	})
}
