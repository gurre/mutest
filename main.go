// Command mutest measures what the test suite would actually notice.
//
// A green suite proves the tests pass, not that they would fail if the code were wrong. mutest
// makes the code wrong, one small deliberate defect at a time, and runs the tests against each
// one. A defect every test still passes is the finding: the code could behave that way in
// production and nothing in this repository would say so.
//
// It is installed with "go install github.com/gurre/mutest@latest" and run from the root of the
// module being measured, which is never this one: mutest is a command on the PATH rather than a
// dependency, and nothing it measures imports it.
//
//	mutest -packages internal/billing
//	mutest -jobs 8 -results mutants.json
//	mutest -packages internal/billing -list
//
// Each package's tests are run once unchanged before anything is mutated. That one run is what
// lets the report separate a defect the tests run past without objecting from one they never
// reach, say so when a package's tests were already failing rather than crediting them for the
// mutants that failure kills, and spend a trial only where the answer is not already known.
//
// -h prints the flags, the operators it applies and what each outcome in the report means, which
// is what somebody reading a report needs: the flags alone do not say what a survivor is. -why
// prints the reasoning behind the defaults — what a sweep costs the machine and the disk, and why
// several defects share one invocation of the go command. The two are separated because they are
// read at different times, and a page nobody reaches the end of documents nothing.
//
// The working tree is never modified. Each worker gets a private copy of the module, mutates it,
// runs one package's tests and restores the file. Those copies, and the directories the go
// command builds in, are all under one scratch directory that is removed when the sweep ends.
// A sweep that dies before it can do that — killed, or out of memory — is reclaimed by the next
// one, so an interrupted sweep does not leave its copies on the disk for ever. A -scratch named
// on the command line is the exception: it is the operator's, and is left as it was found.
//
// This command shares no packages with the module it measures. A harness whose own correctness
// depended on the code under test could not be trusted to report on it, and a shared package
// would have its mutants judged by tests that also exercise the harness.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"path"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gurre/mutest/internal/buildcache"
	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
	"github.com/gurre/mutest/internal/scorecard"
	"github.com/gurre/mutest/internal/scratch"
	"github.com/gurre/mutest/internal/trial"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(errOut, "mutest:", err)
		os.Exit(1)
	}
}

type settings struct {
	module   string
	packages string
	files    string
	scratch  string
	jobs     int
	batch    int
	budget   time.Duration
	limit    time.Duration
	cool     bool
	results  string
	against  string
	list     bool
	why      bool
	version  bool
	failOn   int

	cache       string
	cacheBudget byteSize
	diskFloor   byteSize
}

// byteSize is a size flag that says its own unit.
//
// A default printed as a bare number is the shape of mistake this tool exists to find:
// somebody reads "10" as ten gigabytes when it is ten bytes, or the other way round, and the flag
// silently does something a thousandfold different from what was meant.
type byteSize int64

// Set reads a size written the way a person writes one.
func (b *byteSize) Set(text string) error {
	trimmed := strings.TrimSpace(text)

	multiplier := int64(1)
	for suffix, unit := range map[string]int64{"GiB": 1 << 30, "MiB": 1 << 20, "GB": 1 << 30, "MB": 1 << 20} {
		if rest, found := strings.CutSuffix(trimmed, suffix); found {
			trimmed, multiplier = strings.TrimSpace(rest), unit

			break
		}
	}

	amount, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil {
		return fmt.Errorf("%q is not a size: write it as 10GiB, 500MiB or a number of bytes", text)
	}
	if amount < 0 {
		return fmt.Errorf("%q is negative, and a size is not", text)
	}
	if amount > math.MaxInt64/multiplier {
		return fmt.Errorf("%q is too large to hold: write it as at most %dGiB", text, math.MaxInt64>>30)
	}

	*b = byteSize(amount * multiplier)

	return nil
}

// String renders a size with the unit it was meant in.
func (b *byteSize) String() string {
	if b == nil || *b == 0 {
		return "0"
	}
	if *b >= 1<<30 && *b%(1<<30) == 0 {
		return strconv.FormatInt(int64(*b)/(1<<30), 10) + "GiB"
	}
	if *b >= 1<<20 && *b%(1<<20) == 0 {
		return strconv.FormatInt(int64(*b)/(1<<20), 10) + "MiB"
	}

	return strconv.FormatInt(int64(*b), 10)
}

// defaultCacheBudget is how much compiled output a sweep may leave lying about.
//
// A trial adds a couple of megabytes that nothing will ever read again, and an unmutated
// dependency graph is a few hundred. Ten gibibytes therefore holds the graph many times over and
// still leaves room for several thousand trials between evictions, which is a handful of pauses
// across a whole sweep.
const defaultCacheBudget = byteSize(10 << 30)

// defaultDiskFloor is how much free space a sweep refuses to eat into.
//
// The budget bounds what this tool leaves behind; the floor is about everything else on the
// machine. A sweep can run for half an hour or more, and a machine with no space left is a machine
// where nothing works, so it is better to refuse at the start than to fill the disk and report
// nothing.
const defaultDiskFloor = byteSize(20 << 30)

// defaultBatch is how many mutants share one invocation of the go command.
//
// Starting the go command and working out what to do costs several times what running a package's
// tests does, and a batch pays it once rather than once per mutant — so the invocation is the unit
// worth economising. Eight is chosen to capture most of that while keeping the number of test
// binaries a single worker has in flight close to the number of cores it is sharing.
const defaultBatch = 8

// version, commit and date are stamped into a released binary at link time. They are empty in a
// binary built any other way, which is what release falls back from.
var (
	version string
	commit  string
	date    string
)

// release says which build this is.
//
// A sweep's output is a report somebody pastes into an issue, and a report that cannot say what
// produced it costs a round trip on every one. The two ways a binary arrives answer that
// differently: a release is stamped at link time, and `go install` is not stamped at all but
// carries the module version the proxy served in its build info. Falling back to the second is
// what keeps the question answerable either way.
func release() string {
	stamped := version
	if stamped == "" {
		if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
			stamped = info.Main.Version
		}
	}
	if stamped == "" {
		stamped = "(unknown)"
	}

	described := "mutest " + stamped
	if commit != "" {
		described += " (" + commit + ")"
	}
	if date != "" {
		described += " built " + date
	}

	return described
}

