# mutest: measure, then cut, what a trial costs

## Context

A sweep is slow because of how the go command works, not because of mutest's own code. Every
trial is one `go test` invocation, and each invocation loads and hashes the whole package graph,
compiles the mutated package, vets it, links a fresh test binary and runs the whole suite. If we do
nothing, a single-package sweep (the README's "usual way") keeps paying all of that once per
mutant, and the tool stays something people run weekly in CI instead of after writing a test.

Decisions taken with the user: optimise **up to mutant schemata, gated by measurement**, and
benchmark **both** workloads (one heavy package, many packages) from the start. The user named
the two pains to steer by: **compile CPU** and **build-cache disk**. So the headline metrics are
`cpu-s/mutant` and `cache-MB/mutant`, with wall clock third, and every step is judged on those.

How each step answers the two pains:

| Step | Compile CPU | Cache disk |
|------|-------------|------------|
| 1a `-vet=off` | one type-check pass less per trial | no vet output cached per trial |
| 2 in-process type check | no go command for ~10% of trials | those trials write nothing |
| 3 cache program | none | trial output never outlives its trial; growth is zero |
| 4 hybrid schemata | one compile and link per package chunk, not per mutant | one build's output per chunk |

### Review findings (read from code and the Go 1.27.2 `cmd/go` source; nothing timed yet)

| # | Finding | Where | Expected effect |
|---|---------|-------|-----------------|
| 1 | Two mutants of one package never share an invocation, so `-packages x` runs at batch 1: start + compile + link + run per mutant | `internal/trial/bench.go` `batches` | The floor. Only schemata removes it |
| 2 | Vet runs on every trial; no `-vet=off` is passed, so each mutant is type-checked twice | `internal/trial/toolchain.go` `arguments` | Cheap, every trial |
| 3 | A mutant that does not compile costs a whole invocation (about 10% of trials in the README sample) | `tryBatch` → `outcomeOf` | Settle in-process with `go/types` |
| 4 | Probes are one invocation per package, while trials share one | `bench.go` `probeAll` | Whole-module sweeps only |
| 5 | `copyTree` copies every file, `.git` included, once per worker | `bench.go` `copyTree` | Unknown; measure setup first |
| 6 | `go.mod` is re-read on every trial | `toolchain.go` `modulePath` | Micro; fix in passing |
| 7 | Only two benchmarks exist and neither runs a trial | `toolchain_test.go`, `mutation_test.go` | No way to see a regression today |

Already right and left alone: `-trimpath` cache sharing, `-p` bound, debug info already omitted
by `go test` (`OmitDebug`), the private build cache.

Rejected, with the trade-off:
- `-failfast`: faster kills, but `KilledBy` would hold only the first failing test and the
  "tests that caught nothing" list (`scorecard.go` `IdleTests`) would become wrong.
- `-overlay` instead of module copies: no copying, but tests would run inside the real working
  tree, concurrently, against the promise that it is never written.
- Replaying compile/link commands without the go command: reimplements the build graph, the same
  mistake `dependency` already made once and documented.
- A verdict cache across sweeps: any test edit invalidates it, and a stale kill is a hidden survivor.
  Later built as a ledger keyed by a fingerprint of each package's whole test binary, which answers
  the staleness; see `plan-incremental-sweeps.md`.
- `-gcflags=-N -l` on the mutated package: cheaper compiles, but tests that count allocations or
  time would fail for a reason that is not the mutant, which is a false kill.

## Method

One loop per step, one commit per step, on `main`:

1. Run the benchmarks before (`-count 6`), keep the raw output.
2. Make the change with its unit tests.
3. Run the benchmarks after; compare with `benchstat` (run via `go run golang.org/x/perf/cmd/benchstat@latest`, not added to `go.mod`).
4. Keep the change only if its target metric moves beyond noise; otherwise revert and note why.
5. Sweep the touched package: `go run . -packages internal/trial -limit 20m` (with `-cool`, or not at all, between 20:00 and 06:00).
6. `gofmt -l .`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run`, `go test -race -count=1 ./...`.

Constraints that override the global Go preferences here: the binary is **stdlib-only** (CI checks
it), so `encoding/json` stays and no new dependency is added; `pgregory.net/rapid` is allowed in tests.

## Phase 0: benchmarks and the regression net (no behaviour change, ~1h agent time)

**Fixture.** A generator in test code, `internal/trial/fixture_test.go`, writes a module into
`b.TempDir()` with three dials: package count, in-module fan-in, and dependency weight (a "heavy"
package imports `net/http` and `crypto/tls` so the link is realistic). Stdlib-only, so it is
hermetic. Two named shapes: **one heavy package** and **sixteen independent packages**.

**Benchmarks**, `internal/trial/sweep_bench_unix_test.go`, skipped under `-short`, fixed `Width` and a
fixed mutant count so runs compare, private `GOCACHE` warmed outside the timer:

- `BenchmarkSweepOnePackage`, `BenchmarkSweepManyPackages`: a real `NewBench` + `Run`. Metrics
  via `b.ReportMetric`, gathered by a counting decorator around `Toolchain` passed as
  `Options.Tester` and `Options.Prober` (both, or the bench skips probing):
  `cpu-s/mutant` (user + system time of this process and every child it waited for, from
  `getrusage`), `cache-MB/mutant` and `cache-files/mutant` (growth of the private `GOCACHE`
  across the trial phase), `ms/mutant`, `invocations/mutant`, `go-overhead-ms/mutant`
  (invocation wall minus the tests' own `Report.Elapsed`), `test-ms/mutant`, `setup-ms`
  (copies + graph), `probe-ms/package`.
- `BenchmarkTrialPhases`: one invocation through `Toolchain.execute` with
  `-debug-actiongraph=<file>` as an extra argument; the per-action `TimeStart`/`TimeDone` give
  `load-ms`, `compile-cpu-ms`, `vet-cpu-ms`, `link-cpu-ms`, `run-ms` and `compiled-packages/trial` (how many
  packages one defect forces the compiler to redo). The flag is undocumented, so the
  benchmark skips with a reason when the file does not parse instead of reporting zeros.

**Regression tests** are counts, never wall-clock, so they cannot flake or rot:

- a real two-mutant sweep of the fixture agrees with expected outcomes (killed / survived /
  invalid), which is the reference every later phase is compared against;
- invocation budget: N pending mutants over k independent packages at batch w cost at most the
  bound the batching property tests already state (`batch_property_test.go`), extended to probes;
- each later step adds its own (listed below).

Also in Phase 0: property tests 1-3 from the section below.

Deliverable: a table of where a trial's time goes for both shapes, reported before anything changes.

## Property tests with rapid, where the gain is high

Existing rapid coverage is good for pure helpers (mutant spans, batching, dependency graph,
coverage, scorecard, byte sizes). The gaps are the code that turns go command output into a
verdict and the code every optimisation below rewrites. A wrong answer there is a hidden survivor,
which no example test reliably catches. Ranked by gain; the first three land in Phase 0, before any
behaviour changes, so they guard every later step.

| Pri | Property (file) | Why it pays |
|-----|-----------------|-------------|
| 1 | **`classify` agrees with a reference model** over generated test2json streams: random packages, tests, subtests, interleaving, build-fail via `FailedBuild` and via the `[build failed]`/`[setup failed]` line, timeout panics, non-JSON lines. Checks: a package with no terminal event is absent; `Failed`/`Tests`/`Skipped` are sorted, distinct, top-level only; one package's events never change another's report; a logged phrase never makes `CompileFailed`. Plus `FuzzClassify` (no panic, diagnostic bounded by `maxDiagnostic`). (`internal/trial/classify_property_test.go`) | The one parser every verdict passes through, and today only examples cover it. Phases 1b and 4 feed it new shapes (multi-package probes, `test2json` on a bare binary) |
| 2 | **`Bench.Run` with a scripted tester**: for random mutant sets, packages, widths, batch sizes and per-package scripted reports: exactly one result per mutant in input order; outcome equals `verdictFromBaseline` else `outcomeOf` of that package's report; every module copy is byte-identical to the source afterwards; invocation count ≤ ⌈pending/batch⌉ per independent set; cancelling at a random point leaves no empty outcome. (`internal/trial/bench_property_test.go`) | Every phase changes what `Run` dispatches. This is the invariant the speed-ups must not move, checked in milliseconds without a toolchain |
| 3 | **Verdict precedence**: for random `Baseline`/`Report` flag combinations, `verdictFromBaseline` and `outcomeOf` match a written-out decision table (toolchain failure > compile failed > no test files > failing > unreached; compile > no tests > timeout > pass > kill), and a caught outcome is never produced from a report that did not run. | The comments say "the order is the whole of it"; nothing checks the order exhaustively |
| 4 | **Probe batching (1b)**: for random package sets with random silent/refused members, each package gets exactly one baseline, a member's failure never appears on a neighbour, and a package's baseline equals what probing it alone yields from the same scripted prober. | New code, attribution bug class |
| 5 | **Type checker (2) is one-sided**: over `mutation`'s generated packages (reuse the generator in `mutation_property_test.go`), the unmutated source is never `invalid`; whenever the checker says `invalid`, `go build` of that mutant also fails (differential, sampled, skipped under `-short`). | A false `invalid` deletes a survivor from the report |
| 6 | **Cache helper (3)**: random sequences of put/get/close across the kept and trial stores against a map model: a get returns exactly the bytes put, `DiskPath` exists until its trial store is removed, kept entries survive every trial removal, trial puts never reach the kept store. `FuzzCacheRequest` on the decoder. | Protocol state machine; the disk guarantee rests on it |
| 7 | **Hybrid schemata (4) are equivalent**: for generated functions and their mutants in every switchable tier, the schema with no id selected is the original program, and with id *i* selected behaves as `mutant.AppendTo` of *i* (a generated table of inputs run on both builds, sampled); every inline encoding evaluates each operand exactly once (counted through generated side-effecting calls). | The whole correctness argument for the largest change |

Not worth a property test: `buildParallelism`, `budgetFor`, flag wiring and help text (small,
enumerable, already covered by examples). Each new property gets a comment saying what it
covers and why, and is mutation-checked with mutest on its package before the phase is kept.

## Phase 1: cheap wins (~1h agent time)

**1a. `-vet=off`** in `Toolchain.arguments`. First a test pinning what a vet-rejected mutant is
reported as today. Trade-off: mutants that compile but trip vet stop being `invalid` and get a
real verdict, and a package that only fails vet becomes measurable; scores shift slightly on
such modules. Tests: arguments carry `-vet=off` for trials and probes alike (extend
`TestTheBenchBoundsTheToolchainItBuilds` style tests in `toolchain_test.go`). Update the `-why` text.

**1b. Batched probes.** `probeAll` hands each worker up to `batch` packages per invocation with
one `-coverprofile`; independence is not needed because nothing is mutated. Rules that keep
attribution right: `-against` stays one probe per package (it needs `-coverpkg`); any member the
invocation reached no verdict about is re-probed alone, so one nested module or refused package
cannot blame its neighbours; duration still comes from each package's own `Report.Elapsed`.
Tests with the existing `recordingTester`-style doubles: P packages cost at most ⌈P/batch⌉ probe
invocations when all report, a silent member is re-probed alone and only it carries the
`ToolchainFailure`, `Announce` still fires once per package.

**1c. Read the module path once** in `NewBench` and carry it on `Toolchain`.

**1d. Module copies: decide from `setup-ms`.** Act only if setup is a visible share of a sweep.
Skipping `.git` is the candidate; its trade-off is that a suite that shells out to git would then
fail its baseline (visibly, as "tests were already failing"), so it is raised with the user
before it is made, not assumed.

## Phase 2: settle invalid mutants without a trial (~2h agent time)

New package `internal/typecheck`: loads a package's export data once
(`go list -export -deps -json`, `importer.ForCompiler(fset, "gc", lookup)`), then for each mutant
re-parses only the mutated file and runs `types.Config.Check` with `GoVersion` from `go.mod`.
The bench asks it before queueing a trial, next to `verdictFromBaseline`, through a small
consumer-side interface (nil disables it, as `Keeper` and `Grouper` do).

One-sided by construction, because a false `invalid` is a hidden survivor:
- a mutant is settled `invalid` only if the **unmutated** package checks clean in-process and the
  mutated one does not; anything else goes to a trial as today;
- if the unmutated package does not check clean (toolchain newer than the binary's `go/types`,
  cgo, anything unexpected) the check turns itself off for that package and says so once;
- test files are not judged here; a mutant that only breaks a test file's build still reaches
  the toolchain and is reported as now.

Tests: every operator in `testdata/operators.go` gets the same valid/invalid answer from the
checker and from the real compiler (differential, skipped under `-short`); a rapid property that
the unmutated source of a generated package is never called invalid; an invalid mutant costs zero
tester invocations; a self-disabled package sends everything to trials. The result detail gains
the first type error.

This is also the precondition for Phase 4: one non-compiling mutant would break a shared build.

## Phase 3: trial output that never reaches the cache (~2-3h agent time)

**Gate.** Go ahead if `cache-MB/mutant` is still material after Phases 1-2 (it is expected to be:
every remaining trial still caches archives nothing reads again).

The go command can delegate its cache to a helper program (`GOCACHEPROG`, a documented JSON
protocol over stdin/stdout, stable since Go 1.24; checked in `cmd/go/internal/cacheprog`). mutest
becomes that helper for its own go commands, by re-invoking its own binary:

- *Data:* two stores in mutest's own layout, so nothing depends on the go command's cache
  format. A **kept** store under `-cache` (what unmutated runs produce) and a **trial** store
  inside the scratch, one directory per invocation.
- *Behaviour:* during probes, and one unmutated non-coverage warm-up build per package, puts go
  to the kept store. During a trial, gets are served from kept then trial; puts go to the trial
  directory, which the worker removes when its invocation returns.
- *Consequences:* cache growth per trial is zero; the eviction pause, the reader/writer gate
  around every trial and the "two sweeps sharing a cache" caveat stop applying on this path;
  `-cache-budget` bounds only the kept store.
- *Trade-offs:* one small helper process per go command; Go 1.23 has no stable `GOCACHEPROG`,
  so there the current budget-and-trim path stays as is. Two paths cost maintenance; raising the
  floor to 1.24 would delete one of them and is the user's call, not made here.

Tests: a protocol test driving the helper with recorded requests (put then get returns the same
bytes and an existing `DiskPath`; unknown commands refused as the protocol requires) plus a
`FuzzRequest` for the decoder; a trial-phase put never lands in the kept store; removing a trial
directory leaves every kept entry readable; a real two-mutant sweep leaves the kept store's size
unchanged between the end of probing and the end of the sweep (the regression test for the disk
pain itself); the toolchain picks the helper on 1.24+ and the old path on 1.23.

## Phase 4: hybrid schemata, mutants clubbed into one build (~5-7h agent time)

**Gate.** Go ahead only if, after Phases 1-3, `BenchmarkTrialPhases` shows load + compile + link
at 60% or more of `cpu-s/mutant` on the one-package shape. Below that, test time is the cost and
the next lever is test selection (out of scope). The gate result is reported to the user either
way before work starts. Phase 0 also prints a histogram of `-list` by tier (below) for this
module and the fixture, so the order of the tiers is decided by measured share, not guessed.

**Idea.** Not every mutant needs the same mechanism. Each one is put in the cheapest tier that can
carry it; everything a tier can carry is clubbed into one build per package chunk, and selected at
run time by an id the binary reads once from its environment. What no tier can carry keeps today's
one-build-per-mutant path. The tier is decided syntactically by the enumerator, which already holds
the AST; no type information is needed for any tier.

**Data model.** A sealed variant on the mutant (one unexported marker method, exhaustive switch):

| Tier | Carries | Encoding in the schema source | Code growth |
|------|---------|--------------------------------|-------------|
| `inlineCondition` | every mutant whose original and replacement are boolean expressions: conditional-boundary, negate-conditional, logical-connector, remove-negation, guard-never/always, boolean-literal | `((mutestOn(7) && (a <= b)) \|\| (!mutestOn(7) && (a < b)))`. Short-circuit evaluates exactly one side, so operands with side effects run once; the result stays untyped bool or the operands' named bool type, so it is assignable wherever the original was | a few bytes per mutant |
| `inlineStatement` | a whole statement swapped for another: remove-statement, increment, assign operators, loop-control, error-swallow, remove-defer, goroutine-inline | `if mutestOn(7) { <replacement> } else { <original> }`. `break`/`continue`/`defer`/`go`/`return` keep their meaning inside an `if` | a statement per mutant |
| `functionCopy` | the rest inside a function body: arithmetic, bitwise, shift, numeric and string literals, argument-swap, field-omit/swap, append-nothing, channel-buffer, select-default, context-detach | one renamed copy of the enclosing function per mutant, made with `mutant.AppendTo`, and a dispatch at the top of the original. Recursion goes back through the dispatch, so the defect applies everywhere, as it does in its own build | the function's size per mutant |
| `standalone` | anything outside a function body (package-level vars, consts, struct tags), anything in a constant context (const declarations, array lengths), and functions that call `recover`, `runtime.Caller*` or carry `//go:` directives | today's per-mutant path, batched across independent packages as now | none |

**Clubbing rules.**
- Within a package: all `inline*` mutants share one build. `functionCopy` mutants are chunked by
  the bytes they add, capped at a multiple of the package's own source size (the multiple is a
  benchmark result, not a constant picked here).
