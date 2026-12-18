package ledger

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Fingerprint is a digest of everything that decided a package's verdicts. Two sweeps that compute
// the same one for a package would try its defects against byte-identical inputs.
type Fingerprint string

// formatVersion changes whenever what a fingerprint covers changes, so a ledger written by a
// build that covered less is never read as if it covered as much.
const formatVersion = "mutest-ledger-2" //mutest:accept string-literal what it is compared with is a ledger written by another build, which no test of this one has

// Reacher answers which packages of the module a package's test binary links, itself included.
// It reports false for a package it knows nothing about.
type Reacher interface {
	Reaches(packageDir string) ([]string, bool)
}

// Settings are what besides the module's own packages decides a verdict.
type Settings struct {
	// Harness identifies the mutest build. A different harness may enumerate, try or judge a
	// defect differently, so nothing it recorded is reused. HarnessDigest computes it.
	Harness string
	// Toolchain identifies the go command and its configuration. ToolchainOf computes it.
	Toolchain string
	// Against is the package whose tests every defect runs, empty for each defect's own.
	Against string
	// Outside are the files and directories outside the module's packages that its build reads:
	// the workspace file, workspace modules, local replacements and the vendor directory, as
	// absolute paths. OutsideSources finds them. Each is hashed whole.
	Outside []string
	// Budget is how long a package's tests may run before the defect counts as caught by a hang.
	Budget time.Duration
}

// Fingerprints computes one fingerprint per package.
//
// A package's covers the harness, the toolchain, the settings, the module's go.mod, go.sum and
// go.work, everything in Settings.Outside, and every file in every package its test binary links
// from the module — the test package's when Settings.Against names one — and in each one's
// directories that are not packages of their own, testdata included. A package the reacher does
// not know is left out: its verdicts are never reused, because nothing says what they depended on.
//
// Example:
//
//	prints, err := ledger.Fingerprints("/path/to/module", []string{"internal/billing"}, graph, settings)
func Fingerprints(module string, packages []string, reacher Reacher, settings Settings) (map[string]Fingerprint, error) {
	prints := map[string]Fingerprint{}

	shared := sha256.New()
	writeField(shared, formatVersion) //mutest:accept remove-statement only a ledger from another build, with another version, could tell
	writeField(shared, settings.Harness)
	writeField(shared, settings.Toolchain)
	writeField(shared, settings.Budget.String())
	writeField(shared, settings.Against)
	for _, name := range []string{"go.mod", "go.sum", "go.work", "go.work.sum"} {
		if err := hashFile(shared, filepath.Join(module, name), name); err != nil {
			return prints, err
		}
	}
	for _, outside := range settings.Outside {
		if err := hashPath(shared, outside, filepath.Clean(module)); err != nil {
			return prints, err
		}
	}
	base := shared.Sum(nil)

	// A directory's digest is computed once however many closures it is in.
	directories := map[string][]byte{}

	for _, packageDir := range packages {
		tested := packageDir
		if settings.Against != "" {
			tested = settings.Against
		}

		closure, known := reacher.Reaches(tested)
		if !known {
			continue
		}
		if !slices.Contains(closure, packageDir) {
			closure = append(slices.Clone(closure), packageDir)
			slices.Sort(closure)
		}

		digest := sha256.New()
		digest.Write(base)
		writeField(digest, packageDir) //mutest:accept remove-statement verdicts are keyed by file as well, so two packages sharing a closure cannot share one; this keeps the fingerprints apart regardless
		for _, member := range closure {
			sum, seen := directories[member]
			if !seen { //mutest:accept guard-always a memo: computing a directory's digest again gives the same digest
				var err error
				sum, err = directoryDigest(module, member)
				if err != nil {
					return prints, err
				}
				directories[member] = sum
			}
			writeField(digest, member)
			digest.Write(sum)
		}

		prints[packageDir] = Fingerprint(hex.EncodeToString(digest.Sum(nil)))
	}

	return prints, nil
}

// directoryDigest hashes one package directory: every regular file's name, mode and bytes, and
// every subdirectory that is not a package of its own, recursively.
//
// testdata is always walked, whatever it holds, because tests read it. Any other subdirectory
// holding a .go file or a go.mod is another package, which a closure that links it covers
// separately — and walking it would invalidate this package's verdicts on every edit to code its
// tests never run. Directories starting with a dot or an underscore are walked, because embed can
// reach them; only a version control system's own directory is skipped, since it changes on every
// commit and no build reads it. Symbolic links are skipped, as the module copies skip them.
func directoryDigest(module, packageDir string) ([]byte, error) {
	digest := sha256.New()
	if err := walkDirectory(digest, filepath.Join(module, filepath.FromSlash(packageDir)), "", false, ""); err != nil {
		return nil, err
	}

	return digest.Sum(nil), nil
}

