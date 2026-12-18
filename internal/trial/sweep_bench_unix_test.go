//go:build unix

package trial

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/typecheck"
)

// The benchmarks in this file measure what a sweep costs the machine, in the two currencies a
// sweep is actually short of: compiler CPU and build-cache disk. Wall clock is reported too, but
// it is the least useful of the three — it depends on how many cores the machine has idle, and
// those two do not.
//
// Every iteration rewrites the fixture's salt line, so every package under test compiles and
// links afresh exactly as it would in a sweep of changed code, while the standard library and the
// shared package stay compiled in a cache kept for the whole test binary. That cache is private:
// a benchmark that filled the developer's own build cache would be committing the very cost it
// measures.

var (
	// benchCacheOnce creates the build cache every benchmark here shares, and benchCacheDir is it.
	// Shared so the standard library is compiled once per test binary rather than once per run.
	benchCacheOnce sync.Once
	benchCacheDir  string
	benchCacheErr  error
	// benchSalt numbers the fixture rewrites. Process-wide, so no two iterations of any benchmark
	// in this test binary compile the same source into the cache they share.
	benchSalt atomic.Int64
)

func TestMain(m *testing.M) {
	benchSalt.Store(time.Now().UnixNano() % 1_000_000_000)
	code := m.Run()
	if benchCacheDir != "" {
		_ = os.RemoveAll(benchCacheDir)
	}
	os.Exit(code)
}

// benchCache is the build cache the benchmarks share.
func benchCache(b *testing.B) string {
	b.Helper()

	benchCacheOnce.Do(func() {
		benchCacheDir, benchCacheErr = os.MkdirTemp("", "mutest-bench-cache-")
	})
	if benchCacheErr != nil {
		b.Fatalf("creating the benchmark build cache must succeed, got error: %v", benchCacheErr)
	}

	return benchCacheDir
}

// processCPU is the processor time this process and every child it has waited for have used: the
// go commands and everything they waited for — compilers, linkers and test binaries — and the work
// the sweep does itself, which the in-process type check and the shared-build rewrite moved here
// from the go command. Counting only the children would credit those moves as savings.
func processCPU(b *testing.B) time.Duration {
	b.Helper()

	total := time.Duration(0)
	for _, who := range []int{syscall.RUSAGE_CHILDREN, syscall.RUSAGE_SELF} {
		var usage syscall.Rusage
		if err := syscall.Getrusage(who, &usage); err != nil {
			b.Fatalf("reading resource usage must succeed, got error: %v", err)
		}
		total += time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
	}

	return total
}

// diskUsage is the bytes and the files under a directory.
func diskUsage(b *testing.B, directory string) (int64, int64) {
	b.Helper()

	var bytes, files int64
	err := filepath.WalkDir(directory, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			bytes += info.Size()
			files++
		}

		return nil
	})
	if err != nil {
		b.Fatalf("measuring %s must succeed, got error: %v", directory, err)
	}

	return bytes, files
}

// sweepMeter is what one sweep cost, gathered by meteredToolchain as the bench drives it.
type sweepMeter struct {
	mu sync.Mutex
	b  *testing.B

	cache string

	probes           int
	probeWall        time.Duration
	probeInvocations int
	chunkBuilds      int
	binaryRuns       int
	invocations      int
	testElapsed      time.Duration
	// overhead is, per invocation, its wall clock less the longest any one package's tests ran:
	// what starting the go command and building cost. Packages in one invocation run side by side,
	// so subtracting the sum of their times would count the same seconds more than once.
	overhead time.Duration

	// Taken when the first trial or chunk build starts, which is after every probe and the type
	// check: what the processor spends after it is what the trials cost on their own.
	trialsStarted bool
	cpuAtTrials   time.Duration
}

func (m *sweepMeter) trialStarting() {
	if m.trialsStarted {
		return
	}
	m.trialsStarted = true
	m.cpuAtTrials = processCPU(m.b)
}

