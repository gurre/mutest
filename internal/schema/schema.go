// Package schema lays several mutants of one package into one build, each switched on at run
// time, so a sweep compiles and links a package once per chunk of mutants rather than once per
// mutant.
//
// A trial is mostly the go command and the linker: starting the command, loading and hashing the
// package graph, compiling the mutated package and linking a fresh test binary account for nearly
// all of a trial's processor time, and running the tests for very little of it. A schema pays that
// once and then runs the same binary once per mutant, with an environment variable naming which
// one is in force.
//
// Only one shape of mutant is carried here: a defect inside a boolean expression in a function
// body. The outermost boolean expression of the statement is rewritten to evaluate exactly one of
// its versions — each mutant's, or the original — never two:
//
//	((mutestActive == 7 && (a <= b)) || (mutestActive == 8 && (a >= b)) ||
//		((mutestActive < 7 || mutestActive > 8) && (a < b)))
//
// Short-circuit evaluation runs exactly one side, so an operand with a side effect still runs once;
// the comparison with the variable is an untyped boolean, so the whole stays assignable wherever
// the original was, named boolean types included; and no type information is needed to write it.
// Everything else — a defect outside a function body, one in a constant expression, one that is
// not inside a boolean expression at all — is left standalone and tried the old way, in a build of
// its own.
//
// Only the standard library is imported.
package schema

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/gurre/mutest/internal/mutant"
)

// Variable is the environment variable a schema's test binary reads to learn which mutant is in
// force, written by Selecting. Unset, or naming another package, means none: the binary is then the
// unmutated package.
//
// It names the package as well as the number because one test binary can link several schemata:
// a chunk of package b built beside a chunk of package a that b imports carries both. A bare number
// would switch on a's defect of that number while b's tests run, and a failure there would be
// credited to b's — a survivor reported as a kill.
const Variable = "MUTEST_MUTANT"

// Selecting is the value of Variable that puts one member of a package's chunk in force, zero for
// none.
//
// Example:
//
//	command.Env = append(command.Env, schema.Variable+"="+schema.Selecting("internal/billing", 3))
func Selecting(packageDir string, member int) string {
	return path.Clean(packageDir) + "=" + strconv.Itoa(member)
}

// Chunk is one build carrying several mutants.
type Chunk struct {
	// Files is what the chunk writes into the package, keyed by module-relative slash path: the
	// rewritten files and the one declaring the selector. Every other file is left as it is.
	Files map[string][]byte
	// Members are the mutants it carries, as indices into what Layout was given. Members[i] is in
	// force when Variable is i+1.
	Members []int
}

// Layout is how a package's mutants are tried.
type Layout struct {
	Chunks []Chunk
	// Standalone are the mutants no chunk could carry, as indices into what Layout was given.
	Standalone []int
}

