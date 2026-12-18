package trial

import (
	"bytes"
	"context"
	"os"
	"sync/atomic"
	"testing"
	"time"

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

// TestChunksReachTheVerdictsEachDefectReachesInABuildOfItsOwn covers the end-to-end claim of
// carrying several mutants in one build, against the real go command: a whole generated module is
// swept twice, once with chunks and once with -batch 1, where every defect is tried alone in a build
// of its own, and every mutant must come back with the same outcome both times. It also checks that
// no chunk binary outlives its chunk, since a sweep has one per chunk and they are tens of megabytes.
func TestChunksReachTheVerdictsEachDefectReachesInABuildOfItsOwn(t *testing.T) {
	if testing.Short() {
		t.Skip("sweeps a generated module twice with the go command")
	}

	// Chained, so the second package's tests run the first package's code: a defect of the first
	// switched on while the second is tested would change the second's verdict.
	shape := fixtureShape{packages: 2, shared: true, chained: true}
	root := t.TempDir()
	writeFixture(t, root, shape, 0)

	var mutants []mutant.Mutant
	for index := range shape.packages {
		found, err := mutation.Generate(root, fixturePackage(index))
		if err != nil {
			t.Fatalf("enumerating the fixture must succeed, got error: %v", err)
		}
		mutants = append(mutants, found...)
	}

	sweep := func(batch int) []mutant.Result {
		bench, err := NewBench(context.Background(), Options{Source: root, Scratch: t.TempDir(), Width: 4, Batch: batch})
		if err != nil {
			t.Fatalf("preparing the bench must succeed, got error: %v", err)
		}
		defer bench.Close()

		if (bench.chunkRunner != nil) != (batch > 1) {
			t.Fatalf("chunks must be on exactly when the batch allows sharing, got runner %v at batch %d", bench.chunkRunner != nil, batch)
		}
		var notes bytes.Buffer
		bench.notes = &notes
		counting := &countingChunkRunner{inner: bench.chunkRunner}
		if bench.chunkRunner != nil {
			bench.chunkRunner = counting
		}

		results, _ := bench.Run(context.Background(), mutants, nil)
		if err := bench.Fault(); err != nil {
			t.Fatalf("the sweep must run to the end, got fault: %v", err)
		}

		if batch > 1 && counting.members.Load() == 0 {
			t.Error("no mutant was run in a chunk, so this compared the standalone path with itself")
		}
		// Agreement alone is not enough: a chunk that disagreed with its confirming trial has its
		// package tried again alone, so the final verdicts would agree even with a chunk that was
		// wrong. Nothing may have needed saying.
		if notes.Len() > 0 {
			t.Errorf("a sound sweep of this module must not fall back or disagree, but said:\n%s", notes.String())
		}

		if bench.chunks != "" {
			left, err := os.ReadDir(bench.chunks)
			if err != nil {
				t.Fatalf("reading the chunk directory must succeed, got error: %v", err)
			}
			for _, entry := range left {
				if entry.Name() != "test2json" {
					t.Errorf("a chunk binary outlived its chunk: %s", entry.Name())
				}
			}
		}

		return results
	}

	chunked := sweep(8)
	alone := sweep(1)

	counts := map[mutant.Outcome]int{}
	for index := range mutants {
		counts[chunked[index].Outcome]++
		if chunked[index].Outcome != alone[index].Outcome {
			t.Errorf("%s: %s with chunks, %s alone", mutants[index], chunked[index].Outcome, alone[index].Outcome)
		}
	}
	t.Logf("%d mutants agree: %v", len(mutants), counts)
}

// countingChunkRunner counts the member runs a chunk runner makes, so a test can tell chunks were
// used at all.
type countingChunkRunner struct {
	inner   ChunkRunner
	members atomic.Int64
}

func (c *countingChunkRunner) BuildChunk(ctx context.Context, moduleDir string, packageDirs []string, outputDir string) error {
	return c.inner.BuildChunk(ctx, moduleDir, packageDirs, outputDir)
}

func (c *countingChunkRunner) RunChunk(ctx context.Context, moduleDir, packageDir, binary string, member int, budget time.Duration) Reports {
	if member > 0 {
		c.members.Add(1)
	}

	return c.inner.RunChunk(ctx, moduleDir, packageDir, binary, member, budget)
}
