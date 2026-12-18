package schema

import (
	"bytes"
	"fmt"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
)

// The generated functions take three ints and two bools, count every evaluation of a ticked
// operand in n, and return what a boolean expression said and how many evaluations it took. A
// schema that evaluated both sides of a wrap, or the wrong one, changes one or the other.
const functionHeader = "func F(a, b, c int, p, q bool) (bool, int) {\n\tn := 0\n"

// drawInt draws an integer expression, depth-limited, sometimes through tick so evaluation counts.
func drawInt(t *rapid.T, depth int) string {
	choices := []string{"a", "b", "c", "0", "1", "3"}
	if depth > 0 {
		choices = append(choices, "tick", "+", "-")
	}
	switch rapid.SampledFrom(choices).Draw(t, "int") {
	case "tick":
		return "tick(&n, " + drawInt(t, depth-1) + ")"
	case "+":
		return drawInt(t, depth-1) + " + " + drawInt(t, depth-1)
	case "-":
		return drawInt(t, depth-1) + " - " + drawInt(t, depth-1)
	default:
		return rapid.SampledFrom([]string{"a", "b", "c", "0", "1", "3"}).Draw(t, "leaf")
	}
}

// drawBool draws a boolean expression of comparisons, connectives, negations and literals.
func drawBool(t *rapid.T, depth int) string {
	choices := []string{"cmp", "p", "q", "true", "false"}
	if depth > 0 {
		choices = append(choices, "&&", "||", "!", "cmp")
	}
	switch rapid.SampledFrom(choices).Draw(t, "bool") {
	case "cmp":
		operator := rapid.SampledFrom([]string{"<", "<=", ">", ">=", "==", "!="}).Draw(t, "comparison")
		return drawInt(t, 2) + " " + operator + " " + drawInt(t, 2)
	case "&&", "||":
		return "(" + drawBool(t, depth-1) + ") " + rapid.SampledFrom([]string{"&&", "||"}).Draw(t, "connective") + " (" + drawBool(t, depth-1) + ")"
	case "!":
		return "!(" + drawBool(t, depth-1) + ")"
	default:
		return rapid.SampledFrom([]string{"p", "q", "true", "false"}).Draw(t, "literal")
	}
}

// drawFunction draws a whole function: a result, a guard that changes the count, and a guard
// re-evaluated in a loop. The loop is bounded by its range rather than by a condition, because a
// mutated loop condition is a mutant that never returns, and the comparison has to finish.
func drawFunction(t *rapid.T) string {
	return "package subject\n\n" + functionHeader +
		"\tr := " + drawBool(t, 3) + "\n" +
		"\tif " + drawBool(t, 2) + " {\n\t\tn += 100\n\t}\n" +
		"\tfor range 2 {\n\t\tif " + drawBool(t, 1) + " {\n\t\t\tn += 1000\n\t\t}\n\t}\n\n" +
		"\treturn r, n\n}\n"
}

// laidOut enumerates a generated function with the real enumerator and lays it out.
func laidOut(t interface {
	Fatalf(string, ...any)
}, root, source string) ([]mutant.Mutant, Layout) {
	return laidOutWithin(t, root, source, copyBudget)
}

// laidOutWithin is laidOut with a copy budget of the caller's choosing, so chunks can be made to
// split.
func laidOutWithin(t interface {
	Fatalf(string, ...any)
}, root, source string, budget int) ([]mutant.Mutant, Layout) {
	directory := filepath.Join(root, "subject")
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatalf("creating the package must succeed, got error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "go.mod"), []byte("module example\n\ngo 1.23\n"), 0o600); err != nil {
		t.Fatalf("writing go.mod must succeed, got error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "subject.go"), []byte(source), 0o600); err != nil {
		t.Fatalf("writing the function must succeed, got error: %v", err)
	}

	mutants, err := mutation.Generate(root, "subject")
	if err != nil {
		t.Fatalf("enumerating must succeed, got error: %v", err)
	}

	return mutants, lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants, budget)
}