- Across packages: activation is at run time, so a schema of package B linked into A's test
  binary is inert unless B's id is selected. Building schemata therefore no longer needs the
  independence rule: one `go test -c -o <dir>` invocation builds the chunk for every target
  package at once (multi-package `-c` with `-o` directory exists since Go 1.21, inside the 1.23
  floor). Batching by independence remains for `standalone` mutants only.
- Each generated chunk is type-checked in-process (Phase 2) before the build. A mutant that breaks
  the chunk is found by bisection and demoted one tier (inline → functionCopy → standalone), so one
  awkward site never costs its neighbours their shared build.

**Run.** One binary per package chunk, executed once per mutant with its id set, from the package
directory of an unmutated worker copy, under `-test.timeout` and `-test.count=1`, its output fed
through `$(go env GOTOOLDIR)/test2json` executed directly (no go command start) so `classify` is
reused unchanged. Workers run mutants of the same package side by side; a binary is deleted when
its chunk's last mutant is settled, so disk holds one binary per worker, not one per mutant.

**Soundness guards**, because a false kill hides a survivor:
1. *Schema baseline.* Each binary is first run with no id set. Its passing, failing and skipped
   tests must equal the package's real baseline; any difference (a test that counts allocations,
   inspects function names or stack depth, or reads its own source) sends that chunk back to the
   per-mutant path, and the report says so once per package.
