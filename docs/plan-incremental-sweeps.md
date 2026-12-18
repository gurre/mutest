# mutest: incremental sweeps and accepted defects

## Context

Right now every sweep re-runs every mutant. A `-limit 20m` session that stops halfway throws away nothing it recorded, yet the next session starts again from zero. A survivor nobody can kill (an unreachable branch, an AWS timeout constant) comes back in every report and counts against `-fail-on` forever. Teams then either contort a test around it or stop reading the report, and that is how a real survivor goes unseen.

`docs/plan-trial-performance.md` turned down a verdict cache because "a stale kill is a hidden survivor". This plan answers that objection. A verdict is reused only while every input that decided it is byte-identical. So the cache can make a sweep faster, but it can never change a verdict.

Decisions the user made:
- **Acceptance lives in the source**, as `//mutest:accept <op>[,<op>] <reason>`. It moves with the code and gets reviewed in PRs.
- **Invalidation is per package.** A verdict is keyed by a fingerprint of everything the package's test binary links from the module. When a package or its tests change, that package re-runs; everything else is reused.
- **The verdict ledger lives in the user cache dir**: `<UserCacheDir>/mutest/verdicts/<sha256(abs module path)[:16]>.jsonl`, beside the default build cache at `…/mutest/build` whatever `-cache` says. It is on by default with no flag. To start fresh, delete the file; its path is printed on every sweep.

Another agent is working in `internal/trial/bench.go`, `main.go` and the untracked `internal/schema/`. This plan does not touch `bench.go`. Its `main.go` changes are kept to a hook of about 20 lines, with the logic in new files.

## Data model

- **Fingerprint** (`type Fingerprint string`, sha256 hex). One per targeted package P. Let T be the test package: P, or the `-against` package. The hash covers, in sorted order:
  - a format version
  - sha256 of the running mutest executable (`os.Executable`), so `go run .` dev builds also invalidate when mutest changes
  - `go env GOVERSION GOOS GOARCH GOFLAGS CGO_ENABLED GOEXPERIMENT`
  - `-budget` and `-against`
  - `go.mod`, `go.sum` and `go.work` if present
  - for every directory in `closure(T) ∪ {P}`: every regular file's name and bytes, recursing into subdirectories that are not packages themselves (no `.go` file, no `go.mod`), so `testdata/` and embedded directories are included
  - If the graph does not know T (a broken package), there is **no fingerprint**, so nothing is cached and the mutants always run.
- **Key**: the mutant's file, offset, length, operator and replacement. Offsets are stable inside one fingerprint.
- **Ledger entries** (append-only JSONL, "store what happened"). The entry is a sealed interface with two cases, and `kind` is used only at the JSON boundary:
  - `verdict{fingerprint, key, result mutant.Result}`
  - `suite{fingerprint, package, suite scorecard.Suite}`
- **What gets cached** is only verdicts about the mutant: killed, survived, timed-out, invalid, unreached, untested. Errored and unmeasured are facts about the harness or the environment, so they always re-run. A suite is cached only when its probe was conclusive: not unprobed, no toolchain failure, no timeout.
- **Folding** ("compute what is"): `map[(fingerprint,key)]result` and `map[(fingerprint,pkg)]suite`, with the latest entry winning. A truncated last line (a sweep killed mid-write) is skipped, not fatal.

## Acceptance directive

- The syntax is `//mutest:accept conditional-boundary,guard-never reason text`. It goes either at the end of the site's line or alone on the line directly above it.
- It needs at least one known operator and a non-empty reason. If either is missing, enumeration fails with `file:line` (fail fast). There is no `*` wildcard, because a blanket accept would silently swallow operators added later.
- It is parsed inside `mutation.Generate`, which already parses each file (`internal/mutation/mutation.go:288`); the change adds `parser.ParseComments`.
  - `mutant.Mutant` gains `Accepted string` (the reason).
  - `Generate` returns `Enumeration{Mutants, Unmatched []Directive}`.
- A directive that matches no defect is printed as a warning at enumeration time (`…:12: //mutest:accept shift matches no defect on that line; remove it`), so acceptances don't rot.
- There is a new outcome, `mutant.Accepted`. It is neither caught nor scored, it is excluded from `-fail-on`, and its reason goes in `Detail`. Accepted mutants are never handed to the bench.

## Flow in `run()` (main.go)

The flow is enumerate → split off accepted → open the buildcache → `dependency.Load` → fingerprint the targeted packages → settle against the ledger:
- `reused` are cached results.
- `pending` is everything else. If any package has no cached suite, all of its mutants go to pending.

If `pending` is empty, **skip the scratch claim and the module copies entirely** and report from the cache. Otherwise run `bench.Run(pending)` with an observer that appends each cacheable verdict to the ledger as it lands. That way an interrupted or `-limit` sweep keeps everything it finished.

The report merges `accepted ∪ reused ∪ fresh`. Suites are fresh where a package was probed and cached otherwise. `Suite.Mutants` is set to the full enumerated count. The `-results` file and journal get the full merged set, so they stay complete.

