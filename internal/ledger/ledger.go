// Package ledger keeps what earlier sweeps of a module found, so a sweep only tries the defects
// nothing has decided yet.
//
// A verdict is reused only under the fingerprint it was recorded with: a digest of the harness, the
// go command, the settings that decide a verdict, the module's go.mod and go.sum, what its build reads
// from outside it — workspace, vendor directory, local replacements — and every file in every
// package the defect's test binary links from the module. Change any of those and the package
// is tried again from the start, so the ledger can make a sweep faster and cannot change what one
// reports. A stale kill would be a survivor nobody sees, which is the one mistake this harness must
// not make, so the fingerprint errs towards trying again.
//
// What it cannot see: a test that reads a file outside its package, the environment, the network
// or the clock. A verdict that depends on one of those is reused as it was. Deleting the ledger,
// whose path every sweep prints, starts over.
//
// The file is append-only JSON lines — what happened, in the order it happened — and what is known
// now is folded from it, the latest entry for a defect winning; a latest entry that is not reusable,
// such as an errored retry, withdraws the ones before it. Every sweep rewrites it once at the
// start without the entries its own fingerprints show are stale, so a package's outdated verdicts go
// the next time it is swept; those of a package never swept again stay until the file is deleted.
// Writers take an advisory lock beside it, so two sweeps of one module can share it.
//
// Only the standard library and this command's own packages are imported.
package ledger

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/scorecard"
)

// Location is where a module's ledger lives: under the user's cache directory, beside mutest's
// default build cache whatever -cache says, one file per module root.
//
// It is outside the module on purpose. Timing decides some verdicts, so one machine's ledger is not
// another's, and a file in the repository would be a merge conflict between every two sweeps.
//
// Example:
//
//	path, err := ledger.Location("/path/to/module")
func Location(module string) (string, error) {
	home := os.Getenv("XDG_CACHE_HOME")
	if home == "" {
		user, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("finding somewhere to keep the verdicts: %w", err)
		}
		home = filepath.Join(user, ".cache")
	}

	digest := sha256.Sum256([]byte(module))

	return filepath.Join(home, "mutest", "verdicts", hex.EncodeToString(digest[:8])+".jsonl"), nil
}

// Cacheable reports whether an outcome is a fact about the defect that its fingerprint fully
// decides, and may therefore be reused.
//
// Errored and unmeasured are facts about the harness or the machine at the time — an interrupted
// sweep, a suite that failed before anything was mutated — and accepted is decided by the source on
// every sweep, so none of those is kept.
//
// Example:
//
//	if ledger.Cacheable(result.Outcome) { ... }
func Cacheable(outcome mutant.Outcome) bool {
	switch outcome {
	case mutant.Killed, mutant.Survived, mutant.TimedOut, mutant.Invalid, mutant.Unreached, mutant.Untested:
		return true
	default:
		return false
	}
}

// Ledger is one module's record of verdicts, read once when it is opened and appended to as
// verdicts land.
type Ledger struct {
	mu       sync.Mutex
	verdicts map[verdictKey]mutant.Result
	suites   map[suiteKey]scorecard.Suite
	path     string
}

// key names one defect within a fingerprint. Offsets are stable while the fingerprint is, because
// any edit to the file changes the fingerprint.
type key struct {
	File        string `json:"file"`
	Offset      int    `json:"offset"`
	Length      int    `json:"length"`
	Operator    string `json:"operator"`
	Original    string `json:"original"`
	Replacement string `json:"replacement"`
}

func keyOf(defect mutant.Mutant) key {
	return key{
		File:        defect.Site.File,
		Offset:      defect.Site.Offset,
		Length:      defect.Site.Length,
		Operator:    defect.Operator,
		Original:    defect.Original,
		Replacement: defect.Replacement,
	}
}

type verdictKey struct {
	fingerprint Fingerprint
	defect      key
}

type suiteKey struct {
	fingerprint Fingerprint
	packageDir  string
}

