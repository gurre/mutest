# mutest: carry the other 41% of defects in shared builds

## Context

Continues `docs/plan-trial-performance.md`. Done there: 1a (no vet), 1b (shared probes), 2 (in-process
type check), 4(a) (conditions in shared builds). Not done: 3 (cache helper; a disk fix, not a speed
fix, stays deferred), 4(b) (statement tier) and 4(c) (function copies).

Measured today on a scratch copy of this repo (M4 Pro, Go 1.27.4, fresh ledger):

| What | Figure |
|------|--------|
| Defects in the module | 5618: 3290 in shared builds, **2328 (41%) each get their own `go test`** |
| Standalone trial | ~0.4 s wall of go command + compile + link, ~0.35 cpu-s |
| Shared-build member run | ~0.03 s (the test binaries here run in ~10 ms) |
| `internal/scorecard` sweep | 334 defects, 179 standalone, 24 s wall, 94 cpu-s |
| Standalone defects inside an ordinary function body | 1874 of 1967 outside the root package (95%); 74 at package level, 18 under `//go:` directives, 1 using `recover`/`runtime.Caller` |
| Source a copy-per-defect would add | ~6.1 MB against 0.4 MB of non-test source, so chunks need a byte cap |
| In-process type check | 0.07–2.4 s per package: below noise, left alone |

So almost all remaining compile and link CPU goes to the standalone 41%. If nothing changes,
`argument-swap`, `remove-statement`, `field-omit`, `integer-literal`, `append-nothing` and the
other non-boolean operators keep costing a full go command each, and a single-package sweep stays
about 2–3× slower than it needs to be.

**A blocker found while measuring.** `incremental.go` `settlement.record`/`release` holds every
shared-build verdict until the whole sweep finishes, because the bench checks shared builds only
at the end (`bench.go` `Run` → `reconcile`). Today that is 59% of verdicts. With function copies it
would be ~95%, so a `-limit 20m` sweep that stops early would keep almost nothing for the next
one. Step 1 removes that first, as its gravestone comment already asks.

## Approach

### Step 1 — check shared builds per package, and drop the hold (~1.5h agent time)

- `internal/trial/bench.go` `Run` and `chunk.go` `reconcile`: count, per package, the shared
  members and confirming trials still outstanding. When a package's count reaches zero, reconcile
  that package alone. If everything agrees, send its verdicts to the observer. If something
  disagrees, send the confirmed ones and queue standalone retries, which are final when they land.
  Chunk members' verdicts are never sent before their package is checked.
- Confirming trials are queued as soon as their chunk is laid, ahead of other standalone batches,
  so packages finish one by one instead of all at the end.
- Interrupted mid-package: verdicts not yet checked become `errored` with "the sweep ended before
  this defect's shared build was checked", the same way `abandon` treats untried ones.
- `incremental.go`: delete `shared`, `held`, `holding`, `release` and the per-defect
  `schema.Lay` estimate. `record` keeps every verdict it is sent.
- Trade-off: progress moves in package-sized steps while a package's chunks run.
- Tests: extend `bench_property_test.go` (scripted tester). For random chunks, confirmations and
  cancellation points, the observer never gets a chunk verdict before every confirmation of its
  package has settled, and every verdict sent equals the final result. A `-limit`-style
  cancellation keeps the verdicts of packages that finished. The existing ledger-hold property
  tests get rewritten against the new guarantee.

### Step 2 — function-copy tier in `internal/schema` (~2.5h agent time)

This replaces 4(b) and 4(c) with one mechanism. It needs no type information, and it carries every
operator, statement-level ones included.

- **Eligible:** a defect inside the body of a top-level `FuncDecl` that `typecheck` says compiles,
  where the function is not a plain `init`, has no `//go:` directive in its doc, does not call
  `recover` or `runtime.Caller*`, and has no `_` type parameter. Everything else stays standalone as
  today: package-level code, the root package's `init`, and the like.
- **Encoding**, per function with copied members, spliced back to front with the existing wraps:
  - at the body's `{`, on the same line so no line shifts:
    `switch mutestActive { case 7: return f·m7[T](a, b, xs...); case 9: … }`
    For a function with no results: `f·m7(…); return`. For a method: `recv.f·m7(…)`.
  - the original signature gets unnamed and `_` params and receivers named with fresh names.
  - each copy is appended at the end of the file: the original function's text with only that
    defect applied, renamed with a free name (extend `freeNames`), and preceded by `//line :N` so
    panics and logged positions report the original line. The line form is checked by a test
    before it is relied on.
  - Copies are made from the original text, so a function that also carries condition wraps keeps
    those wraps in the original and none in its copies.
- **Chunking:** `Lay` returns several chunks. The first holds every condition wrap plus copies up
  to a cap on added bytes. The rest hold copies only. The cap is a named constant set from the
  benchmark: try 256 KiB, 1 MiB and 4 MiB on the fixture and on `internal/trial`.
