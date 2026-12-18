package mutation

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// acceptFixture writes one Go file into a package directory under a fresh module root and returns
// the root, so Enumerate reads it exactly as a sweep would.
func acceptFixture(t *testing.T, source string) string {
	t.Helper()

	root := t.TempDir()
	directory := filepath.Join(root, "subject")
	if err := os.MkdirAll(directory, 0o750); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, "subject.go"), []byte(source), 0o600); err != nil {
		t.Fatalf("writing the package source: %v", err)
	}

	return root
}

// acceptedOperators maps each accepted mutant's line and operator to its reason.
func acceptedOperators(t *testing.T, root string) (map[string]string, Enumeration) {
	t.Helper()

	enumeration, err := Enumerate(root, "subject")
	if err != nil {
		t.Fatalf("enumerating the fixture: %v", err)
	}

	accepted := map[string]string{}
	for _, candidate := range enumeration.Mutants {
		if candidate.Accepted != "" {
			accepted[candidate.Site.String()+" "+candidate.Operator] = candidate.Accepted
		}
	}

	return accepted, enumeration
}

// TestADirectiveAtTheEndOfALineAcceptsThatLinesDefects covers the trailing placement. It exists
// because that is the form most acceptances take, and one that matched nothing would leave the
// survivor in every report while its author believed it was dealt with.
func TestADirectiveAtTheEndOfALineAcceptsThatLinesDefects(t *testing.T) {
	root := acceptFixture(t, "package subject\n\nfunc F(a, b int) bool {\n\treturn a < b //mutest:accept conditional-boundary callers never pass equal values\n}\n")

	accepted, enumeration := acceptedOperators(t, root)

	if got := accepted["subject/subject.go:4:11 conditional-boundary"]; got != "callers never pass equal values" {
		t.Errorf("the boundary on the directive's own line was not accepted with its reason; accepted: %v", accepted)
	}
	for _, candidate := range enumeration.Mutants {
		if candidate.Operator == "negate-conditional" && candidate.Accepted != "" {
			t.Errorf("%s was accepted, but the directive names only conditional-boundary", candidate)
		}
	}
	if len(enumeration.Unmatched) != 0 {
		t.Errorf("a directive that matched was reported as matching nothing: %v", enumeration.Unmatched)
	}
}

// TestADirectiveAloneOnALineAcceptsTheNextLinesDefects covers the line-above placement, the form a
// long line or a gofmt-aligned block needs. It exists because applying it to its own line, which
// has no code, would accept nothing.
func TestADirectiveAloneOnALineAcceptsTheNextLinesDefects(t *testing.T) {
	root := acceptFixture(t, "package subject\n\nfunc F(a, b int) bool {\n\t//mutest:accept conditional-boundary,negate-conditional the order is fixed upstream\n\treturn a < b\n}\n")

	accepted, enumeration := acceptedOperators(t, root)

	for _, operator := range []string{"conditional-boundary", "negate-conditional"} {
		if accepted["subject/subject.go:5:11 "+operator] == "" {
			t.Errorf("%s on the line below the directive was not accepted; accepted: %v", operator, accepted)
		}
	}
	if len(enumeration.Unmatched) != 0 {
		t.Errorf("a directive that matched was reported as matching nothing: %v", enumeration.Unmatched)
	}
}

// TestADirectiveThatMatchesNothingIsReported covers the stale acceptance. It exists because code
// changes under its directives, and an acceptance that names nothing any more is one that will
// silently accept whatever the line becomes next.
func TestADirectiveThatMatchesNothingIsReported(t *testing.T) {
	root := acceptFixture(t, "package subject\n\nfunc F(a, b int) bool {\n\treturn a < b //mutest:accept conditional-boundary,shift the order is fixed upstream\n}\n")

	_, enumeration := acceptedOperators(t, root)

	if len(enumeration.Unmatched) != 1 {
		t.Fatalf("want one directive reported as matching nothing, got %v", enumeration.Unmatched)
	}
	stale := enumeration.Unmatched[0]
	if !slices.Equal(stale.Operators, []string{"shift"}) || stale.Line != 4 || stale.File != "subject/subject.go" {
		t.Errorf("want subject/subject.go:4 trimmed to shift, the operator with no defect there, got %v", stale)
	}
}

