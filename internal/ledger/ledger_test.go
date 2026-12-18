package ledger

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/scorecard"
)

// defectAt is a mutant in package pkg, distinguished by its offset.
func defectAt(pkg string, offset int) mutant.Mutant {
	return mutant.Mutant{
		Site:        mutant.Site{Package: pkg, File: pkg + "/x.go", Line: 1 + offset, Column: 1, Offset: offset, Length: 1},
		Operator:    "arithmetic",
		Original:    "+",
		Replacement: "-",
		Line:        "a + b",
	}
}

// openAt opens the ledger at path, failing the test on error.
func openAt(t interface {
	Fatalf(string, ...any)
}, path string, current map[string]Fingerprint,
) *Ledger {
	book, err := Open(path, current)
	if err != nil {
		t.Fatalf("opening the ledger: %v", err)
	}

	return book
}

// TestAVerdictRecordedIsReadBackUnderItsFingerprintOnly covers the round trip and the one rule the
// whole cache rests on. It exists because a verdict read back under a different fingerprint is a
// verdict about code that is no longer there — a stale kill hiding a survivor.
func TestAVerdictRecordedIsReadBackUnderItsFingerprintOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book := openAt(t, path, map[string]Fingerprint{})

	defect := defectAt("a", 3)
	recorded := mutant.Result{Mutant: defect, Outcome: mutant.Killed, KilledBy: []string{"TestA"}}
	if err := book.RecordVerdict("one", recorded); err != nil {
		t.Fatalf("recording: %v", err)
	}
	if err := book.RecordSuite("one", scorecard.Suite{Package: "a", Tests: []string{"TestA"}, Mutants: 1}); err != nil {
		t.Fatalf("recording the suite: %v", err)
	}

	reopened := openAt(t, path, map[string]Fingerprint{"a": "one"})
	got, ok := reopened.Verdict("one", defect)
	if !ok || !reflect.DeepEqual(got, recorded) {
		t.Errorf("want %+v back under its fingerprint, got %+v (found %v)", recorded, got, ok)
	}
	if _, ok := reopened.Verdict("two", defect); ok {
		t.Error("a verdict was read back under a fingerprint it was not recorded with")
	}
	if found, ok := reopened.Suite("one", "a"); !ok || found.Mutants != 1 {
		t.Errorf("the suite was not read back: %+v, %v", found, ok)
	}
}

// TestOnlyVerdictsTheFingerprintDecidesAreKept covers Cacheable. It exists because an errored or
// unmeasured result is a fact about one sweep's machine — an interrupt, a failing baseline — and
// reusing one would report an interruption as a verdict forever.
func TestOnlyVerdictsTheFingerprintDecidesAreKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book := openAt(t, path, map[string]Fingerprint{})

	for offset, outcome := range mutant.AllOutcomes {
		if err := book.RecordVerdict("one", mutant.Result{Mutant: defectAt("a", offset), Outcome: outcome}); err != nil {
			t.Fatalf("recording: %v", err)
		}
	}
	if err := book.RecordSuite("one", scorecard.Suite{Package: "b", Failure: "the tests were already failing"}); err != nil {
		t.Fatalf("recording the suite: %v", err)
	}

	reopened := openAt(t, path, map[string]Fingerprint{})
	for offset, outcome := range mutant.AllOutcomes {
		_, ok := reopened.Verdict("one", defectAt("a", offset))
		want := outcome != mutant.Errored && outcome != mutant.Unmeasured && outcome != mutant.Accepted
		if ok != want {
			t.Errorf("%s: kept=%v, want %v", outcome, ok, want)
		}
	}
	if _, ok := reopened.Suite("one", "b"); ok {
		t.Error("a suite that could not be measured was kept, so its package would never be measured again")
	}
}

