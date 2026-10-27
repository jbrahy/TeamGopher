package vector

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func mustType(t *testing.T, s string) contract.Type {
	t.Helper()
	ty, err := contract.ParseType(s)
	if err != nil {
		t.Fatal(err)
	}
	return ty
}

func TestCheckShape(t *testing.T) {
	const rec = `record{a:int64,b:optional<string>}`
	tests := []struct {
		name    string
		typ     string
		val     string
		wantErr string // empty means valid
	}{
		{"string ok", "string", `"x"`, ""},
		{"string empty ok", "string", `""`, ""},
		{"string got number", "string", `1`, "want string, got number"},
		{"string got null", "string", `null`, "null for non-optional string"},
		{"int ok", "int64", `-42`, ""},
		{"int at limit", "int64", `9007199254740992`, ""},
		{"int over limit", "int64", `9007199254740993`, "exceeds 2^53"},
		{"int beyond int64", "int64", `18446744073709551617`, "exceeds 2^53"},
		{"int fraction", "int64", `1.5`, "without fraction or exponent"},
		{"int 1.0", "int64", `1.0`, "without fraction or exponent"},
		{"int exponent", "int64", `1e2`, "without fraction or exponent"},
		{"int got string", "int64", `"1"`, "want integer, got string"},
		{"float ok", "float64", `1.5e3`, ""},
		{"float int literal ok", "float64", `2`, ""},
		{"float got string", "float64", `"1.5"`, "want number, got string"},
		{"bool true", "bool", `true`, ""},
		{"bool false", "bool", `false`, ""},
		{"bool got string", "bool", `"true"`, "want boolean, got string"},
		{"bool got 1", "bool", `1`, "want boolean, got number"},
		{"bytes ok", "bytes", `"aGk="`, ""},
		{"bytes empty ok", "bytes", `""`, ""},
		{"bytes unpadded", "bytes", `"aGk"`, "padded standard base64"},
		{"bytes url alphabet", "bytes", `"__8="`, "padded standard base64"},
		{"bytes got number", "bytes", `1`, "want base64 string"},
		{"list ok", "list<int64>", `[1,2]`, ""},
		{"list empty ok", "list<int64>", `[]`, ""},
		{"list got object", "list<int64>", `{}`, "want array, got object"},
		{"list bad element", "list<int64>", `[1,"x"]`, "at $[1]: want integer, got string"},
		{"map ok", "map<string,bool>", `{"a":true}`, ""},
		{"map bad value", "map<string,bool>", `{"a":1}`, "at $.a: want boolean"},
		{"map got array", "map<string,bool>", `[]`, "want object, got array"},
		{"map non-string key", "map<int64,bool>", `{"1":true}`, "map key type int64 is unsupported"},
		{"optional null", "optional<string>", `null`, ""},
		{"optional value", "optional<string>", `"x"`, ""},
		{"optional bad value", "optional<string>", `1`, "want string"},
		{"empty record ok", "record{}", `{}`, ""},
		{"empty record ok with space", "record{}", `{ }`, ""},
		{"empty record null", "record{}", `null`, "null for non-optional record"},
		{"empty record array", "record{}", `[]`, "want object, got array"},
		{"empty record string", "record{}", `""`, "want object, got string"},
		{"empty record number", "record{}", `0`, "want object, got number"},
		{"empty record bool", "record{}", `false`, "want object, got boolean"},
		{"empty record with a field", "record{}", `{"a":1}`, `unexpected field "a"`},
		{"empty record with a null field", "record{}", `{"a":null}`, `unexpected field "a"`},
		{"optional empty record null", "optional<record{}>", `null`, ""},
		{"optional empty record value", "optional<record{}>", `{}`, ""},
		{"optional empty record with field", "optional<record{}>", `{"a":1}`, `unexpected field "a"`},
		{"list of empty records", "list<record{}>", `[{},{}]`, ""},
		{"list of empty records bad", "list<record{}>", `[{},null]`, "at $[1]: null for non-optional record"},
		{"list of empty records field", "list<record{}>", `[{},{"x":1}]`, `at $[1]: unexpected field "x"`},
		{"map of empty records", "map<string,record{}>", `{"a":{}}`, ""},
		{"map of empty records bad", "map<string,record{}>", `{"a":[]}`, "at $.a: want object, got array"},
		{"record with an empty record field", "record{a:record{},b:int64}", `{"a":{},"b":1}`, ""},
		{"record with an empty record field missing", "record{a:record{},b:int64}", `{"b":1}`, `missing field "a"`},
		{"record with an empty record field null", "record{a:record{},b:int64}", `{"a":null,"b":1}`, "at $.a: null for non-optional record"},
		{"record ok", rec, `{"a":1,"b":null}`, ""},
		{"record ok with value", rec, `{"a":1,"b":"x"}`, ""},
		{"record missing field", rec, `{"a":1}`, `missing field "b"`},
		{"record extra field", rec, `{"a":1,"b":null,"c":2}`, `unexpected field "c"`},
		{"record null required", rec, `{"a":null,"b":null}`, "at $.a: null for non-optional int64"},
		{"record got array", rec, `[]`, "want object, got array"},
		{"nested path", "list<map<string,list<" + rec + ">>>", `[{"k":[{"a":1,"b":null},{"a":"x","b":null}]}]`, "at $[0].k[1].a: want integer, got string"},
		{"nested ok", "list<map<string,list<" + rec + ">>>", `[{"k":[{"a":1,"b":null}]}]`, ""},
		{"nested int over limit", "list<list<int64>>", `[[1,[2]]]`, "at $[0][1]: want integer, got array"},
		{"nested 2^53 in record", rec, `{"a":9007199254740993,"b":null}`, "at $.a: integer 9007199254740993 exceeds 2^53"},
		{"trailing data", "string", `"a" "b"`, "trailing data"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := checkShape(json.RawMessage(tt.val), mustType(t, tt.typ))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
			if strings.HasSuffix(err.Error(), ".") {
				t.Errorf("message %q ends with a period", err)
			}
		})
	}
}

