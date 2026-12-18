package trial

import (
	"bytes"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// streamPackageDirs are the packages a generated stream talks about, the module root among them,
// since the root's import path is the one packageDir has to special-case.
var streamPackageDirs = []string{".", "alpha", "beta/gamma"}

// streamEnding is how the go command finished with one package.
type streamEnding string

const (
	endPass        streamEnding = "pass"
	endFail        streamEnding = "fail"
	endNoTestFiles streamEnding = "no test files"
	// endBuildField is a build failure reported the Go 1.24 way, through FailedBuild.
	endBuildField streamEnding = "build failed, structured"
	// endBuildLine is a build failure reported only by the go command's summary line, the way Go
	// 1.23 and GODEBUG=gotestjsonbuildtext=1 report one.
	endBuildLine streamEnding = "build failed, summary line"
	endSetupLine streamEnding = "setup failed, summary line"
	endTimeout   streamEnding = "timed out"
	// endCut is a stream that stopped before the go command said anything terminal.
	endCut streamEnding = "cut short"
)

var streamEndings = []streamEnding{endPass, endFail, endNoTestFiles, endBuildField, endBuildLine, endSetupLine, endTimeout, endCut}

// generatedTest is one top-level test and what happened to it and its subtests.
type generatedTest struct {
	name     string
	action   string // pass, fail or skip
	subtests map[string]string
}

// generatedPackage is one package's part of a stream, with the report a reader that follows the
// rules would produce from it.
type generatedPackage struct {
	dir     string
	events  []string
	want    Report
	reports bool
}

func importPathOf(dir string) string {
	if dir == "." {
		return testModule
	}

	return testModule + "/" + dir
}

// eventLine renders one test2json event.
func eventLine(action, importPath, test, output string, extra string) string {
	line := `{"Action":` + strconv.Quote(action) + `,"Package":` + strconv.Quote(importPath)
	if test != "" {
		line += `,"Test":` + strconv.Quote(test)
	}
	if output != "" {
		line += `,"Output":` + strconv.Quote(output)
	}

	return line + extra + "}"
}

// decoyOutputs are lines a test may print that look like verdicts and are not: only the go
// command's own package-level summary decides a build failure, and only a panic decides a hang.
var decoyOutputs = []string{
	"cannot convert x to y\n",
	"syntax error: unexpected token\n",
	"FAIL\texample/alpha [build failed]\n",
	"FAIL\texample [setup failed]\n",
	"ok  \texample/beta/gamma\t0.1s\n",
}

// drawPackage draws one package's tests and ending, and works out the report independently of
// classify: every field is stated as what the events say rather than how classify reads them.
func drawPackage(t *rapid.T, dir string) generatedPackage {
	path := importPathOf(dir)
	ending := rapid.SampledFrom(streamEndings).Draw(t, dir+" ending")

	generated := generatedPackage{dir: dir}
	add := func(line string) { generated.events = append(generated.events, line) }

	add(eventLine("start", path, "", "", ""))

	failed := map[string]bool{}
	started := map[string]bool{}
	skipped := map[string]bool{}

	// A build failure runs no test, so its events carry none.
	runsTests := ending != endBuildField && ending != endBuildLine && ending != endSetupLine && ending != endNoTestFiles
	if runsTests {
		names := rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"TestA", "TestB", "TestC", "TestD"}), 0, 4, rapid.ID[string]).Draw(t, dir+" tests")
		for _, name := range names {
			test := generatedTest{
				name:     name,
				action:   rapid.SampledFrom([]string{"pass", "fail", "skip"}).Draw(t, dir+" "+name),
				subtests: map[string]string{},
			}
			for _, sub := range rapid.SliceOfNDistinct(rapid.SampledFrom([]string{"one", "two"}), 0, 2, rapid.ID[string]).Draw(t, dir+" "+name+" subtests") {
				test.subtests[name+"/"+sub] = rapid.SampledFrom([]string{"pass", "fail", "skip"}).Draw(t, dir+" "+name+"/"+sub)
			}

			add(eventLine("run", path, name, "", ""))
			started[name] = true
			if rapid.Bool().Draw(t, dir+" "+name+" decoy") {
				add(eventLine("output", path, name, rapid.SampledFrom(decoyOutputs).Draw(t, dir+" "+name+" decoy text"), ""))
			}
			for _, sub := range sortedKeys(test.subtests) {
				add(eventLine("run", path, sub, "", ""))
				add(eventLine(test.subtests[sub], path, sub, "", ""))
				if test.subtests[sub] == "fail" {
					failed[sub] = true
				}
			}
			add(eventLine(test.action, path, name, "", ""))
			switch test.action {
			case "fail":
				failed[name] = true
			case "skip":
				skipped[name] = true
			}
		}
	}

	elapsed := float64(rapid.IntRange(0, 40).Draw(t, dir+" quarter seconds")) / 4
	elapsedField := `,"Elapsed":` + strconv.FormatFloat(elapsed, 'f', -1, 64)
	asDuration := time.Duration(elapsed * float64(time.Second))

	want := Report{}
	generated.reports = true

	switch ending {
	case endPass:
		add(eventLine("pass", path, "", "", elapsedField))
		want.Passed, want.Elapsed = true, asDuration
	case endFail:
		add(eventLine("fail", path, "", "", elapsedField))
		want.Elapsed = asDuration
	case endNoTestFiles:
		add(eventLine("output", path, "", "?   \t"+path+"\t[no test files]\n", ""))
		add(eventLine("skip", path, "", "", ""))
		want.NoTestFiles = true
	case endBuildField:
		// The go command's own shape: the error text against an ImportPath, then a package-level
		// fail naming the build that failed. Which build is drawn, so a dependency's failure is
		// attributed to the dependency.
		culprit := rapid.SampledFrom(streamPackageDirs).Draw(t, dir+" culprit")
		failedBuild := importPathOf(culprit) + " [" + path + ".test]"
		add(`{"ImportPath":` + strconv.Quote(failedBuild) + `,"Action":"build-output","Output":"x.go:1:1: undefined: y\n"}`)
		add(`{"ImportPath":` + strconv.Quote(failedBuild) + `,"Action":"build-fail"}`)
		add(eventLine("output", path, "", "FAIL\t"+path+" [build failed]\n", ""))
		add(eventLine("fail", path, "", "", elapsedField+`,"FailedBuild":`+strconv.Quote(failedBuild)))
		want.CompileFailed, want.FailedBuild, want.Elapsed = true, culprit, asDuration
	case endBuildLine, endSetupLine:
		summary := "[build failed]"
		if ending == endSetupLine {
			summary = "[setup failed]"
		}
		add(eventLine("output", path, "", "FAIL\t"+path+" "+summary+"\n", ""))
		want.CompileFailed = true
		// The fail that follows the summary line may or may not arrive; the summary alone is
		// terminal, so a stream cut after it still says what happened.
		if rapid.Bool().Draw(t, dir+" fail follows summary") {
			add(eventLine("fail", path, "", "", elapsedField))
			want.Elapsed = asDuration
		}
	case endTimeout:
		add(eventLine("output", path, "", "panic: test timed out after 30s\n", ""))
		add(eventLine("fail", path, "", "", elapsedField))
		want.TimedOut, want.Elapsed = true, asDuration
	case endCut:
		generated.reports = false
	}

	want.Failed = sortedKeys(failed)
	want.Tests = sortedKeys(started)
	want.Skipped = sortedKeys(skipped)
	generated.want = want

	return generated
}