// commandLine binds the flags and the help. Both live here rather than inside run so the help
// can be rendered and checked by a test: a sweep reports in a vocabulary — killed, survived,
// invalid, untested — that means nothing to somebody meeting it for the first time, and help
// that has drifted from that vocabulary is worse than none.
func commandLine(options *settings) *flag.FlagSet {
	set := flag.NewFlagSet("mutest", flag.ExitOnError)

	set.StringVar(&options.module, "module", ".", "module root to measure; it is read and never written")
	set.StringVar(&options.packages, "packages", "", "comma separated package directories relative to the module root; empty means every package")
	set.StringVar(&options.files, "files", "", "comma separated Go files relative to the module root; only defects in them are tried, and with no -packages only their packages are enumerated")
	set.StringVar(&options.scratch, "scratch", "", "where the module copies and the go command's build directories go; empty means a temporary one")
	set.IntVar(&options.jobs, "jobs", defaultJobs(), "how many trials run at once; each worker's go command is held to a share of the machine, not all of it")
	set.DurationVar(&options.budget, "budget", 2*time.Minute, "how long one package's tests may run before the mutant counts as caught by a hang")
	set.DurationVar(&options.limit, "limit", 0, "stop the whole sweep after this long and report what finished; unfinished defects are untried, and the exit status is non-zero; 0 means no limit")
	set.StringVar(&options.results, "results", "", "write the full result set here as JSON, and each verdict to the same path plus \"l\" as it lands")
	set.IntVar(&options.batch, "batch", defaultBatch, "how many mutants, or unmutated packages, share one invocation of the go command; 1 gives each defect a build of its own")
	set.StringVar(&options.against, "against", "", "run this package's tests for every mutant, instead of the mutant's own package")
	set.BoolVar(&options.cool, "cool", false, "run gently enough to keep a laptop's fans off: a quarter of the cores unless the worker count is given, at the lowest scheduling priority; it takes longer, so pair it with -limit")
	set.BoolVar(&options.why, "why", false, "print the reasoning behind the defaults, which -h leaves out to stay short")
	set.BoolVar(&options.list, "list", false, "print the defects that would be tried and exit without running any tests")
	set.BoolVar(&options.version, "version", false, "print which build this is and exit")
	set.IntVar(&options.failOn, "fail-on", -1, "exit non-zero above this many unnoticed defects, survivors and unreached sites together; negative disables")

	options.cacheBudget = defaultCacheBudget
	options.diskFloor = defaultDiskFloor
	set.StringVar(&options.cache, "cache", "", "where the go command compiles into; empty means mutest's own, kept warm between sweeps")
	set.Var(&options.cacheBudget, "cache-budget", "how large that may grow before trial output is evicted; the dependency graph never is")
	set.Var(&options.diskFloor, "disk-floor", "free space to leave on the disk; a sweep refuses to start below it, and stops if it reaches it")

	set.Usage = func() {
		out := set.Output()
		fmt.Fprint(out, whatItDoes)
		set.PrintDefaults()
		fmt.Fprint(out, howToReadIt)
	}

	return set
}

// whatItDoes is printed before the flags: what a sweep is and what it costs the caller.
const whatItDoes = `mutest measures what the test suite would actually notice.

A green suite proves the tests pass, not that they would fail if the code were wrong. mutest
makes the code wrong, one small deliberate defect at a time — a "<" that becomes "<=", a "!="
that becomes "==", a "return err" that becomes "return nil", a guard that never fires — and runs
the tests against each one. A defect every test still passes is the finding: the code could behave
that way in production and nothing in this repository would say so.

Each package's tests are also run once unchanged, before anything is mutated. That says whether
there are tests, whether they pass, which of them skipped and which lines they reach — so a
defect nothing runs is told apart from one nothing checks, and a package whose suite is already
red is reported rather than credited for the mutants that failure kills.

The working tree is never modified. Each worker gets a private copy of the module under -scratch,
mutates the copy, runs one package's tests and restores the file. Interrupting a sweep cancels it
and reports the trials that had finished.


Usage:

  go install github.com/gurre/mutest@latest   # once, onto your PATH
  cd /path/to/your/module                     # the module to measure
  mutest [flags]

mutest is a command you install, not a dependency of the module under test: it never appears in
its go.mod, and it measures whatever module it is run from. -module points it at another one.

Flags:

`

// howToReadIt is printed after the flags: the report's vocabulary, what produced each line, and
// what to do about a survivor.
const howToReadIt = `

Outcomes, as the report counts them:

  killed      a test failed, so the defect is covered
  survived    a test runs this line and every test passed with the defect in place
  timed-out   the tests hung, which a reversed loop bound does; counted as caught
  invalid     the mutated source did not compile, so nothing was proved either way
  untested    the package has no test files at all
  unreached   the package has tests, they pass, and none of them runs this line
  unmeasured  nothing could be asked here: the tests were already failing, the package does
              not build, or the go command would not run them. The report says which
  errored     the harness could not run the trial
  accepted    the source says no test should be asked to notice this, at the end of the line
              the defect starts on or alone on the line directly above it:
                //mutest:accept <operator>[,<operator>] <reason>
              operators are named one by one with no wildcard, and a reason is required; a
              directive that matches no defect is warned about. Never tried, and counted in
              neither figure nor in -fail-on

Two of those are findings, and they need different work. A survivor sits in code the tests run and
do not check: it needs a better assertion. An unreached site sits in code the tests never run: it
needs a test. Reported together they cannot be told apart, so they are counted separately.

  reach            reached, over reached plus unreached — how much of the code the tests run
  mutation score   killed plus timed-out, over those two plus survived — of what they run,
                   how much they would notice

Multiplying the two gives the share of all the defects below that this suite would catch. Invalid,
untested, unmeasured and errored are reported but scored in neither, so a defect that never
compiled cannot move either number.

Operators, one per mistake somebody actually makes:

  conditional-boundary   <  <=  >  >=             moves a boundary: the off-by-one
  negate-conditional     <  <=  >  >=  ==  !=     inverts a check, other than a guard outside a loop
  logical-connector      &&  ||                   swaps a connector
  arithmetic             +  -  *  /  %  -x  +=    swaps an operation, assigned or not, or drops a negation
  bitwise                &  |  ^  &^  &=          widens or narrows a mask, assigned or not
  shift                  <<  >>  <<=  >>=         shifts the other way, assigned or not
  increment              ++  --                   counts the other way
  remove-negation        !                        drops a negation, other than a guard outside a loop
  loop-control           break  continue          stops early, or fails to
  guard-never            if c -> if false && (c)  the branch never fires
  guard-always           if c -> if true || (c)   the branch always fires
  case-empty             case x: f() -> case x:   the arm is chosen and does nothing
  error-swallow          return err -> nil        loses a failure on the way out, wrapped or not
  error-chain            Errorf wrap, errors.Is   breaks the chain a caller finds the cause through
  remove-statement       f()                      never makes a call nothing reads
  assign-drop            x.f = v                  never makes a write
  remove-defer           defer f() -> f()         runs a cleanup early, other than an unlock
  struct-tag             dynamodbav omitempty     stores the empty value instead of no attribute
  boolean-literal        true  false              says the opposite
  string-literal         "slot_"                  empties a key, an enum or a compared value
  integer-literal        n becomes n+1, and 1 becomes 0, outside a const declaration
  float-literal          n.m becomes n+1 . m
  argument-swap          f(a, b) -> f(b, a)       transposes two arguments of one shape
  call-twin              HasPrefix -> HasSuffix   calls the mirror: other end, other way, other extreme
  context-detach         f(ctx) -> f(ctx.Background())  drops the deadline and the cancellation
  append-nothing         append(xs, x) -> xs      never adds what was being collected
  field-omit             T{A: x, B: y} -> T{B: y} leaves a field at its zero value
  field-swap             T{A: x, B: y}            transposes two fields of one shape
  channel-buffer         make(chan T, 1)          the send stops being a rendezvous
  goroutine-inline       go f() -> f()            runs the work here instead of alongside
  select-default         drops default:           a select that never waited now does

-fail-on counts survivors and unreached sites together, because both are defects nothing would
notice and only their remedies differ. Counting survivors alone would mean that deleting a test
raises the score, which is the one way this measurement can be gamed. Accepted defects are not
counted: each one is a decision somebody wrote down beside the code.

The exit status is zero unless -fail-on is exceeded or the sweep could not run.

Verdicts are kept between sweeps, so a sweep tries only the defects in packages whose test binary
changed and the ones an interrupted sweep never reached.

-why explains the rest: what a sweep costs the machine and the disk, why several defects
share one invocation, when a kept verdict is reused, and the operators narrower than they look.
`