2. *Sampled confirmation.* A random sample of each package's schema verdicts (5%, at least one per
   verdict class, seeded and printed so it can be replayed) is re-tried on the per-mutant path. A
   disagreement demotes the package to per-mutant for the rest of the sweep and is reported with
   both verdicts, as a bug worth filing.
3. *Diagnosis.* `-batch 1` keeps its documented meaning — each defect alone in its own build — and
   therefore also turns schemata off. No new flag.

**Trade-offs to state in `-why`:** schema code changes inlining and frame layout of mutated
functions, which guard 1 catches in the unmutated state but cannot fully rule out with a mutant
active; guard 2 bounds that risk statistically, not absolutely. Mixed tiers mean two run paths to
maintain. In return, compile CPU becomes roughly one build per package chunk instead of one per
mutant, and cache growth per mutant falls to the chunk's share.

**Delivery order inside the phase**, each step benchmarked and kept only if it moves
`cpu-s/mutant`: (a) the run path plus `inlineCondition`, (b) `inlineStatement`, (c)
`functionCopy` with chunking, (d) cross-package clubbing. Each step is useful on its own, so the
phase can stop wherever the gains flatten.

**Safety net in tests:** property 7 (below, extended to all three switchable tiers: id unset is the
original program, id *i* behaves as `mutant.AppendTo` of *i*); a differential test that schemata
and per-mutant paths agree on every mutant of the fixture; a property that tier assignment never
puts a site in a constant context or outside a function body into a switchable tier; and the same
comparison run by hand over `internal/mutant` and `internal/coverage` (`-results` from both,
diffed) before the phase is kept.

