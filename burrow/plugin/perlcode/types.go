// Package perlcode generates Perl source for Burrow plugin functions.
//
// Guarantees and limits of the body checks. The Perl lint is a scan of the
// raw text (comments and strings included), run by check.pl in the sandbox
// before anything else, and again in Go; it is defense in depth. What holds:
// the scan runs first, a body may not contain BEGIN, END, INIT, CHECK,
// UNITCHECK, no, string eval, do FILE, backticks, the e flag of s///, regex
// code blocks, symbolic references, the symbol table, globs, dynamic method
// names, sort by sub name, qualified names or class calls outside a short
// allowlist, and use and require only name 13 modules. What does not hold:
// perl -c still runs on a lint-clean body, and a lint-clean body can run
// lint-clean code at compile time (use constant X => <expression> evaluates
// the expression, and constant folding runs), so perl -c is not an
// execution-free check. The real boundaries are the scan, the absence of
// BEGIN-like blocks and the container (no network, read-only, capabilities
// dropped, pid and memory limits). Frame introspection (caller, B, PadWalker)
// is refused by the lint only (B is core Perl and is
// present in the image).
//
// Input decoding versus Go: unknown keys of a record input are ignored (Go
// ignores them too). A null for a non-optional value and a missing
// non-optional record field are decode errors here, whereas Go would produce
// a zero value; vector.Validate rejects such stored vectors, so the
// difference is unreachable for verified suites (Python and PHP document the
// same).
package perlcode

import (
	"errors"
	"fmt"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// PerlType returns a short description of the Perl value that stands for a
// contract type. Perl is untyped, so this is documentation for the body, not
// a declaration.
func PerlType(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return "string", nil
	case contract.KindInt64:
		return "integer", nil
	case contract.KindFloat64:
		return "number", nil
	case contract.KindBool:
		return "boolean", nil
	case contract.KindBytes:
		return "byte string", nil
	case contract.KindList:
		if err := checkElem(t.Elem); err != nil {
			return "", err
		}
		return "array ref", nil
	case contract.KindOptional:
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return "optional " + s, nil
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		if err := checkElem(t.Elem); err != nil {
			return "", err
		}
		return "hash ref", nil
	case contract.KindRecord:
		for _, f := range t.Fields {
			if _, err := PerlType(f.Type); err != nil {
				return "", err
			}
		}
		return "hash ref", nil
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func elemType(elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	return PerlType(*elem)
}

func checkElem(elem *contract.Type) error {
	_, err := elemType(elem)
	return err
}

// descriptor returns the Perl literal the harness uses to decode and encode a
// type: a scalar name, or a nested array ref such as ['list', ['optional', 'int64']].
func descriptor(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return `'string'`, nil
	case contract.KindInt64:
		return `'int64'`, nil
	case contract.KindFloat64:
		return `'float64'`, nil
	case contract.KindBool:
		return `'bool'`, nil
	case contract.KindBytes:
		return `'bytes'`, nil
	case contract.KindList:
		return wrapDescriptor("list", t.Elem)
	case contract.KindOptional:
		return wrapDescriptor("optional", t.Elem)
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		return wrapDescriptor("map", t.Elem)
	case contract.KindRecord:
		parts := make([]string, 0, len(t.Fields))
		for _, f := range t.Fields {
			d, err := descriptor(f.Type)
			if err != nil {
				return "", err
			}
			parts = append(parts, fmt.Sprintf("[%s, %s]", perlString(f.Name), d))
		}
		return "['record', [" + strings.Join(parts, ", ") + "]]", nil
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func wrapDescriptor(name string, elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	d, err := descriptor(*elem)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("['%s', %s]", name, d), nil
}

// VarName converts a kebab-case, camelCase or snake_case contract name to a
// Perl variable name (without the sigil) in lower snake case. Characters other
// than ASCII letters and digits separate words. A leading digit gets an x_
// prefix, an empty result becomes x, and the sort variables a and b get a
// trailing underscore. Every other word the lint forbids is legal after a
// sigil, and the upper case special names (ENV, SIG, ...) cannot come out of a
// lower case name, so nothing else needs escaping.
func VarName(name string) string {
	var words []string
	var cur []byte
	flush := func() {
		if len(cur) > 0 {
			words = append(words, string(cur))
			cur = cur[:0]
		}
	}
	isUpper := func(c byte) bool { return c >= 'A' && c <= 'Z' }
	isLower := func(c byte) bool { return c >= 'a' && c <= 'z' }
	isDigit := func(c byte) bool { return c >= '0' && c <= '9' }
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case isUpper(c):
			if i > 0 {
				p := name[i-1]
				if isLower(p) || isDigit(p) || (isUpper(p) && i+1 < len(name) && isLower(name[i+1])) {
					flush()
				}
			}
			cur = append(cur, c+'a'-'A')
		case isLower(c) || isDigit(c):
			cur = append(cur, c)
		default:
			flush()
		}
	}
	flush()
	s := strings.Join(words, "_")
	if s == "" {
		return "x"
	}
	if isDigit(s[0]) {
		s = "x_" + s
	}
	if s == "a" || s == "b" {
		s += "_"
	}
	return s
}

// perlString returns a single-quoted Perl string literal for s.
func perlString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + r.Replace(s) + "'"
}