// TestAStaleDirectiveIsReportedWhereItIsWritten covers the warning's location for the line-above
// form. It exists because the warning is a link somebody clicks to delete the comment, and the line
// it applies to is one below it — often a blank line, once the code under it moved.
func TestAStaleDirectiveIsReportedWhereItIsWritten(t *testing.T) {
	root := acceptFixture(t, "package subject\n\nfunc F(a, b int) bool {\n\t//mutest:accept shift nothing shifts here\n\n\treturn a < b\n}\n")

	_, enumeration := acceptedOperators(t, root)

	if len(enumeration.Unmatched) != 1 {
		t.Fatalf("want one directive reported as matching nothing, got %v", enumeration.Unmatched)
	}
	if got := enumeration.Unmatched[0].String(); !strings.HasPrefix(got, "subject/subject.go:4 ") {
		t.Errorf("want the warning to point at the comment on line 4, got %q", got)
	}
}

// TestAMalformedDirectiveRefusesTheSweep covers every way a directive can be written wrong. It
// exists because one skipped instead of refused accepts nothing while looking like it does, and the
// refusal must name the file and line and quote the syntax, so the fix is in the message.
func TestAMalformedDirectiveRefusesTheSweep(t *testing.T) {
	for name, comment := range map[string]string{
		"no operator":      "//mutest:accept",
		"no reason":        "//mutest:accept conditional-boundary",
		"unknown operator": "//mutest:accept off-by-one because",
		"wildcard":         "//mutest:accept * because",
		"empty element":    "//mutest:accept conditional-boundary,,shift because",
		"named twice":      "//mutest:accept shift,shift because",
	} {
		t.Run(name, func(t *testing.T) {
			root := acceptFixture(t, "package subject\n\nfunc F(a, b int) bool {\n\treturn a < b "+comment+"\n}\n")

			_, err := Enumerate(root, "subject")
			if err == nil {
				t.Fatalf("%q was accepted rather than refused", comment)
			}
			if !strings.Contains(err.Error(), "subject/subject.go:4") || !strings.Contains(err.Error(), AcceptSyntax) {
				t.Errorf("the refusal must name subject/subject.go:4 and quote %q, got: %v", AcceptSyntax, err)
			}
		})
	}
}

// TestTwoDirectivesCannotAcceptOneDefectTwice covers two reasons for one line and operator. It
// exists because only one reason can be recorded, and dropping the other silently loses a decision.
func TestTwoDirectivesCannotAcceptOneDefectTwice(t *testing.T) {
	root := acceptFixture(t, "package subject\n\nfunc F(a, b int) bool {\n\t//mutest:accept shift one reason\n\treturn a << b > 0 //mutest:accept shift another reason\n}\n")

	if _, err := Enumerate(root, "subject"); err == nil || !strings.Contains(err.Error(), "subject/subject.go:5") {
		t.Fatalf("two directives naming shift for line 5 must be refused at that line, got %v", err)
	}
}

// TestACommentThatOnlyStartsLikeADirectiveIsLeftAlone covers prefix matching. It exists because
// "//mutest:acceptance" or a directive quoted inside a string is somebody else's text, and refusing
// a sweep over it would be a bug in this tool.
func TestACommentThatOnlyStartsLikeADirectiveIsLeftAlone(t *testing.T) {
	root := acceptFixture(t, "package subject\n\n// mutest:accept is how a defect is accepted.\nvar usage = \"//mutest:accept shift\"\n\nfunc F(a, b int) bool {\n\treturn a < b //mutest:acceptance criteria\n}\n")

	accepted, enumeration := acceptedOperators(t, root)
	if len(accepted) != 0 || len(enumeration.Unmatched) != 0 {
		t.Errorf("nothing here is a directive, got accepted %v and unmatched %v", accepted, enumeration.Unmatched)
	}
}

