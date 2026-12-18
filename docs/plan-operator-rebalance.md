# Rebalance mutest's operators: add what idiomatic Go misses, prune what tells us nothing

## Context

mutest has 30 operators (`internal/mutation/mutation.go:Operators`). We want to know two things:
which common Go shapes get no mutant at all, and which existing mutants spend trials without producing
findings. The evidence comes from two datasets I folded and counted myself:

- **A**: a full results file from an earlier sweep of another module (3,334 mutants).
- **B**: the seven verdict ledgers in `~/.cache/mutest/verdicts`, folded to the latest verdict per defect
  (3,123 mutants, from mutest itself and two other modules).

**If we don't do this:** idiomatic shapes (field writes, switch arms, wrapped errors) keep scoring as
"covered" with nothing checking them. Meanwhile about 6% of all trials go to mutants that another
operator already decides, and the survivor list carries about 85 entries per corpus that no reasonable
test could kill.

## Part 1: Prune (narrow) low-value mutants

None of the operator names goes away; each change removes one specific site shape. The numbers are from
A+B combined.

1. **`negate-conditional` and `remove-negation` when the expression *is* the whole `if` condition.**
   On those sites, guard-never plus guard-always subsume the inversion. On a single evaluation, inverting
   the condition behaves the same as one of the two forced guards.
   - Measured on single-comparison `if` lines: 346 negate trials and 42 remove-negation trials.
   - Only **2** of those 388 were survivors that neither guard also reported.
   - Result: about 6% of all trials saved, at the cost of 2 findings in 6,457 mutants.
   - Both operators stay everywhere else (`return a == b`, operands of `&&`/`||`, `for` conditions,
     assignments).
2. **`integer-literal` inside a `const` declaration.** A test that names the constant adapts to the
   mutant, so `MaxLedgerRecords = 1024` → 1025 can only be killed by a test that hardcodes 1024. That is
   the opposite of what idiomatic tests do.
   - Declaration-shaped lines survive at 52% (69 of 133); integer literals elsewhere survive at 27%.
   - The surviving lines are timeouts, byte limits and retry counts.
   - *Tradeoff:* a wire-format constant such as `const Version = 4` is no longer tried. Its value is a
     contract, and a golden-file test is the right check for it.
   - The README's accept example (`const timeout = 30 * time.Second`) has to change, because that
     directive would become unmatched.
3. **`remove-defer` when the deferred call is `.Unlock()` or `.RUnlock()`.**
   - 16 of 19 remove-defer mutants survived in B, and they are almost all early unlocks.
   - mutest does not run tests with `-race`, so a test can only detect an early unlock by luck.
   - *Tradeoff:* a real critical-section defect goes unreported. Finding it is `-race`'s job, not ours.
4. **`argument-swap` on `errors.Is`/`errors.As` arguments.** A swapped `errors.Is` is equivalent for an
   unwrapped sentinel and noise otherwise. The new `error-chain` operator below asks the real question.
5. **Fold `arithmetic-assign`, `bitwise-assign` and `shift-assign` into `arithmetic`, `bitwise` and `shift`.**
   The `assignOperators` comment already says "the class follows the operation", and three extra names
   add no remedy. This takes the vocabulary from 30 to 27 names.
   - *Tradeoff:* an existing `//mutest:accept arithmetic-assign …` becomes an unknown operator, and the
     sweep refuses to start. The refusal is loud and the fix is a one-word edit. Backward compatibility is
     not required.

**Kept despite looking weak:**
- `field-swap` (70% invalid, 7 survivors) and `argument-swap` (50% invalid): typecheck now rejects
  invalid mutants in milliseconds, and the survivors are real (`cmp.Compare(b, a)`, transposed key fields).
- The rare operators (`channel-buffer`, `select-default`, `goroutine-inline`, `float-literal`) cost
  nothing when they have no sites.
- `conditional-boundary` survives at about 45%, but it is the off-by-one finder.

## Part 2: Add operators for idiomatic Go

Site counts are from mutest's own non-test source.

| New or widened operator | Sites | Mutation |
|---|---|---|
| `assign-drop` | 219 | drop `x.f = v`, `m[k] = v`, `x = v` (`=` only). Skip all-blank LHS and `select` Comm assigns |
| `case-empty` | 136 | empty a `case`/`default` body in switch and type switch. Skip a lone `panic(...)` arm. This is the switch equivalent of guard-never |
| `error-swallow` widened | 90 | `return …, fmt.Errorf(...)` / `errors.New(...)` / `errors.Join(...)` → `nil`, with imports resolved by `importedName` |
| `error-chain` | 62 + 9 | `%w` → `%v` in a `fmt.Errorf` literal (skip `%%w`). `errors.Is(a, b)` → `(a == b)` |
| `call-twin` | 55 | HasPrefix↔HasSuffix, TrimPrefix↔TrimSuffix, CutPrefix↔CutSuffix, TrimLeft↔TrimRight, Index↔LastIndex (and the Byte and Any forms), ToLower↔ToUpper in strings and bytes. Floor↔Ceil and Min↔Max in math. Min↔Max in slices. Builtins `min`↔`max`. `.Before`↔`.After` |

