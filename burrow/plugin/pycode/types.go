// Package pycode generates Python source for Burrow plugin functions.
package pycode

import (
	"errors"
	"fmt"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// PyType returns the Python annotation for a contract type. A record is a
// plain dict whose keys are the contract field names.
func PyType(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return "str", nil
	case contract.KindInt64:
		return "int", nil
	case contract.KindFloat64:
		return "float", nil
	case contract.KindBool:
		return "bool", nil
	case contract.KindBytes:
		return "bytes", nil
	case contract.KindList:
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return "list[" + s + "]", nil
	case contract.KindOptional:
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return s + " | None", nil
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return "dict[str, " + s + "]", nil
	case contract.KindRecord:
		for _, f := range t.Fields {
			if _, err := PyType(f.Type); err != nil {
				return "", err
			}
		}
		return "dict", nil
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func elemType(elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	return PyType(*elem)
}

// descriptor returns the Python literal the harness uses to decode and encode
// a type: a scalar name, or a nested tuple such as ("list", ("optional", "int64")).
func descriptor(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return `"string"`, nil
	case contract.KindInt64:
		return `"int64"`, nil
	case contract.KindFloat64:
		return `"float64"`, nil
	case contract.KindBool:
		return `"bool"`, nil
	case contract.KindBytes:
		return `"bytes"`, nil
	case contract.KindList, contract.KindOptional:
		name := "list"
		if t.Kind == contract.KindOptional {
			name = "optional"
		}
		return wrapDescriptor(name, t.Elem)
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
			parts = append(parts, fmt.Sprintf("(%s, %s)", pyString(f.Name), d))
		}
		if len(parts) == 1 {
			parts[0] += ","
		}
		fields := "(" + strings.Join(parts, ", ") + ")"
		if len(parts) == 0 {
			fields = "()"
		}
		return `("record", ` + fields + ")", nil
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
	return fmt.Sprintf("(%q, %s)", name, d), nil
}

var pyKeywords = map[string]bool{
	"False": true, "None": true, "True": true, "and": true, "as": true, "assert": true, "async": true,
	"await": true, "break": true, "class": true, "continue": true, "def": true, "del": true, "elif": true,
	"else": true, "except": true, "finally": true, "for": true, "from": true, "global": true, "if": true,
	"import": true, "in": true, "is": true, "lambda": true, "nonlocal": true, "not": true, "or": true,
	"pass": true, "raise": true, "return": true, "try": true, "while": true, "with": true, "yield": true,
}

// Snake converts a kebab-case, camelCase or snake_case name to a Python
// identifier in lower snake case. Characters other than ASCII letters and
// digits separate words. A leading digit gets an x_ prefix, an empty result
// becomes x, and a Python keyword or a name the body lint forbids gets a
// trailing underscore.
func Snake(name string) string {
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
	if pyKeywords[s] || forbiddenSet[s] {
		s += "_"
	}
	return s
}

// pyString returns a Python string literal for s. A JSON string is one.
func pyString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