func sortedKeys[V any](set map[string]V) []string {
	names := make([]string, 0, len(set))
	for name := range set {
		names = append(names, name)
	}
	slices.Sort(names)

	return names
}

// interleave merges the packages' events the way a multi-package invocation does: each package's
// own order kept, the packages' lines shuffled among each other, and the go command's own words
// outside the JSON scattered in between.
func interleave(t *rapid.T, packages []generatedPackage) ([]string, []string) {
	positions := make([]int, len(packages))
	var lines, diagnostics []string

	for {
		var open []int
		for index, generated := range packages {
			if positions[index] < len(generated.events) {
				open = append(open, index)
			}
		}
		if len(open) == 0 {
			return lines, diagnostics
		}

		if rapid.IntRange(0, 9).Draw(t, "non-json here") == 0 {
			// Lines starting with a brace that are not JSON are dropped; anything else is the go
			// command talking about the invocation and is kept.
			if rapid.Bool().Draw(t, "broken json") {
				lines = append(lines, `{"Action":"pass","Package":`)
			} else {
				said := "go: downloading example.com/x v1.0." + strconv.Itoa(len(diagnostics))
				lines = append(lines, said)
				diagnostics = append(diagnostics, said)
			}
		}

		next := rapid.SampledFrom(open).Draw(t, "next package")
		lines = append(lines, packages[next].events[positions[next]])
		positions[next]++
	}
}

