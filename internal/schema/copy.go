package schema

import (
	"bytes"
	"go/ast"
	"go/token"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/gurre/mutest/internal/mutant"
)

// function is what a dispatch at the top of a function needs to hand a call to one of its copies.
type function struct {
	file string
	// brace is the offset just after the body's opening brace, where the dispatch goes. It also
	// names the function within its file.
	brace int
	// receiver is the receiver's name, empty for a plain function, and arguments the parameters as a
	// call passes them on, the last spread when it is variadic.
	receiver      string
	arguments     string
	typeArguments string
	results       bool
	// renames name the original's unnamed and blank parameters, so the dispatch can pass them on.
	// Nothing in the body can refer to such a parameter, so naming it changes nothing else.
	renames []splice
}

// copied is one mutant carried by a copy of its function.
type copied struct {
	member   int
	function *function
	// text is the function with the defect applied, from its func keyword to its closing brace, and
	// nameAt where its name starts within text.
	text   string
	nameAt int
	name   string
	// line and column are where the original's func keyword is, so the copy can report its positions
	// as the original's.
	line, column int
}

// copyOf carries a mutant by a copy of the function whose body holds it, and reports false when it
// cannot: the defect is outside every function body, or the function is one a copy would not
// stand for.
func copyOf(entry *parsedFile, name string, source []byte, candidate mutant.Mutant, member int, selector string, described map[*ast.FuncDecl]*function) (copied, bool) {
	tokens := entry.fileSet.File(entry.file.Pos())
	start, end := candidate.Site.Offset, candidate.Site.Offset+candidate.Site.Length

	for _, declaration := range entry.file.Decls {
		declared, ok := declaration.(*ast.FuncDecl)
		if !ok || declared.Body == nil {
			continue
		}
		if start <= tokens.Offset(declared.Body.Lbrace) || end > tokens.Offset(declared.Body.Rbrace) {
			continue
		}
		if !copyable(declared) {
			return copied{}, false
		}

		mutated, err := candidate.Apply(source)
		if err != nil {
			return copied{}, false
		}
		from, to := tokens.Offset(declared.Pos()), tokens.Offset(declared.End())
		// A file with line directives of its own is left alone: the copy's directive names no file and
		// inherits whichever one is in force where the copies are appended, which for a function
		// above a directive is the wrong one. Naming the file outright would mean naming it as the
		// compiler records it, which is the go command's business. Without directives, the
		// position is the file's own.
		if bytes.Contains(source, []byte("//line ")) || bytes.Contains(source, []byte("/*line ")) {
			return copied{}, false
		}
		position := tokens.Position(declared.Pos())
		if _, known := described[declared]; !known {
			described[declared] = describe(declared, tokens, name, selector)
		}

		return copied{
			member:   member,
			function: described[declared],
			text:     string(mutated[from : to+len(mutated)-len(source)]),
			nameAt:   tokens.Offset(declared.Name.Pos()) - from,
			name:     declared.Name.Name,
			line:     position.Line,
			column:   position.Column,
		}, true
	}

	return copied{}, false
}

// copyable reports whether a copy of a function behaves as the function would with the defect in
// it. A plain init function and one named _ cannot be called, so nothing can hand a call to a copy;
// a //go: directive is about that one function and would not follow its copy; and a function that
// marks itself a test helper or recovers a panic sees one frame more under a copy. Code that reads
// the stack is judged for the whole package, by readsFunctionNames, since it need not be in the
// copied function at all. A blank type parameter cannot be named in the dispatch's instantiation.
func copyable(declared *ast.FuncDecl) bool {
	if declared.Name.Name == "_" || (declared.Recv == nil && declared.Name.Name == "init") {
		return false
	}
	if declared.Doc != nil {
		for _, comment := range declared.Doc.List {
			if strings.HasPrefix(comment.Text, "//go:") {
				return false
			}
		}
	}
	if declared.Type.TypeParams != nil {
		for _, field := range declared.Type.TypeParams.List {
			for _, named := range field.Names {
				if named.Name == "_" {
					return false
				}
			}
		}
	}

	introspects := false
	ast.Inspect(declared.Body, func(node ast.Node) bool {
		switch typed := node.(type) {
		case *ast.CallExpr:
			if called, ok := typed.Fun.(*ast.Ident); ok && called.Name == "recover" {
				introspects = true
			}
		case *ast.SelectorExpr:
			if typed.Sel.Name == "Helper" {
				introspects = true
			}
		}

		return !introspects
	})

	return !introspects
}

// readsFunctionNames says how a package's code or tests could see a function's name or its place on
// the call stack, or "" when nothing does. A copy runs under a name of its own and one frame deeper,
// so code that reads either — the copied function, a helper it calls, a test, a leak checker — can
// tell a copy from the defect's own build. A test asserting a name would then kill every copied
// defect its own build leaves alive, and nothing in the copied function's body would say so. Judged
// by text over every file given — the package's, its tests', and those of every package of the
// module its test binary links — which errs towards no copies: that costs speed, and the other way
// costs verdicts. The signs are the runtime's own calls in any spelling, the loggers' switches that
// record the calling function, the error packages that capture a stack, and leak checkers. What a
// library outside the module does unasked is not seen here.
func readsFunctionNames(sources map[string][]byte) string {
	signs := []string{
		"Caller(", "Callers(", "CallersFrames(", "FuncForPC(", "runtime.Caller", ".Stack(", "PrintStack(",
		`. "runtime"`, `. "runtime/debug"`,
		"AddSource", "AddCaller", "ReportCaller",
		`"github.com/pkg/errors"`, `"golang.org/x/xerrors"`, "goleak",
	}
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		for _, sign := range signs {
			if bytes.Contains(sources[name], []byte(sign)) {
				return name + " mentions " + strings.TrimSuffix(strings.TrimPrefix(sign, "."), "(")
			}
		}
	}

	return ""
}