// meteredToolchain is the real toolchain with a meter on it. It is passed as the bench's tester and
// prober both, because a bench given a tester and no prober skips the baseline altogether.
type meteredToolchain struct {
	toolchain Toolchain
	meter     *sweepMeter
}

var (
	_ BudgetedTester = meteredToolchain{}
	_ Prober         = meteredToolchain{}
)

func (t meteredToolchain) Test(ctx context.Context, moduleDir string, packages []string) Reports {
	t.meter.mu.Lock()
	t.meter.trialStarting()
	t.meter.mu.Unlock()

	started := time.Now()
	reports := t.toolchain.Test(ctx, moduleDir, packages)
	wall := time.Since(started)

	t.meter.mu.Lock()
	defer t.meter.mu.Unlock()

	t.meter.invocations++
	longest := time.Duration(0)
	for _, report := range reports {
		t.meter.testElapsed += report.Elapsed
		longest = max(longest, report.Elapsed)
	}
	t.meter.overhead += max(wall-longest, 0)

	return reports
}

func (t meteredToolchain) WithBudget(budget time.Duration) Tester {
	t.toolchain.Budget = budget

	return t
}

// BuildChunk is a go command like any trial's, and is counted with them as an invocation.
func (t meteredToolchain) BuildChunk(ctx context.Context, moduleDir string, packageDirs []string, outputDir string) error {
	t.meter.mu.Lock()
	t.meter.trialStarting()
	t.meter.mu.Unlock()

	err := t.toolchain.BuildChunk(ctx, moduleDir, packageDirs, outputDir)

	t.meter.mu.Lock()
	defer t.meter.mu.Unlock()

	t.meter.invocations++
	t.meter.chunkBuilds++

	return err
}

// RunChunk runs a test binary and no go command, so it is counted on its own.
func (t meteredToolchain) RunChunk(ctx context.Context, moduleDir, packageDir, binary string, member int, budget time.Duration) Reports {
	reports := t.toolchain.RunChunk(ctx, moduleDir, packageDir, binary, member, budget)

	t.meter.mu.Lock()
	defer t.meter.mu.Unlock()

	t.meter.binaryRuns++

	return reports
}

func (t meteredToolchain) Probe(ctx context.Context, moduleDir string, requests []ProbeRequest) []Baseline {
	started := time.Now()
	baselines := t.toolchain.Probe(ctx, moduleDir, requests)

	t.meter.mu.Lock()
	defer t.meter.mu.Unlock()

	t.meter.probes += len(requests)
	t.meter.probeInvocations++
	t.meter.probeWall += time.Since(started)

	return baselines
}

// sweepCost is the totals across a benchmark's iterations.
type sweepCost struct {
	mutants       int
	wall          time.Duration
	setup         time.Duration
	cpu           time.Duration
	trialCPU      time.Duration
	probes        int
	probeCalls    int
	chunkBuilds   int
	binaryRuns    int
	probeWall     time.Duration
	invocations   int
	testElapsed   time.Duration
	overhead      time.Duration
	cacheGrowth   int64
	cacheNewFiles int64
}