// TestEveryMutantIsLaidOutExactlyOnce covers the bookkeeping: a mutant in no chunk and not
// standalone is never tried and reads as nothing at all, and one in two places is tried twice and
// reported twice. Members of one chunk must also be switched on in exactly one place each — a wrap
// of their own, or a case of their function's dispatch and a copy of their own — which shows up as
// every member's number appearing in its chunk's source exactly as often as the encoding writes it.
func TestEveryMutantIsLaidOutExactlyOnce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		budget := rapid.SampledFrom([]int{1, 400, copyBudget}).Draw(t, "copy budget")
		mutants, layout := laidOutWithin(t, os.TempDir()+"/mutest-schema-"+strconv.Itoa(os.Getpid()), drawFunction(t), budget)

		seen := map[int]int{}
		for _, chunk := range layout.Chunks {
			if len(chunk.Members) == 0 {
				t.Fatalf("a chunk carries nothing, so it is a build for no defect")
			}
			source := string(chunk.Files["subject/subject.go"])
			wraps := len(chunk.Members) - chunk.Copies
			for id, member := range chunk.Members {
				seen[member]++
				number := id + 1
				if id < wraps {
					if count := strings.Count(source, fmt.Sprintf("mutestActive == %d &&", number)); count != 1 {
						t.Fatalf("member %d of a chunk is wrapped %d times, want once", number, count)
					}

					continue
				}
				cases := strings.Count(source, fmt.Sprintf("case %d: ", number))
				copies := strings.Count(source, fmt.Sprintf("func mutestActiveCopy%d(", number))
				if cases != 1 || copies != 1 {
					t.Fatalf("member %d of a chunk has %d dispatch cases and %d copies, want one of each", number, cases, copies)
				}
			}
			if _, ok := chunk.Files["subject/0_mutestActive.go"]; !ok {
				t.Fatalf("a chunk must declare its selector, got files %v", keys(chunk.Files))
			}
		}
		for _, index := range layout.Standalone {
			seen[index]++
		}
		for index := range mutants {
			if seen[index] != 1 {
				t.Fatalf("mutant %d (%s) is laid out %d times", index, mutants[index], seen[index])
			}
		}
	})
}

func keys(files map[string][]byte) []string {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	slices.Sort(names)

	return names
}