## Files

- `internal/trial/toolchain.go` (arguments, module path), `bench.go` (`probeAll`, pre-trial
  settling, later the schemata runner), `probe.go` (multi-package probe).
- New: `internal/trial/fixture_test.go`, `internal/trial/sweep_bench_unix_test.go`,
  `internal/typecheck/` (Phase 2), the cache helper beside `internal/buildcache` (Phase 3),
  schemata code in `internal/mutation` or a sibling (Phase 4).
- `main.go` (`whyItWorksThatWay`, wiring), `README.md`, package comments: updated in the same
  commit as the behaviour they describe.
- Reused as is: `recordingTester` / `statedGrouper` doubles (`bench_test.go`, `batch_test.go`),
  `Toolchain.execute` extra arguments, `classify`, `coverage.Parse`, `mutant.AppendTo`,
  `dependency.Load`.

## Verification

- Per step: the Method loop above; benchstat before/after quoted from raw output, not summarised.
- Break the tests on purpose: `go run . -packages internal/trial` (and `internal/typecheck`) after
  each phase; new survivors in changed code get a test or a stated reason.
- End to end: `go run . -packages internal/mutant -results /tmp/after.json` compared with the same
  run on the starting commit. Outcomes must match except the mutants Phase 1a moves out of `invalid`.