func TestValidateShapeMessageNamesVectorAndIndex(t *testing.T) {
	s := validSuite()
	s[1].Input = raws(`""`, `"ten"`)
	err := s.Validate(testContract())
	if err == nil {
		t.Fatal("want error")
	}
	for _, want := range []string{`vectors[1]`, `"edge"`, `input[1]`, `at $`, `want integer`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	s = validSuite()
	s[0].Expect.Output = raws(`"42"`)
	err = s.Validate(testContract())
	if err == nil || !strings.Contains(err.Error(), "output[0]") {
		t.Errorf("err = %v, want output[0]", err)
	}
}

func TestValidateRejectsUnparseableContractType(t *testing.T) {
	c := testContract()
	c.Inputs[0].Type = "nope"
	if err := validSuite().Validate(c); err == nil {
		t.Fatal("want error")
	}
}

func TestShippedVectorsStillValidate(t *testing.T) {
	cf, err := os.Open(filepath.Join("..", "examples", "hmac", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer cf.Close()
	c, err := contract.Load(cf)
	if err != nil {
		t.Fatal(err)
	}
	vf, err := os.Open(filepath.Join("..", "examples", "hmac", "vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	defer vf.Close()
	s, err := Load(vf)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(c); err != nil {
		t.Fatalf("hmac vectors: %v", err)
	}
}

func TestValidateRejectsUnmatchableExpected(t *testing.T) {
	tests := []struct {
		name    string
		typ     string
		val     string
		wantErr string // empty means valid
	}{
		{"float overflow", "float64", `1e400`, "overflows float64"},
		{"float negative overflow", "float64", `-1e400`, "overflows float64"},
		{"float max ok", "float64", `1.7976931348623157e308`, ""},
		{"float underflow ok", "float64", `1e-400`, ""},
		{"float negative zero ok", "float64", `-0`, ""},
		{"int negative zero", "int64", `-0`, "negative zero"},
		{"int zero ok", "int64", `0`, ""},
		{"bytes trailing bits", "bytes", `"aGl="`, "not canonical base64"},
		{"bytes newline", "bytes", `"aGk=\n"`, "not canonical base64"},
		{"bytes canonical ok", "bytes", `"aGk="`, ""},
		{"exact 1e20 digits", "float64", `100000000000000000000`, ""},
		{"exact 2^53", "float64", `9007199254740992`, ""},
		{"exact 1e21 digits", "float64", `1000000000000000000000`, ""},
		{"exact zero", "float64", `0`, ""},
		{"exact negative", "float64", `-5`, ""},
		{"inexact 1e23 digits", "float64", `100000000000000000000000`, "integer literal not exactly representable as float64"},
		{"inexact big", "float64", `123456789012345678901234567890`, "integer literal not exactly representable as float64"},
		{"inexact in list", "list<float64>", `[1,100000000000000000000000]`, "at $[1]: integer literal not exactly representable as float64"},
		{"inexact in record", "record{a:float64}", `{"a":123456789012345678901234567890}`, "at $.a: integer literal not exactly representable as float64"},
		{"exact in record", "record{a:float64}", `{"a":1000000000000000000000}`, ""},
		{"too many digits", "float64", strings.Repeat("9", 401), "longer than 400 characters"},
		{"inexact decimal point ok", "float64", `100000000000000000000000.0`, ""},
		{"bytes in map", "map<string,bytes>", `{"k":"aGl="}`, "at $.k: bytes value is not canonical base64"},
		{"bytes in record", "record{b:bytes}", `{"b":"aGl="}`, "at $.b: bytes value is not canonical base64"},
		{"int -0 in list", "list<int64>", `[1,-0]`, "at $[1]: int64 value -0 is negative zero"},
		{"int -0 in record", "record{n:int64}", `{"n":-0}`, "at $.n: int64 value -0 is negative zero"},
		{"nested overflow", "list<float64>", `[1,1e400]`, "at $[1]: float64 value 1e400 overflows float64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c := contract.Contract{Verb: "Get", Object: "Value", Inputs: []contract.Param{{Name: "x", Type: "string"}},
				Outputs: []string{tt.typ}}
			s := Suite{{Name: "only", Category: "happy", Input: raws(`"a"`), Expect: Expect{Output: raws(tt.val)}}}
			err := s.Validate(c)
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
			for _, want := range []string{`vectors[0]`, `"only"`, `output[0]`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
		})
	}
}

func TestInputsAreNotHeldToExpectedRules(t *testing.T) {
	if err := checkShape(json.RawMessage(`-0`), mustType(t, "int64")); err != nil {
		t.Fatalf("input -0: %v", err)
	}
	if err := checkShape(json.RawMessage(`"aGl="`), mustType(t, "bytes")); err != nil {
		t.Fatalf("input non-canonical bytes: %v", err)
	}
}

func TestWalkShapeBoundsValueDepth(t *testing.T) {
	ty := contract.Type{Kind: contract.KindString}
	var v any = "x"
	for i := 0; i < 70; i++ {
		ty = contract.Type{Kind: contract.KindList, Elem: &ty}
		v = []any{v}
	}
	err := walkShape(v, ty, false, 0)
	if err == nil || !strings.Contains(err.Error(), "value nesting deeper than 64") {
		t.Fatalf("err = %v", err)
	}
}