// Open reads the ledger at path, creating its directory if need be, and rewrites it without the
// entries current shows are stale: those for a package current names under any other fingerprint.
// Entries for packages current does not name are kept, because this sweep knows nothing about them.
//
// A line that does not decode — the last one, when a sweep was killed while writing it — is
// dropped rather than refused: the ledger is a cache, and losing one verdict costs one trial.
//
// Example:
//
//	book, err := ledger.Open(path, prints)
func Open(path string, current map[string]Fingerprint) (*Ledger, error) {
	book := &Ledger{
		path:     path,
		verdicts: map[verdictKey]mutant.Result{},
		suites:   map[suiteKey]scorecard.Suite{},
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return nil, fmt.Errorf("creating the directory for the verdicts: %w", err)
	}

	unlock, err := book.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()

	// Only the lock holder creates these, so any it does not hold was left by a sweep killed between
	// writing a rewrite and renaming it into place.
	orphans, err := filepath.Glob(path + ".*")
	if err != nil {
		return nil, fmt.Errorf("looking for abandoned rewrites of the verdicts: %w", err)
	}
	for _, orphan := range orphans {
		if orphan == path+".lock" {
			continue
		}
		if err := os.Remove(orphan); err != nil {
			return nil, fmt.Errorf("removing an abandoned rewrite of the verdicts: %w", err)
		}
	}

	entries, err := readEntries(path)
	if err != nil {
		return nil, err
	}

	for _, recorded := range entries {
		switch typed := recorded.(type) {
		case verdict:
			if stale(current, typed.Result.Mutant.Site.Package, typed.Fingerprint) {
				continue
			}
			found := verdictKey{typed.Fingerprint, keyOf(typed.Result.Mutant)}
			// The latest line wins, and a latest line Cacheable refuses withdraws whatever came before
			// it: a verdict the sweep went on to distrust must not outlive the distrust.
			if !Cacheable(typed.Result.Outcome) {
				delete(book.verdicts, found)

				continue
			}
			book.verdicts[found] = typed.Result
		case suite:
			if stale(current, typed.Suite.Package, typed.Fingerprint) {
				continue
			}
			book.suites[suiteKey{typed.Fingerprint, typed.Suite.Package}] = typed.Suite
		}
	}

	if err := book.compact(); err != nil {
		return nil, err
	}

	return book, nil
}

// stale reports whether an entry belongs to a package this sweep fingerprinted differently.
func stale(current map[string]Fingerprint, packageDir string, recorded Fingerprint) bool {
	now, named := current[packageDir]

	return named && now != recorded
}

// Path is where the ledger is kept, so a sweep can say what to delete to start over.
//
// Example:
//
//	fmt.Println("verdicts kept in", book.Path())
func (l *Ledger) Path() string {
	return l.path
}

// Verdict returns what an earlier sweep found for a defect under a fingerprint.
//
// Example:
//
//	if result, ok := book.Verdict(prints[pkg], defect); ok { ... }
func (l *Ledger) Verdict(fingerprint Fingerprint, defect mutant.Mutant) (mutant.Result, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	result, found := l.verdicts[verdictKey{fingerprint, keyOf(defect)}]
	if !found {
		return mutant.Result{}, false
	}
	// The defect as enumerated now, not as recorded: its reported line and function are the
	// source's, and the source is byte-identical, so only an accepted reason could differ.
	result.Mutant = defect

	return result, true
}

// Suite returns what an earlier sweep found about a package's tests under a fingerprint.
//
// Example:
//
//	if found, ok := book.Suite(prints[pkg], pkg); ok { ... }
func (l *Ledger) Suite(fingerprint Fingerprint, packageDir string) (scorecard.Suite, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	found, ok := l.suites[suiteKey{fingerprint, packageDir}]

	return found, ok
}

// RecordVerdict appends a verdict as it lands, so a sweep that is interrupted keeps everything it
// finished.
//
// Every outcome is appended. One Cacheable refuses is never reused, and it withdraws any verdict
// recorded for the same defect before it: a trial the bench replaced with an errored retry, or
// abandoned after distrusting it, must not leave the verdict it distrusted as the latest word.
//
// Example:
//
//	err := book.RecordVerdict(prints[result.Mutant.Site.Package], result)
func (l *Ledger) RecordVerdict(fingerprint Fingerprint, result mutant.Result) error {
	if l.path == "" {
		return errDetached
	}

	return l.append(verdict{Fingerprint: fingerprint, Result: result})
}

// Forget withdraws any verdict recorded for a defect under a fingerprint, so the next sweep tries
// it again. It is for a verdict this sweep reported but could not check before it stopped.
//
// Example:
//
//	err := book.Forget(prints[defect.Site.Package], defect, "the sweep stopped before checking it")
func (l *Ledger) Forget(fingerprint Fingerprint, defect mutant.Mutant, why string) error {
	return l.RecordVerdict(fingerprint, mutant.Result{Mutant: defect, Outcome: mutant.Errored, Detail: why})
}

