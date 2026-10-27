package gate

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

func con(inputs []contract.Param, outputs []string, failures ...string) contract.Contract {
	return contract.Contract{Verb: "Do", Object: "Thing.Value", Inputs: inputs, Outputs: outputs, Failures: failures}
}

func p(name, typ string) contract.Param { return contract.Param{Name: name, Type: typ} }

func wantGate(t *testing.T, want, cand contract.Contract, verdict string, m Mapping) {
	t.Helper()
	got, gm := TypeGate(want, cand)
	if got != verdict {
		t.Fatalf("verdict %q, want %q", got, verdict)
	}
	if verdict == "pass" && (!reflect.DeepEqual(gm.Input, m.Input) || !reflect.DeepEqual(gm.Output, m.Output)) {
		t.Fatalf("mapping %+v, want %+v", gm, m)
	}
}

func TestTypeGateExactSame(t *testing.T) {
	c := con([]contract.Param{p("a", "string"), p("b", "int64"), p("c", "int64")}, []string{"bool", "string"}, "bad")
	wantGate(t, c, c, "pass", Mapping{Input: []int{0, 1, 2}, Output: []int{0, 1}})
	empty := con(nil, []string{"bool"})
	wantGate(t, empty, empty, "pass", Mapping{Input: []int{}, Output: []int{0}})
}

func TestTypeGateByName(t *testing.T) {
	want := con([]contract.Param{p("a", "string"), p("b", "int64"), p("c", "int64")}, []string{"bool"})
	cand := con([]contract.Param{p("c", "int64"), p("A", "string"), p("b", "int64")}, []string{"bool"})
	// stored 0 is c (requester 2), stored 1 is A (requester 0), stored 2 is b (requester 1)
	wantGate(t, want, cand, "pass", Mapping{Input: []int{2, 0, 1}, Output: []int{0}})
}

func TestTypeGateNameTypeMismatchIsParams(t *testing.T) {
	// same names and same type multiset, but the type of b differs from the requester's b
	want := con([]contract.Param{p("a", "string"), p("b", "int64")}, []string{"bool"})
	cand := con([]contract.Param{p("a", "int64"), p("b", "string")}, []string{"bool"})
	wantGate(t, want, cand, "params", Mapping{})
}

func TestTypeGateByPosition(t *testing.T) {
	want := con([]contract.Param{p("x", "int64"), p("y", "int64"), p("z", "string")}, []string{"bool"})
	cand := con([]contract.Param{p("a", "int64"), p("b", "int64"), p("c", "string")}, []string{"bool"})
	wantGate(t, want, cand, "pass", Mapping{Input: []int{0, 1, 2}, Output: []int{0}})
}

func TestTypeGateByType(t *testing.T) {
	want := con([]contract.Param{p("x", "int64"), p("y", "string"), p("z", "bool")}, []string{"bool"})
	cand := con([]contract.Param{p("a", "bool"), p("b", "int64"), p("c", "string")}, []string{"bool"})
	wantGate(t, want, cand, "pass", Mapping{Input: []int{2, 0, 1}, Output: []int{0}})
}

func TestTypeGateParams(t *testing.T) {
	want := con([]contract.Param{p("x", "int64"), p("y", "string"), p("z", "int64")}, []string{"bool"})
	cand := con([]contract.Param{p("a", "int64"), p("b", "int64"), p("c", "string")}, []string{"bool"})
	wantGate(t, want, cand, "params", Mapping{})
}

func TestTypeGateSignatureEffectsFailures(t *testing.T) {
	base := con([]contract.Param{p("a", "string")}, []string{"bool"}, "bad")
	wantGate(t, base, con([]contract.Param{p("a", "int64")}, []string{"bool"}, "bad"), "signature", Mapping{})
	wantGate(t, base, con([]contract.Param{p("a", "string"), p("b", "string")}, []string{"bool"}, "bad"), "signature", Mapping{})
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"string"}, "bad"), "signature", Mapping{})
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"bool", "bool"}, "bad"), "signature", Mapping{})
	eff := base
	eff.Effects = []string{"clock"}
	wantGate(t, base, eff, "effects", Mapping{})
	// effects wins over signature
	eff.Inputs = []contract.Param{p("a", "int64")}
	wantGate(t, base, eff, "effects", Mapping{})
	// failure sets must equal exactly after lower and trim; no failure map
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"bool"}, "worse"), "failures", Mapping{})
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"bool"}), "failures", Mapping{})
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"bool"}, "bad", "other"), "failures", Mapping{})
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"bool"}, "BAD"), "pass", Mapping{Input: []int{0}, Output: []int{0}})
	wantGate(t, base, con([]contract.Param{p("a", "string")}, []string{"bool"}, "bad", "Bad"), "pass", Mapping{Input: []int{0}, Output: []int{0}})
	// requester with no failures against a candidate with some
	wantGate(t, con([]contract.Param{p("a", "string")}, []string{"bool"}), base, "failures", Mapping{})
}

