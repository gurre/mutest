package trial

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"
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
