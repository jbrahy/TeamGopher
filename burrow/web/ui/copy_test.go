package ui

import (
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/web/browse"
)

// forbidden reports why a piece of plain-language text is not acceptable, or "".
func forbidden(s string) string {
	switch {
	case strings.TrimSpace(s) == "":
		return "is empty"
	case strings.ContainsRune(s, '\u2014'):
		return "contains an em dash"
	case strings.ContainsAny(s, "<>"):
		return "contains angle brackets"
	}
	return ""
}

// Every whitelisted table and every column the pages show has a description, and no description is left over for a
// table or column that no longer exists: a schema change fails here until someone has written the plain sentence.
func TestEveryTableAndColumnIsDescribed(t *testing.T) {
	specs := browse.Whitelist()
	if len(specs) < 10 {
		t.Fatalf("only %d whitelisted tables", len(specs))
	}
	seen := map[string]bool{}
	for _, tb := range specs {
		seen[tb.Name] = true
		c, ok := tableCopies[tb.Name]
		if !ok {
			t.Errorf("table %s has no description", tb.Name)
			continue
		}
		if why := forbidden(c.Label); why != "" {
			t.Errorf("table %s label %s", tb.Name, why)
		}
		if why := forbidden(c.Blurb); why != "" {
			t.Errorf("table %s description %s", tb.Name, why)
		}
		cols := columnCopies[tb.Name]
		colSeen := map[string]bool{}
		for _, col := range tb.Columns {
			colSeen[col] = true
			d, ok := cols[col]
			if !ok {
				t.Errorf("column %s.%s has no description", tb.Name, col)
				continue
			}
			if why := forbidden(d); why != "" {
				t.Errorf("column %s.%s description %s", tb.Name, col, why)
			}
		}
		for col := range cols {
			if !colSeen[col] {
				t.Errorf("%s.%s is described but is not a shown column", tb.Name, col)
			}
		}
	}
	for name := range tableCopies {
		if !seen[name] {
			t.Errorf("%s is described but is not a whitelisted table", name)
		}
	}
	for name := range columnCopies {
		if !seen[name] {
			t.Errorf("columns of %s are described but it is not a whitelisted table", name)
		}
	}
}

// The status, result and reason explanations and the glossary follow the same rules, and every term a badge can show
// is defined in the glossary.
func TestGlossaryCoversEveryBadgeTerm(t *testing.T) {
	ids := glossaryTerms()
	if len(ids) != len(glossary) {
		t.Fatalf("glossary ids are not unique: %d ids for %d entries", len(ids), len(glossary))
	}
	for _, g := range glossary {
		if g.ID == "" || forbidden(g.Term) != "" || forbidden(g.Meaning) != "" {
			t.Errorf("glossary entry %+v is not acceptable", g)
		}
	}
	for _, m := range []map[string]string{statusCopy, resultCopy, reasonCopy} {
		for term, text := range m {
			if why := forbidden(text); why != "" {
				t.Errorf("explanation of %s %s", term, why)
			}
			if !ids[term] {
				t.Errorf("%s is shown in a badge but is not in the glossary", term)
			}
		}
	}
	for _, term := range []string{"pinned", "trail", "lookup", "function", "contract", "tests", "code-version", "bundle", "helper", "language", "fingerprint", "sandbox"} {
		if !ids[term] {
			t.Errorf("the pages use %q but the glossary does not define it", term)
		}
	}
}