func TestTypeGateOutputsByType(t *testing.T) {
	in := []contract.Param{p("a", "string")}
	want := con(in, []string{"int64", "string", "bool"})
	cand := con(in, []string{"bool", "int64", "string"})
	wantGate(t, want, cand, "pass", Mapping{Input: []int{0}, Output: []int{2, 0, 1}})
	// repeated output types in a different order cannot be mapped
	wantGate(t, con(in, []string{"int64", "string", "int64"}), con(in, []string{"int64", "int64", "string"}), "params", Mapping{})
	// repeated output types in the same order map by position
	same := con(in, []string{"int64", "int64", "string"})
	wantGate(t, same, same, "pass", Mapping{Input: []int{0}, Output: []int{0, 1, 2}})
}

func raws(vs ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(vs))
	for i, v := range vs {
		out[i] = json.RawMessage(v)
	}
	return out
}

func TestMapSuiteRoundTrip(t *testing.T) {
	// requester: f(x string, y int64, z bool) (int64, string, bool) = (y+1, x, !z)
	want := con([]contract.Param{p("x", "string"), p("y", "int64"), p("z", "bool")}, []string{"int64", "string", "bool"}, "bad")
	// stored: g(b bool, s string, n int64) (bool, int64, string)
	cand := con([]contract.Param{p("b", "bool"), p("s", "string"), p("n", "int64")}, []string{"bool", "int64", "string"}, "bad")
	verdict, m := TypeGate(want, cand)
	if verdict != "pass" {
		t.Fatalf("verdict %s", verdict)
	}
	suite := vector.Suite{
		{Name: "one", Category: "happy", Input: raws(`"hi"`, `4`, `true`), Expect: vector.Expect{Output: raws(`5`, `"hi"`, `false`)}},
		{Name: "two", Category: "failure", Input: raws(`""`, `0`, `false`), Expect: vector.Expect{Failure: "bad"}},
	}
	orig := suite[0].Input[0]
	mapped := MapSuite(suite, m)
	if len(mapped) != 2 || mapped[0].Name != "one" || mapped[1].Name != "two" || mapped[0].Category != "happy" {
		t.Fatalf("names or categories lost: %+v", mapped)
	}
	if mapped[1].Expect.Failure != "bad" || len(mapped[1].Expect.Output) != 0 {
		t.Fatalf("failure vector changed: %+v", mapped[1])
	}
	// fake candidate in stored order
	fake := func(in []json.RawMessage) []string {
		var b bool
		var s string
		var n int64
		_ = json.Unmarshal(in[0], &b)
		_ = json.Unmarshal(in[1], &s)
		_ = json.Unmarshal(in[2], &n)
		bs, _ := json.Marshal(!b)
		ns, _ := json.Marshal(n + 1)
		ss, _ := json.Marshal(s)
		return []string{string(bs), string(ns), string(ss)}
	}
	got := fake(mapped[0].Input)
	for i, w := range mapped[0].Expect.Output {
		if got[i] != string(w) {
			t.Fatalf("output %d: fake gave %s, mapped expectation %s", i, got[i], w)
		}
	}
	if string(suite[0].Input[0]) != string(orig) || string(suite[0].Input[1]) != "4" {
		t.Fatalf("requester suite mutated: %v", suite[0].Input)
	}
	if err := mapped.Validate(cand); err != nil {
		t.Fatalf("mapped suite invalid for the stored contract: %v", err)
	}
}

func TestTypeGateNameBeforePosition(t *testing.T) {
	want := con([]contract.Param{p("lo", "int64"), p("hi", "int64")}, []string{"int64"})
	cand := con([]contract.Param{p("hi", "int64"), p("lo", "int64")}, []string{"int64"})
	wantGate(t, want, cand, "pass", Mapping{Input: []int{1, 0}, Output: []int{0}})
}

func TestTypeGateFailureTrim(t *testing.T) {
	in := []contract.Param{p("a", "string")}
	wantGate(t, con(in, []string{"bool"}, "bad"), con(in, []string{"bool"}, " bad"), "pass", Mapping{Input: []int{0}, Output: []int{0}})
}

