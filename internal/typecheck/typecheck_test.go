package typecheck

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pgregory.net/rapid"

	"github.com/gurre/mutest/internal/mutant"
	"github.com/gurre/mutest/internal/mutation"
)

// moduleWith lays down a module named example holding the given files, keyed by slash path.
func moduleWith(t testing.TB, files map[string]string) string {
	t.Helper()

	root := t.TempDir()
	files["go.mod"] = "module example\n\ngo 1.23\n"
	for path, body := range files {
		full := filepath.Join(root, filepath.FromSlash(path))
		if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
			t.Fatalf("creating the directory for %s must succeed, got error: %v", path, err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatalf("writing %s must succeed, got error: %v", path, err)
		}
	}

	return root
}

// operatorsModule is the repository's one-site-per-operator fixture as a package of its own, plus
// a package whose argument-swap mutants cannot compile, so both answers occur.
func operatorsModule(t testing.TB) string {
	t.Helper()

	source, err := os.ReadFile(filepath.Join("..", "..", "testdata", "operators.go"))
	if err != nil {
		t.Fatalf("reading the operators fixture must succeed, got error: %v", err)
	}

	return moduleWith(t, map[string]string{
		"operators/operators.go": string(source),
		"mixed/mixed.go":         "package mixed\n\nimport \"strings\"\n\n// Repeat swaps into a string where an int goes.\nfunc Repeat(word string, count int) string {\n\tif count < 0 {\n\t\treturn \"\"\n\t}\n\n\treturn strings.Repeat(word, count)\n}\n",
	})
}

// builds reports whether the package compiles with the mutant applied, asking the go command with
// an overlay so the module itself is never written and builds can run side by side.
func builds(t *testing.T, root string, candidate mutant.Mutant) bool {
	t.Helper()

	target := filepath.Join(root, filepath.FromSlash(candidate.Site.File))
	original, err := os.ReadFile(target) //nolint:gosec // a file this test wrote
	if err != nil {
		t.Fatalf("reading %s must succeed, got error: %v", target, err)
	}
	mutated, err := candidate.Apply(original)
	if err != nil {
		t.Fatalf("applying %s must succeed, got error: %v", candidate, err)
	}

	scratch := t.TempDir()
	replacement := filepath.Join(scratch, filepath.Base(target))
	if err := os.WriteFile(replacement, mutated, 0o600); err != nil {
		t.Fatalf("writing the mutated file must succeed, got error: %v", err)
	}
	overlay, err := json.Marshal(map[string]map[string]string{"Replace": {target: replacement}})
	if err != nil {
		t.Fatalf("encoding the overlay must succeed, got error: %v", err)
	}
	overlayPath := filepath.Join(scratch, "overlay.json")
	if err := os.WriteFile(overlayPath, overlay, 0o600); err != nil {
		t.Fatalf("writing the overlay must succeed, got error: %v", err)
	}

	command := exec.Command("go", "build", "-overlay", overlayPath, "-o", os.DevNull, "./"+candidate.Site.Package)
	command.Dir = root
	var output bytes.Buffer
	command.Stdout, command.Stderr = &output, &output

	return command.Run() == nil
}

// TestARejectedMutantNeverBuilds covers the one direction that matters. Every mutant the
// enumerator makes of the one-site-per-operator fixture is checked here and built by the real
// compiler. A mutant rejected here that the compiler accepts would be reported as invalid and
// dropped from the findings, hiding a survivor, so that is a failure. The other disagreement — the
// compiler rejecting what this accepted — only costs the trial this package exists to save, and
// is logged rather than failed.
func TestARejectedMutantNeverBuilds(t *testing.T) {
	if testing.Short() {
		t.Skip("builds every mutant of the fixture with the go command")
	}

	root := operatorsModule(t)
	var mutants []mutant.Mutant
	for _, name := range []string{"operators", "mixed"} {
		found, err := mutation.Generate(root, name)
		if err != nil {
			t.Fatalf("enumerating %s must succeed, got error: %v", name, err)
		}
		mutants = append(mutants, found...)
	}

	answers := Module{Dir: root, Workers: 4}.Check(context.Background(), mutants)

	var mu sync.Mutex
	var group sync.WaitGroup
	rejected, missed, compiled := 0, 0, 0
	limit := make(chan struct{}, 8)

	for index, candidate := range mutants {
		group.Add(1)
		limit <- struct{}{}

		go func() {
			defer group.Done()
			defer func() { <-limit }()

			compiles := builds(t, root, candidate)

			mu.Lock()
			defer mu.Unlock()

			switch answer := answers[index].(type) {
			case Rejected:
				rejected++
				if compiles {
					t.Errorf("%s was rejected (%s) but the compiler builds it", candidate, answer.Reason)
				}
			case Compiles:
				compiled++
				// The other direction matters too now: a mutant said to compile may share a build,
				// and one that does not compile there costs the whole chunk its build.
				if !compiles {
					t.Errorf("%s was said to compile but the compiler rejects it", candidate)
				}
			case Unchecked:
				missed++
			}
		}()
	}
	group.Wait()

	t.Logf("%d mutants: %d rejected, %d said to compile, %d left unchecked", len(mutants), rejected, compiled, missed)
	if rejected == 0 {
		t.Fatal("the fixture holds mutants that do not compile, so a checker that rejects none is not checking")
	}
}