- CI's existing self-sweep check ("at least one invalid mutant") must still pass on 1.23 and stable.
- After each phase: a review board of Sonnet subagents (Go toolchain, mutation-testing soundness,
  benchmarking method, concurrency), then a second round where each assesses all findings.
- A copy of this plan is committed with the first change as `docs/plan-trial-performance.md`.
  Commits stay local; nothing is pushed without being asked (the repository is public).

## Phase 0 measurements (Apple M4 Pro, Go 1.27.2, 6 runs, medians; first metric definitions)

Measured with the first definitions: CPU of child processes only, and cache growth from the first
trial on. The end-to-end table under Results uses the later ones and is not directly comparable.

| Metric | One heavy package (24 mutants) | Sixteen packages (48 mutants) |
|--------|-------------------------------|-------------------------------|
| cpu-s/mutant | 0.348 | 0.263 |
| trial-cpu-s/mutant | 0.321 | 0.121 |
| cache (KiB/mutant) | 168 | 114 |
| invocations/mutant | 0.58 | 0.08 |
| go-overhead-ms/mutant | 186 | 91 |
| probe-ms/package | 430 | 610 |
| setup-ms | 28 | 52 |

One trial of the heavy package (`BenchmarkTrialPhases`): 564 ms CPU, of which compile 43, vet 20,
link 122 and everything else 382. "Everything else" is a residual: it holds the go command's own work
and the test binary's, and a test binary run alone measured close to zero on this fixture, which is
the only evidence that most of it is the go command. One sample of the same benchmark later gave
407 ms, so single samples vary by about a quarter. Two packages are recompiled per defect. On macOS a freshly linked binary also waits about
190 ms of wall clock on its first exec, and `go test` links into a new directory every time.