// TestAChunkBehavesAsEachOfItsMutantsAndAsTheOriginal covers the whole correctness argument for
// carrying several mutants in one build. Functions are generated, mutated by the real enumerator,
// and laid out; then one program runs every input through the original, through each standalone
// mutant, and through each chunk with each member in force and with none. A chunk with member i in
// force must return what mutant i returns, with the same number of evaluations of every ticked
// operand, and a chunk with nothing in force must return what the original does. A difference is a
// verdict about one defect credited to another, or to none.
func TestAChunkBehavesAsEachOfItsMutantsAndAsTheOriginal(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a generated program")
	}

	scratch := t.TempDir()
	var program strings.Builder
	var checks strings.Builder
	cases, members, copied := 0, 0, 0

	rapid.Check(t, func(r *rapid.T) {
		source := drawFunction(r)
		mutants, layout := laidOut(r, filepath.Join(scratch, "case"+strconv.Itoa(cases)), source)
		if len(layout.Chunks) == 0 {
			return
		}
		name := "F" + strconv.Itoa(cases)
		cases++

		body := func(text string) string {
			_, declaration, found := strings.Cut(text, "func F(")
			if !found {
				r.Fatalf("a generated file must declare F, got:\n%s", text)
			}

			return "func F(" + declaration
		}
		rename := func(text, to string) string { return strings.Replace(body(text), "func F(", "func "+to+"(", 1) }

		program.WriteString(rename(source, name) + "\n")
		for chunkIndex, chunk := range layout.Chunks {
			selector := fmt.Sprintf("active%d_%d", cases, chunkIndex)
			chunkName := fmt.Sprintf("%s_c%d", name, chunkIndex)
			rewritten := strings.ReplaceAll(string(chunk.Files["subject/subject.go"]), "mutestActive", selector)
			fmt.Fprintf(&program, "var %s int\n\n%s\n", selector, rename(rewritten, chunkName))
			fmt.Fprintf(&checks, "\tcompare(%q, %s, func() { %s = 0 }, %s)\n", chunkName+" with none in force", name, selector, chunkName)

			for id, member := range chunk.Members {
				members++
				if id >= len(chunk.Members)-chunk.Copies {
					copied++
				}
				mutated, err := mutants[member].Apply([]byte(source))
				if err != nil {
					r.Fatalf("applying %s must succeed, got error: %v", mutants[member], err)
				}
				mutantName := fmt.Sprintf("%s_m%d", name, member)
				program.WriteString(rename(string(mutated), mutantName) + "\n")
				fmt.Fprintf(&checks, "\tcompare(%q, %s, func() { %s = %d }, %s)\n",
					fmt.Sprintf("%s with %s in force", chunkName, mutants[member]), mutantName, selector, id+1, chunkName)
			}
		}
	})

	if members == 0 {
		t.Fatal("no generated function had a mutant a chunk could carry, so nothing was compared")
	}

	main := "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n)\n\n" +
		"func tick(n *int, v int) int {\n\t*n++\n\n\treturn v\n}\n\n" +
		"var failed bool\n\n" +
		"func compare(label string, want func(int, int, int, bool, bool) (bool, int), set func(), got func(int, int, int, bool, bool) (bool, int)) {\n" +
		"\tset()\n\tfor a := -2; a <= 2; a++ {\n\t\tfor b := -2; b <= 2; b++ {\n\t\t\tfor c := -2; c <= 2; c++ {\n" +
		"\t\t\t\tfor _, p := range []bool{false, true} {\n\t\t\t\t\tfor _, q := range []bool{false, true} {\n" +
		"\t\t\t\t\t\twr, wn := want(a, b, c, p, q)\n\t\t\t\t\t\tgr, gn := got(a, b, c, p, q)\n" +
		"\t\t\t\t\t\tif wr != gr || wn != gn {\n\t\t\t\t\t\t\tfmt.Printf(\"%s: F(%d, %d, %d, %v, %v) = %v, %d; want %v, %d\\n\", label, a, b, c, p, q, gr, gn, wr, wn)\n\t\t\t\t\t\t\tfailed = true\n\n\t\t\t\t\t\t\treturn\n\t\t\t\t\t\t}\n" +
		"\t\t\t\t\t}\n\t\t\t\t}\n\t\t\t}\n\t\t}\n\t}\n}\n\n" +
		program.String() +
		"func main() {\n" + checks.String() + "\tif failed {\n\t\tos.Exit(1)\n\t}\n}\n"

	harness := filepath.Join(scratch, "harness")
	if err := os.MkdirAll(harness, 0o750); err != nil {
		t.Fatalf("creating the harness must succeed, got error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(harness, "go.mod"), []byte("module harness\n\ngo 1.23\n"), 0o600); err != nil {
		t.Fatalf("writing go.mod must succeed, got error: %v", err)
	}
	if err := os.WriteFile(filepath.Join(harness, "main.go"), []byte(main), 0o600); err != nil {
		t.Fatalf("writing the harness must succeed, got error: %v", err)
	}

	command := exec.Command("go", "run", ".")
	command.Dir = harness
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Run(); err != nil {
		t.Fatalf("a chunk disagreed with the mutant or the original it stands for (%v):\n%s", err, firstLines(output.String(), 40))
	}
	t.Logf("%d generated functions, %d chunk members, %d of them copies, compared on 500 inputs each", cases, members, copied)
	if copied == 0 {
		t.Fatal("no chunk member was carried by a copy, so copies were not compared")
	}
}

func firstLines(text string, count int) string {
	lines := strings.SplitN(text, "\n", count+1)
	if len(lines) > count {
		lines = lines[:count]
	}

	return strings.Join(lines, "\n")
}