// TestDirectivesDoNotChangeWhichDefectsExist covers the promise that directives only mark mutants.
// It exists because the directive scan is separate from the parse the operators walk, and a comment
// that moved, added or removed a defect would make an accepted sweep measure different code.
func TestDirectivesDoNotChangeWhichDefectsExist(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		operator := rapid.SampledFrom([]string{"conditional-boundary", "negate-conditional", "shift", "arithmetic"}).Draw(t, "operator")
		above := rapid.Bool().Draw(t, "above")

		plain := "package subject\n\nfunc F(a, b int) bool {\n\treturn a+b < b\n}\n"
		directive := "//mutest:accept " + operator + " a reason"
		annotated := "package subject\n\nfunc F(a, b int) bool {\n\treturn a+b < b " + directive + "\n}\n"
		if above {
			annotated = "package subject\n\nfunc F(a, b int) bool {\n\t" + directive + "\n\treturn a+b < b\n}\n"
		}

		without, err := Enumerate(acceptFixtureDir(t, plain), "subject")
		if err != nil {
			t.Fatalf("enumerating without a directive: %v", err)
		}
		with, err := Enumerate(acceptFixtureDir(t, annotated), "subject")
		if err != nil {
			t.Fatalf("enumerating with a directive: %v", err)
		}

		if len(with.Mutants) != len(without.Mutants) {
			t.Fatalf("a directive changed the number of defects from %d to %d", len(without.Mutants), len(with.Mutants))
		}
		for index, candidate := range with.Mutants {
			reference := without.Mutants[index]
			if candidate.Operator != reference.Operator || candidate.Replacement != reference.Replacement || candidate.Original != reference.Original {
				t.Fatalf("a directive changed defect %d from %s to %s", index, reference, candidate)
			}
			if (candidate.Accepted != "") != (candidate.Operator == operator) {
				t.Fatalf("%s accepted=%q, but the directive names exactly %s", candidate, candidate.Accepted, operator)
			}
		}
	})
}

// acceptFixtureDir is acceptFixture for a property, which has no testing.T to hand TempDir.
func acceptFixtureDir(t *rapid.T, source string) string {
	root, err := os.MkdirTemp("", "mutest-accept-*")
	if err != nil {
		t.Fatalf("creating a module root: %v", err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(root); err != nil {
			t.Errorf("removing %s: %v", root, err)
		}
	})
	if err := os.MkdirAll(filepath.Join(root, "subject"), 0o750); err != nil {
		t.Fatalf("creating the package directory: %v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "subject", "subject.go"), []byte(source), 0o600); err != nil {
		t.Fatalf("writing the package source: %v", err)
	}

	return root
}

// FuzzParseDirective covers the directive parser on arbitrary comment text. It exists because the
// parser reads every comment in every file a sweep enumerates, and must never panic; and whatever it
// accepts must be a directive it could have been written as: known operators, and a reason.
func FuzzParseDirective(f *testing.F) {
	for _, seed := range []string{
		"//mutest:accept shift the width is fixed",
		"//mutest:accept conditional-boundary,negate-conditional because",
		"//mutest:accept",
		"//mutest:acceptance",
		"//mutest:accept\tshift\treason",
		"// ordinary comment",
		"/* block */",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, text string) {
		operators, reason, ok, err := ParseDirective(text)
		if !ok && err != nil {
			t.Fatalf("a comment that is not a directive cannot be a malformed one: %v", err)
		}
		if !ok || err != nil {
			return
		}
		if len(operators) == 0 || strings.TrimSpace(reason) == "" {
			t.Fatalf("accepted %q with operators %v and reason %q", text, operators, reason)
		}
		for _, operator := range operators {
			if !slices.Contains(Operators, operator) {
				t.Fatalf("accepted %q naming %q, which is not an operator", text, operator)
			}
		}
	})
}
