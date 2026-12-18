package ledger

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// closures is a Reacher described directly, so a test states what links what.
type closures map[string][]string

func (c closures) Reaches(packageDir string) ([]string, bool) {
	closure, known := c[packageDir]

	return closure, known
}

// moduleFiles is the fixture module: alpha links beta, gamma is unrelated, alpha has a nested
// package, a testdata tree with Go source in it, a plain data directory and a .git directory.
var moduleFiles = map[string]string{
	"go.mod":                       "module example\n\ngo 1.23\n",
	"alpha/alpha.go":               "package alpha\n",
	"alpha/alpha_test.go":          "package alpha\n",
	"alpha/testdata/fixture.go":    "package fixture\n",
	"alpha/static/page.html":       "<p>hello</p>\n",
	"alpha/nested/nested.go":       "package nested\n",
	"alpha/.git/noise":             "changes every commit\n",
	"alpha/_assets/logo.svg":       "<svg/>\n",
	"beta/beta.go":                 "package beta\n",
	"beta/testdata/golden/out.txt": "golden\n",
	"gamma/gamma.go":               "package gamma\n",
}

var fixtureClosures = closures{
	"alpha":        {"alpha", "beta"},
	"beta":         {"beta"},
	"gamma":        {"gamma"},
	"alpha/nested": {"alpha/nested"},
}

func writeModule(t interface {
	Fatalf(string, ...any)
}, root string,
) {
	for name, body := range moduleFiles {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("creating %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}
}

func fingerprintsOf(t interface {
	Fatalf(string, ...any)
}, root string, settings Settings,
) map[string]Fingerprint {
	// broken first, so a package the graph does not know cannot end the loop for the rest.
	prints, err := Fingerprints(root, []string{"broken", "alpha", "beta", "gamma", "alpha/nested"}, fixtureClosures, settings)
	if err != nil {
		t.Fatalf("fingerprinting: %v", err)
	}

	return prints
}

// TestAnEditInvalidatesExactlyThePackagesWhoseTestBinaryHoldsIt covers the fingerprint's closure,
// as a property over which file is edited. It exists because an edit that leaves a dependent
// package's fingerprint alone reuses a verdict about code that is no longer there — a stale kill,
// the one mistake the cache must not make — and an edit that changes an unrelated package's throws
// away verdicts for nothing.
func TestAnEditInvalidatesExactlyThePackagesWhoseTestBinaryHoldsIt(t *testing.T) {
	// For each edited file, which packages' verdicts it can change.
	affects := map[string][]string{
		"alpha/alpha.go":               {"alpha"},
		"alpha/alpha_test.go":          {"alpha"},
		"alpha/testdata/fixture.go":    {"alpha"},
		"alpha/static/page.html":       {"alpha"},
		"alpha/nested/nested.go":       {"alpha/nested"},
		"alpha/.git/noise":             {},
		"alpha/_assets/logo.svg":       {"alpha"},
		"beta/beta.go":                 {"alpha", "beta"},
		"beta/testdata/golden/out.txt": {"alpha", "beta"},
		"gamma/gamma.go":               {"gamma"},
		"go.mod":                       {"alpha", "beta", "gamma", "alpha/nested"},
		"beta/new_test.go":             {"alpha", "beta"},
	}
	edited := make([]string, 0, len(affects))
	for name := range affects {
		edited = append(edited, name)
	}

	rapid.Check(t, func(t *rapid.T) {
		root, err := os.MkdirTemp("", "mutest-fingerprint-*")
		if err != nil {
			t.Fatalf("creating a module root: %v", err)
		}
		defer os.RemoveAll(root) //nolint:errcheck // a temporary directory
		writeModule(t, root)

		before := fingerprintsOf(t, root, Settings{Harness: "h", Toolchain: "go"})
		if _, known := before["broken"]; known {
			t.Fatalf("a package the graph does not know was fingerprinted, so its verdicts would be reused on nothing")
		}

		name := rapid.SampledFrom(edited).Draw(t, "edited")
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("creating %s: %v", name, err)
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatalf("opening %s: %v", name, err)
		}
		if _, err := file.WriteString(rapid.StringMatching(`[a-z ]{1,8}`).Draw(t, "addition")); err != nil {
			t.Fatalf("editing %s: %v", name, err)
		}
		if err := file.Close(); err != nil {
			t.Fatalf("closing %s: %v", name, err)
		}

		after := fingerprintsOf(t, root, Settings{Harness: "h", Toolchain: "go"})

		changed := map[string]bool{}
		for _, pkg := range affects[name] {
			changed[pkg] = true
		}
		for pkg := range fixtureClosures {
			if (before[pkg] != after[pkg]) != changed[pkg] {
				t.Fatalf("editing %s: %s changed=%v, want %v", name, pkg, before[pkg] != after[pkg], changed[pkg])
			}
		}
	})
}

// TestEverySettingThatDecidesAVerdictIsInTheFingerprint covers the inputs that are not files. It
// exists because a new mutest build, another Go version, a longer budget or another -against can
// each turn a kill into a survivor with no file changing at all.
func TestEverySettingThatDecidesAVerdictIsInTheFingerprint(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)

	base := Settings{Harness: "h", Toolchain: "go1.27", Budget: time.Minute}
	reference := fingerprintsOf(t, root, base)

	for name, changed := range map[string]Settings{
		"harness":   {Harness: "h2", Toolchain: "go1.27", Budget: time.Minute},
		"toolchain": {Harness: "h", Toolchain: "go1.28", Budget: time.Minute},
		"budget":    {Harness: "h", Toolchain: "go1.27", Budget: 2 * time.Minute},
		"against":   {Harness: "h", Toolchain: "go1.27", Budget: time.Minute, Against: "alpha"},
	} {
		if fingerprintsOf(t, root, changed)["beta"] == reference["beta"] {
			t.Errorf("changing the %s left beta's fingerprint alone", name)
		}
	}

	if again := fingerprintsOf(t, root, base); again["alpha"] != reference["alpha"] {
		t.Error("the same inputs gave two fingerprints, so nothing would ever be reused")
	}
}