// whyItWorksThatWay is the reasoning behind the defaults, printed by -why rather than by -h.
//
// It is separated because the two are read at different times. -h is read while typing a
// command and wants the vocabulary and the flags; this is read once, when a number looks wrong
// or a sweep costs more than expected, and it is far too long to sit in front of the flags
// every time somebody wants to remember what -batch does.
const whyItWorksThatWay = `
One module copy per worker is hundreds of megabytes, and a sweep killed outright cannot remove
its own. So each sweep first reclaims the abandoned directories beside its own, and what says a
directory is abandoned is a lock the operating system releases however a process ends — not a
recorded process id, which is reused after a reboot, and not an age, which cannot tell a dead
sweep from one that still has twenty minutes to run.
Before mutating a package, its tests are run once unchanged. That run says whether there are tests,
whether they pass, which of them skipped, and which lines they reach — so a package whose suite is
already red is reported rather than scored, and a mutant nothing runs is reported without spending
a test run to confirm it. Nothing is mutated yet, so up to -batch packages share one of those runs
whether or not they link each other; one the go command reaches no verdict about is run again on
its own, so a refusal is never blamed on its neighbours.

Several defects are tried in one invocation of the go command. Almost none of a trial is running
tests — a package's suite is usually quick, and starting the go command and working out what to do
is most of the clock — so the invocation is what is worth economising, and it costs the same however
many packages it names. -batch is how many share one.

A defect that does not compile is found without a go command where that is certain: the package is
type-checked here against the dependencies the go command compiled, once as it stands and once per
defect, and only a package that checks cleanly as it stands can have a defect called invalid this
way. Anything less certain — cgo, a language version newer than this binary, a package that does not
check as it stands — goes to a trial and is said once.

The defects of one package that sit inside a function body are compiled into a few test binaries
together, each switched on at run time by a number the binary reads from its environment. Each binary
is then run once per defect: a compile and a link for a share of the package rather than one per
defect, which is most of what a trial costs. A defect in a condition has the condition rewritten to
evaluate exactly one version of itself, the defect's or the original, so a defect with a side effect
still runs it once. Any other defect gets a copy of its function with the defect applied, and the
original hands every call to the copy while that defect is switched on, so recursion and every other
caller reach it as in a build of its own. A copy reports the original's file and line, but runs under
another name and one frame deeper, so a package gets no copies at all, and says so, when anything its
test binary links from the module — its own code, its tests, any package of the module it imports —
reads function names or frames off the call stack: the runtime's calls, a logger told to record its
caller, an error package that captures stacks, a leak checker. A defect outside a function body, in a
plain init, in a test helper, in a function with a //go: directive or in one that recovers panics,
or in a file with line directives of its own, gets a build of its own. What this cannot see is a
library outside the module reading the stack unasked, and only the confirming trials below stand
against that.

Two checks stand between that and a wrong verdict. Before anything is read from such a binary it is
run with nothing switched on, and must run the package's tests exactly as the unmutated run did; a
test that counts allocations or reads a function's name can tell the rewrite is there, and its
package goes back to one build per defect. And the first of every twenty defects, with the first copy
in each binary, is also tried in a build of its own: a disagreement keeps that verdict, tries every
other defect of the package the same way, and is reported as a bug. A package's verdicts from shared
builds are reported, and kept for the next sweep, only once its checks have landed. -batch 1 turns
sharing a build off.

Vet is not run. go test reports a vet finding as a build failure, so a defect only vet objected to
would be called invalid and dropped from the findings — and vet is a second type-check of every
defect, paid on every trial, for an answer a sweep must not act on.

Two defects are only ever tried together when neither package can reach the other, imports and
test imports included. A package's test binary contains everything it imports, so a package tested
alongside one it links would run with somebody else's defect in place and the failure would be
credited to the wrong mutant — a survivor recorded as a kill. Anything the harness cannot work out
is treated as linked, so an unreadable module costs speed and never a verdict, and -batch 1 tries
each defect entirely alone. If the two ever disagree, that is a bug worth reporting.

What a sweep costs the machine is not what -jobs suggests. A job is not a process: it is a go
command, which left alone starts a compile or a link per core of its own. So the processes in
flight are the jobs times that — and the memory is dominated by the link steps, each pulling in
everything the module under test links. Unbounded, a sweep asks for the core count squared.

So each worker's go command is held to a share of the machine rather than all of it, which is
what stops the two multiplying. The share has a floor: below about four an invocation stops
overlapping its own compiling, linking and running, and one trial costs several times its wall
clock, so squeezing past that point trades a great deal of time for memory already given back.

-jobs itself is the throughput knee and is left there. Halving it does not halve the throughput
but it does cost most of an hour on a large module, and quartering it costs several — while the
ceiling on concurrent compiles falls with it. Lower it when a sweep is competing with something
else for the machine, and expect to pay roughly that.

A sweep costs disk as well as cores. Every trial compiles a package that will never be compiled
again, and the go command caches the archive anyway — a couple of megabytes a trial, and a sweep
has as many trials as the module has defects. Its own trimming does not help: it is by age and
never by size, so nothing goes until it is five days old, whatever the disk says. Left alone this
grows without limit, and the first sign of it is a full disk.

So a sweep compiles into a build cache of its own, under the user's cache directory unless -cache
says otherwise, kept between sweeps because the unmutated dependency graph costs far more to
rebuild than to store. The go command's temporary directories go under -scratch,
since a test killed on its deadline never removes its own.

-cache-budget bounds it, and evicts by what an entry is for rather than how old it is. What the
unmutated runs used is the dependency graph: the only part a later trial can reuse. That is kept
and trial output is evicted, oldest first. Oldest-first alone would be backwards, because the
reusable work is the oldest thing there and the garbage the newest. Used rather than present: the
go command marks an entry each time it reads it, so what earlier sweeps left and this one never
read is evicted too, before the first trial, while nothing is in flight to pause.

Eviction pauses the sweep, briefly and rarely. The go command resolves a cached archive to a path
and opens it much later in the same invocation, so a file removed in between is not a cache miss
but a build failure — recorded as a mutant that did not compile, counted in neither figure and
dropped from the findings. Losing a survivor that way is what the pause buys off. Reading the
cache does not pause anything, and that is most of the work.

The budget is a target, not a ceiling: the sweep is measured now and then, so it overshoots by
whatever it compiles in between.

A pause stops this sweep's own trials, which settles nothing about a second sweep sharing the same
cache. So the eviction takes the directory exclusively for the moment it runs, and a sweep that
cannot have it evicts nothing and says so. Compiling into a shared cache is safe and is most of
the work; only removing from one is not, so the budget gives way rather than the measurement. Two
sweeps at once therefore both grow, and the disk floor is what still stops them.

A string is emptied only where it carries data: a declaration, an assignment, a concatenation, a
comparison, a case, a return, or the value of a composite literal. An error text, a log line and
the name of a map entry can each be anything without a test having an opinion, so mutating those
would bury the findings under survivors nobody should act on. A discarded call is deleted for the
same reason everywhere except logging and printing, and omitempty is dropped from a storage tag
but not from a response one.

A guard is forced by keeping its condition — "false && (c)" rather than "false" — so the variables
it read stay used and the mutant compiles. Short-circuit evaluation means the condition is never
evaluated, so the behaviour is still exactly that the branch cannot fire.

The last eight are about the three places a defect hides from the compiler rather than from the
reader. field-omit is the one most often shipped: an update that wrote a name and a description and
nothing else, a create that dropped two of its fields on the floor, a write that never recorded the
one value the row existed to hold — each built, stored and returned exactly as asked, with one field
reading back as zero. argument-swap and field-swap are its counterpart, the transposition two values
of the same type make invisible: a partition key and a sort key, a start and an end, seven table
names in a row. Nothing here knows types, so only arguments and fields of the same shape are
exchanged —
identifier for identifier, string for string — which is a guess, and a wrong one costs an invalid
mutant rather than a wrong verdict.

The channel operators ask what the concurrency was for. Buffering an unbuffered channel keeps every
value and drops the rendezvous, running a goroutine inline keeps the work and drops the overlap, and
taking a default off a select keeps the cases and drops the not-waiting. A suite that notices none of
those is a suite that would not notice the ordering going wrong.

Some sites are left out because another operator already asks their question, or because no
ordinary test could answer it. Measured over 6,457 defects from three modules:
- Inverting a whole if condition outside a loop is left to the forced guards. On a single evaluation an
  inverted guard behaves like one of them, and of 388 inversions only 2 survived while both forced
  guards were killed. In a loop a guard reading what its branch writes breaks that, so it stays.
- The value of a const is not moved. A test that names the constant reads the moved value too, so
  only one that repeats the number could notice; these survived at twice the rate of other integers,
  and they were timeouts and limits.
- A deferred unlock is not run early. Only a second goroutine arriving at the wrong moment shows
  it, trials do not run under -race, and 16 of 19 early cleanups survived, nearly all of them
  unlocks.

Four operators cover the shapes idiomatic Go is mostly written in, which used to produce no defect
at all. assign-drop drops a write — a field, a map entry, a reassignment — but never a :=, a write
to _ or a select's receive, each of which would only fail to compile or parse. case-empty is the
switch's guard-never; an arm of one call or one write is left to remove-statement and assign-drop,
which already make that edit, and an arm that only panics marks a case that cannot happen.
error-chain unwraps an Errorf and turns errors.Is into ==, which only a test handing over a wrapped
error notices, except on a context's Err, which is never wrapped. error-swallow now also returns nil
in place of an error made on the way out. call-twin swaps a call for its mirror with the same
signature, so the defect compiles and reads correctly in review; time.After is a package function,
not the method, and is left alone.

A sweep picks up where the last one stopped. Every verdict is kept as it lands, under a
fingerprint of everything that decided it: this mutest build, the go command and its settings,
-budget and -against, go.mod, go.sum and the workspace, the vendor directory and every local
directory a replace or use points at, and every file — its bytes and its mode — in every package of
the module the defect's test binary links, testdata and hidden directories included. A later sweep
reuses a verdict only while that fingerprint is unchanged, so an edit re-tries exactly the packages
whose test binary it is in, and a sweep cut short by -limit or an interrupt goes on with the defects
it never reached. A kept kill that no longer held would be a survivor nobody sees, so anything
doubtful is tried again: errored and unmeasured results are never kept, nor is a package whose
baseline was not clean, nor a package that changed while the sweep was starting, nor — when a sweep
stops early — a verdict from a shared build it had not yet checked against a build of its own. What
the fingerprint cannot see is a test that reads a file outside its package, the environment, the
network or the clock; a verdict that depends on one is reused as it was. The verdicts live under
the user's cache directory, in mutest/verdicts whatever -cache says, one file per module, and every
sweep prints the path: delete it to start over. A sweep that cannot open it says so and tries
everything.

A defect no test should be asked to notice is accepted in the source, beside the code it is about:

  //mutest:accept <operator>[,<operator>] <reason>

at the end of the line the defect starts on, or alone on the line directly above it. It moves with
the code and is reviewed with it, which a list kept anywhere else would not be. The reason is
required because an acceptance nobody can read the motivation of is one nobody can ever safely
remove. The operators are named one by one, with no wildcard, because a blanket acceptance would
silently swallow every operator added after it was written; one directive accepts every defect of
the operators it names on that line. Accepted defects are not tried at all — that is most of what
accepting one saves — so a test written later that would kill one is not noticed; delete the
directive to measure it again. A directive that matches no defect on its line is said at the start of
the sweep, because the code under it changed and it now accepts nothing, or will accept whatever
the line becomes next. A malformed one refuses the sweep, naming the file and line.

Examples, run from the root of the module being measured:

  # One package, a few minutes. The usual way to check tests just written.
  mutest -packages internal/billing

  # What would be tried, without running anything.
  mutest -packages internal/billing -list

  # Every package. Minutes on a small module, an hour or more on a large one, and what
  # remains is a compile per defect rather than anything this tool can hurry. mutants.jsonl
  # fills as it goes, and the
  # packages are interleaved, so an interrupted sweep leaves findings from everywhere
  # rather than from the first half of the alphabet.
  mutest -results mutants.json

  # Would the API's tests notice a defect in the store package it reads through?
  mutest -packages internal/store -against internal/api

  # In CI, on a package whose findings have all been dealt with.
  mutest -packages internal/billing -fail-on 0

  # One defect per invocation. Slower, and what a disagreement is diagnosed against.
  mutest -packages internal/billing -batch 1

  # Twenty minutes at a time, lowest priority; run it again and it goes on where it stopped.
  mutest -cool -limit 20m

  # In the source: a boundary the callers make unreachable, accepted with its reason.
  if n > max { //mutest:accept conditional-boundary callers clamp n to max before calling

Each survivor is a sentence of the form "the code could do this instead and nothing would say
so". Some of them no test can kill: an AWS timeout constant, an error branch that cannot be
taken, a nil check the callers make unreachable. Say so in the source with
//mutest:accept <operator> <reason> rather than contorting a test around one.

`

