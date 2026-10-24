// Package rustcode generates Rust source for Burrow plugin functions.
//
// The generated main.rs is one file: a small JSON parser and writer, base64,
// the record structs, the failure type and the harness, followed by the body
// pulled in with include!. There are no crates (no serde) and no cargo; the
// sandbox runs rustc directly.
//
// Guarantees and limits of the body checks. The lint is a scan of the raw text
// (comments and strings included) with white space removed before the path,
// macro and attribute tokens are matched, so "std :: process" is caught. It is
// defense in depth. The crate attribute deny(unsafe_code) is enforced by the
// compiler, whatever the lint saw, and the one allow(unsafe_code) is a
// harness function the body cannot call into. What the lint cannot see: a
// path assembled with a use alias of an unlisted module, or a safe std call
// the lists do not name. The nonce lives only in a local variable of main, so
// a body cannot read it; the saved stdout can be reached by a path such as
// /dev/fd/3 when the lint is skipped, which can spoil a run (a second
// document) but not forge one. The container is the real boundary.
//
// Input decoding versus Go: unknown keys of a record input are ignored. A null
// for a non-optional value and a missing non-optional record field are decode
// errors here, whereas Go would produce a zero value; vector.Validate rejects
// such stored vectors, so the difference is unreachable for verified suites.
package rustcode

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/TeamGopher/burrow/contract"
)

type recField struct {
	Ident string // Rust field name, possibly r#kw
	JSON  string // contract field name
	Type  string // Rust type
}

type recDef struct {
	Name   string
	Fields []recField
}

// Types maps contract types to Rust types and collects the record structs.
// Records are numbered Rec1, Rec2, ... in first-appearance order (pre-order,
// depth first), one per distinct canonical record type.
type Types struct {
	index map[string]int // canonical type text -> index in recs
	recs  []*recDef
}

// NewTypes returns an empty registry.
func NewTypes() *Types { return &Types{index: map[string]int{}} }

// RustType returns the Rust type expression for a contract type, registering
// any record it contains.
func (ts *Types) RustType(t contract.Type) (string, error) {
	switch t.Kind {
	case contract.KindString:
		return "String", nil
	case contract.KindInt64:
		return "i64", nil
	case contract.KindFloat64:
		return "f64", nil
	case contract.KindBool:
		return "bool", nil
	case contract.KindBytes:
		return "Vec<u8>", nil
	case contract.KindList:
		return ts.wrap("Vec<", t.Elem)
	case contract.KindOptional:
		return ts.wrap("Option<", t.Elem)
	case contract.KindMap:
		if t.Key == nil || t.Key.Kind != contract.KindString {
			return "", errors.New("unsupported map key")
		}
		return ts.wrap("std::collections::BTreeMap<String, ", t.Elem)
	case contract.KindRecord:
		return ts.record(t)
	}
	return "", fmt.Errorf("unsupported type kind %d", t.Kind)
}

func (ts *Types) wrap(prefix string, elem *contract.Type) (string, error) {
	if elem == nil {
		return "", errors.New("unsupported type: missing element")
	}
	s, err := ts.RustType(*elem)
	if err != nil {
		return "", err
	}
	return prefix + s + ">", nil
}

func (ts *Types) record(t contract.Type) (string, error) {
	key := t.String()
	if i, ok := ts.index[key]; ok {
		return ts.recs[i].Name, nil
	}
	def := &recDef{Name: "Rec" + strconv.Itoa(len(ts.recs)+1)}
	ts.index[key] = len(ts.recs)
	ts.recs = append(ts.recs, def)
	fields := sortedFields(t.Fields)
	seen := map[string]bool{}
	for _, f := range fields {
		id := VarName(f.Name)
		if seen[id] {
			return "", fmt.Errorf("duplicate field %q", f.Name)
		}
		seen[id] = true
		ft, err := ts.RustType(f.Type)
		if err != nil {
			return "", err
		}
		def.Fields = append(def.Fields, recField{Ident: id, JSON: f.Name, Type: ft})
	}
	return def.Name, nil
}

func sortedFields(in []contract.Field) []contract.Field {
	fields := append([]contract.Field(nil), in...)
	for i := 1; i < len(fields); i++ {
		for j := i; j > 0 && fields[j].Name < fields[j-1].Name; j-- {
			fields[j], fields[j-1] = fields[j-1], fields[j]
		}
	}
	return fields
}

// Structs returns the Rust source of every registered record struct.
func (ts *Types) Structs() string {
	var b strings.Builder
	for _, r := range ts.recs {
		fmt.Fprintf(&b, "#[derive(Clone, Debug, PartialEq)]\npub struct %s {\n", r.Name)
		for _, f := range r.Fields {
			fmt.Fprintf(&b, "    pub %s: %s,\n", f.Ident, f.Type)
		}
		b.WriteString("}\n\n")
	}
	return b.String()
}