// TestAgainstFingerprintsTheTestPackagesBinary covers -against. It exists because the verdict then
// comes from another package's tests, and an edit to those tests must invalidate it.
func TestAgainstFingerprintsTheTestPackagesBinary(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)

	settings := Settings{Harness: "h", Toolchain: "go", Against: "alpha"}
	before := fingerprintsOf(t, root, settings)
	if err := os.WriteFile(filepath.Join(root, "alpha", "alpha_test.go"), []byte("package alpha\n\n// changed\n"), 0o600); err != nil {
		t.Fatalf("editing: %v", err)
	}
	after := fingerprintsOf(t, root, settings)

	if before["gamma"] == after["gamma"] {
		t.Error("gamma's defects run against alpha's tests, and editing them left gamma's fingerprint alone")
	}
}

// TestTheHarnessIsIdentifiedByItsBytes covers HarnessDigest. It exists because it is what retires
// every verdict when mutest itself changes, and an empty or failing digest would retire none.
func TestTheHarnessIsIdentifiedByItsBytes(t *testing.T) {
	first, err := HarnessDigest()
	if err != nil {
		t.Fatalf("digesting the harness: %v", err)
	}
	second, err := HarnessDigest()
	if err != nil {
		t.Fatalf("digesting the harness: %v", err)
	}
	if len(first) != 64 || first != second {
		t.Errorf("want one stable sha256 hex digest, got %q and %q", first, second)
	}
}