func run() error {
	var options settings

	commands := commandLine(&options)
	// ExitOnError: -h prints the explanation and exits zero, an unknown flag prints the same
	// and exits two, so Parse only ever returns here on success.
	_ = commands.Parse(os.Args[1:])

	// Before anything is read from the disk: -why is a question about the tool, not about a
	// module, and asking it from somewhere without a go.mod should answer rather than complain.
	if options.why {
		fmt.Print(whyItWorksThatWay)

		return nil
	}

	if options.version {
		fmt.Println(release())

		return nil
	}

	if options.cool {
		if err := keepCool(commands, &options); err != nil {
			return err
		}
	}

	module, err := filepath.Abs(options.module)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(module, "go.mod")); err != nil {
		return fmt.Errorf("%s does not look like a module root: %w", module, err)
	}

	// Before anything is copied, because both of these are directories this sweep creates fixed
	// names inside and removes again when it ends.
	if err := outsideTheModule(module, options.scratch, "-scratch"); err != nil {
		return err
	}
	if err := outsideTheModule(module, options.cache, "-cache"); err != nil {
		return err
	}

	files, err := targetFiles(options.files)
	if err != nil {
		return err
	}

	requested := options.packages
	if strings.TrimSpace(requested) == "" {
		requested = directoriesOf(files)
	}

	targets, err := targetPackages(module, requested)
	if err != nil {
		return err
	}

	mutants, err := enumerate(module, targets, files)
	if err != nil {
		return err
	}
	if len(files) > 0 {
		mutants = inFiles(mutants, files)
		if len(mutants) == 0 {
			return fmt.Errorf("no defects to try in %s: the files are not Go files in the targeted packages, or have no site any operator applies to", options.files)
		}
	}
	fmt.Fprintf(errOut, "%d mutants across %d packages\n", len(mutants), len(targets))

	if options.list {
		for _, candidate := range mutants {
			if candidate.Accepted != "" {
				fmt.Printf("%s accepted: %s\n", candidate, candidate.Accepted)

				continue
			}
			fmt.Println(candidate)
		}

		return nil
	}
	if len(mutants) == 0 {
		return nil
	}

	sweep, err := scratch.Claim(options.scratch)
	if err != nil {
		return err
	}
	defer sweep.Release()

	// Before the copies rather than after them: a sweep that died left hundreds of megabytes
	// behind, and reclaiming it first is what stops this one adding to a full disk instead of
	// running on the space that was already paid for.
	reclaimed, err := sweep.Reclaim()
	for _, abandoned := range reclaimed {
		fmt.Fprintf(errOut, "reclaimed %s, left behind by a sweep that did not finish\n", abandoned)
	}
	if err != nil {
		// Somebody else's directory in a shared temporary directory is a fact about the machine,
		// not a reason to refuse to measure this module.
		fmt.Fprintln(errOut, "mutest: could not reclaim every abandoned scratch directory:", err)
	}

	// A sweep takes long enough that somebody will interrupt one. Cancelling rather than dying
	// lets the workers finish restoring the files they mutated — and SIGHUP is in the list because
	// closing the terminal on a half-hour sweep otherwise kills it outright, which is one of the
	// ways the abandoned copies above came to exist.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	// A cancel, never context.WithTimeout: the trial package reads an expired deadline as a hung test
	// and counts it as caught, so a deadline here would score every trial in flight as a catch.
	// Cancellation is what an interrupt already is, and is reported as untried.
	ctx, cancelSweep := context.WithCancel(ctx)
	defer cancelSweep()
	var limitReached atomic.Bool
	if options.limit > 0 {
		timer := time.AfterFunc(options.limit, func() {
			limitReached.Store(true)
			cancelSweep()
		})
		defer timer.Stop()
	}

	cache, err := buildcache.Open(buildcache.Options{
		Directory: options.cache,
		Budget:    int64(options.cacheBudget),
		Floor:     int64(options.diskFloor),
	})
	if err != nil {
		return err
	}
	defer cache.Close()

	settled := settle(mutants, openLedger(module, targets, &options, cache.Environment()))
	settled.say()

	started := time.Now()

	journal, err := openJournal(options.results)
	if err != nil {
		return err
	}
	defer journal.Close()
	for _, known := range slices.Concat(settled.accepted, settled.reused) {
		journal.Record(known)
	}

	fresh, err := tryPending(ctx, module, &options, cache, settled, journal, started, sweep.Dir())
	if err != nil {
		return err
	}

	// Before the report, because there is no report to print: every package refused means the go
	// command never ran a test, and a scorecard of zeros would say the suite notices nothing when
	// what happened is that nothing was asked. Verdicts reused from an earlier sweep are a report.
	if failure := unmeasurable(fresh.packages); failure != "" && len(settled.pending) > 0 && len(settled.reused) == 0 {
		return fmt.Errorf("the go command could not run the tests of any package:\n%s", indented(failure))
	}

	results, measured := settled.merge(fresh.results, suites(fresh.packages))
	card := scorecard.Tabulate(results, measured)
	if _, err := card.WriteTo(os.Stdout); err != nil {
		return err
	}
	fmt.Fprintf(errOut, "\nswept in %s\n", time.Since(started).Truncate(time.Second))

	if options.results != "" {
		if err := writeResults(options.results, results); err != nil {
			return err
		}
	}

	// After the report and the results file, not before: a sweep that stopped early still measured
	// everything it finished, and throwing that away because the ending was untidy would waste the
	// half hour it took. The gate is not consulted — a threshold met by a sweep that did not try
	// every defect is not a pass, and reporting one would be the worst kind of green.
	if err := fresh.fault; err != nil {
		if limitReached.Load() {
			return fmt.Errorf("the -limit of %s was reached and not every defect was tried: %w", options.limit, err)
		}

		return fmt.Errorf("the sweep stopped early and did not try every defect: %w", err)
	}

	return gate(card, options.failOn)
}