- **Soundness, reused:** the unmutated-run guard (`buildChunks`) and sampled confirmations
  (`confirmEvery`). `layChunks` also confirms at least one member per tier per chunk, so a
  copy-specific discrepancy cannot hide behind condition-only samples.
- Trade-off for `-why`: a copied defect runs under another function name, so a test that matches
  stack frames by name (goroutine-leak checkers, panic text) can see a difference the standalone
  build would not show. The confirmations bound that risk statistically, not absolutely, as they do
  for conditions today.

### Step 3 — measure, tune, document (~1h agent time)

- Extend the fixture (`fixture_test.go`) with a method, a variadic function and named results, so
  the benchmarks exercise copies.
- Run `BenchmarkSweepOnePackage` and `BenchmarkSweepManyPackages` with `-benchtime 1x -count 6`,
  before and after each step, and compare with benchstat (`go run golang.org/x/perf/cmd/benchstat@latest`).
  Watch `cpu-s/mutant`, `chunk-builds/mutant` and `trial-invocations/mutant`.
- Keep step 2 only if `cpu-s/mutant` drops beyond noise. Note `compile-cpu-ms` per chunk build, to
  see whether a cheaper statement-level encoding would ever pay.
- Update `README.md`, `main.go` `whyItWorksThatWay`, the `schema` package doc, and a "Phase 4(c)
  as built" section with results in `docs/plan-trial-performance.md`. This plan is committed there.

## Files

- `internal/trial/bench.go` (`Run`, observer emission), `chunk.go` (`reconcile`, `layChunks`,
  queueing of confirmations)
- `incremental.go` (hold removed), `incremental_test.go`
- `internal/schema/schema.go` (+ maybe `copy.go`), `schema_test.go`
- `internal/trial/fixture_test.go`, `bench_property_test.go`, `chunk_test.go`
- Reused as is: `mutant.Apply`, `freeNames`, `selectorSource`, `typecheck.Module.Check`,
  `buildChunks` guard, `RunChunk`, `testBinaryName`, `buildGroups`.

## Tests (behaviour and properties)

- Extend `TestAChunkBehavesAsEachOfItsMutantsAndAsTheOriginal` to generate functions with
  statements, loops, `+=`/`++`, appends, string and integer literals, methods with value and
  pointer receivers, generic functions, variadic params, named results with a bare `return`,
  recursion, and `defer` that changes a named result. A chunk with member i in force must return
  what standalone mutant i returns, with the same tick counts, and with nothing in force must match
  the original.
- Property: every chunk `Lay` produces type-checks with `go/types`. A schema bug then shows up as a
  test failure, not as a silent fallback to standalone.
- `TestWhatNoChunkCanCarryIsLeftStandalone`: add `init`, `//go:noinline`, `recover`, package-level
  vars and `_` type params.
- Example: a panic inside a copy reports the same `file:line` as the original.
- Step 1 properties as listed above.

## Verification

1. `gofmt -l .`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run`,
   `go test -race -count=1 ./...`.
2. Differential, by hand. On the scratch copy `/tmp/mutest-measure/src`, sweep `internal/mutant`,
   `internal/coverage` and `internal/scorecard` with `-results` twice: with the new code, and with
   `-batch 1` (no shared builds). Verdicts must be identical. The notes must show no fallback or
   disagreement. Report wall and CPU (`/usr/bin/time -l`) against today's 8 s / 12 s / 24 s.
   Delete the scratch ledger file between runs.
3. `-limit` check: a `-limit 8s` sweep of `internal/scorecard`, then a second sweep. The second
   must reuse the first one's finished packages' verdicts.
4. Mutation-check the changed packages: `go run . -packages internal/schema,internal/trial -limit 20m`.
   After 20:00, add `-cool`. New survivors in changed code get a test or a stated reason.
5. Review board of Sonnet subagents (Go toolchain, mutation-testing soundness, concurrency,
   benchmarking method), then a second round where each assesses all findings.
6. Commit on `main` in steps (step 1; step 2; step 3 + docs), changelog-style messages, staging only
   my paths, after reviewing the uncommitted diff. Nothing is pushed (public repo).
7. Clean up: remove `/tmp/mutest-measure` and its ledger file
   (`~/.cache/mutest/verdicts/66b8d2c995258884.jsonl`, written by today's measuring sweeps).

## Not done, and why

- Statement-level encoding (4(b)): subsumed by copies. It only pays if step 3 shows chunk compile
  CPU mattering.
- Test selection by per-test coverage: this repo's suites run in ~10 ms, so there is nothing to
  gain here. It is the next lever only for slow suites.
- Running test2json in-process: it saves one ~5 ms exec per member run and would mean
  reimplementing toolchain internals.
- Parallelising the type check within a package: 2.4 s at most, below noise for a sweep.
- Observed, out of scope: the build cache reports 13.6 GiB of "dependency graph" against a 10 GiB
  budget. That is the disk pain (Phase 3 territory), not speed.