// TestAnIdentityEditIsNeverRejected covers the guarantee that the unmutated package is never
// called invalid, from the property side. An edit that replaces nothing with nothing leaves the
// source as it was, wherever it lands, so no amount of checking may reject it.
func TestAnIdentityEditIsNeverRejected(t *testing.T) {
	if testing.Short() {
		t.Skip("asks the go command for export data")
	}

	root := operatorsModule(t)
	module := Module{Dir: root}
	listed, err := module.list(context.Background(), []string{"operators"})
	if err != nil {
		t.Fatalf("listing must succeed, got error: %v", err)
	}
	exports := exportsOf(listed)
	source, err := os.ReadFile(filepath.Join(root, "operators", "operators.go"))
	if err != nil {
		t.Fatalf("reading the fixture must succeed, got error: %v", err)
	}

	rapid.Check(t, func(t *rapid.T) {
		check := checkerFor(t, listed.targets["operators"], exports)
		candidate := mutant.Mutant{Site: mutant.Site{
			Package: "operators",
			File:    "operators/operators.go",
			Offset:  rapid.IntRange(0, len(source)).Draw(t, "offset"),
		}}

		if answer := check.reject(candidate); answer != (Compiles{}) {
			t.Fatalf("an edit that changes nothing at offset %d must compile, got %#v", candidate.Site.Offset, answer)
		}
	})
}

// checkerFor builds the package check the way Reject does, for tests that drive it directly.
func checkerFor(t interface{ Fatalf(string, ...any) }, target listedPackage, exports map[string]string) *packageCheck {
	fileSet, imports := importerFor(exports)
	check, refusal := newPackageCheck(fileSet, imports, target)
	if refusal != "" {
		t.Fatalf("the fixture must check cleanly as it stands, got: %s", refusal)
	}

	return check
}

// TestAPackageThatDoesNotCheckAsItStandsRejectsNothing covers the self-disabling rule. A package
// that already fails to type-check here — whatever the reason — cannot be told apart from one this
// checker misunderstands, so every mutant in it goes to a trial and the reason is said once.
func TestAPackageThatDoesNotCheckAsItStandsRejectsNothing(t *testing.T) {
	if testing.Short() {
		t.Skip("asks the go command for export data")
	}

	root := moduleWith(t, map[string]string{
		"broken/broken.go": "package broken\n\nfunc F() int {\n\treturn missing + 1\n}\n",
		"usescgo/c.go":     "package usescgo\n\n// int one() { return 1; }\nimport \"C\"\n\nfunc F() int {\n\treturn int(C.one()) + 1\n}\n",
	})
	mutants := []mutant.Mutant{
		{Site: mutant.Site{Package: "broken", File: "broken/broken.go", Offset: strings.Index("package broken\n\nfunc F() int {\n\treturn missing + 1\n}\n", "+"), Length: 1}, Replacement: "@"},
		{Site: mutant.Site{Package: "usescgo", File: "usescgo/c.go", Offset: 10, Length: 1}, Replacement: "@"},
	}

	var notes bytes.Buffer
	answers := Module{Dir: root, Notes: &notes}.Check(context.Background(), mutants)

	for index, answer := range answers {
		if answer != (Unchecked{}) {
			t.Errorf("mutant %d in a package that does not check as it stands must be unchecked, got %#v", index, answer)
		}
	}
	for _, name := range []string{"broken", "usescgo"} {
		if !strings.Contains(notes.String(), name) {
			t.Errorf("the notes must say %s was not checked, got:\n%s", name, notes.String())
		}
	}
}

// TestTheModulesRootPackageIsCheckedToo covers the package named ".", which every other part of a
// sweep uses for the module root and which a lookup keyed by directory can easily miss.
func TestTheModulesRootPackageIsCheckedToo(t *testing.T) {
	if testing.Short() {
		t.Skip("asks the go command for export data")
	}

	source := "package example\n\nfunc F(n int) int {\n\treturn n + 1\n}\n"
	root := moduleWith(t, map[string]string{"root.go": source})
	broken := mutant.Mutant{
		Site:        mutant.Site{Package: ".", File: "root.go", Offset: strings.Index(source, "n + 1"), Length: 1},
		Replacement: `"n"`,
	}

	answers := Module{Dir: root}.Check(context.Background(), []mutant.Mutant{broken})

	if _, rejected := answers[0].(Rejected); !rejected {
		t.Error("adding a string to an int in the root package must be rejected")
	}
}