// gate is the -fail-on check: it refuses a sweep that left more defects unnoticed than allowed.
//
// Survivors and unreached sites are counted together. Both are defects nothing in this repository
// would notice, and only their remedies differ. Counting survivors alone would mean that deleting
// a test moves one into the other column and raises the score, which is the one way this
// measurement can be gamed.
func gate(card scorecard.Scorecard, failOn int) error {
	if failOn < 0 {
		return nil
	}

	unnoticed := card.Survived + card.Unreached
	if unnoticed <= failOn {
		return nil
	}

	return fmt.Errorf("%d defects would go unnoticed (%d survived, %d in code no test runs), more than the %d allowed",
		unnoticed, card.Survived, card.Unreached, failOn)
}

// suites turns what the baselines found into what the report needs to name it.
//
// The warnings that belong to the same facts are not here: they are said as each probe lands, an
// hour earlier on a large module, which is the only moment somebody can still act on one.
func suites(packages []trial.PackageSummary) []scorecard.Suite {
	built := make([]scorecard.Suite, 0, len(packages))

	for _, summary := range packages {
		suite := scorecard.Suite{
			Package:     summary.Package,
			Tests:       summary.Tests,
			Mutants:     summary.Mutants,
			NoTestFiles: summary.NoTestFiles,
			SkipOnly:    summary.SkipOnly,
		}

		switch {
		// First, because it is the only one of these that is not a statement about the package at
		// all. The sweep ended before this package's tests were ever run, so every other field is
		// a zero value rather than a finding, and reading one as a verdict would report an
		// interruption as a fact about the code.
		case summary.Unprobed:
			suite.Failure = "the sweep ended before these tests were run"
		// Then this one, for the same reason. The go command refused the invocation, so nothing was
		// learned either way, and calling that a failing suite blames the caller's tests for the
		// harness's own configuration.
		case summary.ToolchainFailure != "":
			suite.Failure = "the go command could not run the tests"
		case summary.CompileFailed:
			suite.Failure = "the package does not build"
		// Before the verdict below, for the third time and the same reason. A run that was stopped
		// reached no verdict, so calling it a failing suite reports the harness's own budget as a
		// fact about somebody's tests. This is the one of the three that gets found the hard way:
		// it needs a package slow enough to exceed the budget, which is a property of the machine
		// as much as of the code, so the same commit says different things on different hardware.
		case summary.TimedOut:
			suite.Failure = "the unmutated tests ran out of time; raise -budget"
		case !summary.NoTestFiles && !summary.Passed:
			suite.Failure = "the tests were already failing"
		}

		built = append(built, suite)
	}

	return built
}

