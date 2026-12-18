package trial

import (
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/gurre/mutest/internal/coverage"
	"github.com/gurre/mutest/internal/mutant"
)

// drawReport draws every combination of the flags a test report can carry, with a few failing
// names, so the precedence between them is exercised rather than the one ordering an example picks.
func drawReport(t *rapid.T) Report {
	return Report{
		Failed:        rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"TestA", "TestB", "TestC/sub"}), 0, 3, rapid.ID[string]).Draw(t, "failed"),
		CompileFailed: rapid.Bool().Draw(t, "compile failed"),
		NoTestFiles:   rapid.Bool().Draw(t, "no test files"),
		TimedOut:      rapid.Bool().Draw(t, "timed out"),
		Passed:        rapid.Bool().Draw(t, "passed"),
	}
}

// TestOutcomeOfFollowsTheDecisionTable covers the order outcomeOf checks a report's flags in. Each
// flag is checked before the one that would otherwise swallow it, and getting that order wrong is
// silent: a build failure read as a kill is a defect never tried counted as caught. The table here
// is stated as what each outcome requires, not as the chain the implementation walks.
func TestOutcomeOfFollowsTheDecisionTable(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		report := drawReport(t)

		got := outcomeOf(report)

		var want mutant.Outcome
		switch {
		case report.CompileFailed:
			want = mutant.Invalid
		case report.NoTestFiles:
			want = mutant.Untested
		case report.TimedOut:
			want = mutant.TimedOut
		case report.Passed:
			want = mutant.Survived
		default:
			want = mutant.Killed
		}
		if got != want {
			t.Fatalf("outcomeOf(%+v) = %s, want %s", report, got, want)
		}

		// The same table read the other way: a run that compiled nothing or ran nothing can never
		// be credited to the suite, and a survivor needs a run that compiled, ran and passed.
		if (report.CompileFailed || report.NoTestFiles) && got.Caught() {
			t.Fatalf("a report that ran no test was scored as caught: %+v -> %s", report, got)
		}
		if got == mutant.Survived && (report.CompileFailed || report.NoTestFiles || report.TimedOut || !report.Passed) {
			t.Fatalf("a survivor was read from a run that did not compile, run and pass: %+v", report)
		}
	})
}

// TestTheBaselineSettlesExactlyWhatItCanAnswer covers verdictFromBaseline's precedence. A mutant
// settled by the wrong rule is reported under the wrong remedy, and one settled when the baseline
// could not answer is a trial skipped whose verdict was invented. The rules are written as the
// conditions each verdict needs, so a reordering in the implementation shows up as a disagreement.
func TestTheBaselineSettlesExactlyWhatItCanAnswer(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		baseline := Baseline{Report: drawReport(t)}
		if rapid.Bool().Draw(t, "toolchain refused") {
			baseline.ToolchainFailure = "go: refused\nadvice that follows"
		}
		reached := rapid.Bool().Draw(t, "reached")
		if !reached {
			baseline.Coverage = nothingReached(t)
		}
		candidate := aMutant()

		outcome, detail, decided := verdictFromBaseline(baseline, candidate)

		refused := baseline.ToolchainFailure != ""
		broken := !refused && baseline.CompileFailed
		empty := !refused && !broken && baseline.NoTestFiles
		failing := !refused && !broken && !empty && !baseline.Passed
		unreached := !refused && !broken && !empty && !failing && !reached

		switch {
		case refused:
			if outcome != mutant.Unmeasured || detail != "the go command could not run the tests: go: refused" {
				t.Fatalf("a refused invocation must be unmeasured with its first line quoted, got %s %q", outcome, detail)
			}
		case broken:
			if outcome != mutant.Unmeasured || detail != "the package does not build" {
				t.Fatalf("a package that does not build must be unmeasured, got %s %q", outcome, detail)
			}
		case empty:
			if outcome != mutant.Untested {
				t.Fatalf("a package with no test files must be untested, got %s", outcome)
			}
		case failing:
			if outcome != mutant.Unmeasured {
				t.Fatalf("a suite already failing must be unmeasured, got %s", outcome)
			}
			for _, name := range baseline.Failed {
				if !strings.Contains(detail, name) {
					t.Fatalf("an already failing suite must name %s in %q", name, detail)
				}
			}
		case unreached:
			if outcome != mutant.Unreached {
				t.Fatalf("a site no test runs must be unreached, got %s", outcome)
			}
		}

		settles := refused || broken || empty || failing || unreached
		if decided != settles {
			t.Fatalf("decided = %v, want %v for %+v reached=%v", decided, settles, baseline.Report, reached)
		}
		if decided && outcome.Caught() {
			t.Fatalf("the baseline alone credited the suite with a catch: %s", outcome)
		}
	})
}

// TestAVerdictIsReadOnlyFromItsOwnPackagesReport covers verdict, which turns one invocation's
// reports into one mutant's result. A package the invocation said nothing about must be errored
// rather than read as a pass or a fail, the tests that failed are named only on a catch, and a
// build failure blamed on another member of the batch stops the sweep instead of scoring anything.
func TestAVerdictIsReadOnlyFromItsOwnPackagesReport(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		own := "subject"
		neighbour := "neighbour"
		report := drawReport(t)
		reported := rapid.Bool().Draw(t, "reported")
		blamesNeighbour := report.CompileFailed && rapid.Bool().Draw(t, "blames neighbour")
		if blamesNeighbour {
			report.FailedBuild = neighbour
		}

		reports := Reports{}
		if reported {
			reports[own] = report
		}
		bench := &Bench{}

		result := bench.verdict(aMutant(), own, []string{own, neighbour}, reports)

		switch {
		case !reported:
			if result.Outcome != mutant.Errored || bench.Fault() != nil {
				t.Fatalf("an unreported package must be errored without stopping the sweep, got %s fault %v", result.Outcome, bench.Fault())
			}
		case blamesNeighbour:
			if result.Outcome != mutant.Errored || bench.Fault() == nil {
				t.Fatalf("a build failure blamed on a batch neighbour must stop the sweep, got %s fault %v", result.Outcome, bench.Fault())
			}
		default:
			if result.Outcome != outcomeOf(report) {
				t.Fatalf("verdict = %s, want outcomeOf = %s", result.Outcome, outcomeOf(report))
			}
			if result.Outcome.Caught() && !slices.Equal(result.KilledBy, report.Failed) {
				t.Fatalf("a catch must name the tests that failed, got %v want %v", result.KilledBy, report.Failed)
			}
			if !result.Outcome.Caught() && len(result.KilledBy) > 0 {
				t.Fatalf("only a catch names killing tests, got %v on %s", result.KilledBy, result.Outcome)
			}
			if bench.Fault() != nil {
				t.Fatalf("a sound batch must not stop the sweep, got %v", bench.Fault())
			}
		}
	})
}

// nothingReached is a profile in which no test runs any line of the subject file that aMutant sits
// in, parsed by the real parser so the double cannot disagree with the format the go tool writes.
func nothingReached(t *rapid.T) coverage.Profile {
	profile, err := coverage.Parse(strings.NewReader("mode: set\nexample/subject/subject.go:1.1,9.1 1 0\n"), "example")
	if err != nil {
		t.Fatalf("parsing the profile must succeed, got error: %v", err)
	}

	return profile
}
