package main

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gurre/mutest/internal/buildcache"
	"github.com/gurre/mutest/internal/dependency"
	"github.com/gurre/mutest/internal/ledger"
	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/schema"
	"github.com/gurre/mutest/internal/scorecard"
	"github.com/gurre/mutest/internal/trial"
)

// settlement is a sweep's defects split by what is already known about them: accepted by a
// directive, decided by an earlier sweep under the same fingerprint, or still to be tried.
//
// It is what makes a sweep incremental. A sweep stopped by -limit keeps every verdict it finished,
// and the next one tries only the rest; a sweep after an edit tries only the packages whose test
// binary the edit is in.
type settlement struct {
	kept kept
	// cachedSuites are the earlier sweeps' baselines, for packages this one will not probe.
	cachedSuites map[string]scorecard.Suite
	// enumerated is how many defects each package has that are not accepted, which is what a
	// package's line in the report counts whether its verdicts are fresh or reused.
	enumerated map[string]int

	accepted []mutant.Result
	reused   []mutant.Result
	pending  []mutant.Mutant

	// refused says once that a verdict could not be kept, rather than once per verdict.
	refused sync.Once
}

// kept is the module's ledger and what this sweep fingerprinted.
type kept struct {
	book *ledger.Ledger
	// prints holds a fingerprint for every package whose verdicts may be reused and kept. A
	// package missing from it is tried, and nothing about it is kept.
	prints map[string]ledger.Fingerprint
	// reprint fingerprints the same packages again, to see whether the module changed under the
	// sweep while it was starting.
	reprint func() (map[string]ledger.Fingerprint, error)
}

// openLedger fingerprints the targeted packages and opens the module's ledger against them.
//
// It never refuses the sweep. The ledger only saves time, so a cache directory that is read-only
// or full, a filesystem without locks, or a go command that will not say how it is configured is
// said once and costs the reuse: the sweep tries everything and keeps nothing.
//
// The graph is asked for here as well as by the bench, which loads its own: half a second, against
// a sweep of minutes, to keep this out of the bench's construction.
func openLedger(module string, targets []string, options *settings, environment []string) kept {
	detached := kept{
		book:    ledger.Detached(),
		prints:  map[string]ledger.Fingerprint{},
		reprint: func() (map[string]ledger.Fingerprint, error) { return map[string]ledger.Fingerprint{}, nil },
	}
	refuse := func(err error) kept {
		fmt.Fprintln(errOut, "mutest: no verdicts will be reused or kept by this sweep:", err)

		return detached
	}

	graph, err := dependency.Load(module, environment)
	if err != nil {
		return refuse(fmt.Errorf("working out what each package links: %w", err))
	}
	harness, err := ledger.HarnessDigest()
	if err != nil {
		return refuse(err)
	}
	toolchain, err := ledger.ToolchainOf(module, environment)
	if err != nil {
		return refuse(err)
	}
	outside, err := ledger.OutsideSources(module, environment)
	if err != nil {
		return refuse(err)
	}

	settings := ledger.Settings{
		Harness:   harness,
		Toolchain: toolchain,
		Budget:    options.budget,
		Against:   options.against,
		Outside:   outside,
	}
	reprint := func() (map[string]ledger.Fingerprint, error) {
		return ledger.Fingerprints(module, targets, graph, settings)
	}

	prints, err := reprint()
	if err != nil {
		return refuse(err)
	}
	where, err := ledger.Location(module)
	if err != nil {
		return refuse(err)
	}
	book, err := ledger.Open(where, prints)
	if err != nil {
		return refuse(err)
	}

	return kept{book: book, prints: prints, reprint: reprint}
}

// settle splits the defects. A package is tried again in full when no earlier baseline of it is
// kept, because the report needs one and only a probe produces it; otherwise only its undecided
// defects are tried, and the bench probes it again for them.
func settle(mutants []mutant.Mutant, known kept) *settlement {
	settled := &settlement{
		kept:         known,
		cachedSuites: map[string]scorecard.Suite{},
		enumerated:   map[string]int{},
		accepted:     []mutant.Result{},
		reused:       []mutant.Result{},
		pending:      []mutant.Mutant{},
	}
	book, prints := known.book, known.prints
	byPackage := map[string][]mutant.Mutant{}
	var order []string
	for _, candidate := range mutants {
		if candidate.Accepted != "" {
			settled.accepted = append(settled.accepted, mutant.Result{Mutant: candidate, Outcome: mutant.Accepted, Detail: candidate.Accepted})

			continue
		}
		pkg := candidate.Site.Package
		if _, seen := byPackage[pkg]; !seen {
			order = append(order, pkg)
		}
		byPackage[pkg] = append(byPackage[pkg], candidate)
		settled.enumerated[pkg]++
	}

	// The bench interleaves packages itself; this keeps each package's defects in the order they
	// were enumerated and the packages in the order they were named.
	for _, pkg := range order {
		print, known := prints[pkg]
		found, hasSuite := book.Suite(print, pkg)
		var reused []mutant.Result
		var pending []mutant.Mutant
		for _, candidate := range byPackage[pkg] {
			if result, ok := book.Verdict(print, candidate); known && ok {
				reused = append(reused, result)
			} else {
				pending = append(pending, candidate)
			}
		}

		switch {
		case !known || (!hasSuite && len(pending) == 0):
			settled.pending = append(settled.pending, byPackage[pkg]...)
		case len(pending) == 0:
			settled.reused = append(settled.reused, reused...)
			settled.cachedSuites[pkg] = found
		default:
			settled.reused = append(settled.reused, reused...)
			settled.pending = append(settled.pending, pending...)
		}
	}

	return settled
}