func TestMapSuiteRespellsFailures(t *testing.T) {
	in := []contract.Param{p("a", "int64")}
	want := con(in, []string{"int64"}, "BAD")
	cand := con(in, []string{"int64"}, "bad")
	verdict, m := TypeGate(want, cand)
	if verdict != "pass" {
		t.Fatalf("verdict %s", verdict)
	}
	suite := vector.Suite{
		{Name: "ok", Category: "happy", Input: raws(`1`), Expect: vector.Expect{Output: raws(`1`)}},
		{Name: "f", Category: "failure", Input: raws(`2`), Expect: vector.Expect{Failure: "BAD"}},
	}
	if err := suite.Validate(want); err != nil {
		t.Fatal(err)
	}
	mapped := MapSuite(suite, m)
	if mapped[1].Expect.Failure != "bad" || suite[1].Expect.Failure != "BAD" {
		t.Fatalf("failure not respelled: mapped %q requester %q", mapped[1].Expect.Failure, suite[1].Expect.Failure)
	}
	if err := mapped.Validate(cand); err != nil {
		t.Fatalf("mapped suite invalid for the stored contract: %v", err)
	}
	if v, _ := TypeGate(want, con(in, []string{"int64"}, "other")); v != "failures" {
		t.Fatalf("unknown stored failure gave %s", v)
	}
}

func TestTypeGateRejectsNonPermutation(t *testing.T) {
	// stored inputs a and A both match the requester's a by name, which would map both to requester 0
	want := con([]contract.Param{p("a", "string"), p("b", "string")}, []string{"bool"})
	cand := con([]contract.Param{p("a", "string"), p("A", "string")}, []string{"bool"})
	wantGate(t, want, cand, "params", Mapping{})
}

func TestMapSuiteEmptyFailureKept(t *testing.T) {
	// a stored failure that normalizes to "" must not respell a vector that expects an output
	m := Mapping{Input: []int{0}, Output: []int{0}, Failure: map[string]string{"": " "}}
	suite := vector.Suite{{Name: "ok", Category: "happy", Input: raws(`1`), Expect: vector.Expect{Output: raws(`1`)}}}
	if got := MapSuite(suite, m); got[0].Expect.Failure != "" {
		t.Fatalf("output vector got failure %q", got[0].Expect.Failure)
	}
}

// record{} is an ordinary type to the type gate: it matches itself and nothing else, by name, by position and by type.
func TestTypeGateEmptyRecord(t *testing.T) {
	logLine := con([]contract.Param{p("text", "string")}, []string{"record{}"})
	wantGate(t, logLine, logLine, "pass", Mapping{Input: []int{0}, Output: []int{0}})
	// spelling does not matter
	spaced := con([]contract.Param{p("text", "string")}, []string{" Record{ } "})
	wantGate(t, logLine, spaced, "pass", Mapping{Input: []int{0}, Output: []int{0}})
	// not another type, not a record with a field
	for _, other := range []string{"string", "map<string,string>", "record{a:string}", "optional<record{}>", "list<record{}>", "bool"} {
		wantGate(t, logLine, con([]contract.Param{p("text", "string")}, []string{other}), "signature", Mapping{})
		wantGate(t, con([]contract.Param{p("text", "string")}, []string{other}), logLine, "signature", Mapping{})
	}
	// as inputs: by name, by position, by type, with other inputs around it
	want := con([]contract.Param{p("a", "string"), p("meta", "record{}"), p("n", "int64")}, []string{"bool"})
	cand := con([]contract.Param{p("n", "int64"), p("a", "string"), p("meta", "record{}")}, []string{"bool"})
	wantGate(t, want, cand, "pass", Mapping{Input: []int{2, 0, 1}, Output: []int{0}})
	renamed := con([]contract.Param{p("n", "int64"), p("a", "string"), p("extra", "record{}")}, []string{"bool"})
	wantGate(t, want, renamed, "pass", Mapping{Input: []int{2, 0, 1}, Output: []int{0}})
	// two empty records out, in either order, map to each other by position
	two := con(nil, []string{"record{}", "record{}"})
	wantGate(t, two, two, "pass", Mapping{Input: []int{}, Output: []int{0, 1}})
	mixed := con(nil, []string{"record{}", "string", "record{}"})
	swapped := con(nil, []string{"string", "record{}", "record{}"})
	// ...but with the same type twice and a different order, outputs can only be mapped by type, which is ambiguous
	wantGate(t, mixed, swapped, "params", Mapping{})
	// a record{} input against a record with a field is a signature mismatch
	wantGate(t, want, con([]contract.Param{p("a", "string"), p("meta", "record{x:int64}"), p("n", "int64")}, []string{"bool"}), "signature", Mapping{})
}