// drawStream draws a subset of the packages and one interleaved stream of them.
func drawStream(t *rapid.T) ([]generatedPackage, []string, []string) {
	dirs := rapid.SliceOfNDistinct(rapid.SampledFrom(streamPackageDirs), 1, len(streamPackageDirs), rapid.ID[string]).Draw(t, "packages")
	packages := make([]generatedPackage, 0, len(dirs))
	for _, dir := range dirs {
		packages = append(packages, drawPackage(t, dir))
	}
	lines, diagnostics := interleave(t, packages)

	return packages, lines, diagnostics
}

// TestClassifyAgreesWithAModelOfTheStream covers the one parser every verdict passes through. It
// generates the streams a multi-package invocation produces — tests and subtests that pass, fail
// and skip, both ways a build failure is reported, hangs, streams cut short, decoy lines a test
// prints, and the go command's own words outside the JSON — and compares classify with a report
// written down from the events. A disagreement here is a verdict credited to the wrong package or
// a build failure scored as a catch, both of which hide a survivor.
func TestClassifyAgreesWithAModelOfTheStream(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		packages, lines, diagnostics := drawStream(t)

		reports, diagnostic := classify(stream(lines...), testModule)

		reporting := 0
		for _, generated := range packages {
			got, reported := reports[generated.dir]
			if reported != generated.reports {
				t.Fatalf("%s reported = %v, want %v\nstream:\n%s", generated.dir, reported, generated.reports, strings.Join(lines, "\n"))
			}
			if !reported {
				continue
			}
			reporting++
			if fmt.Sprintf("%+v", got) != fmt.Sprintf("%+v", generated.want) {
				t.Fatalf("%s:\n got %+v\nwant %+v\nstream:\n%s", generated.dir, got, generated.want, strings.Join(lines, "\n"))
			}
		}
		if len(reports) != reporting {
			t.Fatalf("classify reported packages the stream never finished: %v", keysOf(reports))
		}

		if diagnostic != strings.Join(diagnostics, "\n") {
			t.Fatalf("diagnostic = %q, want %q", diagnostic, strings.Join(diagnostics, "\n"))
		}
	})
}

// TestOnePackagesReportDoesNotDependOnItsNeighbours covers batching's safety from the parser's
// side: a package's report read from a shared stream must equal the report read from its own lines
// alone. If it did not, a defect in one batch member could change another member's verdict.
func TestOnePackagesReportDoesNotDependOnItsNeighbours(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		packages, lines, _ := drawStream(t)

		shared, _ := classify(stream(lines...), testModule)

		for _, generated := range packages {
			alone, _ := classify(stream(generated.events...), testModule)
			if fmt.Sprintf("%+v", shared[generated.dir]) != fmt.Sprintf("%+v", alone[generated.dir]) {
				t.Fatalf("%s reads differently beside its neighbours:\nshared %+v\n alone %+v", generated.dir, shared[generated.dir], alone[generated.dir])
			}
		}
	})
}

// FuzzClassify covers what no generator thinks of: whatever the go command or a test binary
// prints, classify must not panic, must keep its name lists sorted and non-nil, and must keep the
// go command's own words bounded however much of them there is.
func FuzzClassify(f *testing.F) {
	f.Add([]byte(`{"Action":"pass","Package":"example/alpha","Elapsed":0.5}`))
	f.Add([]byte("go: refused\n{\"Action\":\"fail\",\"Package\":\"example\",\"FailedBuild\":\"example [example.test]\"}\n"))
	f.Add([]byte(`{"Action":"output","Package":"example/alpha","Output":"FAIL\texample/alpha [setup failed]\n"}`))

	f.Fuzz(func(t *testing.T, input []byte) {
		reports, diagnostic := classify(bytes.NewBuffer(input), testModule)

		for name, report := range reports {
			for _, list := range [][]string{report.Failed, report.Tests, report.Skipped} {
				if list == nil || !slices.IsSorted(list) {
					t.Fatalf("%s: name lists must be sorted and non-nil, got %#v", name, list)
				}
			}
		}

		// Bounded: lines stop being kept once the bound is reached, so at most one line overshoots.
		longest := 0
		for _, line := range bytes.Split(input, []byte("\n")) {
			longest = max(longest, len(line))
		}
		if len(diagnostic) > maxDiagnostic+1+longest {
			t.Fatalf("diagnostic grew to %d bytes, past the bound of %d plus one line", len(diagnostic), maxDiagnostic)
		}
	})
}
