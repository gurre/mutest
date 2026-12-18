package schema

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/build"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
)

// shapes holds a function of every shape a copy has to pass a call on to: methods on value,
// pointer and unnamed receivers, a method with no results, a generic variadic function with a named
// result and a bare return, recursion, a deferred function that rewrites a named result, blank and
// unnamed parameters, and an index that panics. Every loop is over a range and the recursion is
// bounded twice, so no single defect can make a call that never returns.
const shapes = `package subject

import "errors"

// Counter counts up to a ceiling and remembers what it did.
type Counter struct {
	n   int
	log []string
}

func (c *Counter) Add(k int) int {
	c.n += k
	if c.n > 10 {
		c.n = 10
	}
	c.log = append(c.log, "add")

	return c.n
}

func (c Counter) Double() int {
	return c.n * 2
}

func (Counter) Name() string {
	return "counter"
}

func (c *Counter) Reset() {
	c.n = 0
	c.log = nil
}

func Max[T int | float64](xs ...T) (best T) {
	for i, x := range xs {
		if i == 0 || x > best {
			best = x
		}
	}

	return
}

func Fib(n, depth int) int {
	if depth > 12 {
		return -1
	}
	if n < 2 {
		return n
	}

	return Fib(n-1, depth+1) + Fib(n-2, depth+1)
}

func Parse(s string, _ int) (n int, err error) {
	defer func() {
		if err != nil {
			n = -1
		}
	}()
	for _, r := range s {
		if r < '0' || r > '9' {
			return 0, errors.New("not a digit")
		}
		n = n*10 + int(r-'0')
	}

	return n, nil
}

func Pad(string, int) string {
	return "x"
}

func Sum(xs ...int) int {
	total := 0
	for _, x := range xs {
		total += x
	}

	return total * 1
}

func Both(_, _ int) int {
	return 101 + 2
}

func Make(k int) Counter {
	return Counter{n: k, log: []string{"made"}}
}

func Pick(xs []int, i int) int {
	return xs[i] + 1
}
`

// driver calls every function in shapes over a few inputs and writes down what each returned, or
// what it panicked with and at which line of subject.go. The line is what a copy's line directive
// is for: a copy that reported its own position would disagree with the defect's own build there.
const driver = `package subject

import (
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
)

func Run() string {
	var out []string
	for _, k := range []int{-3, 2, 7, 12} {
		c := &Counter{}
		try(&out, func() any { return c.Add(k) })
		try(&out, func() any { return c.Add(k) })
		try(&out, func() any { return c.Double() })
		try(&out, func() any { return Counter{}.Name() })
		try(&out, func() any { c.Reset(); return *c })
	}
	try(&out, func() any { return Max(3, 1, 2) })
	try(&out, func() any { return Max[float64]() })
	try(&out, func() any { return Max(1.5, -2) })
	for n := range 6 {
		try(&out, func() any { return Fib(n, 0) })
	}
	for _, s := range []string{"", "12", "4x", "907"} {
		try(&out, func() any { n, err := Parse(s, 1); return fmt.Sprint(n, " ", err) })
	}
	try(&out, func() any { return Pad("a", 2) })
	try(&out, func() any { return Make(4) })
	for i := range 3 {
		try(&out, func() any { return Pick([]int{4, 5}, i) })
	}

	return strings.Join(out, "\n")
}

func try(out *[]string, call func() any) {
	defer func() {
		if r := recover(); r != nil {
			pcs := make([]uintptr, 64)
			frames := runtime.CallersFrames(pcs[:runtime.Callers(0, pcs)])
			where := "nowhere"
			for {
				frame, more := frames.Next()
				if filepath.Base(frame.File) == "subject.go" {
					where = fmt.Sprintf("subject.go:%d", frame.Line)

					break
				}
				if !more {
					break
				}
			}
			*out = append(*out, fmt.Sprint("panic: ", r, " at ", where))
		}
	}()
	*out = append(*out, fmt.Sprint(call()))
}
`

// compiling keeps the mutants whose package still type-checks, which is what the bench hands the
// schema: a mutant that does not compile is settled before anything is laid out.
func compiling(t *testing.T, imports types.Importer, source string, mutants []mutant.Mutant) []mutant.Mutant {
	t.Helper()

	var kept []mutant.Mutant
	for _, candidate := range mutants {
		mutated, err := candidate.Apply([]byte(source))
		if err != nil {
			t.Fatalf("applying %s must succeed, got error: %v", candidate, err)
		}
		if typeCheck(imports, map[string][]byte{"subject/subject.go": mutated}) == nil {
			kept = append(kept, candidate)
		}
	}

	return kept
}