// TestWhatTheBuildReadsFromOutsideTheModuleIsFound covers OutsideSources. It exists because a local
// replacement or a workspace module is compiled into the test binary like any package of the
// module, and an edit there that went unseen would reuse a kill about code that changed.
func TestWhatTheBuildReadsFromOutsideTheModuleIsFound(t *testing.T) {
	root := t.TempDir()
	module := filepath.Join(root, "main")
	for name, body := range map[string]string{
		"main/go.mod":             "module example\n\ngo 1.23\n\nreplace example.com/near => ../near // a comment\n\nreplace (\n\texample.com/far v1.0.0 => /abs/far\n\texample.com/remote => example.com/fork v1.2.0\n)\n",
		"main/vendor/modules.txt": "# vendored\n",
		"go.work":                 "go 1.23\n\nuse (\n\t./main\n\t./sibling\n)\n\nuse ./other\n",
	} {
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatalf("creating %s: %v", name, err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatalf("writing %s: %v", name, err)
		}
	}

	found, err := OutsideSources(module, []string{"GOWORK=" + filepath.Join(root, "go.work"), "GOFLAGS=-mod=mod"})
	if err != nil {
		t.Fatalf("finding outside sources: %v", err)
	}

	want := []string{
		"/abs/far",
		filepath.Join(root, "go.work"),
		filepath.Join(root, "go.work.sum"),
		filepath.Join(root, "near"),
		filepath.Join(root, "other"),
		filepath.Join(root, "sibling"),
		filepath.Join(module, "vendor"),
	}
	slices.Sort(want)
	if !slices.Equal(found, want) {
		t.Errorf("want\n%v\ngot\n%v", want, found)
	}
}

// TestAnEditOutsideTheModuleThatTheBuildReadsChangesEveryFingerprint covers hashing Settings.Outside.
// It exists because finding a replacement directory is worth nothing if an edit inside it, however
// deep, leaves the fingerprints alone.
func TestAnEditOutsideTheModuleThatTheBuildReadsChangesEveryFingerprint(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)
	outside := filepath.Join(t.TempDir(), "near")
	deep := filepath.Join(outside, "pkg", "inner")
	if err := os.MkdirAll(deep, 0o750); err != nil {
		t.Fatalf("creating the replacement: %v", err)
	}
	if err := os.WriteFile(filepath.Join(deep, "inner.go"), []byte("package inner\n"), 0o600); err != nil {
		t.Fatalf("writing the replacement: %v", err)
	}

	settings := Settings{Harness: "h", Toolchain: "go", Outside: []string{outside}}
	before := fingerprintsOf(t, root, settings)
	if err := os.WriteFile(filepath.Join(deep, "inner.go"), []byte("package inner\n\nconst X = 1\n"), 0o600); err != nil {
		t.Fatalf("editing the replacement: %v", err)
	}
	after := fingerprintsOf(t, root, settings)

	for pkg := range fixtureClosures {
		if before[pkg] == after[pkg] {
			t.Errorf("an edit inside a replacement directory left %s's fingerprint alone", pkg)
		}
	}
}

// TestAModeChangeChangesTheFingerprint covers file modes. It exists because a script in testdata
// that is no longer executable changes what its test does without a byte of it changing.
func TestAModeChangeChangesTheFingerprint(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)

	before := fingerprintsOf(t, root, Settings{})
	if err := os.Chmod(filepath.Join(root, "beta", "testdata", "golden", "out.txt"), 0o700); err != nil {
		t.Fatalf("changing the mode: %v", err)
	}
	after := fingerprintsOf(t, root, Settings{})

	if before["beta"] == after["beta"] {
		t.Error("making a testdata file executable left beta's fingerprint alone")
	}
}