// versionControl are the directories no build reads and every commit rewrites.
var versionControl = []string{".git", ".hg", ".svn", ".jj", ".bzr"}

// walkDirectory hashes a directory recursively. With everything false, subdirectories that are
// packages of their own are left to their own digests; with it true, the whole tree is hashed but
// for the directory exclude.
func walkDirectory(digest hash.Hash, directory, relative string, everything bool, exclude string) error {
	entries, err := os.ReadDir(directory)
	// A missing directory hashes as nothing; creating it with anything in it adds what it holds.
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s to fingerprint it: %w", directory, err)
	}

	// ReadDir sorts by name, so the digest does not depend on the order the filesystem lists them.
	for _, entry := range entries {
		name := entry.Name()
		path := filepath.Join(directory, name)
		inner := relative + "/" + name

		switch {
		case entry.Type().IsRegular():
			if err := hashFile(digest, path, inner); err != nil {
				return err
			}
		case entry.IsDir():
			if slices.Contains(versionControl, name) || path == exclude {
				continue
			}
			if !everything && name != "testdata" {
				own, err := isPackage(path)
				if err != nil {
					return err
				}
				if own {
					continue
				}
			}
			// No entry for the directory itself: every file in it is named by its whole path, and an
			// empty directory changes nothing a build reads.
			if err := walkDirectory(digest, path, inner, everything, exclude); err != nil {
				return err
			}
		}
	}

	return nil
}

// isPackage reports whether a directory holds Go source or a module of its own.
func isPackage(directory string) (bool, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return false, fmt.Errorf("reading %s to fingerprint it: %w", directory, err)
	}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if name := entry.Name(); name == "go.mod" || strings.HasSuffix(name, ".go") {
			return true, nil
		}
	}

	return false, nil
}

// hashPath hashes a file, or a whole directory tree, under its own path, leaving out exclude.
func hashPath(digest hash.Hash, path, exclude string) error {
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s to fingerprint it: %w", path, err)
	}
	if !info.IsDir() {
		return hashFile(digest, path, path)
	}

	return walkDirectory(digest, path, path, true, exclude)
}

// hashFile writes a file's name, mode and bytes into the digest. The mode is there because a
// script in testdata that stops being executable changes what its test does. A file that does not
// exist hashes as nothing, so creating one — even empty — adds its name and changes the digest.
func hashFile(digest hash.Hash, path, name string) error {
	file, err := os.Open(path) //nolint:gosec // a file the module's build reads
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s to fingerprint it: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only; a close error cannot lose data

	info, err := file.Stat()
	if err != nil {
		return fmt.Errorf("reading %s to fingerprint it: %w", path, err)
	}

	writeField(digest, name)
	writeField(digest, info.Mode().Perm().String())
	content := sha256.New()
	if _, err := io.Copy(content, file); err != nil {
		return fmt.Errorf("reading %s to fingerprint it: %w", path, err)
	}
	digest.Write(content.Sum(nil))

	return nil
}

// writeField writes a length-prefixed string, so no two different sequences of fields hash alike.
func writeField(digest hash.Hash, field string) {
	fmt.Fprintf(digest, "%d:%s", len(field), field)
}

// HarnessDigest identifies the running mutest build by the bytes of its executable.
//
// A version string would not do: `go run .` and a binary built from a dirty tree carry none that
// changes when the harness does, and those are exactly the builds somebody changing the harness
// runs.
//
// Example:
//
//	settings.Harness, err = ledger.HarnessDigest()
func HarnessDigest() (string, error) {
	executable, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("finding the running executable: %w", err)
	}

	digest := sha256.New()
	if err := hashFile(digest, executable, "harness"); err != nil {
		return "", err
	}

	return hex.EncodeToString(digest.Sum(nil)), nil
}

// toolchainSettings are the go command's settings that change what a test binary is: which
// compiler, for which machine, with which flags, experiments, workspace and C toolchain.
var toolchainSettings = []string{
	"GOVERSION", "GOTOOLCHAIN", "GOOS", "GOARCH", "GOFLAGS", "GOEXPERIMENT", "GOWORK",
	"GOAMD64", "GOARM", "GOARM64", "GO386", "GOMIPS", "GOMIPS64", "GOPPC64", "GORISCV64", "GOWASM",
	"CGO_ENABLED", "CC", "CXX", "CGO_CFLAGS", "CGO_CPPFLAGS", "CGO_CXXFLAGS", "CGO_FFLAGS", "CGO_LDFLAGS", "PKG_CONFIG",
}