// errDetached is what a ledger that could not be opened says when asked to keep something.
var errDetached = errors.New("there is no ledger to keep verdicts in")

// Detached is a ledger that holds nothing and keeps nothing, for a sweep whose ledger could not be
// opened. The ledger only saves time, so a cache directory that is read-only, full or on a
// filesystem without locks costs the reuse rather than the sweep.
//
// Example:
//
//	book := ledger.Detached()
func Detached() *Ledger {
	return &Ledger{verdicts: map[verdictKey]mutant.Result{}, suites: map[suiteKey]scorecard.Suite{}}
}

// RecordSuite appends what a package's unmutated run found. Only a suite the report could measure
// — Failure empty — is recorded: one that could not be measured is tried again next time anyway.
//
// Example:
//
//	err := book.RecordSuite(prints[suite.Package], suite)
func (l *Ledger) RecordSuite(fingerprint Fingerprint, found scorecard.Suite) error {
	if l.path == "" {
		return errDetached
	}
	if found.Failure != "" {
		return nil
	}

	return l.append(suite{Fingerprint: fingerprint, Suite: found})
}

func (l *Ledger) append(recorded entry) error {
	line, err := encode(recorded)
	if err != nil {
		return err
	}
	// Each line also starts a line. A write torn by a full disk or a kill leaves no newline behind
	// it, and without this the next verdict would be glued onto the torn one and lost with it; the
	// empty lines this leaves in between decode as nothing and are dropped by the next rewrite.
	line = append([]byte{'\n'}, line...)

	l.mu.Lock()
	defer l.mu.Unlock()

	unlock, err := l.lock()
	if err != nil {
		return err
	}
	defer unlock()

	// Opened per line rather than held, so a line written after another sweep compacted the file
	// lands in the file that replaced it rather than the one it unlinked.
	file, err := os.OpenFile(l.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return fmt.Errorf("opening the verdicts to add one: %w", err)
	}
	if _, err := file.Write(line); err != nil {
		return errors.Join(fmt.Errorf("adding a verdict: %w", err), file.Close())
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("adding a verdict: %w", err)
	}

	return nil
}

// compact rewrites the file as what was folded from it, through a temporary file renamed into
// place, so a sweep killed half way through leaves the old file and never half of the new one.
// The caller holds the lock.
func (l *Ledger) compact() error {
	verdictKeys := make([]verdictKey, 0, len(l.verdicts))
	for found := range l.verdicts {
		verdictKeys = append(verdictKeys, found)
	}
	slices.SortFunc(verdictKeys, func(a, b verdictKey) int {
		return strings.Compare(sortable(a), sortable(b))
	})

	suiteKeys := make([]suiteKey, 0, len(l.suites))
	for found := range l.suites {
		suiteKeys = append(suiteKeys, found)
	}
	slices.SortFunc(suiteKeys, func(a, b suiteKey) int {
		return strings.Compare(string(a.fingerprint)+"\x00"+a.packageDir, string(b.fingerprint)+"\x00"+b.packageDir)
	})

	temporary, err := os.CreateTemp(filepath.Dir(l.path), filepath.Base(l.path)+".*")
	if err != nil {
		return fmt.Errorf("rewriting the verdicts: %w", err)
	}
	abandon := func(cause error) error {
		return errors.Join(cause, temporary.Close(), os.Remove(temporary.Name()))
	}

	out := bufio.NewWriter(temporary)
	for _, found := range suiteKeys {
		line, err := encode(suite{Fingerprint: found.fingerprint, Suite: l.suites[found]})
		if err != nil {
			return abandon(err)
		}
		if _, err := out.Write(line); err != nil {
			return abandon(fmt.Errorf("rewriting the verdicts: %w", err))
		}
	}
	for _, found := range verdictKeys {
		line, err := encode(verdict{Fingerprint: found.fingerprint, Result: l.verdicts[found]})
		if err != nil {
			return abandon(err)
		}
		if _, err := out.Write(line); err != nil {
			return abandon(fmt.Errorf("rewriting the verdicts: %w", err))
		}
	}
	if err := out.Flush(); err != nil {
		return abandon(fmt.Errorf("rewriting the verdicts: %w", err))
	}
	if err := temporary.Close(); err != nil {
		return errors.Join(fmt.Errorf("rewriting the verdicts: %w", err), os.Remove(temporary.Name()))
	}
	if err := os.Rename(temporary.Name(), l.path); err != nil {
		return errors.Join(fmt.Errorf("rewriting the verdicts: %w", err), os.Remove(temporary.Name()))
	}

	return nil
}

