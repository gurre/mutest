package trial

import (
	"bytes"
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gurre/mutest/internal/mutant"
)

// TestATestThatPanicsInAChunkIsAFailureRatherThanNoVerdict covers the one way a test binary run
// directly differs from one run by go test. When a test panics the binary dies before printing its
// own verdict, and it is the go command that adds the package's FAIL line; run through test2json
// alone, the package then has no verdict at all. Read that way a defect a test caught by panicking —
// a nil dereference, an index out of range, which is how a great many defects are caught — comes
// back errored and is scored in neither figure.
func TestATestThatPanicsInAChunkIsAFailureRatherThanNoVerdict(t *testing.T) {
	if testing.Short() {
		t.Skip("builds and runs a test binary")
	}

	root := realModule(t, "subject", map[string]string{
		"subject.go":      "package subject\n\nfunc At(values []int, index int) int {\n\treturn values[index]\n}\n",
		"subject_test.go": "package subject\n\nimport \"testing\"\n\nfunc TestFine(t *testing.T) {}\n\nfunc TestAt(t *testing.T) {\n\tif At([]int{1}, 3) != 1 {\n\t\tt.Fatal(\"the first value is one\")\n\t}\n}\n",
	})
	scratch := t.TempDir()
	tool, err := resolveTestToJSON(scratch, Toolchain{}.environment())
	if err != nil {
		t.Fatalf("finding test2json must succeed, got error: %v", err)
	}
	toolchain := Toolchain{TestToJSON: tool}

	output := filepath.Join(scratch, "build")
	if err := toolchain.BuildChunk(context.Background(), root, []string{"subject"}, output); err != nil {
		t.Fatalf("building the test binary must succeed, got error: %v", err)
	}

	reports := toolchain.RunChunk(context.Background(), root, "subject", filepath.Join(output, "subject.test"), 0, time.Minute)

	report, reported := reports["subject"]
	if !reported {
		t.Fatal("a test binary that died on a panic must still be reported, as a failure")
	}
	if report.Passed || !slices.Contains(report.Failed, "TestAt") {
		t.Errorf("the panicking test must be named as the failure, got passed %v failed %v", report.Passed, report.Failed)
	}
	if outcomeOf(report) != "killed" {
		t.Errorf("a panic is a catch, got %s", outcomeOf(report))
	}
}

// conditionMutants are mutants on the one comparison of conditionSource, enough to fill a chunk.
func conditionMutants(compiles bool) []assignment {
	const source = "package subject\n\nfunc F(n int) bool {\n\treturn n > 1\n}\n"
	pending := make([]assignment, 0, minimumChunk)
	for index, replacement := range []string{">=", "<", "<=", "==", "!="}[:minimumChunk] {
		pending = append(pending, assignment{
			index:    index,
			compiles: compiles,
			mutant: mutant.Mutant{
				Site:        mutant.Site{Package: "subject", File: "subject/subject.go", Line: 4, Offset: strings.Index(source, ">"), Length: 1},
				Operator:    "negate-conditional",
				Original:    ">",
				Replacement: replacement,
			},
		})
	}

	return pending
}

// chunkingBench is a bench over a module whose one package holds a comparison and the given test.
func chunkingBench(t *testing.T, test string) (*Bench, *bytes.Buffer) {
	t.Helper()

	root := realModule(t, "subject", map[string]string{
		"subject.go":      "package subject\n\nfunc F(n int) bool {\n\treturn n > 1\n}\n",
		"subject_test.go": test,
	})
	bench := &Bench{source: root, chunkRunner: &scriptedChunkRunner{}}
	notes := &bytes.Buffer{}
	bench.notes = notes

	return bench, notes
}

// TestOnlyWhatCertainlyCompilesSharesABuild covers the one way a shared build compiles what a build
// of the defect alone would not. A chunk keeps the original text beside each mutated one, so a
// mutant that only fails because it leaves a variable or an import unused compiles in a chunk and
// is given a verdict, where on its own it is invalid. Only a mutant the type check is certain
// compiles may join one.
func TestOnlyWhatCertainlyCompilesSharesABuild(t *testing.T) {
	for _, compiles := range []bool{true, false} {
		bench, _ := chunkingBench(t, "package subject\n\nimport \"testing\"\n\nfunc TestF(t *testing.T) {}\n")

		chunks, standalone := bench.layChunks(conditionMutants(compiles), map[string]guardFacts{})

		if shared := len(chunks) > 0; shared != compiles {
			t.Errorf("mutants certain to compile %v: shared a build %v, want %v", compiles, shared, compiles)
		}
		if !compiles && len(standalone) != minimumChunk {
			t.Errorf("every mutant not certain to compile must stay standalone, got %d of %d", len(standalone), minimumChunk)
		}
	}
}

// TestAPackageWhoseTestsLookPastTheirBinaryDoesNotShareABuild covers tests a shared build cannot
// show a mutant to. The chunk's source is put back before any member runs, so a test that runs the
// go command, parses its package or reads its own file sees the package unmutated, and a defect only
// such a test catches would be reported as a survivor. The package stays standalone, and says why.
func TestAPackageWhoseTestsLookPastTheirBinaryDoesNotShareABuild(t *testing.T) {
	for _, imported := range []string{`"os/exec"`, `"go/parser"`, `"go/build"`} {
		bench, notes := chunkingBench(t, "package subject\n\nimport (\n\t"+imported+"\n\t\"testing\"\n)\n\nfunc TestF(t *testing.T) {}\n")

		chunks, standalone := bench.layChunks(conditionMutants(true), map[string]guardFacts{})

		if len(chunks) != 0 || len(standalone) != minimumChunk {
			t.Errorf("tests importing %s: got %d chunks and %d standalone, want none and all", imported, len(chunks), len(standalone))
		}
		if !strings.Contains(notes.String(), "subject") {
			t.Errorf("tests importing %s: the sweep must say why the package is not shared, got %q", imported, notes.String())
		}
	}
}
