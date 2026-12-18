package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/gurre/mutest/internal/ledger"
	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
	"github.com/gurre/mutest/internal/scorecard"
)

// defectIn is a mutant in package pkg, distinguished by its offset.
func defectIn(pkg string, offset int) mutant.Mutant {
	return mutant.Mutant{
		Site:        mutant.Site{Package: pkg, File: pkg + "/x.go", Line: 1 + offset, Column: 1, Offset: offset, Length: 1},
		Operator:    "arithmetic",
		Original:    "+",
		Replacement: "-",
	}
}

// bookWith opens a ledger holding a suite for each named package and a killed verdict for each
// given defect, all under the fingerprints given.
func bookWith(t *testing.T, prints map[string]ledger.Fingerprint, suites []string, decided []mutant.Mutant) *ledger.Ledger {
	t.Helper()

	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book, err := ledger.Open(path, prints)
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}
	for _, pkg := range suites {
		if err := book.RecordSuite(prints[pkg], scorecard.Suite{Package: pkg, Tests: []string{"TestX"}}); err != nil {
			t.Fatalf("recording a suite: %v", err)
		}
	}
	for _, defect := range decided {
		if err := book.RecordVerdict(prints[defect.Site.Package], mutant.Result{Mutant: defect, Outcome: mutant.Killed, KilledBy: []string{"TestX"}}); err != nil {
			t.Fatalf("recording a verdict: %v", err)
		}
	}

	reopened, err := ledger.Open(path, prints)
	if err != nil {
		t.Fatalf("reopening the ledger: %v", err)
	}

	return reopened
}

// TestSettlingTriesOnlyWhatNothingDecided covers how a sweep splits its defects, one package per
// rule. It exists because each rule guards a different failure: a fully decided package that was
// tried again wastes the sweep, a partly decided one tried in full wastes the -limit session before
// it, a package with no kept baseline reported from verdicts alone has no line in the report, and a
// package with no fingerprint reused on nothing would be a stale verdict.
func TestSettlingTriesOnlyWhatNothingDecided(t *testing.T) {
	prints := map[string]ledger.Fingerprint{"done": "f1", "half": "f2", "nosuite": "f3"}

	accepted := defectIn("done", 9)
	accepted.Accepted = "a reason"
	mutants := []mutant.Mutant{
		defectIn("done", 0), defectIn("done", 1), accepted,
		defectIn("half", 0), defectIn("half", 1),
		defectIn("nosuite", 0),
		defectIn("unknown", 0),
	}
	book := bookWith(t, prints, []string{"done", "half"}, []mutant.Mutant{
		defectIn("done", 0), defectIn("done", 1), defectIn("half", 0), defectIn("nosuite", 0),
	})

	settled := settle(mutants, kept{book: book, prints: prints})

	pending := map[string]int{}
	for _, defect := range settled.pending {
		pending[defect.Site.Package]++
	}
	reused := map[string]int{}
	for _, result := range settled.reused {
		reused[result.Mutant.Site.Package]++
	}

	for pkg, want := range map[string][2]int{
		"done":    {2, 0}, // every verdict and the baseline kept: nothing to try
		"half":    {1, 1}, // the undecided defect is tried, the decided one reused
		"nosuite": {0, 1}, // no baseline kept: tried again in full so the report has one
		"unknown": {0, 1}, // no fingerprint: nothing can be reused
	} {
		if reused[pkg] != want[0] || pending[pkg] != want[1] {
			t.Errorf("%s: reused %d and pending %d, want %d and %d", pkg, reused[pkg], pending[pkg], want[0], want[1])
		}
	}

	if len(settled.accepted) != 1 || settled.accepted[0].Outcome != mutant.Accepted || settled.accepted[0].Detail != "a reason" {
		t.Errorf("want the accepted defect split out with its reason, got %+v", settled.accepted)
	}
	if _, ok := settled.cachedSuites["done"]; !ok {
		t.Error("the fully decided package's baseline must come from the ledger, since nothing will probe it")
	}
	if _, ok := settled.cachedSuites["half"]; ok {
		t.Error("a package the bench probes again must be reported from the fresh baseline, not the kept one")
	}
}

// TestMergingReportsEveryDefectAndKeepsTheFreshBaselines covers the merge. It exists because the
// report's per-package size must count every defect a package has, not only those tried this time,
// and a fresh baseline not kept would make the next sweep probe the package again for nothing.
func TestMergingReportsEveryDefectAndKeepsTheFreshBaselines(t *testing.T) {
	prints := map[string]ledger.Fingerprint{"done": "f1", "half": "f2"}
	mutants := []mutant.Mutant{defectIn("done", 0), defectIn("half", 0), defectIn("half", 1)}
	book := bookWith(t, prints, []string{"done"}, []mutant.Mutant{defectIn("done", 0), defectIn("half", 0)})

	settled := settle(mutants, kept{book: book, prints: prints})
	fresh := []mutant.Result{{Mutant: defectIn("half", 1), Outcome: mutant.Survived}}
	settled.record(fresh[0])

	results, suites := settled.merge(fresh, []scorecard.Suite{{Package: "half", Tests: []string{"TestX"}, Mutants: 1}})

	if len(results) != 3 {
		t.Errorf("want every defect in the report, got %d results", len(results))
	}
	sizes := map[string]int{}
	for _, found := range suites {
		sizes[found.Package] = found.Mutants
	}
	if sizes["done"] != 1 || sizes["half"] != 2 {
		t.Errorf("want each package sized by every defect it has, got %v", sizes)
	}

	// The ledger reads its file once, when it is opened, so what was kept is read by reopening it.
	reopened, err := ledger.Open(book.Path(), prints)
	if err != nil {
		t.Fatalf("reopening: %v", err)
	}
	if _, ok := reopened.Suite("f2", "half"); !ok {
		t.Error("the fresh baseline was not kept for the next sweep")
	}
	if result, ok := reopened.Verdict("f2", defectIn("half", 1)); !ok || result.Outcome != mutant.Survived {
		t.Error("the fresh verdict was not kept for the next sweep")
	}
}