// TestWhatNoChunkCanCarryIsLeftStandalone covers the boundary of what a chunk may carry. A defect
// in a declaration outside any function body is evaluated once, at initialisation, where no switch
// can reach it; a plain init function and one named _ cannot be called through a dispatch; a //go:
// directive is about one function and would not follow its copy; a function that recovers a panic
// or marks itself a test helper sees one frame more under a copy. Reading names off the stack anywhere
// in a package is TestAPackageThatReadsFunctionNamesGetsNoCopies. A statement and a comparison in an
// ordinary function body are carried, the one by a copy and the other by a wrap.
func TestWhatNoChunkCanCarryIsLeftStandalone(t *testing.T) {
	source := "package subject\n\nconst limit = 3 < 4\n\nvar ready = 1 < 2\n\n" +
		"func F(n int) int {\n\tn += 2\n\tif n > limit2 {\n\t\treturn 1\n\t}\n\n\treturn n\n}\n\nconst limit2 = 5\n\n" +
		"var count int\n\nfunc init() {\n\tcount = 7 + 8\n}\n\n" +
		"//go:noinline\nfunc G(n int) int {\n\treturn n * 3\n}\n\n" +
		"func H() (n int) {\n\tdefer func() { recover() }()\n\n\treturn 4 + 4\n}\n\n" +
		"func _() int {\n\treturn 6 - 1\n}\n\n" +
		"func K(t interface{ Helper() }) int {\n\tt.Helper()\n\n\treturn 9 / 3\n}\n\n" +
		"// M doubles, and its doc comment is no directive.\nfunc M(n int) int {\n\treturn n * 2\n}\n\n" +
		"func Z[_ any]() int {\n\treturn 1 + 1\n}\n\n" +
		"func L() int {return 2+3}\n"
	at := func(text string) int { return strings.Index(source, text) }
	defect := func(text string, within, length int, replacement string) mutant.Mutant {
		return mutant.Mutant{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at(text) + within, Length: length}, Replacement: replacement}
	}
	mutants := []mutant.Mutant{
		defect("3 < 4", 2, 1, "<="),
		defect("1 < 2", 2, 1, "<="),
		defect("7 + 8", 2, 1, "-"),
		defect("n * 3", 2, 1, "/"),
		defect("4 + 4", 2, 1, "-"),
		defect("6 - 1", 2, 1, "+"),
		defect("+=", 0, 2, "-="),
		defect("n > limit2", 2, 1, ">="),
		defect("9 / 3", 2, 1, "*"),
		defect("n * 2", 2, 1, "/"),
		defect("1 + 1", 2, 1, "-"),
		defect("2+3", 2, 1, "4"),
	}

	layout := Lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants)

	if !slices.Equal(layout.Standalone, []int{0, 1, 2, 3, 4, 5, 8, 10}) {
		t.Errorf("the constant, the initialisers, init, the directive, recover, _, a test helper and a blank type parameter must stay standalone, got %v", layout.Standalone)
	}
	if len(layout.Chunks) != 1 || !slices.Equal(layout.Chunks[0].Members, []int{7, 6, 9, 11}) || layout.Chunks[0].Copies != 3 {
		t.Errorf("the comparison must be wrapped, and the statement, the documented function and the one-line body copied, got %+v", layout.Chunks)
	}
}

// TestAConditionInsideAnotherIsCarriedByACopy covers wraps that would nest. A condition inside a
// function literal inside another condition is a statement of its own, so both get a wrap and the
// inner one sits inside the outer; splicing them corrupts the file and costs the package its chunk.
// The contained one is carried by a copy of its function instead, and the containing one keeps its
// wrap.
func TestAConditionInsideAnotherIsCarriedByACopy(t *testing.T) {
	source := "package subject\n\nimport \"slices\"\n\nfunc F(xs []int) bool {\n\tif slices.IndexFunc(xs, func(x int) bool { return x > 2 }) >= 0 {\n\t\treturn true\n\t}\n\n\treturn false\n}\n"
	at := func(text string) int { return strings.Index(source, text) }
	mutants := []mutant.Mutant{
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at("x > 2") + 2, Length: 1}, Replacement: ">="},
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at(">= 0"), Length: 2}, Replacement: ">"},
	}

	layout := Lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants)

	if len(layout.Standalone) != 0 {
		t.Errorf("both conditions must be carried, got %v standalone", layout.Standalone)
	}
	if len(layout.Chunks) != 1 || !slices.Equal(layout.Chunks[0].Members, []int{1, 0}) || layout.Chunks[0].Copies != 1 {
		t.Fatalf("the containing condition must keep its wrap and the contained one be copied, got %+v", layout.Chunks)
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "subject.go", layout.Chunks[0].Files["subject/subject.go"], 0); err != nil {
		t.Errorf("the chunk's file must still parse, got %v", err)
	}
}