// TestOpeningDropsOnlyWhatThisSweepKnowsIsStale covers compaction, as a property over random
// histories. It exists because compaction is the one place the ledger deletes: dropping a current
// verdict costs a trial, but keeping a stale one under a reused fingerprint would be wrong — and
// dropping another package's verdicts because this sweep did not look at it would make every
// -packages sweep forget the rest of the module.
func TestOpeningDropsOnlyWhatThisSweepKnowsIsStale(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		dir, err := os.MkdirTemp("", "mutest-ledger-*")
		if err != nil {
			t.Fatalf("creating a directory: %v", err)
		}
		defer os.RemoveAll(dir) //nolint:errcheck // a temporary directory
		path := filepath.Join(dir, "verdicts.jsonl")

		packages := []string{"a", "b", "c"}
		prints := []Fingerprint{"one", "two"}
		book := openAt(t, path, map[string]Fingerprint{})

		// reference is the fold: the latest outcome per (fingerprint, defect).
		type id struct {
			print  Fingerprint
			pkg    string
			offset int
		}
		reference := map[id]mutant.Outcome{}
		writes := rapid.IntRange(0, 30).Draw(t, "writes")
		for range writes {
			which := id{
				print:  rapid.SampledFrom(prints).Draw(t, "print"),
				pkg:    rapid.SampledFrom(packages).Draw(t, "package"),
				offset: rapid.IntRange(0, 3).Draw(t, "offset"),
			}
			outcome := rapid.SampledFrom([]mutant.Outcome{mutant.Killed, mutant.Survived, mutant.Unreached}).Draw(t, "outcome")
			if err := book.RecordVerdict(which.print, mutant.Result{Mutant: defectAt(which.pkg, which.offset), Outcome: outcome}); err != nil {
				t.Fatalf("recording: %v", err)
			}
			reference[which] = outcome
		}

		current := map[string]Fingerprint{}
		for _, pkg := range packages {
			if rapid.Bool().Draw(t, "named "+pkg) {
				current[pkg] = rapid.SampledFrom(prints).Draw(t, "current "+pkg)
			}
		}

		compacted := openAt(t, path, current)
		// Opening twice more with nothing named must change nothing: compaction is idempotent.
		again := openAt(t, path, map[string]Fingerprint{})

		for which, outcome := range reference {
			now, named := current[which.pkg]
			wantKept := !named || now == which.print
			for name, opened := range map[string]*Ledger{"compacted": compacted, "reopened": again} {
				got, ok := opened.Verdict(which.print, defectAt(which.pkg, which.offset))
				if ok != wantKept {
					t.Fatalf("%s: %+v kept=%v, want %v under current %v", name, which, ok, wantKept, current)
				}
				if ok && got.Outcome != outcome {
					t.Fatalf("%s: %+v reads %s, want the latest, %s", name, which, got.Outcome, outcome)
				}
			}
		}
	})
}

// TestATornLastLineCostsOneVerdictNotTheLedger covers a sweep killed while writing. It exists
// because a kill mid-line is the ordinary way a sweep ends under -limit or a closed terminal, and
// refusing to open the ledger then would throw away every verdict before it.
func TestATornLastLineCostsOneVerdictNotTheLedger(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book := openAt(t, path, map[string]Fingerprint{})
	if err := book.RecordVerdict("one", mutant.Result{Mutant: defectAt("a", 0), Outcome: mutant.Survived}); err != nil {
		t.Fatalf("recording: %v", err)
	}

	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatalf("opening to tear: %v", err)
	}
	if _, err := file.WriteString(`{"kind":"verdict","fingerprint":"one","result":{"mut`); err != nil {
		t.Fatalf("tearing: %v", err)
	}
	if err := file.Close(); err != nil {
		t.Fatalf("closing: %v", err)
	}

	reopened := openAt(t, path, map[string]Fingerprint{})
	if got, ok := reopened.Verdict("one", defectAt("a", 0)); !ok || got.Outcome != mutant.Survived {
		t.Errorf("the whole line before the torn one was lost: %+v, %v", got, ok)
	}

	content, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading back: %v", err)
	}
	if bytes.Contains(content, []byte(`"result":{"mut`+"\n")) || !bytes.HasSuffix(content, []byte("\n")) {
		t.Errorf("compaction kept the torn line, so the next append would be glued onto it:\n%s", content)
	}
}