// announce says what one package's unmutated run found, at the moment it lands.
//
// Here rather than in the summary the report is built from, which on a large module arrives an
// hour later. Both of these are the harness saying it could not ask the question — a package the
// go command refused, a profile that never appeared — and both are worth acting on while whoever
// started the sweep is still watching, because the answer to either is to stop it and fix the
// configuration rather than to wait out the hour.
//
// It is called from several of the bench's goroutines at once, so it takes a lock. One Fprintf is
// one write, which is atomic only up to the pipe buffer — 512 bytes on Darwin, against a quoted
// toolchain diagnostic that runs to two kibibytes. Two packages refusing at the same moment would
// otherwise interleave mid-line whenever stderr is a pipe, which is what it is under CI.
var announcing sync.Mutex

// errOut is everything a sweep says about itself, as opposed to the report, which goes to stdout
// so it can be redirected on its own.
//
// A variable rather than os.Stderr written fourteen times: the three functions below are the
// sweep's whole running commentary and none of them returns anything, so without a seam here the
// only way to check what a sweep tells somebody is to read it and agree that it looks right.
var errOut io.Writer = os.Stderr

func announce(packageDir string, baseline trial.Baseline) {
	announcing.Lock()
	defer announcing.Unlock()

	if baseline.ToolchainFailure != "" {
		fmt.Fprintf(errOut, "  the go command could not run the tests of %s:\n%s\n",
			packageDir, indented(baseline.ToolchainFailure))
	}

	// Said here rather than left to the report, which on a large module arrives an hour later.
	// This is the one baseline failure somebody can still do something about while the sweep runs,
	// and -budget is the thing to change.
	if baseline.TimedOut {
		fmt.Fprintf(errOut, "  the unmutated tests of %s ran out of time, so nothing there was measured; raise -budget\n",
			packageDir)
	}

	// A sweep that quietly stopped gating on coverage looks exactly like one whose tests reach
	// every line, so this warning is the only thing standing between a missing profile and a
	// report that reads as good news.
	if baseline.CoverageUnavailable != "" {
		fmt.Fprintf(errOut, "  no coverage for %s (%s); every site there was tried\n",
			packageDir, baseline.CoverageUnavailable)
	}
}