// TestAPackageThatReadsFunctionNamesGetsNoCopies covers what a copy cannot hide: its own name. A
// copy runs as mutestActiveCopyN, so code that reads a function's name from the call stack — in the
// mutated function, in a helper it calls, or in a test — sees a different name with any copy in
// force, and a test asserting that name kills every copied defect that its own build would leave
// alive. Nothing in the function's own body says so, so the whole package is judged, test files
// included, and its defects are carried by wraps or tried on their own.
func TestAPackageThatReadsFunctionNamesGetsNoCopies(t *testing.T) {
	const source = "package subject\n\nimport \"runtime\"\n\nfunc where() string {\n\tpc, _, _, _ := runtime.Caller(1)\n\n\treturn runtime.FuncForPC(pc).Name()\n}\n\nfunc Foo(x int) (string, int) {\n\ts := where()\n\n\treturn s, x * 1\n}\n"
	const plain = "package subject\n\nfunc Foo(x int) (string, int) {\n\treturn \"\", x * 1\n}\n"
	defect := func(source string) []mutant.Mutant {
		return []mutant.Mutant{{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: strings.Index(source, "x * 1") + 2, Length: 1}, Replacement: "/"}}
	}
	cases := []struct {
		name    string
		sources map[string][]byte
	}{
		{"a callee reads its caller's name", map[string][]byte{"subject/subject.go": []byte(source)}},
		{"a test reads a stack", map[string][]byte{"subject/subject.go": []byte(plain), "subject/subject_test.go": []byte("package subject\n\nimport \"runtime/debug\"\n\nvar trace = debug.Stack()\n")}},
	}
	for _, next := range cases {
		laid := Lay(next.sources, defect(string(next.sources["subject/subject.go"])))
		if len(laid.Chunks) != 0 || !slices.Equal(laid.Standalone, []int{0}) {
			t.Errorf("%s: the defect must get a build of its own, got %d chunks and standalone %v", next.name, len(laid.Chunks), laid.Standalone)
		}
		if laid.CopiesRefused == "" {
			t.Errorf("%s: the layout must say why the package gets no copies", next.name)
		}
	}

	if laid := Lay(map[string][]byte{"subject/subject.go": []byte(plain)}, defect(plain)); len(laid.Chunks) != 1 || laid.CopiesRefused != "" {
		t.Errorf("a package reading no names must still be copied, got %d chunks, refused %q", len(laid.Chunks), laid.CopiesRefused)
	}
}

// TestCopiesAreDealtIntoChunksUpToTheBudget covers how copies are dealt. A chunk takes copies until
// the next would take it past the budget, and then a new one starts, so the number of builds a
// package costs follows the size of its copies; at the default budget, a handful of small copies
// share one build. Six copies of one function of s bytes against a budget of exactly 2s must come out
// as three chunks of two: the boundary is inclusive.
func TestCopiesAreDealtIntoChunksUpToTheBudget(t *testing.T) {
	const source = "package subject\n\nfunc F(n int) int {\n\tn += 1\n\tn += 2\n\tn += 3\n\tn += 4\n\tn += 5\n\tn += 6\n\n\treturn n\n}\n"
	var mutants []mutant.Mutant
	for at := strings.Index(source, "+="); at >= 0; {
		mutants = append(mutants, mutant.Mutant{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at, Length: 2}, Replacement: "-="})
		next := strings.Index(source[at+2:], "+=")
		if next < 0 {
			break
		}
		at += 2 + next
	}
	size := strings.LastIndex(source, "}") + 1 - strings.Index(source, "func F")
	sources := map[string][]byte{"subject/subject.go": []byte(source)}

	var counts []int
	for _, chunk := range lay(sources, mutants, 2*size).Chunks {
		counts = append(counts, len(chunk.Members))
	}
	if !slices.Equal(counts, []int{2, 2, 2}) {
		t.Errorf("six copies of %d bytes against a budget of %d must make three chunks of two, got %v", size, 2*size, counts)
	}
	if laid := Lay(sources, mutants); len(laid.Chunks) != 1 || len(laid.Chunks[0].Members) != len(mutants) {
		t.Errorf("at the default budget six small copies must share one chunk, got %d chunks", len(laid.Chunks))
	}
}