// Lay plans one package's mutants into chunks.
//
// sources holds every Go file in the package's directory, keyed by module-relative slash path,
// test files included: the selector must not collide with any name the package or its internal
// tests declare. Every mutant must belong to the package. A file that does not parse leaves its
// mutants standalone.
//
// Example:
//
//	layout := schema.Lay(sources, mutants)
//	for _, chunk := range layout.Chunks { ... build chunk.Files once, run each member ... }
func Lay(sources map[string][]byte, mutants []mutant.Mutant) Layout {
	layout := Layout{}
	selector, selectorFile := freeNames(sources)

	// One parse per file; a file that does not parse carries nothing.
	type parsedFile struct {
		fileSet *token.FileSet
		file    *ast.File
	}
	parsed := map[string]*parsedFile{}
	packageName := ""
	packageDir := "."
	if len(mutants) > 0 {
		packageDir = path.Clean(mutants[0].Site.Package)
	}

	// sites groups the carried mutants by the expression they wrap, in the order each expression
	// was first met, so one wrap can hold every alternative for its expression.
	type site struct {
		file       string
		start, end int
	}
	var order []site
	alternatives := map[site][]alternative{}

	for index, candidate := range mutants {
		name := path.Clean(candidate.Site.File)
		source, ok := sources[name]
		if !ok {
			layout.Standalone = append(layout.Standalone, index)

			continue
		}

		entry, seen := parsed[name]
		if !seen {
			fileSet := token.NewFileSet()
			file, err := parser.ParseFile(fileSet, name, source, parser.ParseComments|parser.SkipObjectResolution)
			if err == nil {
				entry = &parsedFile{fileSet: fileSet, file: file}
				if packageName == "" {
					packageName = file.Name.Name
				}
			}
			parsed[name] = entry
		}
		if entry == nil {
			layout.Standalone = append(layout.Standalone, index)

			continue
		}

		start, end, ok := enclosingCondition(entry.fileSet, entry.file, candidate.Site.Offset, candidate.Site.Length)
		if !ok {
			layout.Standalone = append(layout.Standalone, index)

			continue
		}

		mutated, err := candidate.Apply(source)
		if err != nil {
			layout.Standalone = append(layout.Standalone, index)

			continue
		}

		at := site{file: name, start: start, end: end}
		if _, known := alternatives[at]; !known {
			order = append(order, at)
		}
		alternatives[at] = append(alternatives[at], alternative{
			member: index,
			text:   string(mutated[start : end+len(mutated)-len(source)]),
		})
	}

	// Outermost within a statement does not mean disjoint across statements: a condition inside a
	// function literal inside another condition is a statement of its own, and its wrap would sit
	// inside the outer one. Splicing one inside the other corrupts both, so the contained site's
	// mutants are tried standalone and the containing one keeps its wrap.
	var kept []site
	for _, at := range order {
		contained := false
		for _, other := range order {
			if other != at && other.file == at.file && other.start <= at.start && at.end <= other.end {
				contained = true

				break
			}
		}
		if contained {
			for _, next := range alternatives[at] {
				layout.Standalone = append(layout.Standalone, next.member)
			}

			continue
		}
		kept = append(kept, at)
	}
	order = kept
	slices.Sort(layout.Standalone)

	if len(order) == 0 {
		return layout
	}

	// Every wrap left is the outermost boolean expression of its statement and contains no other, so
	// no two overlap and one chunk carries them all. Members are numbered wrap by wrap, so each wrap's are consecutive and
	// its original is in force outside one range.
	chunk := Chunk{Files: map[string][]byte{}}
	wraps := map[string][]wrap{}
	for _, at := range order {
		first := len(chunk.Members) + 1
		var text strings.Builder
		text.WriteString("(")
		for _, next := range alternatives[at] {
			chunk.Members = append(chunk.Members, next.member)
			fmt.Fprintf(&text, "(%s == %d && (%s)) || ", selector, len(chunk.Members), next.text)
		}
		fmt.Fprintf(&text, "((%s < %d || %s > %d) && (%s)))", selector, first, selector, len(chunk.Members), sources[at.file][at.start:at.end])
		wraps[at.file] = append(wraps[at.file], wrap{start: at.start, end: at.end, text: text.String()})
	}

	for name, fileWraps := range wraps {
		// Back to front, so each splice leaves the offsets of the ones still to come alone.
		slices.SortFunc(fileWraps, func(a, b wrap) int { return b.start - a.start })
		rewritten := slices.Clone(sources[name])
		for _, next := range fileWraps {
			rewritten = slices.Concat(rewritten[:next.start], []byte(next.text), rewritten[next.end:])
		}
		chunk.Files[name] = rewritten
	}
	chunk.Files[selectorFile(packageDir)] = selectorSource(packageName, packageDir, selector)
	layout.Chunks = append(layout.Chunks, chunk)

	return layout
}

// alternative is one mutant's version of a wrapped expression.
type alternative struct {
	member int
	text   string
}

// wrap is one expression a chunk rewrites: its span in the original file and what replaces it.
type wrap struct {
	start, end int
	text       string
}

// selectorSource declares the variable every wrap compares against, read once at package
// initialisation. Its imports are renamed so they cannot collide with anything the package
// declares, and they live in this file alone, so no file of the package gains an import.
func selectorSource(packageName, packageDir, selector string) []byte {
	return []byte(fmt.Sprintf(`// Code generated by mutest. DO NOT EDIT.

package %[1]s

import (
	%[2]sos "os"
	%[2]sconv "strconv"
	%[2]sstrings "strings"
)

// %[2]s names the mutant of this package in force, zero for none. A value naming another package
// is for that package's schema, linked into the same binary, and leaves this one unmutated.
var %[2]s = func() int {
	number, mine := %[2]sstrings.CutPrefix(%[2]sos.Getenv(%[3]q), %[4]q)
	if !mine {
		return 0
	}
	active, _ := %[2]sconv.Atoi(number)

	return active
}()
`, packageName, selector, Variable, path.Clean(packageDir)+"="))
}