// TestConcurrentSweepsLoseNoVerdict covers two sweeps of one module, or two workers of one sweep,
// appending at once. It exists because another agent's sweep may share this ledger, and an
// interleaved write is two verdicts lost and a torn line.
func TestConcurrentSweepsLoseNoVerdict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	const writers, each = 8, 40

	var group sync.WaitGroup
	for writer := range writers {
		book := openAt(t, path, map[string]Fingerprint{})
		group.Add(1)
		go func() {
			defer group.Done()
			for index := range each {
				result := mutant.Result{Mutant: defectAt(fmt.Sprintf("p%d", writer), index), Outcome: mutant.Killed, Detail: strings.Repeat("x", 3000)}
				if err := book.RecordVerdict("one", result); err != nil {
					t.Errorf("recording: %v", err)
				}
			}
		}()
	}
	group.Wait()

	reopened := openAt(t, path, map[string]Fingerprint{})
	for writer := range writers {
		for index := range each {
			if _, ok := reopened.Verdict("one", defectAt(fmt.Sprintf("p%d", writer), index)); !ok {
				t.Errorf("writer %d's verdict %d was lost", writer, index)
			}
		}
	}
}

// TestTheLocationIsPerModuleAndUnderTheCacheHome covers Location. It exists because two modules
// sharing one ledger would compact each other's verdicts away, and one written into the user's real
// cache from a test would be found by their next sweep.
func TestTheLocationIsPerModuleAndUnderTheCacheHome(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", home)

	first, err := Location("/a/module")
	if err != nil {
		t.Fatalf("locating: %v", err)
	}
	second, err := Location("/another/module")
	if err != nil {
		t.Fatalf("locating: %v", err)
	}

	if first == second {
		t.Error("two modules share one ledger")
	}
	if !strings.HasPrefix(first, filepath.Join(home, "mutest", "verdicts")+string(filepath.Separator)) {
		t.Errorf("want the ledger under %s, got %s", filepath.Join(home, "mutest", "verdicts"), first)
	}
}

// FuzzParseEntries covers the ledger reader on arbitrary bytes. It exists because the file is
// written by whatever builds of mutest a machine has run and torn by whatever killed them, and must
// never stop a sweep — and every entry it does accept must survive being written back out.
func FuzzParseEntries(f *testing.F) {
	valid, err := encode(verdict{Fingerprint: "one", Result: mutant.Result{Mutant: defectAt("a", 1), Outcome: mutant.Killed}})
	if err != nil {
		f.Fatalf("encoding a seed: %v", err)
	}
	validSuite, err := encode(suite{Fingerprint: "one", Suite: scorecard.Suite{Package: "a"}})
	if err != nil {
		f.Fatalf("encoding a seed: %v", err)
	}
	f.Add(valid)
	f.Add(append(slicesClone(valid), validSuite...))
	f.Add(valid[:len(valid)/2])
	f.Add([]byte(`{"kind":"verdict","fingerprint":"one","suite":{}}` + "\n"))
	f.Add([]byte("\n\n{}\n"))

	f.Fuzz(func(t *testing.T, content []byte) {
		entries, err := parseEntries(bytes.NewReader(content))
		if err != nil {
			t.Fatalf("reading from memory cannot fail, got %v", err)
		}
		for _, recorded := range entries {
			line, err := encode(recorded)
			if err != nil {
				t.Fatalf("an entry that was read could not be written: %v", err)
			}
			back, ok := decode(line)
			if !ok || !reflect.DeepEqual(normalised(back), normalised(recorded)) {
				t.Fatalf("an entry did not survive a round trip:\n%#v\n%#v", recorded, back)
			}
		}
	})
}

func slicesClone(in []byte) []byte {
	return append([]byte{}, in...)
}

// normalised re-encodes an entry, so a nil slice and an empty one compare alike: JSON cannot tell
// them apart and neither can anything that reads the ledger.
func normalised(recorded entry) string {
	line, err := encode(recorded)
	if err != nil {
		return err.Error()
	}

	return string(line)
}

