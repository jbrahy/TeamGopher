// Package gocode generates Go source for Burrow plugin functions.
package gocode

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

// GoType returns the Go type expression for a contract type.
func GoType(t contract.Type) (string, error) {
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
		return "[]byte", nil
	case contract.KindList:
		return wrap("[]", t.Elem)
	case contract.KindOptional:
		return wrap("*", t.Elem)
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		return wrap("map[string]", t.Elem)
	case contract.KindRecord:
		return recordType(t.Fields)
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func wrap(prefix string, elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	s, err := GoType(*elem)
	if err != nil {
		return "", err
	}
	return prefix + s, nil
}

func recordType(in []contract.Field) (string, error) {
	if len(in) == 0 {
		return "struct{}", nil // the empty record: the value {}
	}
	fields := append([]contract.Field(nil), in...)
	sort.Slice(fields, func(i, j int) bool { return fields[i].Name < fields[j].Name })
	seen := map[string]bool{}
	parts := make([]string, 0, len(fields))
	for _, f := range fields {
		name := Pascal(f.Name)
		if seen[name] {
			return "", fmt.Errorf("duplicate field %q", name)
		}
		seen[name] = true
		ft, err := GoType(f.Type)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf("%s %s `json:%q`", name, ft, f.Name))
	}
	return "struct{ " + strings.Join(parts, "; ") + " }", nil
}

// Pascal converts a snake_case, kebab-case or camelCase name to an exported
// Go identifier. Characters other than ASCII letters and digits separate
// words and are dropped. A leading digit, or an empty result, gets an X prefix.
func Pascal(name string) string {
	var b strings.Builder
	upper := true
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z':
			if upper {
				c -= 'a' - 'A'
			}
			b.WriteByte(c)
			upper = false
		case (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9'):
			b.WriteByte(c)
			upper = false
		default:
			upper = true
		}
	}
	s := b.String()
	if s == "" || (s[0] >= '0' && s[0] <= '9') {
		return "X" + s
	}
	return s
}

// FailConst returns the Go constant name for a failure kind, such as
// FailMaxAttemptsExceeded for max_attempts_exceeded.
func FailConst(kind string) string {
	return "Fail" + Pascal(kind)
}
