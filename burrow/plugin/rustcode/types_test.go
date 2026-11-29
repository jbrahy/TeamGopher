package rustcode

import (
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func parse(t *testing.T, s string) contract.Type {
	t.Helper()
	typ, err := contract.ParseType(s)
	if err != nil {
		t.Fatalf("ParseType(%q): %v", s, err)
	}
	return typ
}

func TestRustTypeMap(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", "String"},
		{"int64", "i64"},
		{"float64", "f64"},
		{"bool", "bool"},
		{"bytes", "Vec<u8>"},
		{"list<string>", "Vec<String>"},
		{"optional<int64>", "Option<i64>"},
		{"map<string,bool>", "std::collections::BTreeMap<String, bool>"},
		{"map<string,list<bytes>>", "std::collections::BTreeMap<String, Vec<Vec<u8>>>"},
		{"record{b:int64,a:string}", "Rec1"},
		{"list<optional<record{id:int64,tags:list<string>}>>", "Vec<Option<Rec1>>"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			got, err := NewTypes().RustType(parse(t, tc.in))
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRustRecordsDeduplicatedAndNumbered(t *testing.T) {
	ts := NewTypes()
	for _, s := range []string{
		"record{x:record{y:bool},a:string}", // Rec1 outer, Rec2 inner (first appearance, depth first)
		"list<record{y:bool}>",              // Rec2 again
		"record{a:string,x:record{y:bool}}", // same canonical type as the first: Rec1
		"record{z:int64}",                   // Rec3
	} {
		if _, err := ts.RustType(parse(t, s)); err != nil {
			t.Fatal(err)
		}
	}
	got, _ := ts.RustType(parse(t, "list<record{y:bool}>"))
	if got != "Vec<Rec2>" {
		t.Errorf("got %q, want Vec<Rec2>", got)
	}
	s := ts.Structs()
	if strings.Count(s, "pub struct Rec") != 3 {
		t.Fatalf("want 3 structs:\n%s", s)
	}
	for _, want := range []string{
		"#[derive(Clone, Debug, PartialEq)]\npub struct Rec1 {\n    pub a: String,\n    pub x: Rec2,\n}",
		"pub struct Rec2 {\n    pub y: bool,\n}",
		"pub struct Rec3 {\n    pub z: i64,\n}",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("structs missing %q:\n%s", want, s)
		}
	}
	if strings.Index(s, "Rec1") > strings.Index(s, "Rec2") || strings.Index(s, "Rec2") > strings.Index(s, "Rec3") {
		t.Error("structs not in numbered order")
	}
}

func TestRustKeywordFields(t *testing.T) {
	ts := NewTypes()
	if _, err := ts.RustType(parse(t, "record{type:string,match:int64,self:bool,crate:bool,loop:bool,foo_bar:bool,async:bool}")); err != nil {
		t.Fatal(err)
	}
	s := ts.Structs()
	for _, want := range []string{"pub r#type: String", "pub r#match: i64", "pub self_: bool", "pub crate_: bool", "pub r#loop: bool", "pub foo_bar: bool", "pub r#async: bool"} {
		if !strings.Contains(s, want) {
			t.Errorf("structs missing %q:\n%s", want, s)
		}
	}
	enc, err := ts.rustEncodeExpr(parse(t, "record{type:string,match:int64,self:bool,crate:bool,loop:bool,foo_bar:bool,async:bool}"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(enc, `\"type\":"`) || !strings.Contains(enc, "&x.r#type") {
		t.Errorf("encode expr: %s", enc)
	}
}

func TestRustTypeErrors(t *testing.T) {
	str := contract.Type{Kind: contract.KindString}
	i := contract.Type{Kind: contract.KindInt64}
	tests := []struct {
		name string
		typ  contract.Type
		want string
	}{
		{"map key not string", contract.Type{Kind: contract.KindMap, Key: &i, Elem: &str}, "unsupported map key"},
		{"duplicate field", contract.Type{Kind: contract.KindRecord, Fields: []contract.Field{{Name: "a_b", Type: str}, {Name: "aB", Type: str}}}, "duplicate field"},
		{"missing elem", contract.Type{Kind: contract.KindList}, "missing element"},
		{"unknown kind", contract.Type{Kind: contract.Kind(99)}, "unsupported type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NewTypes().RustType(tc.typ)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestRustDecodeEncodeExprs(t *testing.T) {
	ts := NewTypes()
	typ := parse(t, "list<optional<record{a:int64,b:bytes}>>")
	dec, err := ts.rustDecodeExpr(typ)
	if err != nil {
		t.Fatal(err)
	}
	wantDec := `|v: &J| burrow_dec_list(v, |v: &J| burrow_dec_opt(v, |v: &J| -> Result<Rec1, String> { let o = burrow_dec_obj(v)?; Ok(Rec1 { a: (burrow_dec_int64)(burrow_field(o, "a"))?, b: (burrow_dec_bytes)(burrow_field(o, "b"))? }) }))`
	if dec != wantDec {
		t.Errorf("decode:\n got %s\nwant %s", dec, wantDec)
	}
	enc, err := ts.rustEncodeExpr(typ)
	if err != nil {
		t.Fatal(err)
	}
	wantEnc := `|o: &mut String, x: &Vec<Option<Rec1>>| burrow_enc_list(o, x, |o: &mut String, x: &Option<Rec1>| burrow_enc_opt(o, x, |o: &mut String, x: &Rec1| -> Result<(), String> { o.push_str("{\"a\":"); (burrow_enc_int64)(o, &x.a)?; o.push_str(",\"b\":"); (burrow_enc_bytes)(o, &x.b)?; o.push('}'); Ok(()) }))`
	if enc != wantEnc {
		t.Errorf("encode:\n got %s\nwant %s", enc, wantEnc)
	}
	for _, tc := range []struct{ in, dec, enc string }{
		{"string", "burrow_dec_string", "burrow_enc_string"},
		{"float64", "burrow_dec_float64", "burrow_enc_float64"},
		{"map<string,bool>", "|v: &J| burrow_dec_map(v, burrow_dec_bool)", "|o: &mut String, x: &std::collections::BTreeMap<String, bool>| burrow_enc_map(o, x, burrow_enc_bool)"},
	} {
		d, _ := NewTypes().rustDecodeExpr(parse(t, tc.in))
		e, _ := NewTypes().rustEncodeExpr(parse(t, tc.in))
		if d != tc.dec || e != tc.enc {
			t.Errorf("%s: got %q %q", tc.in, d, e)
		}
	}
}

func TestRustVarName(t *testing.T) {
	tests := []struct{ in, want string }{
		{"key", "key"},
		{"maxAttempts", "max_attempts"},
		{"kebab-case", "kebab_case"},
		{"HTTPServer", "http_server"},
		{"1st", "x_1st"},
		{"", "x"},
		{"type", "r#type"},
		{"fn", "r#fn"},
		{"yield", "r#yield"},
		{"self", "self_"},
		{"Self", "self_"},
		{"super", "super_"},
		{"crate", "crate_"},
	}
	for _, tc := range tests {
		if got := VarName(tc.in); got != tc.want {
			t.Errorf("VarName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestRustFailConst(t *testing.T) {
	for in, want := range map[string]string{"invalid_input": "FAIL_INVALID_INPUT", "not-found": "FAIL_NOT_FOUND", "maxTries": "FAIL_MAX_TRIES", "type": "FAIL_TYPE"} {
		if got := FailConst(in); got != want {
			t.Errorf("FailConst(%q) = %q, want %q", in, got, want)
		}
	}
}
