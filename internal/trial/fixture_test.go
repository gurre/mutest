package trial

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
)

// fixtureShape is the shape of a generated module to sweep: how many packages carry mutants, how
// much each one links, and whether they share a package of their own. It stands in for the two
// workloads a sweep is run on — one package of a service, and a whole module — without reaching
// outside the standard library, so a benchmark of it is hermetic.
type fixtureShape struct {
	// packages is how many target packages there are, p00 upwards.
	packages int
	// heavy makes each target link net/http and crypto/tls, so a trial's link step costs what it
	// costs in a service rather than in a toy.
	heavy bool
	// shared makes each target import one module package, base, which is never mutated: the
	// in-module fan-in a real module has, and a dependency every trial must find already compiled.
	shared bool
	// chained makes each target after the first import the one before it and test through it, so a
	// defect switched on in the wrong package changes the verdict of the package that links it.
	chained bool
}

// The two shapes the benchmarks are named after.
var (
	oneHeavyPackage = fixtureShape{packages: 1, heavy: true, shared: true}
	manyPackages    = fixtureShape{packages: 16, shared: true}
)

// fixtureSaltLine marks the line rewritten between benchmark iterations. Mutants on it are dropped.
const fixtureSaltLine = "var Salt = "

// fixtureSource is one target package. Its functions are chosen to give every verdict a sweep can
// reach — killed, survived, invalid and unreached — against the tests in fixtureTest.
func fixtureSource(name string, shape fixtureShape, salt int) string {
	var source strings.Builder

	imports := []string{`"strings"`}
	if shape.heavy {
		imports = append(imports, `"crypto/tls"`, `"net/http"`)
	}
	if shape.shared {
		imports = append(imports, `"example/base"`)
	}
	if shape.chained && name != fixturePackage(0) {
		imports = append(imports, `"example/`+previousPackage(name)+`"`)
	}

	fmt.Fprintf(&source, "package %s\n\nimport (\n\t%s\n)\n", name, strings.Join(imports, "\n\t"))
	if shape.chained && name != fixturePackage(0) {
		// First in the file, so this package numbers its shared defects differently from the one
		// before it: defect k here is not defect k there.
		source.WriteString("\n// Positive is tested on one side only.\nfunc Positive(n int) bool {\n\treturn n > 0\n}\n")
	}
	source.WriteString(`
// Clamp is tested at its low bound only, so the high bound's mutants survive.
func Clamp(value, low, high int) int {
	if value < low {
		return low
	}
	if value > high {
		return high
	}

	return value
}

// Total is tested, so its mutants are killed.
func Total(values []int) int {
	total := 0
	for _, value := range values {
		total += value
	}

	return total
}

// Ready is tested in one direction only.
func Ready(open, closed bool) bool {
	return open && !closed
}

// Repeat's arguments are two identifiers of different types, so swapping them does not compile.
func Repeat(word string, count int) string {
	return strings.Repeat(word, count)
}

// Unused is never called by a test, so its mutants are unreached.
func Unused(n int) int {
	if n > 10 {
		return n - 10
	}

	return n * 2
}
`)
	if shape.shared {
		source.WriteString("\n// Scaled reaches into the shared package.\nfunc Scaled(n int) int {\n\treturn base.Scale * n\n}\n")
	}
	if shape.chained && name != fixturePackage(0) {
		fmt.Fprintf(&source, "\n// Inherited clamps through the package before this one.\nfunc Inherited(value int) int {\n\treturn %s.Clamp(value, 0, 10)\n}\n", previousPackage(name))
	}
	if shape.heavy {
		source.WriteString("\n// Client links the TLS stack into every test binary.\nfunc Client() *http.Client {\n\treturn &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12}}}\n}\n")
	}
	// Last, so rewriting it moves no other site's offset. It changes the compiled package, which is
	// what makes every iteration of a benchmark compile and link afresh rather than hit the cache.
	fmt.Fprintf(&source, "\n%s%d\n", fixtureSaltLine, salt)

	return source.String()
}

