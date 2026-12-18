package ledger

import (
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
const formatVersion = "mutest-ledger-1"

// Reacher answers which packages of the module a package's test binary links, itself included.
// It reports false for a package it knows nothing about.
type Reacher interface {
	Reaches(packageDir string) ([]string, bool)
}

// Settings are what besides the source decides a verdict.
type Settings struct {
	// Harness identifies the mutest build. A different harness may enumerate, try or judge a
	// defect differently, so nothing it recorded is reused. HarnessDigest computes it.
	Harness string
	// Toolchain identifies the go command and its configuration. ToolchainOf computes it.
	Toolchain string
	// Budget is how long a package's tests may run before the defect counts as caught by a hang.
	Budget time.Duration
	// Against is the package whose tests every defect runs, empty for each defect's own.
	Against string
}

// Fingerprints computes one fingerprint per package.
//
// A package's covers the harness, the toolchain, the settings, the module's go.mod, go.sum and
// go.work, and every file in every package its test binary links from the module — the test
// package's when Settings.Against names one — and in each one's directories that are not packages
// of their own, testdata included. A package the reacher does not know is left out: its verdicts
// are never reused, because nothing says what they depended on.
//
// Example:
//
//	prints, err := ledger.Fingerprints("/path/to/module", []string{"internal/billing"}, graph, settings)
func Fingerprints(module string, packages []string, reacher Reacher, settings Settings) (map[string]Fingerprint, error) {
	prints := map[string]Fingerprint{}

	shared := sha256.New()
	writeField(shared, formatVersion)
	writeField(shared, settings.Harness)
	writeField(shared, settings.Toolchain)
	writeField(shared, settings.Budget.String())
	writeField(shared, settings.Against)
	for _, name := range []string{"go.mod", "go.sum", "go.work", "go.work.sum"} {
		if err := hashFile(shared, filepath.Join(module, name), name); err != nil {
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
		writeField(digest, packageDir)
		for _, member := range closure {
			sum, seen := directories[member]
			if !seen {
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

// directoryDigest hashes one package directory: every regular file's name and bytes, and every
// subdirectory that is not a package of its own, recursively.
//
// testdata is always walked, whatever it holds, because tests read it. Any other subdirectory
// holding a .go file or a go.mod is another package, which a closure that links it covers
// separately — and walking it would invalidate this package's verdicts on every edit to code its
// tests never run. Directories whose names start with a dot or an underscore are skipped: the go
// command ignores them, and .git changes on every commit. Symbolic links are skipped, as the module
// copies skip them.
func directoryDigest(module, packageDir string) ([]byte, error) {
	digest := sha256.New()
	if err := walkDirectory(digest, filepath.Join(module, filepath.FromSlash(packageDir)), ""); err != nil {
		return nil, err
	}

	return digest.Sum(nil), nil
}

func walkDirectory(digest hash.Hash, directory, relative string) error {
	entries, err := os.ReadDir(directory)
	// Written as absent rather than refused, as a missing file is, so creating it changes the digest.
	if os.IsNotExist(err) {
		writeField(digest, relative+"/ absent")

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
			if strings.HasPrefix(name, ".") || strings.HasPrefix(name, "_") {
				continue
			}
			if name != "testdata" {
				own, err := isPackage(path)
				if err != nil {
					return err
				}
				if own {
					continue
				}
			}
			writeField(digest, inner+"/")
			if err := walkDirectory(digest, path, inner); err != nil {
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

// hashFile writes a file's name and bytes into the digest. A file that does not exist is written
// as absent rather than skipped, so creating one changes the digest.
func hashFile(digest hash.Hash, path, name string) error {
	file, err := os.Open(path) //nolint:gosec // a file inside the module being measured
	if os.IsNotExist(err) {
		writeField(digest, name+" absent")

		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s to fingerprint it: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only; a close error cannot lose data

	writeField(digest, name)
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

// ToolchainOf identifies the go command a module's tests will be run with, and how it is
// configured: version, platform, flags, cgo and experiments.
//
// It asks the go command from inside the module and with the sweep's environment, because a
// toolchain directive or a GOFLAGS there selects a different compiler than the one on PATH.
//
// Example:
//
//	settings.Toolchain, err = ledger.ToolchainOf("/path/to/module", cache.Environment())
func ToolchainOf(module string, environment []string) (string, error) {
	command := exec.Command("go", "env", "GOVERSION", "GOOS", "GOARCH", "GOFLAGS", "CGO_ENABLED", "GOEXPERIMENT", "GOAMD64", "GOARM64")
	command.Dir = module
	command.Env = append(os.Environ(), environment...)

	var out, problems bytes.Buffer
	command.Stdout = &out
	command.Stderr = &problems
	if err := command.Run(); err != nil {
		return "", fmt.Errorf("asking the go command which toolchain it is: %w: %s", err, problems.String())
	}

	return out.String(), nil
}