// TestTheSelectorDeclaresThePackagesOwnName covers a package whose name is not its directory's. The
// selector's file joins the package, so it must declare the package's name; declaring the directory's
// makes the chunk a build error, and every defect in it falls back to a build of its own. The
// variable reads its own package's prefix from the environment, which is the directory, so a binary
// linking schemata of several packages switches on only this one's defect.
func TestTheSelectorDeclaresThePackagesOwnName(t *testing.T) {
	const source = "package other\n\nfunc F(n int) int {\n\tn += 1\n\n\treturn n\n}\n"
	laid := Lay(map[string][]byte{"lib/x.go": []byte(source)}, []mutant.Mutant{
		{Site: mutant.Site{Package: "lib", File: "lib/x.go", Offset: strings.Index(source, "+="), Length: 2}, Replacement: "-="},
	})
	if len(laid.Chunks) != 1 {
		t.Fatalf("the defect must be carried, got %d chunks", len(laid.Chunks))
	}
	selector := string(laid.Chunks[0].Files["lib/0_mutestActive.go"])
	if !strings.Contains(selector, "\npackage other\n") {
		t.Errorf("the selector must declare package other, got:\n%s", selector)
	}
	if !strings.Contains(selector, `"lib="`) {
		t.Errorf("the selector must read the directory's prefix, lib=, got:\n%s", selector)
	}
}

// TestAFileWithLineDirectivesGetsNoCopies covers generated code such as a parser written by goyacc,
// whose positions come from its own line directives. A copy's directive names no file and inherits
// whichever is in force where copies are appended, which for a function above the file's directive
// is the wrong one, so a panic or a log line from the copy would name a place the defect's own build
// never would. Such a file's defects get a build of their own, and the file's conditions still share.
func TestAFileWithLineDirectivesGetsNoCopies(t *testing.T) {
	const source = "package subject\n\nfunc F(n int) int {\n\tn += 1\n\n\treturn n\n}\n\n//line gen.y:100\nfunc G(n int) bool {\n\treturn n > 1\n}\n"
	mutants := []mutant.Mutant{
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: strings.Index(source, "+="), Length: 2}, Replacement: "-="},
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: strings.Index(source, ">"), Length: 1}, Replacement: ">="},
	}

	laid := Lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants)

	if !slices.Equal(laid.Standalone, []int{0}) {
		t.Errorf("the statement must get a build of its own, got standalone %v", laid.Standalone)
	}
	if len(laid.Chunks) != 1 || laid.Chunks[0].Copies != 0 {
		t.Errorf("the condition must still be wrapped, and nothing copied, got %+v", laid.Chunks)
	}
}

// TestEverySignOfReadingNamesTurnsCopiesOff covers the list readsFunctionNames looks for, one sign at
// a time, each in a file of a linked package rather than the package itself: a logger told to record
// its caller, an error package that captures stacks, a method value of the runtime's own call.
func TestEverySignOfReadingNamesTurnsCopiesOff(t *testing.T) {
	const source = "package subject\n\nfunc F(n int) int {\n\tn += 1\n\n\treturn n\n}\n"
	defects := []mutant.Mutant{{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: strings.Index(source, "+="), Length: 2}, Replacement: "-="}}
	for _, linked := range []string{
		"package log\n\nimport \"log/slog\"\n\nvar options = slog.HandlerOptions{AddSource: true}\n",
		"package log\n\nimport \"go.uber.org/zap\"\n\nvar logger, _ = zap.NewDevelopment(zap.AddCaller())\n",
		"package log\n\nimport \"github.com/sirupsen/logrus\"\n\nfunc init() { logrus.SetReportCaller(true) }\n",
		"package log\n\nimport \"github.com/pkg/errors\"\n\nvar failed = errors.New(\"x\")\n",
		"package log\n\nimport \"runtime\"\n\nvar caller = runtime.Caller\n",
		"package log\n\nimport . \"runtime/debug\"\n\nvar trace = Stack\n",
	} {
		laid := Lay(map[string][]byte{"subject/subject.go": []byte(source), "log/log.go": []byte(linked)}, defects)
		if len(laid.Chunks) != 0 || laid.CopiesRefused == "" {
			t.Errorf("linking this must turn copies off, got %d chunks:\n%s", len(laid.Chunks), linked)
		}
	}
}