// indented offsets a quoted diagnostic so the go command's words are visibly its own rather than
// the report's.
func indented(text string) string {
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	for i, line := range lines {
		lines[i] = "    " + line
	}

	return strings.Join(lines, "\n")
}

// unmeasurable reports the first toolchain failure when every package hit one.
//
// A sweep where nothing could be asked has not measured a suite at 0%, it has failed, and the
// difference is the whole point of the exit status. Printing a scorecard of zeros would be the
// harness stating a result it did not obtain.
func unmeasurable(packages []trial.PackageSummary) string {
	if len(packages) == 0 {
		return ""
	}

	first := ""
	for _, summary := range packages {
		if summary.ToolchainFailure == "" {
			return ""
		}
		if first == "" {
			first = summary.ToolchainFailure
		}
	}

	return first
}

// sayWhatTheBuildLeftOut names the files this configuration does not compile, and therefore does
// not measure.
//
// Worth a line of its own because the alternative is silence about a gap that looks like a clean
// result. Nothing compiles an excluded file, so no test can reach it and no defect in it can be
// caught — and before these were left out of the sweep they were mutated anyway, tried against a
// build that did not contain them, and reported as defects the tests had run past. They were the
// majority of the findings on the first third-party library this was measured against.
//
// The files are named rather than counted while there are few of them. A platform-specific
// implementation is one or two files and worth reading; a module whose other half is behind a tag
// is dozens, and then the count and the remedy are the useful part.
func sayWhatTheBuildLeftOut(excluded []string) {
	if len(excluded) == 0 {
		return
	}

	fmt.Fprintf(errOut, "%d %s excluded by build constraints for %s/%s, so nothing here measures them\n",
		len(excluded), plural(len(excluded), "file"), runtime.GOOS, runtime.GOARCH)

	const named = 5
	for index, name := range excluded {
		if index == named {
			fmt.Fprintf(errOut, "  and %d more\n", len(excluded)-named)

			break
		}
		fmt.Fprintf(errOut, "  %s\n", name)
	}

	fmt.Fprintln(errOut, "  sweep again with GOOS, GOARCH or -tags set for them to measure the rest")
}

// plural keeps a count reading as English, because a line read at speed stops the reader on
// "1 files" for the wrong reason.
func plural(count int, noun string) string {
	if count == 1 {
		return noun
	}

	return noun + "s"
}

// outsideTheModule refuses a working directory that sits inside the module being measured.
//
// Two things go wrong at once when one does, and neither announces itself. A sweep creates fixed
// names inside these directories and removes them again — bench-0, profiles, gotmp — so pointing
// one at a tree that already holds a directory of that name deletes it, against a promise that the
// working tree is never written to. And the copier walks the module as it finds it, so a scratch
// inside the module means every worker copies the other workers' half-written copies, which grows
// until the disk says no.
//
// An empty name is the default: a temporary directory, or the user's cache directory. Neither can
// be inside the module.
func outsideTheModule(module, directory, flagName string) error {
	if strings.TrimSpace(directory) == "" {
		return nil
	}

	absolute, err := filepath.Abs(directory)
	if err != nil {
		return err
	}

	// Lexical, and deliberately so: the directory usually does not exist yet, which is not
	// something a resolved symlink can be asked about. It catches what somebody actually types —
	// "." or "./work" from the module root — and a symlink pointing back into the module is left
	// to the copier, which does not follow them.
	relative, err := filepath.Rel(module, absolute)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return nil
	}

	return fmt.Errorf("%s is %s, which is inside the module being measured: a sweep makes and removes directories of its own in there, and the module is only ever read — name one outside it",
		flagName, absolute)
}

// targetPackages resolves the -packages flag, defaulting to every package in the module.
//
// It also says what the build constraints left out, which is a fact about this sweep rather than
// about the module: the same command run for another platform or another tag set measures a
// different half of the same code, and a sweep that cannot say which half it measured invites its
// score to be read as covering all of it.
func targetPackages(module, requested string) ([]string, error) {
	if strings.TrimSpace(requested) == "" {
		found, excluded, err := mutation.Packages(module)
		if err != nil {
			return nil, err
		}

		sayWhatTheBuildLeftOut(excluded)

		return found, nil
	}

	var targets []string
	for _, name := range strings.Split(requested, ",") {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}

		// Cleaned, because what somebody types here is what they just typed at go test — "./mutation",
		// or a name with a trailing slash — while a package is named by its directory everywhere
		// else in a sweep. An uncleaned name matches nothing the go command reports against, and a
		// package nothing was reported about reads as one whose tests were already failing: a
		// healthy suite reported as red, with the exit status still saying everything is fine.
		cleaned := path.Clean(filepath.ToSlash(trimmed))

		// Local, because every later step joins this onto a directory — the enumerator reads it
		// under the module root, a trial writes it under a module copy. A name that climbs out of
		// the tree with ".." is read and mutated outside the module the caller pointed at, and a
		// sweep killed between writing the defect and restoring the file leaves it there.
		if !filepath.IsLocal(cleaned) {
			return nil, fmt.Errorf("%q is not inside the module: name a package by its directory relative to the module root, as in -packages internal/billing", trimmed)
		}

		targets = append(targets, cleaned)
	}

	return targets, nil
}

// enumerate lists every defect in the targeted packages, those a `//mutest:accept` directive
// accepts included, and says which directives in the files being swept accept nothing — at the start of the sweep, where
// somebody can still act on it, rather than in a report they read an hour later.
func enumerate(module string, targets []string, files map[string]bool) ([]mutant.Mutant, error) {
	mutants := []mutant.Mutant{}

	for _, target := range targets {
		found, err := mutation.Enumerate(module, target)
		if err != nil {
			return nil, fmt.Errorf("enumerating %s: %w", target, err)
		}
		mutants = append(mutants, found.Mutants...)
		for _, stale := range found.Unmatched {
			// -files narrows the sweep to some files, and a warning about one it left out is noise.
			if len(files) > 0 && !files[stale.File] {
				continue
			}
			fmt.Fprintf(errOut, "%s matches no defect on that line; remove it, or name the operators that are there\n", stale)
		}
	}

	return mutants, nil
}

