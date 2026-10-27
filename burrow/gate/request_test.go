package gate

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func testContract() contract.Contract {
	return contract.Contract{
		Verb: "Clamp", Object: "Number.Range",
		Inputs:   []contract.Param{{Name: "value", Type: "int64"}, {Name: "low", Type: "int64"}},
		Outputs:  []string{"int64"},
		Failures: []string{"invalid_input"},
	}
}

func okVectors() string {
	return `[{"input":[1,2],"expect":{"output":[2]}},{"input":[5,9],"expect":{"failure":"invalid_input"}}]`
}

func mustInvalid(t *testing.T, c contract.Contract, raw string, want string) {
	t.Helper()
	_, err := PrepareVectors(c, json.RawMessage(raw))
	if err == nil {
		t.Fatalf("want error containing %q, got none", want)
	}
	if !errors.Is(err, ErrInvalid) {
		t.Fatalf("error %v does not wrap ErrInvalid", err)
	}
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("error %q lacks %q", err, want)
	}
}

func TestPrepareVectorsDefaults(t *testing.T) {
	s, err := PrepareVectors(testContract(), json.RawMessage(okVectors()))
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 2 {
		t.Fatalf("got %d vectors", len(s))
	}
	if s[0].Name != "v0" || s[1].Name != "v1" {
		t.Fatalf("names %q %q", s[0].Name, s[1].Name)
	}
	if s[0].Category != "happy" || s[1].Category != "failure" {
		t.Fatalf("categories %q %q", s[0].Category, s[1].Category)
	}
	given := `[{"name":"a","category":"edge","input":[1,2],"expect":{"output":[2]}},{"input":[5,9],"expect":{"failure":"invalid_input"}}]`
	s, err = PrepareVectors(testContract(), json.RawMessage(given))
	if err != nil {
		t.Fatal(err)
	}
	if s[0].Name != "a" || s[0].Category != "edge" || s[1].Name != "v1" {
		t.Fatalf("given values not kept: %+v", s)
	}
}