Tier shares over this module's 2971 mutants (operators mapped provisionally): inlineCondition
about 54%, inlineStatement about 12%, functionCopy about a third.

## Results

Measured on an Apple M4 Pro, Go 1.27.2, with `-benchtime 1x -count 6` and benchstat. Every figure is
from the generated benchmark module, whose tests take microseconds: compile and link dominate it far
more than they would a suite that takes seconds, so these are not production estimates. CPU counts
this process as well as its children, so work moved in-process is not credited as saved.

Step by step, each against the step before, on the shape stated. These rows were measured with the
first definitions — child CPU only, cache from the first trial — so moves into this process and
compile output written during setup are not counted; step 2 and step 4 look better here than they
would under the later definitions:

| Step | Shape | Effect (p=0.002 unless stated) |
|------|-------|--------------------------------|
| 1a -vet=off | both, 3 mutants per package | cpu −22%, cache files −19%; a vet-only defect is no longer called invalid |
| 1b probes share invocations | 16 packages × 3 | cpu −17% (p<0.001), probe invocations −75%; inflated by only 3 mutants per package |
| 1c, 1d | — | skipped: below measurement, and a trade-off for suites that call git |
| 2 in-process type check | one package; 16 × 3 | trial invocations −14%, cpu −4%; neutral on 16 × 3 |
| 4 shared builds | 16 × 12 | cpu −38%, cache −53%, trial invocations −57% |