// ToolchainOf identifies the go command a module's tests will be run with, and how it is
// configured: version, platform, flags, experiments, workspace and the C toolchain cgo uses.
//
// It asks the go command from inside the module and with the sweep's environment, because a
// toolchain directive or a GOFLAGS there selects a different compiler than the one on PATH.
//
// Example:
//
//	settings.Toolchain, err = ledger.ToolchainOf("/path/to/module", cache.Environment())
func ToolchainOf(module string, environment []string) (string, error) {
	return goEnv(module, environment, toolchainSettings...)
}

func goEnv(module string, environment []string, names ...string) (string, error) {
	command := exec.Command("go", append([]string{"env"}, names...)...) //nolint:gosec // fixed names
	command.Dir = module
	command.Env = append(os.Environ(), environment...)

	var out, problems bytes.Buffer
	command.Stdout = &out
	command.Stderr = &problems
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("asking the go command how it is configured: %w: %s", err, problems.String())
	}

	return out.String(), nil
}

// OutsideSources finds what the module's build reads from outside its own packages: the vendor
// directory, the workspace file the go command uses, the modules that workspace uses, and every
// local directory a replace directive in go.mod or go.work points at.
//
// A change in any of them can turn a kill into a survivor without a file of the module changing,
// so each is hashed whole into every fingerprint — leaving out the module itself where a workspace
// member contains it, since its packages are fingerprinted one by one. Replace directives anywhere
// else, in a replacement's own go.mod for one, are ignored by the go command, so they are here too.
//
// Example:
//
//	settings.Outside, err = ledger.OutsideSources("/path/to/module", cache.Environment())
func OutsideSources(module string, environment []string) ([]string, error) {
	sources := []string{}

	vendor := filepath.Join(module, "vendor")
	if info, err := os.Stat(vendor); err == nil && info.IsDir() {
		sources = append(sources, vendor)
	}

	locals, err := localPaths(filepath.Join(module, "go.mod"))
	if err != nil {
		return sources, err
	}
	sources = append(sources, locals...)

	workspace, err := goEnv(module, environment, "GOWORK")
	if err != nil {
		return sources, err
	}
	if workspace = strings.TrimSpace(workspace); workspace != "" && workspace != "off" {
		sources = append(sources, workspace, workspace+".sum")
		members, err := localPaths(workspace)
		if err != nil {
			return sources, err
		}
		sources = append(sources, members...)
	}

	// The module itself is covered package by package; hashing it whole would invalidate every
	// verdict on every edit.
	kept := sources[:0]
	for _, source := range sources {
		if filepath.Clean(source) != filepath.Clean(module) {
			kept = append(kept, filepath.Clean(source))
		}
	}
	slices.Sort(kept)

	return slices.Compact(kept), nil
}

// localPaths reads the local directories a go.mod or go.work names: the target of every replace
// directive that is a filesystem path, and every use directive, resolved against the file's own
// directory. A file that does not exist names none.
func localPaths(file string) ([]string, error) {
	content, err := os.ReadFile(file) //nolint:gosec // the module's own go.mod or go.work
	if os.IsNotExist(err) {
		return []string{}, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading %s for the local directories it names: %w", file, err)
	}

	base := filepath.Dir(file)
	paths := []string{}
	inUse := false

	lines := bufio.NewScanner(bytes.NewReader(content))
	for lines.Scan() {
		line, _, _ := strings.Cut(lines.Text(), "//")
		line = strings.TrimSpace(line)

		var candidate string
		switch {
		case strings.Contains(line, "=>"):
			_, target, _ := strings.Cut(line, "=>")
			if fields := strings.Fields(target); len(fields) > 0 {
				candidate = fields[0]
			}
		case line == "use (":
			inUse = true
		case inUse && line == ")":
			inUse = false
		case inUse && line != "":
			candidate = line
		case strings.HasPrefix(line, "use "):
			candidate = strings.TrimSpace(strings.TrimPrefix(line, "use "))
		}

		candidate = strings.Trim(candidate, "\"`")
		if !isLocalPath(candidate) {
			continue
		}
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(base, filepath.FromSlash(candidate))
		}
		paths = append(paths, candidate)
	}
	if err := lines.Err(); err != nil {
		return nil, fmt.Errorf("reading %s for the local directories it names: %w", file, err)
	}

	return paths, nil
}

// isLocalPath reports whether a replace target or use entry is a filesystem path rather than a
// module path, by the go command's own rule: it starts with ./ or ../, or is absolute.
func isLocalPath(candidate string) bool {
	return candidate == "." || candidate == ".." ||
		strings.HasPrefix(candidate, "./") || strings.HasPrefix(candidate, "../") || filepath.IsAbs(candidate)
}