func TestPrepareVectorsCaps(t *testing.T) {
	c := testContract()
	one := `{"input":[1,2],"expect":{"output":[2]}}`
	many := make([]string, MaxVectors+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"name":"n%d","input":[1,2],"expect":{"output":[2]}}`, i)
	}
	mustInvalid(t, c, "["+strings.Join(many, ",")+"]", "vectors")
	// exactly the cap is fine on count (needs a failure vector too, so swap the last one)
	many = many[:MaxVectors-1]
	many = append(many, `{"name":"f","input":[5,9],"expect":{"failure":"invalid_input"}}`)
	if _, err := PrepareVectors(c, json.RawMessage("["+strings.Join(many, ",")+"]")); err != nil {
		t.Fatalf("64 vectors rejected: %v", err)
	}
	big := `{"name":"` + strings.Repeat("x", MaxVectorBytes) + `","input":[1,2],"expect":{"output":[2]}}`
	mustInvalid(t, c, "["+big+","+one+"]", "bytes")
	// total over the cap with each vector under its own cap
	pad := `{"name":"` + strings.Repeat("y", MaxVectorBytes-200) + `%d","input":[1,2],"expect":{"output":[2]}}`
	var parts []string
	for i := 0; len(strings.Join(parts, ",")) <= MaxVectorsBytes; i++ {
		parts = append(parts, fmt.Sprintf(pad, i))
	}
	if len(parts) > MaxVectors {
		t.Fatalf("test setup needs %d vectors", len(parts))
	}
	mustInvalid(t, c, "["+strings.Join(parts, ",")+"]", "bytes")
	mustInvalid(t, c, `[]`, "vector")
	mustInvalid(t, c, `null`, "vector")
	mustInvalid(t, c, ``, "vector")
	mustInvalid(t, c, `{"input":[]}`, "vectors")
	mustInvalid(t, c, okVectors()+` []`, "trailing")
}

func TestPrepareVectorsValidates(t *testing.T) {
	c := testContract()
	mustInvalid(t, c, `[{"input":[1],"expect":{"output":[2]}},`+`{"input":[5,9],"expect":{"failure":"invalid_input"}}]`, "input count")
	mustInvalid(t, c, `[{"input":["1",2],"expect":{"output":[2]}},`+`{"input":[5,9],"expect":{"failure":"invalid_input"}}]`, "input[0]")
	mustInvalid(t, c, `[{"input":[1,2],"expect":{"output":[2]}},{"input":[5,9],"expect":{"failure":"nope"}}]`, "failure")
	mustInvalid(t, c, `[{"input":[1,2],"expect":{"output":[2]}},{"input":[5,9],"expect":{"failure":"Invalid_Input"}}]`, "failure")
	mustInvalid(t, c, `[{"name":"a","input":[1,2],"expect":{"output":[2]}},{"name":"a","input":[5,9],"expect":{"failure":"invalid_input"}}]`, "duplicated")
	mustInvalid(t, c, `[{"input":[1,2],"expect":{"output":[2]}}]`, "failure vector")
	mustInvalid(t, c, `[{"input":[1,2],"expect":{"output":[2]},"extra":1}]`, "extra")

	b := contract.Contract{Verb: "Echo", Object: "Bytes.Value", Inputs: []contract.Param{{Name: "b", Type: "bytes"}}, Outputs: []string{"bytes"}}
	mustInvalid(t, b, `[{"input":["AQ"],"expect":{"output":["AQ=="]}}]`, "input[0]")
	mustInvalid(t, b, `[{"input":["AQ=="],"expect":{"output":["AQ"]}}]`, "output[0]")
	if _, err := PrepareVectors(b, json.RawMessage(`[{"input":["AQ=="],"expect":{"output":["AQ=="]}}]`)); err != nil {
		t.Fatal(err)
	}
}

func TestParsePin(t *testing.T) {
	h := strings.Repeat("ab12", 16)
	id := "number/range/clamp@" + h
	v := "bv1-" + strings.Repeat("0f", 32)
	p, err := ParsePin(id, v)
	if err != nil {
		t.Fatal(err)
	}
	if p.ID != id || p.Version != v {
		t.Fatalf("pin %+v", p)
	}
	bad := []struct{ id, v string }{
		{"number/range/clamp@" + h[:12], v},
		{"number/range/clamp@" + strings.ToUpper(h), v},
		{id, "bv1-" + strings.ToUpper(strings.Repeat("0f", 32))},
		{id, "bv2-" + strings.Repeat("0f", 32)},
		{id, "bv1-" + strings.Repeat("0f", 31)},
		{id, ""},
		{"", v},
		{"number/../clamp@" + h, v},
		{"number/ra nge/clamp@" + h, v},
		{"/number/clamp@" + h, v},
		{"number//clamp@" + h, v},
		{"number/clamp@" + h + "\n", v},
		{id, v + "\n"},
		{"clamp@" + h, v},
	}
	for _, b := range bad {
		if _, err := ParsePin(b.id, b.v); err == nil || !errors.Is(err, ErrInvalid) {
			t.Errorf("ParsePin(%q, %q) = %v, want ErrInvalid", b.id, b.v, err)
		}
	}
}

func TestPrepareVectorsInputStrictness(t *testing.T) {
	mk := func(typ, in, out string) (contract.Contract, string) {
		c := contract.Contract{Verb: "Echo", Object: "Value.Thing", Inputs: []contract.Param{{Name: "a", Type: typ}}, Outputs: []string{"bool"}}
		return c, `[{"input":[` + in + `],"expect":{"output":[` + out + `]}}]`
	}
	for _, tc := range []struct{ typ, in string }{
		{"float64", `1e400`},
		{"float64", `-1e999`},
		{"list<float64>", `[1,1e400]`},
		{"optional<float64>", `1e400`},
		{"int64", `-0`},
		{"list<int64>", `[1,-0]`},
		{"int64", `1e1`},
		{"bytes", `"AR=="`},
		{"bytes", `"AQ"`},
		{"bytes", `"AQ==\n"`},
		{"bytes", `"AQ ="`},
		{"bytes", `"_-8="`},
		{"map<string,bytes>", `{"k":"AR=="}`},
		{"list<optional<bytes>>", `["AQ==","AR=="]`},
	} {
		c, raw := mk(tc.typ, tc.in, `true`)
		if _, err := PrepareVectors(c, json.RawMessage(raw)); err == nil || !errors.Is(err, ErrInvalid) {
			t.Errorf("%s %s accepted: %v", tc.typ, tc.in, err)
		}
	}
	for _, tc := range []struct{ typ, in string }{
		{"float64", `1.5e300`},
		{"float64", `-0`},
		{"float64", `9007199254740993`},
		{"int64", `0`},
		{"int64", `-9007199254740992`},
		{"bytes", `"AQ=="`},
		{"bytes", `""`},
		{"optional<bytes>", `null`},
		{"list<bytes>", `["AQI=","/+8="]`},
	} {
		c, raw := mk(tc.typ, tc.in, `true`)
		if _, err := PrepareVectors(c, json.RawMessage(raw)); err != nil {
			t.Errorf("%s %s rejected: %v", tc.typ, tc.in, err)
		}
	}
}

func TestPrepareVectorsDefaultNamesAvoidGiven(t *testing.T) {
	c := testContract()
	raw := `[{"name":"v1","input":[1,2],"expect":{"output":[2]}},{"input":[3,4],"expect":{"output":[4]}},{"input":[5,9],"expect":{"failure":"invalid_input"}}]`
	s, err := PrepareVectors(c, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if s[0].Name != "v1" || s[1].Name != "v2" || s[2].Name != "v3" {
		t.Fatalf("names %q %q %q", s[0].Name, s[1].Name, s[2].Name)
	}
}

func TestPrepareVectorsRejectsAmbiguousKeys(t *testing.T) {
	c := testContract()
	good := `{"input":[1,2],"expect":{"output":[2]}}`
	f := `{"input":[5,9],"expect":{"failure":"invalid_input"}}`
	mustInvalid(t, c, `[{"INPUT":[1,2],"expect":{"output":[2]}},`+f+`]`, "INPUT")
	mustInvalid(t, c, `[{"input":[1,2],"Expect":{"output":[2]}},`+f+`]`, "Expect")
	mustInvalid(t, c, `[{"input":[1,2],"expect":{"Output":[2]}},`+f+`]`, "Output")
	mustInvalid(t, c, `[{"input":[1,2],"input":[3,4],"expect":{"output":[2]}},`+f+`]`, "duplicate")
	mustInvalid(t, c, `[{"input":[1,2],"expect":{"output":[2],"output":[3]}},`+f+`]`, "duplicate")
	mustInvalid(t, c, `[{"name":"a","name":"b","input":[1,2],"expect":{"output":[2]}},`+f+`]`, "duplicate")
	rc := contract.Contract{Verb: "Echo", Object: "Value.Thing", Inputs: []contract.Param{{Name: "a", Type: "record{x:int64}"}}, Outputs: []string{"bool"}}
	mustInvalid(t, rc, `[{"input":[{"x":1,"x":2}],"expect":{"output":[true]}}]`, "duplicate")
	if _, err := PrepareVectors(c, json.RawMessage(`[`+good+`,`+f+`]`)); err != nil {
		t.Fatal(err)
	}
}

// A NUL (U+0000) anywhere in the vectors or the contract cannot be stored in the trail's jsonb, so it is refused up
// front as an invalid request rather than failing the trail write.
func TestPrepareVectorsRejectsNUL(t *testing.T) {
	for name, raw := range map[string]string{
		"name":           `[{"name":"a\u0000","input":[1,2],"expect":{"output":[2]}}]`,
		"category":       `[{"category":"edge\u0000","input":[1,2],"expect":{"output":[2]}}]`,
		"failure":        `[{"input":[1,2],"expect":{"failure":"invalid_input\u0000"}}]`,
		"string input":   `[{"input":["a\u0000b"],"expect":{"output":[0]}}]`,
		"record key":     `[{"input":[{"a\u0000":1}],"expect":{"output":[0]}}]`,
		"unknown nested": `[{"input":[[{"x":"\u0000"}]],"expect":{"output":[0]}}]`,
	} {
		t.Run(name, func(t *testing.T) {
			c := testContract()
			if name != "name" && name != "category" && name != "failure" {
				c = contract.Contract{Verb: "Count", Object: "Text.Words",
					Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"int64"}}
			}
			mustInvalid(t, c, raw, "NUL")
		})
	}
	// An escaped backslash before u0000 is the six characters \u0000, not a NUL, and is accepted.
	words := contract.Contract{Verb: "Count", Object: "Text.Words",
		Inputs: []contract.Param{{Name: "text", Type: "string"}}, Outputs: []string{"int64"}}
	if _, err := PrepareVectors(words, json.RawMessage(`[{"input":["\\u0000"],"expect":{"output":[1]}}]`)); err != nil {
		t.Fatalf("escaped backslash refused: %v", err)
	}
	c := testContract()
	c.Inputs[0].Name = "val\x00ue"
	mustInvalid(t, c, okVectors(), "NUL")
}

func emptyRecordContract() contract.Contract {
	return contract.Contract{Verb: "Log", Object: "Log.Line", Inputs: []contract.Param{{Name: "text", Type: "string"}},
		Outputs: []string{"record{}"}, Failures: []string{"too_long"}}
}

// A contract with record{} as its output takes vectors whose expected output is the object {}.
func TestPrepareVectorsEmptyRecordOutput(t *testing.T) {
	c := emptyRecordContract()
	s, err := PrepareVectors(c, json.RawMessage(`[{"input":["hello"],"expect":{"output":[{}]}},{"input":["x"],"expect":{"output":[{ }]}},{"input":["y"],"expect":{"failure":"too_long"}}]`))
	if err != nil {
		t.Fatal(err)
	}
	if len(s) != 3 || string(s[0].Expect.Output[0]) != "{}" {
		t.Fatalf("suite %+v", s)
	}
	for name, raw := range map[string]string{
		"null":           `[{"input":["a"],"expect":{"output":[null]}}]`,
		"array":          `[{"input":["a"],"expect":{"output":[[]]}}]`,
		"object":         `[{"input":["a"],"expect":{"output":[{"ok":true}]}}]`,
		"string":         `[{"input":["a"],"expect":{"output":[""]}}]`,
		"number":         `[{"input":["a"],"expect":{"output":[0]}}]`,
		"no output":      `[{"input":["a"],"expect":{"output":[]}}]`,
		"two outputs":    `[{"input":["a"],"expect":{"output":[{},{}]}}]`,
		"empty vs field": `[{"input":["a"],"expect":{"output":[{"a":null}]}}]`,
	} {
		if _, err := PrepareVectors(c, json.RawMessage(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
}

func TestPrepareVectorsEmptyRecordInput(t *testing.T) {
	c := contract.Contract{Verb: "Count", Object: "Thing.Fields", Inputs: []contract.Param{{Name: "meta", Type: "record{}"}, {Name: "n", Type: "int64"}},
		Outputs: []string{"int64"}}
	if _, err := PrepareVectors(c, json.RawMessage(`[{"input":[{},1],"expect":{"output":[0]}}]`)); err != nil {
		t.Fatal(err)
	}
	for name, raw := range map[string]string{
		"null":  `[{"input":[null,1],"expect":{"output":[0]}}]`,
		"field": `[{"input":[{"a":1},1],"expect":{"output":[0]}}]`,
		"list":  `[{"input":[[],1],"expect":{"output":[0]}}]`,
	} {
		if _, err := PrepareVectors(c, json.RawMessage(raw)); !errors.Is(err, ErrInvalid) {
			t.Errorf("%s: %v, want ErrInvalid", name, err)
		}
	}
	// optional and collections of empty records
	oc := contract.Contract{Verb: "Count", Object: "Thing.Fields", Inputs: []contract.Param{{Name: "a", Type: "optional<record{}>"}, {Name: "b", Type: "list<record{}>"}, {Name: "c", Type: "map<string,record{}>"}},
		Outputs: []string{"int64"}}
	if _, err := PrepareVectors(oc, json.RawMessage(`[{"input":[null,[{},{}],{"k":{}}],"expect":{"output":[0]}},{"input":[{},[],{}],"expect":{"output":[0]}}]`)); err != nil {
		t.Fatal(err)
	}
	if _, err := PrepareVectors(oc, json.RawMessage(`[{"input":[null,[null],{}],"expect":{"output":[0]}}]`)); !errors.Is(err, ErrInvalid) {
		t.Errorf("null element of a list of records: %v", err)
	}
}