// typeCheck checks one package's files as the compiler would, and returns the first error.
func typeCheck(imports types.Importer, files map[string][]byte) error {
	fileSet := token.NewFileSet()
	var parsed []*ast.File
	for _, name := range slices.Sorted(func(yield func(string) bool) {
		for name := range files {
			if !yield(name) {
				return
			}
		}
	}) {
		file, err := parser.ParseFile(fileSet, name, files[name], parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		parsed = append(parsed, file)
	}
	config := types.Config{Importer: imports, GoVersion: "go1.23"}
	_, err := config.Check("example/subject", fileSet, parsed, nil)

	return err
}

// TestACopyBehavesAsItsMutantInEveryShapeOfFunction covers the copy tier over the shapes of
// function a copy has to pass a call on to, which the generated functions of the other property do
// not reach: receivers of every kind, generics, variadic and blank parameters, named results,
// deferred rewrites of them, recursion and panics. Every chunk must type-check, and every chunk
// with a member in force must behave exactly as that defect's own build — return the same values
// and panic with the same message at the same line — and with none in force as the original.
func TestACopyBehavesAsItsMutantInEveryShapeOfFunction(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a generated program")
	}

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "subject"), 0o750); err != nil {
		t.Fatalf("creating the package must succeed, got error: %v", err)
	}
	for name, content := range map[string]string{"go.mod": "module example\n\ngo 1.23\n", "subject/subject.go": shapes} {
		if err := os.WriteFile(filepath.Join(root, filepath.FromSlash(name)), []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s must succeed, got error: %v", name, err)
		}
	}
	generated, err := mutation.Generate(root, "subject")
	if err != nil {
		t.Fatalf("enumerating must succeed, got error: %v", err)
	}

	// The source importer finds the standard library through go/build, which only knows GOROOT if
	// the environment says it; the go command always knows.
	goroot, err := exec.Command("go", "env", "GOROOT").Output()
	if err != nil {
		t.Fatalf("asking the go command for GOROOT must succeed, got error: %v", err)
	}
	build.Default.GOROOT = strings.TrimSpace(string(goroot))
	imports := importer.ForCompiler(token.NewFileSet(), "source", nil)
	mutants := compiling(t, imports, shapes, generated)
	// A small budget, so the copies are dealt into several chunks and a function's copies land in
	// different ones.
	layout := lay(map[string][]byte{"subject/subject.go": []byte(shapes)}, mutants, 600)

	copied := 0
	for _, chunk := range layout.Chunks {
		copied += chunk.Copies
	}
	if len(layout.Chunks) < 2 || copied < len(mutants)/2 {
		t.Fatalf("the shapes must fill several chunks mostly with copies, got %d chunks carrying %d copies of %d mutants (standalone %v)",
			len(layout.Chunks), copied, len(mutants), layout.Standalone)
	}

	harness := filepath.Join(t.TempDir(), "harness")
	write := func(name, content string) {
		target := filepath.Join(harness, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(target), 0o750); err != nil {
			t.Fatalf("creating %s must succeed, got error: %v", name, err)
		}
		if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
			t.Fatalf("writing %s must succeed, got error: %v", name, err)
		}
	}
	write("go.mod", "module harness\n\ngo 1.23\n")
	write("original/subject.go", shapes)
	write("original/driver.go", driver)

	var imported, checks strings.Builder
	imported.WriteString("\toriginal \"harness/original\"\n")
	for index, chunk := range layout.Chunks {
		if err := typeCheck(imports, chunk.Files); err != nil {
			t.Fatalf("chunk %d does not type-check: %v\n%s", index, err, chunk.Files["subject/subject.go"])
		}
		name := fmt.Sprintf("chunk%d", index)
		for file, content := range chunk.Files {
			write(name+"/"+path.Base(file), string(content))
		}
		write(name+"/driver.go", driver)
		write(name+"/set.go", "package subject\n\nfunc Set(n int) { mutestActive = n }\n")
		fmt.Fprintf(&imported, "\t%s \"harness/%s\"\n", name, name)
		fmt.Fprintf(&checks, "\tcompare(%q, original.Run, func() { %s.Set(0) }, %s.Run)\n", name+" with none in force", name, name)

		for id, member := range chunk.Members {
			mutated, err := mutants[member].Apply([]byte(shapes))
			if err != nil {
				t.Fatalf("applying %s must succeed, got error: %v", mutants[member], err)
			}
			own := fmt.Sprintf("mutant%d", member)
			write(own+"/subject.go", string(mutated))
			write(own+"/driver.go", driver)
			fmt.Fprintf(&imported, "\t%s \"harness/%s\"\n", own, own)
			fmt.Fprintf(&checks, "\tcompare(%q, %s.Run, func() { %s.Set(%d) }, %s.Run)\n",
				fmt.Sprintf("%s with %s in force", name, mutants[member]), own, name, id+1, name)
		}
	}
	write("main.go", "package main\n\nimport (\n\t\"fmt\"\n\t\"os\"\n\n"+imported.String()+")\n\n"+
		"var failed bool\n\n"+
		"func compare(label string, want func() string, set func(), got func() string) {\n"+
		"\tset()\n\tif w, g := want(), got(); w != g {\n\t\tfmt.Printf(\"%s:\\n got: %q\\nwant: %q\\n\", label, g, w)\n\t\tfailed = true\n\t}\n}\n\n"+
		"func main() {\n"+checks.String()+"\tif failed {\n\t\tos.Exit(1)\n\t}\n}\n")

	command := exec.Command("go", "run", ".")
	command.Dir = harness
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output
	if err := command.Run(); err != nil {
		t.Fatalf("a chunk disagreed with the mutant or the original it stands for (%v):\n%s", err, firstLines(output.String(), 60))
	}
	t.Logf("%d mutants, %d chunks, %d members carried by copies, each compared with its own build", len(mutants), len(layout.Chunks), copied)
}