func sortable(found verdictKey) string {
	return fmt.Sprintf("%s\x00%s\x00%012d\x00%s\x00%s", found.fingerprint, found.defect.File, found.defect.Offset, found.defect.Operator, found.defect.Replacement)
}

// lock takes the advisory lock beside the ledger, waiting for it, and returns its release.
func (l *Ledger) lock() (func(), error) {
	file, err := os.OpenFile(l.path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening the lock beside the verdicts: %w", err)
	}
	if err := lockExclusive(file.Fd()); err != nil {
		return nil, errors.Join(fmt.Errorf("locking the verdicts: %w", err), file.Close())
	}

	// Closing the descriptor releases the lock; an error closing a lock file loses nothing.
	return func() { _ = file.Close() }, nil
}

// entry is one line of the ledger: a verdict on a defect, or what a package's unmutated run found.
type entry interface {
	entry()
}

// verdict is what a trial, or the coverage of an unmutated run, found about one defect.
type verdict struct {
	Fingerprint Fingerprint
	Result      mutant.Result
}

// suite is what one package's unmutated run found about its tests.
type suite struct {
	Fingerprint Fingerprint
	Suite       scorecard.Suite
}

func (verdict) entry() {}
func (suite) entry()   {}

// line is an entry as it is written: Kind says which, and only that one's field is set.
type line struct {
	Kind        string           `json:"kind"`
	Fingerprint Fingerprint      `json:"fingerprint"`
	Result      *mutant.Result   `json:"result,omitempty"`
	Suite       *scorecard.Suite `json:"suite,omitempty"`
}

const (
	kindVerdict = "verdict"
	kindSuite   = "suite"
)

func encode(recorded entry) ([]byte, error) {
	var written line
	switch typed := recorded.(type) {
	case verdict:
		written = line{Kind: kindVerdict, Fingerprint: typed.Fingerprint, Result: &typed.Result}
	case suite:
		written = line{Kind: kindSuite, Fingerprint: typed.Fingerprint, Suite: &typed.Suite}
	default:
		panic(fmt.Sprintf("ledger: an entry of type %T has no encoding", recorded))
	}

	encoded, err := json.Marshal(written)
	if err != nil {
		return nil, fmt.Errorf("encoding a verdict: %w", err)
	}

	return append(encoded, '\n'), nil
}

// decode reads one line. It reports false for a line that is not an entry this build wrote.
func decode(text []byte) (entry, bool) {
	var read line
	if err := json.Unmarshal(text, &read); err != nil || read.Fingerprint == "" {
		return nil, false
	}

	switch {
	case read.Kind == kindVerdict && read.Result != nil && read.Suite == nil:
		return verdict{Fingerprint: read.Fingerprint, Result: *read.Result}, true
	case read.Kind == kindSuite && read.Suite != nil && read.Result == nil:
		return suite{Fingerprint: read.Fingerprint, Suite: *read.Suite}, true
	default:
		return nil, false
	}
}

// readEntries reads every entry in the file, in order. A file that does not exist holds none.
func readEntries(path string) ([]entry, error) {
	file, err := os.Open(path) //nolint:gosec // the ledger path this package chose
	if os.IsNotExist(err) {
		return []entry{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the verdicts: %w", err)
	}
	defer file.Close() //nolint:errcheck // read-only; a close error cannot lose data

	return parseEntries(file)
}

// parseEntries reads entries one line at a time, skipping any line that does not decode.
func parseEntries(in io.Reader) ([]entry, error) {
	entries := []entry{}
	reader := bufio.NewReader(in)

	for {
		text, err := reader.ReadBytes('\n')
		if len(text) > 0 {
			if recorded, ok := decode(text); ok {
				entries = append(entries, recorded)
			}
		}
		if errors.Is(err, io.EOF) {
			return entries, nil
		}
		if err != nil {
			return nil, fmt.Errorf("reading the verdicts: %w", err)
		}
	}
}