// benchmarkSweep sweeps a fixture of the given shape once per iteration through a real bench and
// the real go command, and reports per-mutant costs.
func benchmarkSweep(b *testing.B, shape fixtureShape, perPackage, width int) {
	if testing.Short() {
		b.Skip("sweeps a generated module with the go command")
	}

	cache := benchCache(b)
	root := b.TempDir()
	writeFixture(b, root, shape, int(benchSalt.Add(1)))
	mutants := fixtureMutants(b, root, shape, perPackage)
	// Into the private cache: the go command may build test2json, and that must not land in the
	// developer's own.
	testToJSON, err := resolveTestToJSON(root, b.TempDir(), append(Toolchain{}.environment(), "GOCACHE="+cache))
	if err != nil {
		b.Fatalf("finding test2json must succeed, got error: %v", err)
	}

	sweep := func() sweepCost {
		meter := &sweepMeter{b: b, cache: cache}
		metered := meteredToolchain{
			meter: meter,
			toolchain: Toolchain{
				Parallelism: buildParallelism(width),
				Environment: []string{"GOCACHE=" + cache, "GOTMPDIR=" + b.TempDir()},
			},
		}

		// The bench builds this itself when it runs the real toolchain; given a metered one it has to
		// be handed the same thing.
		typechecker := typecheck.Module{Dir: root, Environment: metered.toolchain.environment(), Workers: width}
		metered.toolchain.TestToJSON = testToJSON

		// The whole sweep, setup and probes included: a probe compiles the packages under test with
		// coverage, and the type check compiles export data, and a sweep pays for both every time.
		cacheBefore, filesBefore := diskUsage(b, cache)
		cpuBefore := processCPU(b)
		started := time.Now()

		bench, err := NewBench(context.Background(), Options{
			Source:      root,
			Scratch:     b.TempDir(),
			Width:       width,
			Batch:       defaultBenchBatch,
			Environment: []string{"GOCACHE=" + cache},
			Tester:      metered,
			Prober:      metered,
			Typechecker: typechecker,
			ChunkRunner: metered,
		})
		if err != nil {
			b.Fatalf("preparing the bench must succeed, got error: %v", err)
		}
		setup := time.Since(started)

		results, _ := bench.Run(context.Background(), mutants, nil)
		wall := time.Since(started)
		cpu := processCPU(b) - cpuBefore
		if err := bench.Close(); err != nil {
			b.Fatalf("closing the bench must succeed, got error: %v", err)
		}

		for _, result := range results {
			if result.Outcome == mutant.Errored {
				b.Fatalf("a benchmarked sweep must not error, or it measures a broken path: %s: %s", result.Mutant, result.Detail)
			}
		}

		cacheAfter, filesAfter := diskUsage(b, cache)
		trialCPU := time.Duration(0)
		if meter.trialsStarted {
			trialCPU = processCPU(b) - meter.cpuAtTrials
		}

		return sweepCost{
			mutants:       len(mutants),
			wall:          wall,
			setup:         setup,
			cpu:           cpu,
			trialCPU:      trialCPU,
			probes:        meter.probes,
			probeCalls:    meter.probeInvocations,
			chunkBuilds:   meter.chunkBuilds,
			binaryRuns:    meter.binaryRuns,
			probeWall:     meter.probeWall,
			invocations:   meter.invocations,
			testElapsed:   meter.testElapsed,
			overhead:      meter.overhead,
			cacheGrowth:   cacheAfter - cacheBefore,
			cacheNewFiles: filesAfter - filesBefore,
		}
	}

	// Untimed: the first sweep against an empty cache compiles the standard library, which no
	// sweep after it pays again.
	_ = sweep()

	b.ResetTimer()

	var total sweepCost
	for range b.N {
		b.StopTimer()
		writeFixture(b, root, shape, int(benchSalt.Add(1)))
		b.StartTimer()

		cost := sweep()
		total.mutants += cost.mutants
		total.wall += cost.wall
		total.setup += cost.setup
		total.cpu += cost.cpu
		total.trialCPU += cost.trialCPU
		total.probes += cost.probes
		total.probeCalls += cost.probeCalls
		total.chunkBuilds += cost.chunkBuilds
		total.binaryRuns += cost.binaryRuns
		total.probeWall += cost.probeWall
		total.invocations += cost.invocations
		total.testElapsed += cost.testElapsed
		total.overhead += cost.overhead
		total.cacheGrowth += cost.cacheGrowth
		total.cacheNewFiles += cost.cacheNewFiles
	}

	perMutant := func(value float64) float64 { return value / float64(total.mutants) }
	milliseconds := func(duration time.Duration) float64 { return float64(duration) / float64(time.Millisecond) }

	b.ReportMetric(perMutant(total.cpu.Seconds()), "cpu-s/mutant")
	b.ReportMetric(perMutant(total.trialCPU.Seconds()), "trial-cpu-s/mutant")
	b.ReportMetric(perMutant(float64(total.cacheGrowth)/(1<<20)), "cache-MB/mutant")
	b.ReportMetric(perMutant(float64(total.cacheNewFiles)), "cache-files/mutant")
	b.ReportMetric(perMutant(milliseconds(total.wall)), "ms/mutant")
	b.ReportMetric(perMutant(float64(total.invocations)), "trial-invocations/mutant")
	b.ReportMetric(perMutant(float64(total.chunkBuilds)), "chunk-builds/mutant")
	b.ReportMetric(perMutant(float64(total.binaryRuns)), "binary-runs/mutant")
	b.ReportMetric(perMutant(milliseconds(total.overhead)), "go-overhead-ms/mutant")
	b.ReportMetric(perMutant(milliseconds(total.testElapsed)), "test-ms/mutant")
	b.ReportMetric(milliseconds(total.setup)/float64(b.N), "setup-ms")
	if total.probes > 0 {
		b.ReportMetric(milliseconds(total.probeWall)/float64(total.probes), "probe-ms/package")
		b.ReportMetric(float64(total.probeCalls)/float64(total.probes), "probe-invocations/package")
	}
}