End to end on the final shapes, final code against the same code with vet on, no type check and no
shared builds (probe sharing stayed on in both): This uses the later definitions — this process's CPU as
well as its children's, and cache growth over the whole sweep, which is why its cache figures differ
from the step rows for the same change. "Cache" is the build cache: the shared builds' test
binaries live in the scratch directory instead, at most a few at a time, and are not counted.

| Shape | cpu-s/mutant | cache KiB/mutant | cache files/mutant | trial invocations/mutant |
|-------|-------------|------------------|--------------------|--------------------------|
| one package, 24 mutants | 0.357 → 0.119 (−67%) | 182 → 73 (−60%) | 6.3 → 2.1 | 0.58 → 0.17 |
| 16 packages × 12 | 0.115 → 0.070 (−40%) | 116 → 63 (−46%) | 7.9 → 3.5 | 0.073 → 0.031 |

The two sides ran as back-to-back blocks rather than interleaved, so the 16-package result was
repeated with the order reversed — final code first — and gave −40.1% CPU and −46% cache again.

By hand on this module, shared builds against -batch 1 with a warm private cache and alternating
order: internal/mutant (43 mutants) CPU −35%, internal/coverage (148) −57%, verdicts identical, no
fallbacks or disagreements.

Phase 4 ran before Phase 3 because shared builds cut both pains. Phase 3's helper is deferred: the
larger disk problem was the keep set, which classed everything present after the probes as
dependency graph, so earlier sweeps' trial output was never evicted (28.8 GiB against a 10 GiB
budget on the author's machine). It now keeps what the sweep read. Phase 4 (b) statement-level and
(c) function-copy tiers were built later as one; see below.

A review board (toolchain, soundness, concurrency, benchmarking) found one wrong-verdict bug in shared
builds — one mutant number switched on defects in two linked packages — and several smaller ones;
each was reproduced or pinned by a test before it was fixed.

## Phase 4(c) as built: function copies, and shared builds checked package by package

Replanned on 2026-12-18 after measuring this module: 2328 of 5618 defects (41%) still had a build of
their own, at ~0.4 s and ~0.35 cpu-s each against ~0.03 s for a shared-build run, and 95% of them
outside the root package sat in an ordinary function body. One mechanism replaced (b) and (c): a copy
of the defect's function with the defect applied, and a switch at the top of the original that hands
each call to the copy in force. It needs no type information and carries every operator. Copies carry
a `//line :N:C` directive (without a column the compiler records no file name), so positions in panics
and logs match a build of the defect alone. Still standalone: package-level code, a plain `init`, `_`,
`//go:` directives, `recover`, `runtime.Caller*`, blank type parameters.