// freeNames picks a selector identifier and a file name nothing in the package already uses. The
// identifier is checked against the raw text of every file, which is stricter than it needs to be
// and cannot miss a declaration.
//
// The file name starts with a digit so it sorts before nearly every file a package has. The go
// command hands the compiler files in name order, and a package variable with no dependencies is
// initialised in that order: first, so the selector is set before any other initialiser can reach
// mutated code through an interface or a func value, which initialisation order does not follow.
// Not quite every file: a name such as 00_x.go sorts earlier, and cgo's generated files come
// first. An initialiser there that reached mutated code would run it unmutated, which only the
// confirming trials would notice.
func freeNames(sources map[string][]byte) (string, func(string) string) {
	selector := "mutestActive"
	for suffix := 1; ; suffix++ {
		taken := false
		for _, source := range sources {
			if strings.Contains(string(source), selector) {
				taken = true

				break
			}
		}
		if !taken {
			break
		}
		selector = "mutestActive" + strconv.Itoa(suffix)
	}

	return selector, func(packageDir string) string {
		name := path.Join(packageDir, "0_"+selector+".go")
		for suffix := 1; ; suffix++ {
			if _, taken := sources[name]; !taken {
				return name
			}
			name = path.Join(packageDir, "0_"+selector+strconv.Itoa(suffix)+".go")
		}
	}
}

// enclosingCondition finds the outermost boolean expression of the statement, inside a function body,
// that holds the byte span [offset, offset+length), and returns its own span. Outermost, so that
// every mutant of one condition shares one wrap and no two wraps in a statement overlap. It reports false when there is
// none, or when the span sits in a constant declaration, where a variable cannot appear.
//
// An expression counts as boolean when its shape says so without type information: a comparison,
// a logical connective, a negation, the literal true or false, or the condition of an if or a for.
// Climbing stops at the first node that is not an expression — a statement, a field list — so the
// expression is always one evaluation in one place.
func enclosingCondition(fileSet *token.FileSet, file *ast.File, offset, length int) (int, int, bool) {
	tokens := fileSet.File(file.Pos())
	end := offset + length

	var path []ast.Node
	ast.Inspect(file, func(node ast.Node) bool {
		if node == nil {
			return false
		}
		start, stop := tokens.Offset(node.Pos()), tokens.Offset(node.End())
		if start <= offset && end <= stop && (length > 0 || offset < stop) {
			path = append(path, node)

			return true
		}

		return false
	})

	inBody := false
	for index, node := range path {
		switch typed := node.(type) {
		case *ast.GenDecl:
			if typed.Tok == token.CONST {
				return 0, 0, false
			}
		case *ast.FuncDecl:
			if index+1 < len(path) && path[index+1] == typed.Body {
				inBody = true
			}
		case *ast.FuncLit:
			if index+1 < len(path) && path[index+1] == typed.Body {
				inBody = true
			}
		}
	}
	if !inBody {
		return 0, 0, false
	}

	var outermost ast.Expr
	for index := len(path) - 1; index >= 0; index-- {
		expression, isExpression := path[index].(ast.Expr)
		if !isExpression {
			break
		}

		var parent ast.Node
		if index > 0 {
			parent = path[index-1]
		}
		if boolean(expression, parent) {
			outermost = expression
		}
	}
	if outermost == nil {
		return 0, 0, false
	}

	return tokens.Offset(outermost.Pos()), tokens.Offset(outermost.End()), true
}

// boolean reports whether an expression's shape alone says it is a boolean.
func boolean(expression ast.Expr, parent ast.Node) bool {
	switch typed := expression.(type) {
	case *ast.BinaryExpr:
		switch typed.Op {
		case token.EQL, token.NEQ, token.LSS, token.LEQ, token.GTR, token.GEQ, token.LAND, token.LOR:
			return true
		}
	case *ast.UnaryExpr:
		return typed.Op == token.NOT
	case *ast.Ident:
		if typed.Name == "true" || typed.Name == "false" {
			return true
		}
	}

	switch typed := parent.(type) {
	case *ast.IfStmt:
		return typed.Cond == expression
	case *ast.ForStmt:
		return typed.Cond == expression
	}

	return false
}