// describe works out how the dispatch at the top of a function passes a call on, naming the
// receiver and parameters the dispatch needs and the source leaves unnamed or blank.
func describe(declared *ast.FuncDecl, tokens *token.File, name, selector string) *function {
	described := &function{
		file:    name,
		brace:   tokens.Offset(declared.Body.Lbrace) + 1,
		results: declared.Type.Results != nil && len(declared.Type.Results.List) > 0,
	}

	// nameField gives a field's names, naming an unnamed field and every blank name in it.
	nameField := func(field *ast.Field, fresh func() string) []string {
		if len(field.Names) == 0 {
			given := fresh()
			at := tokens.Offset(field.Type.Pos())
			described.renames = append(described.renames, splice{start: at, end: at, text: given + " "})

			return []string{given}
		}
		var names []string
		for _, named := range field.Names {
			if named.Name != "_" {
				names = append(names, named.Name)

				continue
			}
			given := fresh()
			at := tokens.Offset(named.Pos())
			described.renames = append(described.renames, splice{start: at, end: at + 1, text: given})
			names = append(names, given)
		}

		return names
	}

	if declared.Recv != nil && len(declared.Recv.List) > 0 {
		described.receiver = nameField(declared.Recv.List[0], func() string { return selector + "Receiver" })[0]
	}

	// given counts the names handed out rather than the fields, since one field can hold several
	// blank names, as in (_, _ int), and each needs a name of its own.
	var arguments []string
	given := 0
	for _, field := range declared.Type.Params.List {
		names := nameField(field, func() string {
			given++

			return selector + "Argument" + strconv.Itoa(given)
		})
		if _, variadic := field.Type.(*ast.Ellipsis); variadic {
			names[len(names)-1] += "..."
		}
		arguments = append(arguments, names...)
	}
	described.arguments = strings.Join(arguments, ", ")

	if declared.Type.TypeParams != nil {
		var parameters []string
		for _, field := range declared.Type.TypeParams.List {
			for _, named := range field.Names {
				parameters = append(parameters, named.Name)
			}
		}
		described.typeArguments = "[" + strings.Join(parameters, ", ") + "]"
	}

	return described
}

// chunkBuilder gathers one chunk's edits before they are written into its files.
type chunkBuilder struct {
	chunk Chunk
	// edits are the splices into each file, and appended the copies added at its end.
	edits    map[string][]splice
	appended map[string]string
	// cases are the dispatch cases of each function the chunk copies, in the order first met.
	functions []*function
	cases     map[*function][]string
}

func newChunkBuilder() *chunkBuilder {
	return &chunkBuilder{
		chunk:    Chunk{Files: map[string][]byte{}},
		edits:    map[string][]splice{},
		appended: map[string]string{},
		cases:    map[*function][]string{},
	}
}

// add makes a copy a member of the chunk: the copy itself at the end of its file, and a case in its
// function's dispatch.
func (c *chunkBuilder) add(carried copied, selector string) {
	c.chunk.Members = append(c.chunk.Members, carried.member)
	c.chunk.Copies++
	number := len(c.chunk.Members)
	renamed := selector + "Copy" + strconv.Itoa(number)

	described := carried.function
	if _, seen := c.cases[described]; !seen {
		c.functions = append(c.functions, described)
	}
	call := renamed + described.typeArguments + "(" + described.arguments + ")"
	if described.receiver != "" {
		call = described.receiver + "." + call
	}
	if described.results {
		call = "return " + call
	} else {
		call += "; return"
	}
	c.cases[described] = append(c.cases[described], "case "+strconv.Itoa(number)+": "+call)

	// The directive must start a line, and names the original's position for the line after it, so
	// what a panic or a log line reports from the copy is what the original would report. Without a
	// column the go command would record no file name at all.
	c.appended[described.file] += "\n\n//line :" + strconv.Itoa(carried.line) + ":" + strconv.Itoa(carried.column) + "\n" +
		carried.text[:carried.nameAt] + renamed + carried.text[carried.nameAt+len(carried.name):] + "\n"
}

// finish turns each copied function's cases into the switch at the top of its body, and names the
// parameters that switch passes on.
func (c *chunkBuilder) finish(selector string) {
	for _, described := range c.functions {
		dispatch := " switch " + selector + " { " + strings.Join(c.cases[described], "; ") + " }; "
		c.edits[described.file] = append(c.edits[described.file], described.renames...)
		c.edits[described.file] = append(c.edits[described.file], splice{start: described.brace, end: described.brace, text: dispatch})
	}
	// Every file that gains a copy gains its function's dispatch too, so every appended file has an
	// edit and is written. One that did not would lose its copies silently, which is a bug here.
	for name := range c.appended {
		if _, ok := c.edits[name]; !ok {
			panic("schema: " + name + " gains copies but no dispatch")
		}
	}
}