Done first, because copies would have made it acute: the bench used to check shared builds against
their confirming trials only after every trial, so the ledger held those verdicts until the sweep
finished, and a `-limit` sweep kept none of them. A package is now checked once its last member and
confirmation land, its verdicts are sent on only then, and confirmations lead the standalone queue.
On `internal/scorecard`, a 10 s `-limit` sweep followed by a full one: HEAD dropped 170 shared
verdicts and the next sweep tried everything again; now the next sweep reused 218 and tried 131.

Measured by hand on this module (M4 Pro, Go 1.27.4, a private cache shared across runs, fresh
ledger, one run each in the fixed order before → after → `-batch 1`, load average 17–32 from other
sessions). Warm cache and load drift favour the later run, and sys time, 40–45% of the CPU here, is
sensitive to load, so the size of the effect (2–3× on CPU) is credible and the exact percentages are
indicative:

| Package (defects) | CPU before → after | Wall before → after |
|-------------------|--------------------|---------------------|
| internal/mutant (44) | 14.6 s → 8.9 s (−39%) | 3.5 s → 2.0 s |
| internal/coverage (148) | 28.5 s → 13.0 s (−54%) | 5.1 s → 2.3 s |
| internal/scorecard (349) | 62.9 s → 20.1 s (−68%) | 11.1 s → 3.8 s |

Repeated interleaved after the reviews, on the final code with the operator set of that day: the
same build with copies switched off against with them on, three alternating pairs per package, fresh
ledger each, load average 66–87 throughout (CPU user+sys, median and range):

| Package | Without copies | With copies | Change of medians |
|---------|----------------|-------------|-------------------|
| internal/coverage | 23.0 s (22.4–23.3) | 13.3 s (12.3–13.4) | −42% |
| internal/scorecard | 116 s (72–126) | 21 s (21–25) | −82% |

Every pair moved the same way. The spread without copies is the load acting on more go commands.

Verdicts against `-batch 1` (every defect alone): identical for mutant and coverage. Scorecard
differed in 5 of 349; the build before copies and three repeated `-batch 1` runs differ from each
other by 4–7 of the same kind, one pair of them flipping between survived and unreached in the
unmutated coverage run, so the difference is within the suite's run-to-run variation. That is
evidence the copies add no drift, not proof.

Benchmark fixture (benchstat, 6 runs): one package −11% cpu-s/mutant and −25% trial
invocations/mutant; no change detected for sixteen packages, whose fixture defects are conditions.
On the one-package shape wall time (+38%), setup (+59%) and probe time (+35%) rose too. Setup and
probing run before any shared build exists, and the two sides ran 17 minutes apart rather than
interleaved on a loaded machine, so those rises are not attributed to this change.

Copy budget per chunk, `internal/scorecard`, two runs each, not interleaved: 64 KiB ~26 cpu-s,
256 KiB ~22, 1 MiB ~19, 4 MiB ~18. At ~15% noise that mildly supports going past 256 KiB and cannot
separate 1 MiB from 4 MiB. 1 MiB is a reversible default: past it, compile memory per worker and
the cost of a chunk that falls back keep growing. Settling it takes five interleaved runs per setting
on a quiet machine.

A review board for this phase (Go toolchain, soundness, concurrency, benchmarking method), in two
rounds, found one wrong verdict. A callee that reads its caller's name off the stack saw the copy's
name, so defects their own builds leave alive were reported killed, and the per-chunk sample missed
it. Round one closed it for the package itself; round two showed the same through a helper in another
package of the module, caught in its reproduction only because a sampled confirmation happened to
land on it. Copies are now refused for a package when any file it, its tests or any module package
its test binary links mentions a way of reading names off the stack: the runtime's calls in any
spelling, loggers' caller switches, stack-capturing error packages, leak checkers. What a library
outside the module does unasked remains guarded only by the confirmations. Smaller findings fixed:
two blank parameters in one field, test helpers, files with their own `//line` directives (their
functions are no longer copied: no directive without a file name is right for all of them), notes
written from several workers, and a check run against trials that a stop had killed. An
initialisation cycle that only the union of several copies forms makes a chunk fall back, which costs
speed and is left as is.