// subjectModule writes a one-package module whose function holds a boundary inside a condition and
// a call statement outside any, and returns its root and the package's defects.
func subjectModule(t *testing.T) (string, []mutant.Mutant) {
	t.Helper()

	root := t.TempDir()
	for name, body := range map[string]string{
		"go.mod":            "module example\n\ngo 1.23\n",
		"subject/s.go":      "package subject\n\nfunc F(a, b int) bool {\n\tg()\n\treturn a < b\n}\n\nfunc g() {}\n",
		"subject/s_test.go": "package subject\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("creating %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}

	enumeration, err := mutation.Enumerate(root, "subject")
	if err != nil {
		t.Fatalf("enumerating: %v", err)
	}

	return root, enumeration.Mutants
}

// TestAPackageThatChangedWhileTheSweepStartedKeepsNothing covers recheck. It exists because the
// trials run on copies taken after the fingerprint and the enumeration, and a verdict about code
// that changed in between, kept under the old fingerprint, comes back as a stale kill when the
// change is reverted.
func TestAPackageThatChangedWhileTheSweepStartedKeepsNothing(t *testing.T) {
	for name, edit := range map[string]func(t *testing.T, root string){
		// The fingerprint moved: what reprint sees differs from what was opened against.
		"fingerprint": func(*testing.T, string) {},
		// The fingerprint agrees but the text a defect replaces is no longer at its offset.
		"offsets": func(t *testing.T, root string) {
			if err := os.WriteFile(filepath.Join(root, "subject", "s.go"), []byte("package subject\n\n// moved\nfunc F(a, b int) bool {\n\tg()\n\treturn a < b\n}\n\nfunc g() {}\n"), 0o600); err != nil {
				t.Fatalf("editing: %v", err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			root, mutants := subjectModule(t)
			prints := map[string]ledger.Fingerprint{"subject": "before"}
			after := prints["subject"]
			if name == "fingerprint" {
				after = "after"
			}
			book := bookWith(t, prints, nil, nil)
			settled := settle(mutants, kept{book: book, prints: prints, reprint: func() (map[string]ledger.Fingerprint, error) {
				return map[string]ledger.Fingerprint{"subject": after}, nil
			}})
			edit(t, root)

			settled.recheck(root)

			if _, known := settled.kept.prints["subject"]; known {
				t.Error("a package that changed under the sweep would still have its verdicts kept")
			}
		})
	}

	// And the control: nothing changed, so everything is kept.
	root, mutants := subjectModule(t)
	prints := map[string]ledger.Fingerprint{"subject": "same"}
	settled := settle(mutants, kept{book: bookWith(t, prints, nil, nil), prints: prints, reprint: func() (map[string]ledger.Fingerprint, error) {
		return map[string]ledger.Fingerprint{"subject": "same"}, nil
	}})
	settled.recheck(root)
	if _, known := settled.kept.prints["subject"]; !known {
		t.Error("a package nothing changed in lost its fingerprint, so nothing would ever be kept")
	}
}

// TestAStoppedSweepForgetsOnlyVerdictsAShareBuildCouldHaveGiven covers forgetUnchecked. It exists
// because the bench checks a shared build's verdicts only after every trial, so a -limit sweep stops
// with some unchecked — and keeping those is a kill nobody verified, while forgetting the verdicts
// of defects that had a build of their own would throw away the -limit session for nothing.
func TestAStoppedSweepForgetsOnlyVerdictsAShareBuildCouldHaveGiven(t *testing.T) {
	root, mutants := subjectModule(t)
	prints := map[string]ledger.Fingerprint{"subject": "one"}
	book := bookWith(t, prints, nil, nil)
	settled := settle(mutants, kept{book: book, prints: prints})

	fresh := make([]mutant.Result, 0, len(mutants))
	for _, defect := range mutants {
		result := mutant.Result{Mutant: defect, Outcome: mutant.Killed}
		fresh = append(fresh, result)
		settled.record(result)
	}

	settled.forgetUnchecked(root, fresh)

	reopened, err := ledger.Open(book.Path(), prints)
	if err != nil {
		t.Fatalf("reopening: %v", err)
	}
	sawShared, sawOwn := false, false
	for _, defect := range mutants {
		_, kept := reopened.Verdict("one", defect)
		inCondition := defect.Operator == "conditional-boundary" || defect.Operator == "negate-conditional"
		switch {
		case inCondition && kept:
			t.Errorf("%s could have shared a build and was kept unchecked", defect)
		case !inCondition && !kept && defect.Operator == "remove-statement":
			t.Errorf("%s had a build of its own and was forgotten", defect)
		}
		sawShared = sawShared || inCondition
		sawOwn = sawOwn || defect.Operator == "remove-statement"
	}
	if !sawShared || !sawOwn {
		t.Fatalf("the fixture must hold both kinds of defect, got %v", mutants)
	}
}