var scalarSuffix = map[contract.Kind]string{
	contract.KindString: "string", contract.KindInt64: "int64", contract.KindFloat64: "float64",
	contract.KindBool: "bool", contract.KindBytes: "bytes",
}

var collectionSuffix = map[contract.Kind]string{
	contract.KindList: "list", contract.KindOptional: "opt", contract.KindMap: "map",
}

// rustDecodeExpr returns a Rust expression for a function from &J to
// Result<T, String>: a plain function name for a scalar, a closure otherwise.
func (ts *Types) rustDecodeExpr(t contract.Type) (string, error) {
	if s, ok := scalarSuffix[t.Kind]; ok {
		return "burrow_dec_" + s, nil
	}
	if _, err := ts.RustType(t); err != nil {
		return "", err
	}
	if t.Kind == contract.KindRecord {
		name, _ := ts.RustType(t)
		var b strings.Builder
		fmt.Fprintf(&b, "|v: &J| -> Result<%s, String> { let o = burrow_dec_obj(v)?; Ok(%s { ", name, name)
		for i, f := range ts.recs[ts.index[t.String()]].Fields {
			ft := fieldType(t, f.JSON)
			inner, err := ts.rustDecodeExpr(ft)
			if err != nil {
				return "", err
			}
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%s: (%s)(burrow_field(o, %s))?", f.Ident, inner, strconv.Quote(f.JSON))
		}
		b.WriteString(" }) }")
		return b.String(), nil
	}
	inner, err := ts.rustDecodeExpr(*t.Elem)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("|v: &J| burrow_dec_%s(v, %s)", collectionSuffix[t.Kind], inner), nil
}

func fieldType(rec contract.Type, name string) contract.Type {
	for _, f := range rec.Fields {
		if f.Name == name {
			return f.Type
		}
	}
	return contract.Type{}
}

// rustEncodeExpr returns a Rust expression for a function from
// (&mut String, &T) to Result<(), String> that appends the JSON text of the
// value: a plain function name for a scalar, a closure otherwise.
func (ts *Types) rustEncodeExpr(t contract.Type) (string, error) {
	if s, ok := scalarSuffix[t.Kind]; ok {
		return "burrow_enc_" + s, nil
	}
	typ, err := ts.RustType(t)
	if err != nil {
		return "", err
	}
	if t.Kind == contract.KindRecord {
		var b strings.Builder
		fmt.Fprintf(&b, "|o: &mut String, x: &%s| -> Result<(), String> { ", typ)
		for i, f := range ts.recs[ts.index[t.String()]].Fields {
			inner, err := ts.rustEncodeExpr(fieldType(t, f.JSON))
			if err != nil {
				return "", err
			}
			sep := "{"
			if i > 0 {
				sep = ","
			}
			fmt.Fprintf(&b, "o.push_str(%s); (%s)(o, &x.%s)?; ", strconv.Quote(sep+strconv.Quote(f.JSON)+":"), inner, f.Ident)
		}
		b.WriteString("o.push('}'); Ok(()) }")
		return b.String(), nil
	}
	inner, err := ts.rustEncodeExpr(*t.Elem)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("|o: &mut String, x: &%s| burrow_enc_%s(o, x, %s)", typ, collectionSuffix[t.Kind], inner), nil
}

var rustKeywords = map[string]bool{}

func init() {
	for _, k := range strings.Fields(`as async await break const continue dyn else enum extern false fn for if impl in let loop match mod move mut pub ref
		return static struct trait true type unsafe use where while abstract become box do final macro override priv typeof unsized virtual yield try gen`) {
		rustKeywords[k] = true
	}
}

// snake converts a kebab-case, camelCase or snake_case contract name to lower
// snake case. Characters other than ASCII letters and digits separate words. A
// leading digit gets an x_ prefix and an empty result becomes x.
func snake(name string) string {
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
	return s
}

// VarName converts a contract name to a Rust identifier for a parameter or a
// record field. Keywords become raw identifiers (r#type); self, super and
// crate cannot be raw, so they get a trailing underscore.
func VarName(name string) string {
	s := snake(name)
	switch s {
	case "self", "super", "crate":
		return s + "_"
	}
	if rustKeywords[s] {
		return "r#" + s
	}
	return s
}

// FailConst returns the constant name for a failure kind, such as
// FAIL_MAX_ATTEMPTS for max_attempts.
func FailConst(kind string) string {
	return "FAIL_" + strings.ToUpper(snake(kind))
}
