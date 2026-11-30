// Package tscode generates TypeScript source for Burrow plugin functions. The
// runtime is Deno, which type-checks TypeScript and also runs plain JavaScript.
package tscode

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// TSType returns the TypeScript type for a contract type. int64 and float64 are
// both number, bytes is Uint8Array, an optional is T | null, a map is
// Record<string, T> and a record is an object type keyed by the contract field
// names (the empty record is Record<string, never>).
func TSType(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return "string", nil
	case contract.KindInt64, contract.KindFloat64:
		return "number", nil
	case contract.KindBool:
		return "boolean", nil
	case contract.KindBytes:
		return "Uint8Array", nil
	case contract.KindList:
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		if strings.Contains(s, " | ") {
			return "Array<" + s + ">", nil
		}
		return s + "[]", nil
	case contract.KindOptional:
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return s + " | null", nil
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return "Record<string, " + s + ">", nil
	case contract.KindRecord:
		if len(t.Fields) == 0 {
			return "Record<string, never>", nil
		}
		parts := make([]string, 0, len(t.Fields))
		for _, f := range t.Fields {
			s, err := TSType(f.Type)
			if err != nil {
				return "", err
			}
			parts = append(parts, tsKey(f.Name)+": "+s)
		}
		return "{ " + strings.Join(parts, "; ") + " }", nil
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func elemType(elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	return TSType(*elem)
}

var identRe = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]*$`)

// tsKey returns a record field name as an object type key: the name itself when
// it is an identifier, otherwise a quoted string.
func tsKey(name string) string {
	if identRe.MatchString(name) {
		return name
	}
	return strconv.Quote(name)
}

// descriptor returns the value the harness uses to decode and encode a type,
// marshaled to JSON: a scalar name, or a nested array such as
// ["list", ["optional", "int64"]] or ["record", [["a", "string"]]].
func descriptor(t contract.Type) (any, error) {
	switch t.Kind {
	case contract.KindString:
		return "string", nil
	case contract.KindInt64:
		return "int64", nil
	case contract.KindFloat64:
		return "float64", nil
	case contract.KindBool:
		return "bool", nil
	case contract.KindBytes:
		return "bytes", nil
	case contract.KindList, contract.KindOptional:
		name := "list"
		if t.Kind == contract.KindOptional {
			name = "optional"
		}
		return wrapDescriptor(name, t.Elem)
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return nil, errors.New("unsupported map key")
		}
		return wrapDescriptor("map", t.Elem)
	case contract.KindRecord:
		fields := make([]any, 0, len(t.Fields))
		for _, f := range t.Fields {
			d, err := descriptor(f.Type)
			if err != nil {
				return nil, err
			}
			fields = append(fields, []any{f.Name, d})
		}
		return []any{"record", fields}, nil
	}
	return nil, fmt.Errorf("unsupported type kind %d", t.Kind)
}

func wrapDescriptor(name string, elem *contract.Type) (any, error) {
	if elem == nil {
		return nil, errors.New("unsupported type: missing element")
	}
	d, err := descriptor(*elem)
	if err != nil {
		return nil, err
	}
	return []any{name, d}, nil
}

// reservedWords are the JavaScript and TypeScript words a parameter may not be named.
var reservedWords = map[string]bool{
	"break": true, "case": true, "catch": true, "class": true, "const": true, "continue": true, "debugger": true,
	"default": true, "delete": true, "do": true, "else": true, "enum": true, "export": true, "extends": true,
	"false": true, "finally": true, "for": true, "function": true, "if": true, "import": true, "in": true,
	"instanceof": true, "new": true, "null": true, "return": true, "super": true, "switch": true, "this": true,
	"throw": true, "true": true, "try": true, "typeof": true, "var": true, "void": true, "while": true,
	"with": true, "yield": true, "let": true, "static": true, "implements": true, "interface": true,
	"package": true, "private": true, "protected": true, "public": true, "await": true, "async": true,
	"any": true, "undefined": true, "NaN": true, "Infinity": true, "run": true,
}

// Camel converts a kebab-case, camelCase or snake_case name to a TypeScript
// identifier in lower camel case. Characters other than ASCII letters and digits
// separate words. A leading digit gets an x prefix, an empty result becomes x,
// and a reserved word or a name the body lint forbids gets a trailing underscore.
func Camel(name string) string {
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
	var b strings.Builder
	for i, w := range words {
		if i > 0 {
			w = strings.ToUpper(w[:1]) + w[1:]
		}
		b.WriteString(w)
	}
	s := b.String()
	if s == "" {
		return "x"
	}
	if isDigit(s[0]) {
		s = "x" + s
	}
	if reservedWords[s] || forbiddenSet[s] {
		s += "_"
	}
	return s
}