// say tells the reader what the ledger saved them, and where it is, so they know what to delete
// to start over.
func (s *settlement) say() {
	if s.kept.book.Path() == "" {
		fmt.Fprintf(errOut, "%d accepted, trying %d, keeping none\n", len(s.accepted), len(s.pending))

		return
	}
	fmt.Fprintf(errOut, "reused %d verdicts from %s, %d accepted, trying %d\n",
		len(s.reused), s.kept.book.Path(), len(s.accepted), len(s.pending))
}

// record keeps a fresh verdict as it lands. A ledger that cannot be written is said once and the
// sweep carries on: the verdicts are still reported, only the next sweep will try them again.
func (s *settlement) record(result mutant.Result) {
	print, known := s.kept.prints[result.Mutant.Site.Package]
	if !known {
		return
	}
	if err := s.kept.book.RecordVerdict(print, result); err != nil {
		s.refused.Do(func() {
			fmt.Fprintln(errOut, "mutest: verdicts will not be kept for the next sweep:", err)
		})
	}
}

// merge puts the accepted, the reused and the fresh together into one report, keeps the fresh
// baselines, and gives each package's baseline the count of every defect it has rather than only
// the ones tried this time.
func (s *settlement) merge(fresh []mutant.Result, freshSuites []scorecard.Suite) ([]mutant.Result, []scorecard.Suite) {
	results := slices.Concat(s.accepted, s.reused, fresh)

	suites := make([]scorecard.Suite, 0, len(freshSuites)+len(s.cachedSuites))
	for _, found := range freshSuites {
		if print, known := s.kept.prints[found.Package]; known {
			if err := s.kept.book.RecordSuite(print, found); err != nil {
				s.refused.Do(func() {
					fmt.Fprintln(errOut, "mutest: verdicts will not be kept for the next sweep:", err)
				})
			}
		}
		found.Mutants = s.enumerated[found.Package]
		suites = append(suites, found)
	}

	cached := make([]string, 0, len(s.cachedSuites))
	for pkg := range s.cachedSuites {
		cached = append(cached, pkg)
	}
	slices.Sort(cached)
	for _, pkg := range cached {
		found := s.cachedSuites[pkg]
		found.Mutants = s.enumerated[pkg]
		suites = append(suites, found)
	}

	return results, suites
}

// recheck fingerprints the module again once the bench has copied it, and stops keeping verdicts
// for any package that changed since it was enumerated and fingerprinted. Those verdicts are about
// the copies, which hold the new code, while their fingerprint and offsets describe the old: kept,
// a revert would bring the old fingerprint back with verdicts about code it does not describe.
// They are still reported; only the next sweep tries them again.
func (s *settlement) recheck(module string) {
	now, err := s.kept.reprint()
	if err != nil {
		fmt.Fprintln(errOut, "mutest: no verdicts will be kept by this sweep:", err)
		s.kept.prints = map[string]ledger.Fingerprint{}

		return
	}

	changed := map[string]bool{}
	for pkg, print := range s.kept.prints {
		if now[pkg] != print {
			changed[pkg] = true
		}
	}
	// The fingerprint was taken after enumeration, so an edit in between leaves it matching the
	// copies while the offsets describe what was there before. The text each defect replaces is
	// what says so.
	sources := map[string][]byte{}
	for _, candidate := range s.pending {
		pkg := candidate.Site.Package
		if changed[pkg] {
			continue
		}
		if _, known := s.kept.prints[pkg]; !known {
			continue
		}
		source, read := sources[candidate.Site.File]
		if !read {
			source, err = os.ReadFile(filepath.Join(module, filepath.FromSlash(candidate.Site.File))) //nolint:gosec // a file of the module being measured
			if err != nil {
				changed[pkg] = true

				continue
			}
			sources[candidate.Site.File] = source
		}
		end := candidate.Site.Offset + candidate.Site.Length
		if end > len(source) || string(source[candidate.Site.Offset:end]) != candidate.Original {
			changed[pkg] = true
		}
	}

	for _, pkg := range slices.Sorted(maps.Keys(changed)) {
		fmt.Fprintf(errOut, "%s changed while the sweep was starting; its verdicts are reported but not kept\n", pkg)
		delete(s.kept.prints, pkg)
	}
}