// TestAWorkspaceMemberHoldingTheModuleDoesNotHashTheModuleWhole covers the exclusion. It exists
// because a go.work one directory up that uses its own directory names an ancestor of the module,
// and hashing that whole would put every file of the module into every package's fingerprint: any
// edit anywhere would re-try everything, which is the incremental sweep undone.
func TestAWorkspaceMemberHoldingTheModuleDoesNotHashTheModuleWhole(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "module")
	writeModule(t, root)
	settings := Settings{Harness: "h", Toolchain: "go", Outside: []string{parent}}

	before := fingerprintsOf(t, root, settings)
	if err := os.WriteFile(filepath.Join(root, "alpha", "alpha.go"), []byte("package alpha\n\n// edited\n"), 0o600); err != nil {
		t.Fatalf("editing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(parent, "sibling.txt"), []byte("beside the module\n"), 0o600); err != nil {
		t.Fatalf("writing beside the module: %v", err)
	}
	after := fingerprintsOf(t, root, settings)

	if before["gamma"] == after["gamma"] {
		t.Error("a file beside the module in the workspace member changed, and gamma's fingerprint did not")
	}

	// Only the edit inside the module: gamma does not link alpha, so its fingerprint must hold.
	before = after
	if err := os.WriteFile(filepath.Join(root, "alpha", "alpha.go"), []byte("package alpha\n\n// edited again\n"), 0o600); err != nil {
		t.Fatalf("editing: %v", err)
	}
	after = fingerprintsOf(t, root, settings)
	if before["gamma"] != after["gamma"] {
		t.Error("an edit to alpha changed gamma's fingerprint through the workspace member that holds the module")
	}
}

// TestAgainstAPackageThatLinksTheSameIsStillAnotherFingerprint covers the -against setting when the
// closures coincide. It exists because alpha links beta, so beta's closure plus alpha is exactly
// alpha's own: without the setting in the fingerprint, a verdict from beta's tests would be reused
// as one from alpha's.
func TestAgainstAPackageThatLinksTheSameIsStillAnotherFingerprint(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)

	own := fingerprintsOf(t, root, Settings{Harness: "h", Toolchain: "go"})
	against := fingerprintsOf(t, root, Settings{Harness: "h", Toolchain: "go", Against: "beta"})

	if own["alpha"] == against["alpha"] {
		t.Error("alpha's defects tried by beta's tests share a fingerprint with alpha's own tests")
	}
}

// TestAgainstAnUnlinkedPackageStillCoversTheMutatedOne covers the mutated package outside the test
// package's closure. It exists because -against gamma runs gamma's tests with alpha mutated, and
// alpha is no part of gamma's closure: leave it out, and an edit to alpha would reuse the verdict.
func TestAgainstAnUnlinkedPackageStillCoversTheMutatedOne(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)
	settings := Settings{Harness: "h", Toolchain: "go", Against: "gamma"}

	before := fingerprintsOf(t, root, settings)
	if err := os.WriteFile(filepath.Join(root, "alpha", "alpha.go"), []byte("package alpha\n\n// edited\n"), 0o600); err != nil {
		t.Fatalf("editing: %v", err)
	}
	after := fingerprintsOf(t, root, settings)

	if before["alpha"] == after["alpha"] {
		t.Error("an edit to the mutated package left its fingerprint alone because the test package does not link it")
	}
}

// TestRenamingALinkedPackageChangesTheFingerprint covers the names of the closure's members. It
// exists because two directories can hold the same bytes, and a package that links a different one
// with identical content links different code paths in the import graph — its verdict was not
// decided by this one.
func TestRenamingALinkedPackageChangesTheFingerprint(t *testing.T) {
	root := t.TempDir()
	writeModule(t, root)
	if err := os.MkdirAll(filepath.Join(root, "beta2"), 0o750); err != nil {
		t.Fatalf("creating: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "beta2", "beta.go"), []byte("package beta\n"), 0o600); err != nil {
		t.Fatalf("writing: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "beta2", "testdata", "golden"), 0o750); err != nil {
		t.Fatalf("creating: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "beta2", "testdata", "golden", "out.txt"), []byte("golden\n"), 0o600); err != nil {
		t.Fatalf("writing: %v", err)
	}

	first, err := Fingerprints(root, []string{"alpha"}, closures{"alpha": {"alpha", "beta"}}, Settings{})
	if err != nil {
		t.Fatalf("fingerprinting: %v", err)
	}
	second, err := Fingerprints(root, []string{"alpha"}, closures{"alpha": {"alpha", "beta2"}}, Settings{})
	if err != nil {
		t.Fatalf("fingerprinting: %v", err)
	}
	if first["alpha"] == second["alpha"] {
		t.Error("linking beta2 instead of an identical beta left alpha's fingerprint alone")
	}
}