On stderr: `reused 412 verdicts from <path>, 3 accepted, trying 57`.

**Compaction** runs at load, under an exclusive flock on `<ledger>.lock`:
- It drops entries for packages fingerprinted this sweep whose fingerprint is stale.
- It keeps entries for packages this sweep did not fingerprint.
- It rewrites via temp file + rename.

**Appends** take the same lock, then open with O_APPEND, write one line and close. That keeps two sweeps of one module safe, including another agent's sweep.

## Files

- New `internal/ledger/`: `ledger.go` (Open, Settle, Record, compaction, flock modelled on `internal/scratch/lock_unix.go`), `fingerprint.go`, plus tests. It declares a local interface for the graph (`Reacher`).
- `internal/dependency/dependency.go`: add `Graph.Reaches(packageDir) ([]string, bool)`, the in-module closure. The data is already in `reaches`.
- `internal/mutation/mutation.go`: directive parsing, `Enumeration` return type, and matching each directive to sites by line.
- `internal/mutant/mutant.go`: the `Accepted` outcome (added to `AllOutcomes`) and the `Mutant.Accepted` field.
- `internal/scorecard/scorecard.go`: count `Accepted` and print `accepted N` on the counts line.
- New root `incremental.go`: `settle(...)` and the merge step, so `run()` only gains a short hook.
- `main.go`: the hook in `run()`, enumerate's return type, and `-list` marking accepted mutants (`… accepted: <reason>`).
- `docs/plan-incremental-sweeps.md`: this plan, committed with the work.

## Docs and help text for the `//mutest:accept` syntax

Every surface where a reader meets the directive states the same four rules:
1. Where it goes: at the end of the site's line, or alone on the line directly above it.
2. One or more operator names, separated by commas, with no wildcard.
3. A reason is required.
4. A directive that matches nothing is warned about.

The places to update:

- **`mutest -h`** (`howToReadIt` in `main.go`):
  - Add `accepted` to the outcomes table: "a `//mutest:accept` directive says no test should be asked to notice this; counted in neither figure nor in -fail-on".
  - Add a short "Accepting a defect" block with the syntax line, one example and the rules.
  - The closing paragraph "Say so rather than contorting a test around one" becomes "Say so in the source with `//mutest:accept <operator> <reason>` rather than contorting a test around one".
  - Note in the `-fail-on` paragraph that accepted defects are not counted.
- **`mutest -why`** (`whyItWorksThatWay`):
  - Why a reason is required and why there is no wildcard.
  - Why accepted defects are skipped and not run.
  - Why stale directives are warned about.
  - A paragraph on picking up where the last sweep stopped: what the fingerprint covers, where the ledger lives, and how to reset it.
  - Add to the examples block: a second `-limit 20m` run that continues, and a line showing `//mutest:accept`.
- **`README.md`**:
  - A new section, "Accepting a defect nobody should test": the syntax, an example with both placements, the rules, and how it shows in the report (`accepted N`) and in `-fail-on`.
  - A new section, "Picking up where the last sweep stopped".
  - "Using it in CI": accepted defects make `-fail-on 0` reachable without contorting tests.
  - "What it does not do": inputs outside the fingerprint (files outside the package, env, network) and accepted defects are never re-checked.
  - Update the quick-reference command block.
- **Go doc comments**:
  - The `mutation` package doc and `Generate`: the directive grammar and the `Enumeration` return.
  - `mutant.Accepted` and `Mutant.Accepted`.
  - A new `ledger` package doc covering the fingerprint inputs and caveats.