// forgetUnchecked withdraws the fresh verdicts a sweep that stopped early may not have checked.
//
// The bench compiles a package's defects in conditions into one shared test binary, and checks
// those verdicts against builds of their own only once every trial has run; a sweep stopped before
// then reports them unchecked. Which defects shared a build is the bench's to know, so this takes
// every defect the schema would let share one — never fewer than the bench shared — and forgets
// each fresh verdict among them, so the next sweep tries them again.
//
// Gravestone: this goes once the bench tells its observer which verdicts are provisional, or holds
// a shared build's verdicts back until they are checked. Until then a sweep stopped early keeps
// only the verdicts of defects that had a build of their own.
func (s *settlement) forgetUnchecked(module string, fresh []mutant.Result) {
	byPackage := map[string][]mutant.Mutant{}
	for _, candidate := range s.pending {
		byPackage[candidate.Site.Package] = append(byPackage[candidate.Site.Package], candidate)
	}

	shared := map[mutant.Site]map[string]bool{}
	for pkg, members := range byPackage {
		sources, err := packageSourcesOf(module, pkg)
		layout := schema.Layout{}
		if err == nil {
			layout = schema.Lay(sources, members)
		}
		standalone := map[int]bool{}
		for _, index := range layout.Standalone {
			standalone[index] = true
		}
		for index, member := range members {
			// Unreadable sources count as shared: forgetting costs a trial, keeping costs a verdict.
			if err == nil && standalone[index] {
				continue
			}
			if shared[member.Site] == nil {
				shared[member.Site] = map[string]bool{}
			}
			shared[member.Site][member.Operator+"\x00"+member.Replacement] = true
		}
	}

	for _, result := range fresh {
		if !ledger.Cacheable(result.Outcome) || !shared[result.Mutant.Site][result.Mutant.Operator+"\x00"+result.Mutant.Replacement] {
			continue
		}
		print, known := s.kept.prints[result.Mutant.Site.Package]
		if !known {
			continue
		}
		if err := s.kept.book.Forget(print, result.Mutant, "the sweep stopped before this shared build's verdict was checked"); err != nil {
			s.refused.Do(func() {
				fmt.Fprintln(errOut, "mutest: verdicts will not be kept for the next sweep:", err)
			})
		}
	}
}

// packageSourcesOf reads every Go file in a package directory, keyed by module-relative slash path,
// which is what the schema lays a package's defects out from.
func packageSourcesOf(module, packageDir string) (map[string][]byte, error) {
	directory := filepath.Join(module, filepath.FromSlash(packageDir))
	entries, err := os.ReadDir(directory)
	if err != nil {
		return nil, err
	}

	sources := map[string][]byte{}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || !strings.HasSuffix(entry.Name(), ".go") {
			continue
		}
		source, err := os.ReadFile(filepath.Join(directory, entry.Name())) //nolint:gosec // a file of the module being measured
		if err != nil {
			return nil, err
		}
		sources[path.Join(packageDir, entry.Name())] = source
	}

	return sources, nil
}

// tried is what a bench run over the pending defects produced.
type tried struct {
	// results are the fresh verdicts.
	results []mutant.Result
	// packages are the baselines of the packages it probed.
	packages []trial.PackageSummary
	// fault is non-nil when the sweep stopped before trying everything.
	fault error
}

// tryPending runs the bench over the defects nothing has decided, recording each verdict in the
// journal and the ledger as it lands. With nothing pending it prepares no module copies at all: a
// sweep whose every verdict is known reports in the time it takes to fingerprint the module.
func tryPending(ctx context.Context, module string, options *settings, cache *buildcache.Cache, settled *settlement, journal *journalFile, started time.Time, scratchDir string) (tried, error) {
	if len(settled.pending) == 0 {
		return tried{results: []mutant.Result{}, packages: []trial.PackageSummary{}}, nil
	}

	fmt.Fprintf(errOut, "preparing %d module copies under %s\n", options.jobs, scratchDir)

	bench, err := trial.NewBench(ctx, trial.Options{
		Source:           module,
		Scratch:          scratchDir,
		Environment:      cache.Environment(),
		Keeper:           cache,
		Width:            options.jobs,
		Batch:            options.batch,
		Budget:           options.budget,
		PackageUnderTest: options.against,
		Announce:         announce,
	})
	if err != nil {
		return tried{}, err
	}
	defer bench.Close()

	// After the copies exist and before anything is recorded: what the trials run is the copies.
	settled.recheck(module)

	progress := newProgress(started)

	results, packages := bench.Run(ctx, settled.pending, func(done, total int, result mutant.Result) {
		journal.Record(result)
		settled.record(result)
		progress.report(done, total)
	})

	fault := bench.Fault()
	if fault != nil {
		settled.forgetUnchecked(module, results)
	}

	return tried{results: results, packages: packages, fault: fault}, nil
}
