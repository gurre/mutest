package mutation

import (
	"bytes"
	"fmt"
	"go/scanner"
	"go/token"
	"slices"
	"strings"

	"github.com/gurre/mutest/internal/mutant"
)

// AcceptSyntax is how a `//mutest:accept` directive is written, quoted in every refusal so the fix
// is in the message.
//
// A directive says a defect is not worth a test and why: an unreachable branch, an AWS timeout
// constant, a nil check its callers make impossible. It goes at the end of the line the defect
// starts on, or alone on the line directly above it. It names one or more operators, separated
// by commas, and there is no wildcard: a blanket acceptance would silently swallow every operator
// added after it was written. The reason is required, because an acceptance nobody can read the
// motivation of is one nobody can ever safely remove.
const AcceptSyntax = "//mutest:accept <operator>[,<operator>] <reason>"

// acceptPrefix opens a directive. It is spelled like the go command's own directives — no space
// after the slashes — so it reads as an instruction to a tool and not as prose.
const acceptPrefix = "//mutest:accept"

// Operators is every operator the generator produces, in the order the help lists them.
//
// It is what a directive is checked against: an acceptance naming an operator that does not exist
// would match nothing, forever, and say so only as a warning nobody reads.
//
// Example:
//
//	if slices.Contains(mutation.Operators, name) { ... }
var Operators = []string{
	"conditional-boundary", "negate-conditional", "logical-connector",
	"arithmetic", "bitwise", "shift", "increment", "remove-negation", "loop-control",
	"guard-never", "guard-always", "case-empty", "error-swallow", "error-chain",
	"remove-statement", "assign-drop", "remove-defer",
	"struct-tag", "boolean-literal", "string-literal", "integer-literal", "float-literal",
	"argument-swap", "call-twin", "context-detach", "append-nothing", "field-omit", "field-swap",
	"channel-buffer", "goroutine-inline", "select-default",
}

// Directive is one `//mutest:accept` comment, or what is left of one after enumeration matched it.
type Directive struct {
	// File is the file's path relative to the module root, slash separated.
	File string `json:"file"`
	// Line is the line the directive applies to: its own line when it ends a line of code, the
	// next one when it stands alone.
	Line int `json:"line"`
	// Written is the line the comment itself is on, which is where somebody goes to fix it.
	Written int `json:"written"`
	// Operators are the operators it accepts on that line.
	Operators []string `json:"operators"`
	// Reason is why nobody should be asked to write a test for them.
	Reason string `json:"reason"`
}

// String renders a directive as file:line, the line it is written on, and the operators it names,
// which terminals turn into a link to the comment.
//
// Example:
//
//	fmt.Println(directive) // internal/store/store.go:88 //mutest:accept shift
func (d Directive) String() string {
	return fmt.Sprintf("%s:%d %s %s", d.File, d.Written, acceptPrefix, strings.Join(d.Operators, ","))
}

// ParseDirective reads one comment's text, `//` included.
//
// It reports false for a comment that is not a directive at all. A comment that is one and is
// malformed — no operator, an unknown operator, no reason — is an error rather than something
// skipped, because a directive that silently accepts nothing leaves the survivor in every report
// while its author believes it is dealt with.
//
// Example:
//
//	operators, reason, ok, err := mutation.ParseDirective("//mutest:accept shift the width is fixed")
func ParseDirective(text string) ([]string, string, bool, error) {
	rest, found := strings.CutPrefix(text, acceptPrefix)
	if !found {
		return nil, "", false, nil
	}
	// "//mutest:acceptance" is somebody else's word, not this directive.
	if rest != "" && rest[0] != ' ' && rest[0] != '\t' {
		return nil, "", false, nil
	}

	fields := strings.Fields(rest)
	if len(fields) == 0 {
		return nil, "", true, fmt.Errorf("names no operator: want %s", AcceptSyntax)
	}

	var operators []string
	for _, name := range strings.Split(fields[0], ",") {
		if !slices.Contains(Operators, name) {
			return nil, "", true, fmt.Errorf("%q is not an operator: want %s, with operators from mutest -h", name, AcceptSyntax)
		}
		if slices.Contains(operators, name) {
			return nil, "", true, fmt.Errorf("names %q twice: want %s", name, AcceptSyntax)
		}
		operators = append(operators, name)
	}

	reason := strings.Join(fields[1:], " ")
	if reason == "" {
		return nil, "", true, fmt.Errorf("gives no reason: want %s", AcceptSyntax)
	}

	return operators, reason, true, nil
}

// directivesIn reads every directive in one file.
//
// It scans tokens rather than parsing, so the parse the operators walk is exactly what it was
// before directives existed and the mutants a file produces cannot change because of them. Two
// directives naming the same operator for the same line are refused: one of the two reasons would
// be silently thrown away.
func directivesIn(source []byte, relativePath string) ([]Directive, error) {
	fileSet := token.NewFileSet()
	file := fileSet.AddFile(relativePath, fileSet.Base(), len(source))

	var lexer scanner.Scanner
	// Errors are the parser's business: Generate parses the same file and refuses it there.
	lexer.Init(file, source, nil, scanner.ScanComments)

	var directives []Directive
	accepted := map[int][]string{}

	for {
		position, kind, text := lexer.Scan()
		if kind == token.EOF {
			break
		}
		if kind != token.COMMENT {
			continue
		}

		operators, reason, ok, err := ParseDirective(text)
		if !ok {
			continue
		}
		offset := file.Offset(position)
		written := file.Line(position)
		line := written
		if err != nil {
			return nil, fmt.Errorf("%s:%d: %s %w", relativePath, written, acceptPrefix, err)
		}

		// A directive alone on its line applies to the next one; one after code applies to that code.
		lineStart := bytes.LastIndexByte(source[:offset], '\n') + 1
		if len(bytes.TrimSpace(source[lineStart:offset])) == 0 {
			line++
		}

		for _, operator := range operators {
			if slices.Contains(accepted[line], operator) {
				return nil, fmt.Errorf("%s:%d: %s %s is given twice for line %d, and only one reason can stand", relativePath, written, acceptPrefix, operator, line)
			}
			accepted[line] = append(accepted[line], operator)
		}

		directives = append(directives, Directive{File: relativePath, Line: line, Written: written, Operators: operators, Reason: reason})
	}

	return directives, nil
}

// accept marks the mutants a file's directives name and returns the directives, trimmed to the
// operators that matched nothing.
//
// A defect is named by the line it starts on and its operator, so one directive accepts every
// defect of that operator on that line — both replacements of a boundary, every argument a swap
// pairs — which is the granularity somebody reading the line decides at.
func accept(mutants []mutant.Mutant, directives []Directive) []Directive {
	matched := map[int]map[string]bool{}

	for index := range mutants {
		candidate := &mutants[index]
		for _, directive := range directives {
			if directive.Line != candidate.Site.Line || !slices.Contains(directive.Operators, candidate.Operator) {
				continue
			}
			candidate.Accepted = directive.Reason
			if matched[directive.Line] == nil {
				matched[directive.Line] = map[string]bool{}
			}
			matched[directive.Line][candidate.Operator] = true
		}
	}

	var unmatched []Directive
	for _, directive := range directives {
		var idle []string
		for _, operator := range directive.Operators {
			if !matched[directive.Line][operator] {
				idle = append(idle, operator)
			}
		}
		if len(idle) > 0 {
			directive.Operators = idle
			unmatched = append(unmatched, directive)
		}
	}

	return unmatched
}
