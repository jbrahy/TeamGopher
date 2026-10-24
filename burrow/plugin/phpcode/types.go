// Package phpcode generates PHP source for Burrow plugin functions.
package phpcode

import (
	"errors"
	"fmt"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// PhpType returns the PHP parameter type for a contract type. Lists, maps and
// records are all plain arrays.
func PhpType(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString, contract.KindBytes:
		return "string", nil
	case contract.KindInt64:
		return "int", nil
	case contract.KindFloat64:
		return "float", nil
	case contract.KindBool:
		return "bool", nil
	case contract.KindList:
		if err := checkElem(t.Elem); err != nil {
			return "", err
		}
		return "array", nil
	case contract.KindOptional:
		s, err := elemType(t.Elem)
		if err != nil {
			return "", err
		}
		return "?" + s, nil
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		if err := checkElem(t.Elem); err != nil {
			return "", err
		}
		return "array", nil
	case contract.KindRecord:
		for _, f := range t.Fields {
			if _, err := PhpType(f.Type); err != nil {
				return "", err
			}
		}
		return "array", nil
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func elemType(elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	return PhpType(*elem)
}

func checkElem(elem *contract.Type) error {
	_, err := elemType(elem)
	return err
}

// descriptor returns the PHP array literal the harness uses to decode and
// encode a type: a scalar name, or a nested array such as ['list', ['optional', 'int64']].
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
			parts = append(parts, fmt.Sprintf("[%s, %s]", phpString(f.Name), d))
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

// forbiddenVarSet holds the variable names (lower case, no dollar sign) that
// a parameter must avoid: those the lint rejects and $this.
var forbiddenVarSet = func() map[string]bool {
	m := map[string]bool{"this": true}
	for _, n := range forbiddenVars {
		m[n] = true
	}
	return m
}()

// VarName converts a kebab-case, camelCase or snake_case contract name to a
// PHP variable name (without the dollar sign) in lower snake case. Characters
// other than ASCII letters and digits separate words. A leading digit gets an
// x_ prefix, an empty result becomes x, and a name the body lint forbids or
// that PHP reserves ($this) gets a trailing underscore.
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
	if forbiddenVarSet[s] {
		s += "_"
	}
	return s
}

// phpString returns a single-quoted PHP string literal for s.
func phpString(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `'`, `\'`)
	return "'" + r.Replace(s) + "'"
}