- **Error and warning texts**: a malformed directive's error quotes the correct syntax (`want //mutest:accept <operator>[,<operator>] <reason>`), so the fix is in the message itself.
- **`docs/plan-trial-performance.md`**: the "verdict cache across sweeps" rejection bullet gets a one-line pointer to `plan-incremental-sweeps.md` explaining how staleness is answered (the other agent's file, so this is the only edit).
- **Drift tests** in `main_test.go`, in the style of `TestTheHelpExplainsEveryOutcome`:
  - `-h` names `//mutest:accept`, the `accepted` outcome, and that a reason is required.
  - The `-h` syntax example parses with the real directive parser, so the help can't advertise syntax the parser refuses.
  - `README.md` contains the same syntax line.

## Tradeoffs stated

- **Per-package invalidation** re-runs a whole package after a one-line test edit. The other choice was to trust earlier kills, which is faster but unsound.
- **Inputs outside the fingerprint** are tests that read outside their package dir, env vars or the network. A verdict that depends on them can be reused stale. This is documented; deleting the ledger resets it.
- **Flaky kills persist** until the package changes, where today they last one sweep.
- **Skipping accepted mutants** saves the run but never notices that a test now kills one. Stale directives are only caught when the operator no longer matches the line.
- **The graph is loaded twice** (main and `NewBench`), about 0.5s, so that `bench.go` stays untouched while the other agent works in it.
- **`encoding/json` from the standard library**, not goccy: the repo is stdlib-only, and CI enforces it.

## Verification

1. Unit and property tests (rapid), each with a "what/why" comment:
   - The fold is latest-wins.
   - Ledger write/read round-trips.
   - Compaction keeps current entries and drops only stale fingerprints of fingerprinted packages.
   - Changing any byte in `closure(T)` changes the fingerprint; changing a byte outside it does not.
   - N concurrent appenders produce N parseable lines.
   - `FuzzRead` covers the JSONL reader and `FuzzDirective` covers the directive parser.
   - Directive tests cover the trailing form, the line-above form, a missing reason (error), an unknown operator (error) and unmatched directives (reported).
2. End-to-end test in `main_test.go` on a fixture module:
   - Sweep twice; the second sweep tries 0 mutants and prints an identical report.
   - Edit a test file; only that package re-runs.
   - A `-limit`-interrupted sweep, followed by another sweep, completes the remainder.
   - `HOME` is redirected so the user's real cache dir is never touched.
3. **Falsify the cache.** After a cached sweep, weaken a fixture's assertion and confirm a previously killed mutant now reports as survived. If it does not, the fingerprint is missing an input.
4. Dogfood with `go run . -packages internal/ledger -limit 20m` (add `-cool` between 20:00 and 06:00), then run it again. The second run should reuse everything. Then mutation-test the new code: sweep `internal/ledger` and `internal/mutation` and kill or accept the survivors.
5. Toolchain: `gofmt -l .`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run` and `go test -race -count=1 ./...`, all with zero findings.
6. A board of Sonnet reviewers (correctness, concurrency/crash-safety, cache soundness, CLI/docs), then a second round where each reviewer assesses all findings.
7. Read the rendered `go run . -h`, `go run . -why` and the README through once, and check that all four directive rules appear in each.
8. Commit on `main` in small steps (ledger → directive → wiring → docs and help), staging only my paths. Before each commit, review `git diff main.go`; if it holds the other agent's uncommitted edits, ask before committing.

Agent time estimate: about 2–3 hours including sweeps.

## As built

- `mutation.Generate` kept its signature; `mutation.Enumerate` returns the `Enumeration`, so the
  callers in `trial`, `schema` and `typecheck` tests were left alone while another agent worked there.
- `-h` grew past its 135-line budget to fit the directive's rules; the budget is now 144.
- Falsified on a copy of the module: weakening `internal/mutant`'s tests re-tried all 44 of its
  defects and dropped kills from 31 to 26; an edit to `internal/mutant` re-tried its 44 and reused the
  232 of two packages that do not link it; a `-limit 12s` sweep of `internal/scorecard` kept 276
  verdicts and the next sweep tried the remaining 58.
- Found while doing so: two fresh sweeps of `internal/scorecard` disagree by 42 kills, all decided by
  the rapid property `TestTheReportDoesNotDependOnTheOrderTrialsSettled`. A kept verdict freezes
  whichever draw it saw, which is the "flaky kills persist" trade-off above, observed.
- First review round (cache soundness, concurrency and crash safety, directive and docs) found:
  - a shared build's verdict was kept before the bench checked it. A distrusted kill replaced by an
    errored retry stayed the latest entry, and an interrupt before the check kept it unchecked.
    Fixed with tombstones: every outcome is written, and one that is not reusable withdraws the ones
    before it. A sweep that stops early also forgets the fresh verdicts of every defect the schema
    could have laid into a shared build.
    Gravestone: that over-approximation goes once the bench marks shared-build verdicts
    provisional, or holds them until checked.
  - fingerprint gaps, now covered: workspace files and members, local replace targets, `vendor/`,
    hidden and underscore directories (only VCS directories are skipped), file modes, and more go env
    settings (GOWORK, GOTOOLCHAIN, per-arch levels, cgo's C toolchain).
  - an edit landing between enumeration, fingerprint and the module copies: the sweep re-fingerprints
    after copying, checks each pending defect's original text at its offset, and keeps nothing for
    a package that moved.
  - a ledger that could not be opened refused the sweep; now it warns and the sweep runs uncached.
  - smaller items: rewrites orphaned by a kill are removed, each appended line starts on a new line,
    a stale directive is reported at the line it is written on, and `-files` narrows those warnings.
- Second review round: forgetting after a fault does not survive SIGKILL, and laying all pending
  defects out together is not a superset of what the bench shares. The schema sets a defect apart
  for its neighbours only, so a smaller set can share what a larger one would not. Replaced by
  holding: verdicts of every defect the schema would share *when laid out alone* stay in memory
  and are written only once a sweep finishes, by when the bench has checked them. A property test
  over random subsets pins the superset, and fails against the old whole-set layout. Also:
  - the orphan cleanup lists the directory rather than globbing it;
  - a parent `go.work.sum` is hashed;
  - a workspace member that holds the module no longer hashes the module whole;
  - redundant hash fields and the compaction sort were removed after the self sweep showed them
    unobservable.
- Self sweep of the new code: about 71% before the targeted tests. Surviving now, deliberately:
  - unreachable I/O error branches;
  - mutex-release timing that only a concurrent test could observe;
  - three `//mutest:accept` directives on lines no test of this build can observe.