// defaultBenchBatch mirrors the command's -batch default, so the benchmark batches as a sweep does.
const defaultBenchBatch = 8

// BenchmarkSweepOnePackage measures the workload of checking tests just written: one package of a
// service, linking the TLS stack, every mutant its own invocation because no two mutants of one
// package may share one.
func BenchmarkSweepOnePackage(b *testing.B) {
	benchmarkSweep(b, oneHeavyPackage, 24, 4)
}

// BenchmarkSweepManyPackages measures the whole-module workload: sixteen independent packages
// sharing one dependency, twelve mutants each, where batching, probing and chunks all apply. Twelve
// rather than a token few, because a real module has dozens of mutants per package and a benchmark
// with three would measure a sweep nobody runs.
func BenchmarkSweepManyPackages(b *testing.B) {
	benchmarkSweep(b, manyPackages, 12, 4)
}

// actionRecord is the part of one entry of the go command's -debug-actiongraph output read here.
// The flag is undocumented and unstable, which is why BenchmarkTrialPhases skips rather than
// reports zeros when the file does not read.
type actionRecord struct {
	Mode      string
	Cmd       []string
	TimeStart time.Time
	TimeDone  time.Time
	CmdUser   time.Duration
	CmdSys    time.Duration
}

// BenchmarkTrialPhases splits one trial of the heavy package into what the go command spends it
// on: loading and planning, compiling, vetting, linking and running. It is what decides which
// optimisation is worth making, so it reports CPU per phase rather than only time, and how many
// packages one defect forces the compiler to redo.
func BenchmarkTrialPhases(b *testing.B) {
	if testing.Short() {
		b.Skip("runs the go command against a generated module")
	}

	cache := benchCache(b)
	root := b.TempDir()
	shape := oneHeavyPackage
	writeFixture(b, root, shape, int(benchSalt.Add(1)))

	target := fixturePackage(0)
	// One real defect, applied after every rewrite of the salt. The salt sits at the end of the file,
	// so rewriting it moves none of the defect's offsets.
	var defect mutant.Mutant
	for _, candidate := range fixtureMutants(b, root, shape, 24) {
		if candidate.Site.Func == "Clamp" && candidate.Operator == "negate-conditional" {
			defect = candidate

			break
		}
	}
	if defect.Operator == "" {
		b.Fatal("the fixture must hold a negate-conditional mutant in Clamp")
	}
	apply := func() {
		b.Helper()
		path := filepath.Join(root, filepath.FromSlash(defect.Site.File))
		original, err := os.ReadFile(path)
		if err != nil {
			b.Fatalf("reading the target must succeed, got error: %v", err)
		}
		mutated, err := defect.Apply(original)
		if err != nil {
			b.Fatalf("applying the defect must succeed, got error: %v", err)
		}
		if err := os.WriteFile(path, mutated, 0o600); err != nil {
			b.Fatalf("writing the defect must succeed, got error: %v", err)
		}
	}
	apply()

	toolchain := Toolchain{
		Parallelism: buildParallelism(4),
		Environment: []string{"GOCACHE=" + cache, "GOTMPDIR=" + b.TempDir()},
	}
	graphFile := filepath.Join(b.TempDir(), "actions.json")

	type phases struct {
		wall, load, run                  time.Duration
		cpu, compileCPU, vetCPU, linkCPU time.Duration
		compiled                         int
	}

	trial := func() (phases, bool) {
		cpuBefore := processCPU(b)
		started := time.Now()
		reports, _, _ := toolchain.execute(context.Background(), root, []string{target}, "-debug-actiongraph="+graphFile)
		measured := phases{wall: time.Since(started), cpu: processCPU(b) - cpuBefore}
		if _, ok := reports[target]; !ok {
			b.Fatalf("the trial must reach a verdict about %s, or this measures a broken path", target)
		}

		body, err := os.ReadFile(graphFile)
		if err != nil {
			return measured, false
		}
		var actions []actionRecord
		if err := json.Unmarshal(body, &actions); err != nil || len(actions) == 0 {
			return measured, false
		}

		first := time.Time{}
		for _, action := range actions {
			if !action.TimeStart.IsZero() && (first.IsZero() || action.TimeStart.Before(first)) {
				first = action.TimeStart
			}
			if action.Cmd == nil {
				if action.Mode == "test run" {
					measured.run += action.TimeDone.Sub(action.TimeStart)
				}

				continue
			}
			spent := action.CmdUser + action.CmdSys
			switch action.Mode {
			case "build":
				measured.compileCPU += spent
				measured.compiled++
			case "vet":
				measured.vetCPU += spent
			case "link":
				measured.linkCPU += spent
			}
		}
		if !first.IsZero() {
			measured.load = first.Sub(started)
		}

		return measured, true
	}

	// Untimed, for the same reason as the sweeps: the first trial against an empty cache compiles
	// the standard library.
	if _, ok := trial(); !ok {
		b.Skip("this go command's -debug-actiongraph output did not read; the flag is undocumented and may have changed")
	}

	b.ResetTimer()

	var total phases
	for range b.N {
		b.StopTimer()
		writeFixture(b, root, shape, int(benchSalt.Add(1)))
		apply()
		b.StartTimer()

		measured, ok := trial()
		if !ok {
			b.Fatal("the action graph read once and then stopped reading")
		}
		total.wall += measured.wall
		total.load += measured.load
		total.run += measured.run
		total.cpu += measured.cpu
		total.compileCPU += measured.compileCPU
		total.vetCPU += measured.vetCPU
		total.linkCPU += measured.linkCPU
		total.compiled += measured.compiled
	}

	per := func(duration time.Duration) float64 {
		return float64(duration) / float64(time.Millisecond) / float64(b.N)
	}
	b.ReportMetric(per(total.cpu), "cpu-ms/trial")
	b.ReportMetric(per(total.compileCPU), "compile-cpu-ms/trial")
	b.ReportMetric(per(total.vetCPU), "vet-cpu-ms/trial")
	b.ReportMetric(per(total.linkCPU), "link-cpu-ms/trial")
	b.ReportMetric(per(total.cpu-total.compileCPU-total.vetCPU-total.linkCPU), "other-cpu-ms/trial")
	b.ReportMetric(per(total.load), "load-ms/trial")
	b.ReportMetric(per(total.run), "run-ms/trial")
	b.ReportMetric(float64(total.compiled)/float64(b.N), "compiled-packages/trial")
}