// TestADistrustedVerdictIsWithdrawnByWhatReplacedIt covers tombstones. It exists because the bench
// replaces a verdict it came to distrust with an errored retry or an abandoned one, and if only
// reusable outcomes were written the distrusted kill would stay the latest word and be reused.
func TestADistrustedVerdictIsWithdrawnByWhatReplacedIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book := openAt(t, path, map[string]Fingerprint{})
	defect := defectAt("a", 0)

	if err := book.RecordVerdict("one", mutant.Result{Mutant: defect, Outcome: mutant.Killed}); err != nil {
		t.Fatalf("recording: %v", err)
	}
	if err := book.RecordVerdict("one", mutant.Result{Mutant: defect, Outcome: mutant.Errored, Detail: "retry interrupted"}); err != nil {
		t.Fatalf("recording the retry: %v", err)
	}
	if _, ok := openAt(t, path, map[string]Fingerprint{}).Verdict("one", defect); ok {
		t.Error("a kill replaced by an errored retry was reused")
	}

	if err := book.RecordVerdict("one", mutant.Result{Mutant: defect, Outcome: mutant.Survived}); err != nil {
		t.Fatalf("recording: %v", err)
	}
	if err := book.RecordVerdict("one", mutant.Result{Mutant: defect, Outcome: mutant.Errored, Detail: "the sweep ended before this defect was tried again on its own"}); err != nil {
		t.Fatalf("recording the abandoned retry: %v", err)
	}
	if _, ok := openAt(t, path, map[string]Fingerprint{}).Verdict("one", defect); ok {
		t.Error("a survivor replaced by an abandoned retry was reused")
	}

	// And the reverse: a reusable verdict after a withdrawn one is reused, so withdrawal is not
	// permanent for the defect.
	if err := book.RecordVerdict("one", mutant.Result{Mutant: defect, Outcome: mutant.Killed}); err != nil {
		t.Fatalf("recording: %v", err)
	}
	if got, ok := openAt(t, path, map[string]Fingerprint{}).Verdict("one", defect); !ok || got.Outcome != mutant.Killed {
		t.Errorf("a verdict recorded after a withdrawal was not reused: %+v, %v", got, ok)
	}
}

// TestAnAbandonedRewriteIsRemoved covers a sweep killed between writing a rewrite and renaming it.
// It exists because nothing else ever removes those files, and every such kill would leave one
// more copy of the whole ledger in the user's cache directory.
func TestAnAbandonedRewriteIsRemoved(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "verdicts.jsonl")
	orphan := path + ".123456"
	if err := os.WriteFile(orphan, []byte("left behind\n"), 0o600); err != nil {
		t.Fatalf("leaving an orphan: %v", err)
	}

	openAt(t, path, map[string]Fingerprint{})

	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Errorf("the abandoned rewrite is still there: %v", err)
	}
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Errorf("the lock must survive the cleanup: %v", err)
	}
}

// TestADetachedLedgerReusesNothingAndSaysSo covers the ledger a sweep uses when its own could not be
// opened. It exists because the ledger only saves time: a read-only cache must cost the reuse, not
// the sweep, and a write to nowhere must be an error the sweep can say rather than a silent no-op.
func TestADetachedLedgerReusesNothingAndSaysSo(t *testing.T) {
	book := Detached()

	if _, ok := book.Verdict("one", defectAt("a", 0)); ok {
		t.Error("a detached ledger returned a verdict")
	}
	if err := book.RecordVerdict("one", mutant.Result{Mutant: defectAt("a", 0), Outcome: mutant.Killed}); err == nil {
		t.Error("recording into a detached ledger must say it kept nothing")
	}
	if err := book.RecordSuite("one", scorecard.Suite{Package: "a"}); err == nil {
		t.Error("recording a suite into a detached ledger must say it kept nothing")
	}
}

