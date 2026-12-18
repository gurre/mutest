package trial

import (
	"context"
	"testing"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
)

// TestARealSweepOfTheFixtureReachesEveryVerdict covers the whole path a mutant takes through the
// real go command: copy, probe with coverage, settle what the baseline answers, batch, apply,
// test, classify and restore. It is the reference every speed-up of that path is held to, so it
// names one mutant per verdict and the verdict each must get — a kill, a survivor, a mutant that
// does not compile, and a site no test reaches. A change that makes a sweep faster by losing any
// of the four fails here rather than in somebody's report.
func TestARealSweepOfTheFixtureReachesEveryVerdict(t *testing.T) {
	if testing.Short() {
		t.Skip("runs the go command against a generated module")
	}

	shape := fixtureShape{packages: 2, shared: true}
	root := t.TempDir()
	writeFixture(t, root, shape, 0)

	type expectation struct {
		function, operator, original string
		outcome                      mutant.Outcome
	}
	expectations := []expectation{
		{"Clamp", "negate-conditional", "<", mutant.Killed},
		{"Clamp", "conditional-boundary", ">", mutant.Survived},
		{"Repeat", "argument-swap", "word, count", mutant.Invalid},
		{"Unused", "negate-conditional", ">", mutant.Unreached},
		{"Total", "arithmetic-assign", "+=", mutant.Killed},
	}

	// The same expectations in both packages, so the two are batched into shared invocations and
	// each verdict has to be attributed to the right one of them.
	var mutants []mutant.Mutant
	var wanted []mutant.Outcome
	for index := range shape.packages {
		found, err := mutation.Generate(root, fixturePackage(index))
		if err != nil {
			t.Fatalf("enumerating the fixture must succeed, got error: %v", err)
		}
		for _, expected := range expectations {
			matched := false
			for _, candidate := range found {
				if candidate.Site.Func == expected.function && candidate.Operator == expected.operator && candidate.Original == expected.original {
					mutants = append(mutants, candidate)
					wanted = append(wanted, expected.outcome)
					matched = true

					break
				}
			}
			if !matched {
				t.Fatalf("the fixture must hold a %s mutant of %q in %s; the enumerator or the fixture changed", expected.operator, expected.original, expected.function)
			}
		}
	}

	bench, err := NewBench(context.Background(), Options{
		Source:  root,
		Scratch: t.TempDir(),
		Width:   2,
		Batch:   8,
	})
	if err != nil {
		t.Fatalf("preparing the bench must succeed, got error: %v", err)
	}
	t.Cleanup(func() { _ = bench.Close() })

	results, _ := bench.Run(context.Background(), mutants, nil)

	if err := bench.Fault(); err != nil {
		t.Fatalf("the sweep must run to the end, got fault: %v", err)
	}
	for index, result := range results {
		if result.Outcome != wanted[index] {
			t.Errorf("%s: got %s (%s), want %s", result.Mutant, result.Outcome, result.Detail, wanted[index])
		}
	}
}