func fixtureTest(name string, shape fixtureShape) string {
	var test strings.Builder

	fmt.Fprintf(&test, "package %s\n\nimport \"testing\"\n", name)
	test.WriteString(`
func TestClamp(t *testing.T) {
	if Clamp(5, 0, 10) != 5 {
		t.Fatal("a value inside the range is unchanged")
	}
	if Clamp(-1, 0, 10) != 0 {
		t.Fatal("a value below the range is the low bound")
	}
}

func TestTotal(t *testing.T) {
	if Total([]int{1, 2, 3}) != 6 {
		t.Fatal("one, two and three add up to six")
	}
}

func TestReady(t *testing.T) {
	if !Ready(true, false) {
		t.Fatal("open and not closed is ready")
	}
}

func TestRepeat(t *testing.T) {
	if Repeat("ab", 2) != "abab" {
		t.Fatal("ab twice is abab")
	}
}
`)
	if shape.chained && name != fixturePackage(0) {
		test.WriteString("\nfunc TestPositive(t *testing.T) {\n\tif !Positive(1) {\n\t\tt.Fatal(\"one is positive\")\n\t}\n}\n")
		test.WriteString("\nfunc TestInherited(t *testing.T) {\n\tif Inherited(5) != 5 || Inherited(-1) != 0 {\n\t\tt.Fatal(\"the package before clamps\")\n\t}\n}\n")
	}
	if shape.heavy {
		test.WriteString("\nfunc TestClient(t *testing.T) {\n\tif Client().Transport == nil {\n\t\tt.Fatal(\"a client has a transport\")\n\t}\n}\n")
	}

	return test.String()
}

// fixturePackage names target package index.
func fixturePackage(index int) string {
	return fmt.Sprintf("p%02d", index)
}

// writeFixture lays the module down under root, or rewrites it there with a new salt.
func writeFixture(tb testing.TB, root string, shape fixtureShape, salt int) {
	tb.Helper()

	write := func(path, body string) {
		tb.Helper()
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			tb.Fatalf("creating the directory for %s must succeed, got error: %v", path, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			tb.Fatalf("writing %s must succeed, got error: %v", path, err)
		}
	}

	write("go.mod", "module example\n\ngo 1.23\n")
	if shape.shared {
		write("base/base.go", "package base\n\n// Scale is read by every target package.\nvar Scale = 3\n")
	}
	for index := range shape.packages {
		name := fixturePackage(index)
		write(name+"/"+name+".go", fixtureSource(name, shape, salt))
		write(name+"/"+name+"_test.go", fixtureTest(name, shape))
	}
}

// fixtureMutants enumerates the targets with the real enumerator and keeps perPackage mutants of
// each, spread evenly across the package so every function contributes, with the salt line left
// out. A fixed count is what keeps one run of a benchmark comparable with the next.
func fixtureMutants(tb testing.TB, root string, shape fixtureShape, perPackage int) []mutant.Mutant {
	tb.Helper()

	var kept []mutant.Mutant
	for index := range shape.packages {
		found, err := mutation.Generate(root, fixturePackage(index))
		if err != nil {
			tb.Fatalf("enumerating the fixture must succeed, got error: %v", err)
		}

		var eligible []mutant.Mutant
		for _, candidate := range found {
			if !strings.Contains(candidate.Line, fixtureSaltLine) {
				eligible = append(eligible, candidate)
			}
		}
		if len(eligible) < perPackage {
			tb.Fatalf("the fixture holds %d mutants per package, fewer than the %d asked for", len(eligible), perPackage)
		}
		for step := range perPackage {
			kept = append(kept, eligible[step*len(eligible)/perPackage])
		}
	}

	return kept
}

// previousPackage names the target before this one, for a chained fixture.
func previousPackage(name string) string {
	var index int
	if _, err := fmt.Sscanf(name, "p%02d", &index); err != nil || index == 0 {
		panic("previousPackage needs a target after the first, got " + name)
	}

	return fixturePackage(index - 1)
}
