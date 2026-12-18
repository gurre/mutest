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

	return mutants, Lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants)
}

// TestEveryMutantIsLaidOutExactlyOnce covers the bookkeeping: a mutant in no chunk and not
// standalone is never tried and reads as nothing at all, and one in two places is tried twice and
// reported twice. Members of one chunk must also have distinct, disjoint wraps, which shows up as
// every member's identifier appearing in its chunk's source exactly as often as the encoding
// writes it.
func TestEveryMutantIsLaidOutExactlyOnce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		mutants, layout := laidOut(t, os.TempDir()+"/mutest-schema-"+strconv.Itoa(os.Getpid()), drawFunction(t))

		seen := map[int]int{}
		for _, chunk := range layout.Chunks {
			for id, member := range chunk.Members {
				seen[member]++
				count := strings.Count(string(chunk.Files["subject/subject.go"]), fmt.Sprintf("mutestActive == %d &&", id+1))
				if count != 1 {
					t.Fatalf("member %d of a chunk is wrapped %d times, want once", id+1, count)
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
	cases, members := 0, 0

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
	t.Logf("%d generated functions, %d chunk members compared on 500 inputs each", cases, members)
}

func firstLines(text string, count int) string {
	lines := strings.SplitN(text, "\n", count+1)
	if len(lines) > count {
		lines = lines[:count]
	}

	return strings.Join(lines, "\n")
}

// TestWhatNoChunkCanCarryIsLeftStandalone covers the boundary of what a wrap may touch. A defect
// in a constant declaration cannot read a variable, one outside any function body cannot be
// wrapped in an expression evaluated at the right moment, and one in a statement rather than a
// boolean expression has no expression to wrap.
func TestWhatNoChunkCanCarryIsLeftStandalone(t *testing.T) {
	source := "package subject\n\nconst limit = 3 < 4\n\nvar ready = 1 < 2\n\nfunc F(n int) int {\n\tn += 2\n\tif n > limit2 {\n\t\treturn 1\n\t}\n\n\treturn n\n}\n\nconst limit2 = 5\n"
	at := func(text string) int { return strings.Index(source, text) }
	mutants := []mutant.Mutant{
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at("<"), Length: 1}, Replacement: "<="},
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at("1 < 2") + 2, Length: 1}, Replacement: "<="},
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at("+="), Length: 2}, Replacement: "-="},
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at(">"), Length: 1}, Replacement: ">="},
	}

	layout := Lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants)

	if !slices.Equal(layout.Standalone, []int{0, 1, 2}) {
		t.Errorf("the constant, the package-level initialiser and the statement must stay standalone, got %v", layout.Standalone)
	}
	if len(layout.Chunks) != 1 || !slices.Equal(layout.Chunks[0].Members, []int{3}) {
		t.Errorf("the comparison in the function body must be carried, got %+v", layout.Chunks)
	}
}

// TestAConditionInsideAnotherIsLeftStandalone covers wraps that would nest. A condition inside a
// function literal inside another condition is a statement of its own, so both get a wrap and the
// inner one sits inside the outer; splicing them corrupts the file and costs the package its chunk.
// The contained one is tried standalone instead, and the containing one keeps its wrap.
func TestAConditionInsideAnotherIsLeftStandalone(t *testing.T) {
	source := "package subject\n\nimport \"slices\"\n\nfunc F(xs []int) bool {\n\tif slices.IndexFunc(xs, func(x int) bool { return x > 2 }) >= 0 {\n\t\treturn true\n\t}\n\n\treturn false\n}\n"
	at := func(text string) int { return strings.Index(source, text) }
	mutants := []mutant.Mutant{
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at("x > 2") + 2, Length: 1}, Replacement: ">="},
		{Site: mutant.Site{Package: "subject", File: "subject/subject.go", Offset: at(">= 0"), Length: 2}, Replacement: ">"},
	}

	layout := Lay(map[string][]byte{"subject/subject.go": []byte(source)}, mutants)

	if !slices.Equal(layout.Standalone, []int{0}) {
		t.Errorf("the condition inside the function literal must be standalone, got %v", layout.Standalone)
	}
	if len(layout.Chunks) != 1 || !slices.Equal(layout.Chunks[0].Members, []int{1}) {
		t.Fatalf("the containing condition must keep its wrap, got %d chunks", len(layout.Chunks))
	}
	if _, err := parser.ParseFile(token.NewFileSet(), "subject.go", layout.Chunks[0].Files["subject/subject.go"], 0); err != nil {
		t.Errorf("the chunk's file must still parse, got %v", err)
	}
}
