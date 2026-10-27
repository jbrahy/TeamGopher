// Package contract parses language-neutral function contracts and derives intent keys.
package contract

import (
	"fmt"
	"sort"
	"strings"
)

// Kind identifies the shape of a Type.
type Kind int

// Type kinds.
const (
	KindString Kind = iota
	KindInt64
	KindFloat64
	KindBool
	KindBytes
	KindList
	KindMap
	KindOptional
	KindRecord
)

// Type is a node in the neutral type system. Elem is used by list, optional,
// and map (value); Key by map; Fields by record.
type Type struct {
	Kind   Kind
	Elem   *Type
	Key    *Type
	Fields []Field
}

// Field is a named member of a record type.
type Field struct {
	Name string
	Type Type
}

var scalarNames = map[Kind]string{
	KindString:  "string",
	KindInt64:   "int64",
	KindFloat64: "float64",
	KindBool:    "bool",
	KindBytes:   "bytes",
}

func (k Kind) isScalar() bool {
	_, ok := scalarNames[k]
	return ok
}

// String returns the canonical form of the type: no whitespace, lowercase
// keywords, record fields sorted by name.
func (t Type) String() string {
	var b strings.Builder
	t.write(&b)
	return b.String()
}

func (t Type) write(b *strings.Builder) {
	switch t.Kind {
	case KindList:
		b.WriteString("list<")
		t.Elem.write(b)
		b.WriteString(">")
	case KindOptional:
		b.WriteString("optional<")
		t.Elem.write(b)
		b.WriteString(">")
	case KindMap:
		b.WriteString("map<")
		t.Key.write(b)
		b.WriteString(",")
		t.Elem.write(b)
		b.WriteString(">")
	case KindRecord:
		fields := append([]Field(nil), t.Fields...)
		sort.Slice(fields, func(i, j int) bool { return fields[i].Name < fields[j].Name })
		b.WriteString("record{")
		for i, f := range fields {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString(f.Name)
			b.WriteString(":")
			f.Type.write(b)
		}
		b.WriteString("}")
	default:
		b.WriteString(scalarNames[t.Kind])
	}
}

// ParseType parses a type expression. Record fields in the result are sorted
// by name so that equal types compare equal. record{} (also with whitespace inside the braces) is the empty record,
// canonically "record{}", whose only value is the JSON object {}.
func ParseType(s string) (Type, error) {
	if len(s) > MaxTypeBytes {
		return Type{}, fmt.Errorf("type longer than %d bytes", MaxTypeBytes)
	}
	p := &typeParser{s: s}
	t, err := p.parseType()
	if err != nil {
		return Type{}, err
	}
	p.skipSpace()
	if p.pos != len(p.s) {
		return Type{}, fmt.Errorf("unexpected %q at offset %d", p.s[p.pos:], p.pos)
	}
	return t, nil
}

// Limits on a type expression, so a hostile contract cannot exhaust the stack.
const (
	// MaxTypeBytes is the longest accepted type string.
	MaxTypeBytes = 1024
	// MaxTypeDepth is the deepest accepted nesting of list, optional, map and record.
	MaxTypeDepth = 32
)

type typeParser struct {
	s     string
	pos   int
	depth int
}

func (p *typeParser) skipSpace() {
	for p.pos < len(p.s) {
		switch p.s[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

func (p *typeParser) expect(c byte) error {
	p.skipSpace()
	if p.pos >= len(p.s) || p.s[p.pos] != c {
		return fmt.Errorf("expected %q at offset %d", string(c), p.pos)
	}
	p.pos++
	return nil
}

func (p *typeParser) word() string {
	p.skipSpace()
	start := p.pos
	for p.pos < len(p.s) {
		c := p.s[p.pos]
		if c == '_' || (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			p.pos++
			continue
		}
		break
	}
	return p.s[start:p.pos]
}

func (p *typeParser) parseType() (Type, error) {
	start := p.pos
	w := p.word()
	if w == "" {
		return Type{}, fmt.Errorf("expected type at offset %d", p.pos)
	}
	switch strings.ToLower(w) {
	case "list", "optional", "map", "record":
		if p.depth >= MaxTypeDepth {
			return Type{}, fmt.Errorf("type nesting deeper than %d", MaxTypeDepth)
		}
		p.depth++
		defer func() { p.depth-- }()
	}
	switch kw := strings.ToLower(w); kw {
	case "string":
		return Type{Kind: KindString}, nil
	case "int64":
		return Type{Kind: KindInt64}, nil
	case "float64":
		return Type{Kind: KindFloat64}, nil
	case "bool":
		return Type{Kind: KindBool}, nil
	case "bytes":
		return Type{Kind: KindBytes}, nil
	case "list", "optional":
		if err := p.expect('<'); err != nil {
			return Type{}, err
		}
		elem, err := p.parseType()
		if err != nil {
			return Type{}, err
		}
		if err := p.expect('>'); err != nil {
			return Type{}, err
		}
		k := KindList
		if kw == "optional" {
			k = KindOptional
		}
		return Type{Kind: k, Elem: &elem}, nil
	case "map":
		if err := p.expect('<'); err != nil {
			return Type{}, err
		}
		keyPos := p.pos
		key, err := p.parseType()
		if err != nil {
			return Type{}, err
		}
		if !key.Kind.isScalar() {
			return Type{}, fmt.Errorf("map key at offset %d must be a scalar type", keyPos)
		}
		if err := p.expect(','); err != nil {
			return Type{}, err
		}
		elem, err := p.parseType()
		if err != nil {
			return Type{}, err
		}
		if err := p.expect('>'); err != nil {
			return Type{}, err
		}
		return Type{Kind: KindMap, Key: &key, Elem: &elem}, nil
	case "record":
		return p.parseRecord()
	default:
		return Type{}, fmt.Errorf("unknown type %q at offset %d", w, start)
	}
}

func (p *typeParser) parseRecord() (Type, error) {
	if err := p.expect('{'); err != nil {
		return Type{}, err
	}
	// record{} (any whitespace between the braces) is the empty record: no fields, the value {}.
	p.skipSpace()
	if p.pos < len(p.s) && p.s[p.pos] == '}' {
		p.pos++
		return Type{Kind: KindRecord}, nil
	}
	var fields []Field
	seen := map[string]bool{}
	for {
		p.skipSpace()
		namePos := p.pos
		name := p.word()
		if !validName(name) {
			return Type{}, fmt.Errorf("invalid field name %q at offset %d", name, namePos)
		}
		if seen[name] {
			return Type{}, fmt.Errorf("duplicate field %q at offset %d", name, namePos)
		}
		seen[name] = true
		if err := p.expect(':'); err != nil {
			return Type{}, err
		}
		ft, err := p.parseType()
		if err != nil {
			return Type{}, err
		}
		fields = append(fields, Field{Name: name, Type: ft})
		p.skipSpace()
		if p.pos < len(p.s) && p.s[p.pos] == ',' {
			p.pos++
			continue
		}
		break
	}
	if err := p.expect('}'); err != nil {
		return Type{}, err
	}
	sort.Slice(fields, func(i, j int) bool { return fields[i].Name < fields[j].Name })
	return Type{Kind: KindRecord, Fields: fields}, nil
}

func validName(n string) bool {
	if n == "" || n[0] < 'a' || n[0] > 'z' {
		return false
	}
	for i := 1; i < len(n); i++ {
		c := n[i]
		if c != '_' && (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