Tradeoffs:
- The widened error-swallow partly overlaps guard-never inside `if err != nil`.
- `error-chain` on `errors.Is` is equivalent where no producer wraps the sentinel; `//mutest:accept`
  covers those.
- `assign-drop` produces some equivalent mutants (writing a value that is already there). Invalid
  mutants are cheap now that typecheck rejects them.

**Tier 2, later:**
- `result-swap`: `return a, b` with the same shape, excluding error-like names.
- `cancel-ignore`: drop `case <-x.Done():`. Each hanging mutant uses the full `-budget`.

**Not recommended:**
- slice-bound: out-of-range panics kill these mutants without telling us anything.
- nil-collection: too narrow.
- constant-sibling: needs a package-wide pre-pass.
- error-inject: any success-path test kills it.

**Net effect:** 27 names (+2 new, −3 folded, `error-swallow` widened). Roughly 400 fewer redundant trials
and about 85 fewer unkillable survivors per corpus this size, plus around 570 new sites in shapes that
were previously unmeasured.

## Expert panel (reasoned inline)

- *Mutation-testing researcher:* the redundant-mutant pruning in item 1 follows the minimal-mutant and
  subsumption results (Kaminski/Ammann for relational operators). Here it is confirmed empirically
  rather than assumed.
- *Go maintainer:* early unlocks and const tunables are the two survivor classes Go teams learn to
  ignore, and a report people learn to skim stops being read.
- *Skeptic:* the 2 lost findings are a real cost. A heuristic "decl-shaped line" overcounts real consts,
  so re-measure after implementing (Verification step 3).
- *Cost:* the change alters the harness digest, so every kept verdict is retried once after the upgrade.

## Files

- `internal/mutation/mutation.go`
  - Edit `Operators` and `assignOperators` (fold the class names).
  - In `mutateFile`:
    - `*ast.BinaryExpr` and `*ast.UnaryExpr`: skip the negate swap when `parent` is an `*ast.IfStmt` whose
      `Cond` is this node.
    - `*ast.BasicLit` INT: skip when an ancestor `*ast.GenDecl` has `Tok == token.CONST`, walking
      `ancestors`.
    - `*ast.DeferStmt`: skip Unlock and RUnlock.
    - `swapArguments`: skip `errors.Is`/`errors.As`.
    - Add the new operator cases.
  - Reuse `span`, `record`, `importedName`, `rootIdent`, `interchangeable` and `looksLikeError`. Update
    the doc comments to say why each narrowing exists, with the measured numbers.
- `main.go`: update the operator table (~L314–345), and add one sentence per narrowing to
  `whyItWorksThatWay`.
- `README.md`: fix the accept example so it no longer uses a const integer, and update the operator
  names in the sample report.
- `internal/mutation/mutation_test.go`: one test per new operator and one per narrowing (the site is no
  longer produced). Adjust existing tests that used `if a < b` for negation, such as
  `TestABoundaryComparisonYieldsBothAnOffByOneAndAnInversion`, to a non-guard position.
- `internal/mutation/mutation_property_test.go`: extend `statements` to also draw switch clauses,
  field and map assignments, `fmt.Errorf("%w")` returns, const blocks and deferred unlocks. That way
  `TestEveryGeneratedMutantAddressesItsOriginalAndStaysValidGo` covers every change.

## Verification

1. `go test -count=1 -race ./...`, `gofmt -l .`, `go vet ./...`, `staticcheck ./...`, `golangci-lint run`
2. `go run . -list`, then compare per-operator counts before and after. The deltas should match the
   estimates above, within the heuristic's error.
3. Re-measure the pruning claim: re-sweep one ledgered package with `-cool -limit 20m` (outside
   20:00–06:00). Check that the survivor list lost the const and unlock lines and kept everything else.
4. Falsify: revert each narrowing one at a time and confirm its test fails. Then run mutest on
   `internal/mutation` and confirm every new closure's sites are killed.
5. Review by an expert board (Sonnet subagents), with a second round on the combined findings. Commit
   with this plan in two changelog-style commits, prune first, then add, so each can be reverted alone.

## Outcome (after two review rounds)

Measured on this module with `go run . -list`: pruning took 5,043 defects to 4,545; the new operators
add about 700 sites (assign-drop ~440, case-empty ~130, error-swallow +~80, call-twin ~70, error-chain ~70).

Changed from the plan after review:
- The whole-guard inversion skip applies only outside a loop. A loop guard that reads what its branch
  writes (a running maximum) tells an inversion from both forced guards.
- case-empty leaves an arm of one call or one `=` write to remove-statement and assign-drop, which made
  byte-identical mutants; this also covers panic-only, log-only and `_ = x` arms.
- call-twin does not mirror Before/After on an imported package (`time.After` has no `time.Before`).
- error-chain skips `errors.Is(x.Err(), …)`: an Err accessor hands back an unwrapped error.
- Mutants are sorted by offset, so Generate's documented position order holds.

Declined, with the reason recorded beside the code or in `-why`: narrowing error-swallow inside
`if err != nil` (same overlap as bare `return err`), Index/ToLower narrowing (survivors are real input
gaps), a const name filter (a guess), zero-value dataflow for assign-drop (estimated 20–30% equivalent
there; needs flow analysis), and `%[1]w` (rare, a conservative miss).
