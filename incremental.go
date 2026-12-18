package main

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/gurre/mutest/internal/buildcache"
	"github.com/gurre/mutest/internal/dependency"
	"github.com/gurre/mutest/internal/ledger"
	"github.com/gurre/mutest/internal/mutant"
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
	book   *ledger.Ledger
	prints map[string]ledger.Fingerprint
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

// openLedger fingerprints the targeted packages and opens the module's ledger against them.
//
// The graph is asked for here as well as by the bench, which loads its own: half a second, against
// a sweep of minutes, to keep this out of the bench's construction.
func openLedger(module string, targets []string, options *settings, environment []string) (*ledger.Ledger, map[string]ledger.Fingerprint, error) {
	graph, err := dependency.Load(module, environment)
	if err != nil {
		return nil, nil, fmt.Errorf("working out what each package links, to know which verdicts still hold: %w", err)
	}

	harness, err := ledger.HarnessDigest()
	if err != nil {
		return nil, nil, err
	}
	toolchain, err := ledger.ToolchainOf(module, environment)
	if err != nil {
		return nil, nil, err
	}

	prints, err := ledger.Fingerprints(module, targets, graph, ledger.Settings{
		Harness:   harness,
		Toolchain: toolchain,
		Budget:    options.budget,
		Against:   options.against,
	})
	if err != nil {
		return nil, nil, err
	}

	path, err := ledger.Location(module)
	if err != nil {
		return nil, nil, err
	}
	book, err := ledger.Open(path, prints)
	if err != nil {
		return nil, nil, err
	}

	return book, prints, nil
}

// settle splits the defects. A package is tried again in full when no earlier baseline of it is
// kept, because the report needs one and only a probe produces it; otherwise only its undecided
// defects are tried, and the bench probes it again for them.
func settle(mutants []mutant.Mutant, book *ledger.Ledger, prints map[string]ledger.Fingerprint) *settlement {
	settled := &settlement{
		book:         book,
		prints:       prints,
		cachedSuites: map[string]scorecard.Suite{},
		enumerated:   map[string]int{},
		accepted:     []mutant.Result{},
		reused:       []mutant.Result{},
		pending:      []mutant.Mutant{},
	}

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
	fmt.Fprintf(errOut, "reused %d verdicts from %s, %d accepted, trying %d\n",
		len(s.reused), s.book.Path(), len(s.accepted), len(s.pending))
}

// record keeps a fresh verdict as it lands. A ledger that cannot be written is said once and the
// sweep carries on: the verdicts are still reported, only the next sweep will try them again.
func (s *settlement) record(result mutant.Result) {
	print, known := s.prints[result.Mutant.Site.Package]
	if !known {
		return
	}
	if err := s.book.RecordVerdict(print, result); err != nil {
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
		if print, known := s.prints[found.Package]; known {
			if err := s.book.RecordSuite(print, found); err != nil {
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

	progress := newProgress(started)

	results, packages := bench.Run(ctx, settled.pending, func(done, total int, result mutant.Result) {
		journal.Record(result)
		settled.record(result)
		progress.report(done, total)
	})

	return tried{results: results, packages: packages, fault: bench.Fault()}, nil
}