// progress prints a line every so often with an estimate, because a sweep of a whole module runs
// long enough that silence is indistinguishable from a hang.
//
// It is paced by the clock rather than by a count of trials. Most of a sweep's mutants are now
// settled by the baseline rather than tried, and thousands of those land in the same instant — a
// line every twenty-five of them would scroll the report that follows off the screen.
type progress struct {
	mu      sync.Mutex
	started time.Time
	last    time.Time
}

func newProgress(started time.Time) *progress {
	return &progress{started: started, last: started}
}

// interval is how often a sweep says where it is.
const interval = 3 * time.Second

func (p *progress) report(done, total int) {
	now := time.Now()

	p.mu.Lock()
	if done != total && now.Sub(p.last) < interval {
		p.mu.Unlock()

		return
	}
	p.last = now
	p.mu.Unlock()

	elapsed := now.Sub(p.started)
	remaining := time.Duration(0)
	if done > 0 {
		remaining = (elapsed / time.Duration(done)) * time.Duration(total-done)
	}

	fmt.Fprintf(errOut, "  %d/%d  %s elapsed  %s remaining\n",
		done, total, elapsed.Truncate(time.Second), remaining.Truncate(time.Second))
}

// journal appends each verdict as it lands, one JSON object per line.
//
// A sweep of a whole module takes twenty minutes or more. Writing the findings only at the end
// means an interruption in the last minute loses all of them, which is exactly what makes people
// stop running the tool. The line-per-result file is also readable while the sweep is going.
type journalFile struct {
	mu   sync.Mutex
	file *os.File
}

// openJournal creates the journal beside the result file. An empty path disables it.
func openJournal(resultsPath string) (*journalFile, error) {
	if resultsPath == "" {
		return &journalFile{}, nil
	}

	// The path is an operator-supplied flag on a developer tool, which is the whole point of
	// the flag.
	file, err := os.Create(resultsPath + "l") //nolint:gosec // "mutants.json" -> "mutants.jsonl"
	if err != nil {
		return nil, err
	}

	return &journalFile{file: file}, nil
}

// Record appends one verdict. A journal that cannot be written is not worth stopping a sweep
// for, so the error is dropped rather than losing twenty minutes of trials to a full disk.
func (j *journalFile) Record(result mutant.Result) {
	if j.file == nil {
		return
	}

	encoded, err := json.Marshal(result)
	if err != nil {
		return
	}

	j.mu.Lock()
	defer j.mu.Unlock()

	_, _ = j.file.Write(append(encoded, '\n'))
}

func (j *journalFile) Close() error {
	if j.file == nil {
		return nil
	}

	return j.file.Close()
}

// writeResults writes the whole result set as one JSON document.
//
// It encodes straight into the file rather than into a string first. A sweep of a large module ends
// holding tens of thousands of results, and rendering them into memory to hand the bytes to the
// filesystem doubles that — at the one moment a sweep has everything it has ever collected still
// alive.
func writeResults(path string, results []mutant.Result) error {
	// The path is an operator-supplied flag on a developer tool, which is the whole point of the
	// flag.
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600) //nolint:gosec
	if err != nil {
		return err
	}

	encoder := json.NewEncoder(file)
	encoder.SetIndent("", "  ")
	if err := encoder.Encode(results); err != nil {
		_ = file.Close()

		return err
	}

	return file.Close()
}

// defaultJobs leaves the machine two cores. A sweep saturates every worker with a compile, and
// taking the last core makes the machine it runs on unusable for the length of one.
//
// This is the throughput knee and not an arbitrary figure: measured over one package set, a sweep
// runs in 1m20s here, against 1m58s at half as many workers and 2m56s at a quarter. What keeps
// that from costing the machine is the bound each worker's own go command is held to — see
// trial's buildParallelism, which is what stops the two multiplying into a compiler per core per
// worker.
func defaultJobs() int {
	jobs := runtime.NumCPU() - 2
	if jobs < 1 {
		return 1
	}

	return jobs
}

// targetFiles resolves the -files flag into cleaned, module-relative slash paths.
//
// The same rules as a package name apply for the same reason: the path is joined onto the module
// root and onto every module copy, so one that climbs out with ".." would be read outside the
// module the caller pointed at.
func targetFiles(requested string) (map[string]bool, error) {
	files := map[string]bool{}

	for _, name := range strings.Split(requested, ",") {
		trimmed := strings.TrimSpace(name)
		if trimmed == "" {
			continue
		}

		cleaned := path.Clean(filepath.ToSlash(trimmed))
		if !filepath.IsLocal(cleaned) {
			return nil, fmt.Errorf("%q is not inside the module: name a file relative to the module root, as in -files internal/billing/invoice.go", trimmed)
		}
		if !strings.HasSuffix(cleaned, ".go") {
			return nil, fmt.Errorf("%q is not a Go file: -files names source files, use -packages for a directory", trimmed)
		}

		files[cleaned] = true
	}

	return files, nil
}

// directoriesOf joins the directories holding the files into a -packages value, so a sweep
// limited to a file does not enumerate every other package in the module first.
func directoriesOf(files map[string]bool) string {
	directories := make([]string, 0, len(files))
	for file := range files {
		directories = append(directories, path.Dir(file))
	}
	slices.Sort(directories)

	return strings.Join(slices.Compact(directories), ",")
}

// inFiles keeps the mutants whose site is in one of the files.
func inFiles(mutants []mutant.Mutant, files map[string]bool) []mutant.Mutant {
	var kept []mutant.Mutant
	for _, candidate := range mutants {
		if files[filepath.ToSlash(candidate.Site.File)] {
			kept = append(kept, candidate)
		}
	}

	return kept
}

// keepCool makes the sweep gentle on the machine it runs on.
//
// Fans follow sustained heat, and heat follows how many cores are busy, so the lever is width: a
// quarter of the cores, or whatever -jobs asked for. The lowest priority is set on this process
// and inherited by every go command it starts, so a sweep started at night yields to anything the
// person at the machine does. The cost is wall-clock time, which -limit bounds.
func keepCool(commands *flag.FlagSet, options *settings) error {
	explicit := false
	commands.Visit(func(f *flag.Flag) {
		if f.Name == "jobs" {
			explicit = true
		}
	})
	if !explicit {
		options.jobs = max(1, runtime.NumCPU()/4)
	}

	// A failure means the guarantee of a quiet machine does not hold, so it is refused rather than
	// ignored.
	if err := lowestPriority(); err != nil {
		return fmt.Errorf("-cool could not lower the scheduling priority: %w", err)
	}

	return nil
}