// TestWithoutACacheHomeTheLedgerIsUnderTheUsersCache covers the fallback location. It exists because
// most machines set no XDG_CACHE_HOME, and a ledger there that fell back to somewhere else would
// leave every sweep starting over.
func TestWithoutACacheHomeTheLedgerIsUnderTheUsersCache(t *testing.T) {
	home := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("HOME", home)

	path, err := Location("/a/module")
	if err != nil {
		t.Fatalf("locating: %v", err)
	}
	if want := filepath.Join(home, ".cache", "mutest", "verdicts") + string(filepath.Separator); !strings.HasPrefix(path, want) {
		t.Errorf("want the ledger under %s, got %s", want, path)
	}
}

// TestASuiteSurvivesRewritesAndGoesWithItsFingerprint covers suites through compaction. It exists
// because a suite lost in a rewrite makes the next sweep re-try a whole package it had decided, and
// a stale one kept would be a report about tests that changed.
func TestASuiteSurvivesRewritesAndGoesWithItsFingerprint(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book := openAt(t, path, map[string]Fingerprint{})
	if err := book.RecordSuite("one", scorecard.Suite{Package: "a", Tests: []string{"TestA"}}); err != nil {
		t.Fatalf("recording: %v", err)
	}

	openAt(t, path, map[string]Fingerprint{"a": "one"})
	if _, ok := openAt(t, path, map[string]Fingerprint{"a": "one"}).Suite("one", "a"); !ok {
		t.Error("a current suite did not survive two rewrites")
	}

	openAt(t, path, map[string]Fingerprint{"a": "two"})
	if _, ok := openAt(t, path, map[string]Fingerprint{}).Suite("one", "a"); ok {
		t.Error("a suite whose package was fingerprinted differently was kept")
	}
}

// TestOpeningKeepsTheLockFileItself covers the orphan cleanup's one exception. It exists because a
// lock file removed and recreated while another sweep holds the old one gives two sweeps two
// different locks, and then nothing stops one rewriting the file under the other's append.
func TestOpeningKeepsTheLockFileItself(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	openAt(t, path, map[string]Fingerprint{})
	before, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatalf("the lock file must exist: %v", err)
	}

	openAt(t, path, map[string]Fingerprint{})
	after, err := os.Stat(path + ".lock")
	if err != nil {
		t.Fatalf("the lock file must still exist: %v", err)
	}
	if !os.SameFile(before, after) {
		t.Error("opening replaced the lock file, so a sweep holding the old one no longer excludes this one")
	}
}

// TestDefectsThatDifferAnywhereInTheirKeyDoNotShareAVerdict covers the key. It exists because two
// defects at one offset — a statement removed and a defer removed, a span and its swap — that read
// each other's verdicts would report one's kill as the other's.
func TestDefectsThatDifferAnywhereInTheirKeyDoNotShareAVerdict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "verdicts.jsonl")
	book := openAt(t, path, map[string]Fingerprint{})

	recorded := defectAt("a", 5)
	recorded.Site.Length = 3
	if err := book.RecordVerdict("one", mutant.Result{Mutant: recorded, Outcome: mutant.Killed}); err != nil {
		t.Fatalf("recording: %v", err)
	}
	reopened := openAt(t, path, map[string]Fingerprint{})

	longer := recorded
	longer.Site.Length = 4
	swapped := recorded
	swapped.Site.Offset, swapped.Site.Length = 3, 5
	other := recorded
	other.Operator = "remove-statement"
	replaced := recorded
	replaced.Replacement = "*"
	elsewhere := recorded
	elsewhere.Site.File = "a/y.go"

	for name, defect := range map[string]mutant.Mutant{"length": longer, "offset and length swapped": swapped, "operator": other, "replacement": replaced, "file": elsewhere} {
		if _, ok := reopened.Verdict("one", defect); ok {
			t.Errorf("a defect differing in %s read the recorded one's verdict", name)
		}
	}
	if _, ok := reopened.Verdict("one", recorded); !ok {
		t.Error("the recorded defect itself must read its verdict, or this test checks nothing")
	}
}
