package generate

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
	"github.com/TeamGopher/burrow/vector"
)

func rs(vals ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(vals))
	for i, v := range vals {
		out[i] = json.RawMessage(v)
	}
	return out
}

func vec(name, cat string, in []string, out ...string) vector.Vector {
	return vector.Vector{Name: name, Category: cat, Input: rs(in...), Expect: vector.Expect{Output: rs(out...)}}
}

func failVec(name string, in []string, kind string) vector.Vector {
	return vector.Vector{Name: name, Category: "failure", Input: rs(in...), Expect: vector.Expect{Failure: kind}}
}

func goodClamp() vector.Suite {
	return vector.Suite{
		vec("inside", "happy", []string{"5", "0", "10"}, "5"),
		vec("below", "edge", []string{"-3", "0", "10"}, "0"),
		vec("above", "edge", []string{"30", "0", "10"}, "10"),
		failVec("inverted", []string{"1", "10", "0"}, "invalid_input"),
	}
}

func names(s vector.Suite) string {
	var n []string
	for _, v := range s {
		n = append(n, v.Name)
	}
	return strings.Join(n, ",")
}

func TestAcceptGoodSuiteKeptInOrder(t *testing.T) {
	got, st := Accept(clampContract(), goodClamp())
	if names(got) != "inside,below,above,inverted" || st != (Stats{Proposed: 4, Accepted: 4}) {
		t.Fatalf("%s %+v", names(got), st)
	}
}

func TestAcceptTable(t *testing.T) {
	c := clampContract()
	long := strings.Repeat("a", 65)
	huge := vec("huge", "edge", []string{"1", "2", "3"}, "1")
	huge.Input[0] = json.RawMessage(`"` + strings.Repeat("x", 3000) + `"`)
	tests := []struct {
		name string
		bad  vector.Vector
		want func(Stats) int
	}{
		{"string where int64", vec("bad", "edge", []string{`"x"`, "0", "10"}, "1"), func(s Stats) int { return s.Invalid }},
		{"too few inputs", vec("bad", "edge", []string{"1", "2"}, "1"), func(s Stats) int { return s.Invalid }},
		{"too many inputs", vec("bad", "edge", []string{"1", "2", "3", "4"}, "1"), func(s Stats) int { return s.Invalid }},
		{"failure not in contract", failVec("bad", []string{"1", "2", "3"}, "timeout"), func(s Stats) int { return s.Invalid }},
		{"1e400 expectation", vec("bad", "edge", []string{"1", "2", "3"}, "1e400"), func(s Stats) int { return s.Invalid }},
		{"-0 for int64", vec("bad", "edge", []string{"1", "2", "3"}, "-0"), func(s Stats) int { return s.Invalid }},
		{"both output and failure", vector.Vector{Name: "bad", Category: "edge", Input: rs("1", "2", "3"), Expect: vector.Expect{Output: rs("1"), Failure: "invalid_input"}}, func(s Stats) int { return s.Invalid }},
		{"neither", vector.Vector{Name: "bad", Category: "edge", Input: rs("1", "2", "3")}, func(s Stats) int { return s.Invalid }},
		{"empty name", vec("  ", "edge", []string{"1", "2", "3"}, "1"), func(s Stats) int { return s.Invalid }},
		{"newline in name", vec("a\nb", "edge", []string{"1", "2", "3"}, "1"), func(s Stats) int { return s.Invalid }},
		{"long name", vec(long, "edge", []string{"1", "2", "3"}, "1"), func(s Stats) int { return s.Invalid }},
		{"invalid utf8 name", vec("a\xffb", "edge", []string{"1", "2", "3"}, "1"), func(s Stats) int { return s.Invalid }},
		{"bad category", vec("bad", "sad", []string{"1", "2", "3"}, "1"), func(s Stats) int { return s.Invalid }},
		{"3000 bytes", huge, func(s Stats) int { return s.Oversize }},
		{"duplicate name", vec("inside", "edge", []string{"7", "0", "10"}, "7"), func(s Stats) int { return s.DuplicateName }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := append(goodClamp(), tt.bad)
			got, st := Accept(c, in)
			if names(got) != "inside,below,above,inverted" || st.Accepted != 4 || st.Proposed != 5 || tt.want(st) != 1 || st.SuiteRule {
				t.Fatalf("%s %+v", names(got), st)
			}
		})
	}
}

func TestAcceptNoFailuresContractRejectsFailureVector(t *testing.T) {
	c := clampContract()
	c.Failures = []string{}
	got, st := Accept(c, vector.Suite{vec("ok", "happy", []string{"1", "0", "9"}, "1"), vec("ok2", "happy", []string{"2", "0", "9"}, "2"), vec("ok3", "happy", []string{"3", "0", "9"}, "3"), failVec("f", []string{"1", "9", "0"}, "invalid_input")})
	if names(got) != "ok,ok2,ok3" || st.Invalid != 1 || st.Accepted != 3 {
		t.Fatalf("%s %+v", names(got), st)
	}
}

func TestAcceptFloatExpectation(t *testing.T) {
	c := contract.Contract{Verb: "Half", Object: "Float64", Inputs: []contract.Param{{Name: "x", Type: "float64"}},
		Outputs: []string{"float64"}, Effects: []string{}, Traits: []string{}, Failures: []string{}}
	got, st := Accept(c, vector.Suite{
		vec("big", "edge", []string{"1"}, "1e400"),
		vec("ok", "happy", []string{"4"}, "2"),
		vec("ok2", "happy", []string{"6"}, "3"),
		vec("ok3", "happy", []string{"8"}, "4"),
	})
	if names(got) != "ok,ok2,ok3" || st.Invalid != 1 {
		t.Fatalf("%s %+v", names(got), st)
	}
}

func TestAcceptDuplicateInputSameExpectation(t *testing.T) {
	in := append(goodClamp(),
		vec("inside again", "happy", []string{"5", "0", "10"}, "5"),
		// Same input with different whitespace, same canonical key and expectation.
		vec("inside spelled", "happy", []string{" 5", "0\n", "10"}, "5 "))
	got, st := Accept(clampContract(), in)
	if names(got) != "inside,below,above,inverted" || st.DuplicateInput != 2 || st.Accepted != 4 {
		t.Fatalf("%s %+v", names(got), st)
	}
}

func TestAcceptConflictDropsBoth(t *testing.T) {
	in := vector.Suite{
		vec("a", "happy", []string{"5", "0", "10"}, "5"),
		vec("b", "edge", []string{"-3", "0", "10"}, "0"),
		failVec("f", []string{"1", "10", "0"}, "invalid_input"),
		vec("a2", "happy", []string{"5", "0", "10"}, "6"),
		vec("c", "edge", []string{"30", "0", "10"}, "10"),
	}
	got, st := Accept(clampContract(), in)
	if names(got) != "b,f,c" || st.Conflicting != 2 || st.Accepted != 3 || st.Proposed != 5 {
		t.Fatalf("%s %+v", names(got), st)
	}
	// A third vector with the conflicting input is dropped too and not revived.
	in = append(in, vec("a3", "happy", []string{"5", "0", "10"}, "5"))
	got, st = Accept(clampContract(), in)
	if names(got) != "b,f,c" || st.Conflicting != 3 {
		t.Fatalf("%s %+v", names(got), st)
	}
}

func TestAcceptConflictFailureVsOutput(t *testing.T) {
	in := vector.Suite{
		vec("a", "happy", []string{"1", "0", "9"}, "1"),
		failVec("a-fail", []string{"1", "0", "9"}, "invalid_input"),
		failVec("keep", []string{"1", "9", "0"}, "invalid_input"),
		vec("b", "edge", []string{"-3", "0", "10"}, "0"),
		vec("c", "edge", []string{"30", "0", "10"}, "10"),
	}
	got, st := Accept(clampContract(), in)
	if names(got) != "keep,b,c" || st.Conflicting != 2 {
		t.Fatalf("%s %+v", names(got), st)
	}
}

func TestAcceptAllInvalid(t *testing.T) {
	got, st := Accept(clampContract(), vector.Suite{
		vec("x", "edge", []string{`"s"`, "0", "1"}, "1"),
		vec("", "edge", []string{"1", "0", "1"}, "1"),
	})
	if len(got) != 0 || st.Invalid != 2 || st.Accepted != 0 || st.SuiteRule {
		t.Fatalf("%v %+v", got, st)
	}
	if got, st := Accept(clampContract(), nil); len(got) != 0 || st != (Stats{}) {
		t.Fatalf("%v %+v", got, st)
	}
}

func TestAcceptSuiteRuleNoFailureVector(t *testing.T) {
	got, st := Accept(clampContract(), goodClamp()[:3])
	if len(got) != 0 || !st.SuiteRule || st.Accepted != 0 || st.Proposed != 3 {
		t.Fatalf("%v %+v", got, st)
	}
}

func TestAcceptFailureVectorDroppedByConflictTripsSuiteRule(t *testing.T) {
	in := append(goodClamp(), vec("clash", "edge", []string{"1", "10", "0"}, "0"))
	got, st := Accept(clampContract(), in)
	if len(got) != 0 || !st.SuiteRule || st.Conflicting != 2 {
		t.Fatalf("%v %+v", got, st)
	}
}

func TestAcceptFloorTooFewVectors(t *testing.T) {
	in := vector.Suite{
		vec("inside", "happy", []string{"5", "0", "10"}, "5"),
		failVec("inverted", []string{"1", "10", "0"}, "invalid_input"),
	}
	got, st := Accept(clampContract(), in)
	if len(got) != 0 || st.Accepted != 0 || st.Floor != 2 || st.SuiteRule || st.Proposed != 2 {
		t.Fatalf("%v %+v", got, st)
	}
}

func TestAcceptFloorNoSuccessVector(t *testing.T) {
	in := vector.Suite{
		failVec("f1", []string{"1", "10", "0"}, "invalid_input"),
		failVec("f2", []string{"2", "10", "0"}, "invalid_input"),
		failVec("f3", []string{"3", "10", "0"}, "invalid_input"),
	}
	got, st := Accept(clampContract(), in)
	if len(got) != 0 || st.Accepted != 0 || st.Floor != 3 || st.SuiteRule {
		t.Fatalf("%v %+v", got, st)
	}
}

func TestAcceptFloorLiveCase(t *testing.T) {
	// one failure vector of nine survived in the live run: it passes a body that always fails
	in := vector.Suite{failVec("inverted", []string{"1", "10", "0"}, "invalid_input")}
	for i := 0; i < 8; i++ {
		in = append(in, vec("bad"+strings.Repeat("x", i), "edge", []string{`"s"`, "0", "1"}, "1"))
	}
	got, st := Accept(clampContract(), in)
	if len(got) != 0 || st.Accepted != 0 || st.Floor != 1 || st.Invalid != 8 {
		t.Fatalf("%v %+v", got, st)
	}
}

func TestAcceptFloorExactlyThreeWithBothKinds(t *testing.T) {
	in := goodClamp()[:2]
	in = append(in, goodClamp()[3])
	got, st := Accept(clampContract(), in)
	if len(got) != 3 || st.Accepted != 3 || st.Floor != 0 {
		t.Fatalf("%v %+v", got, st)
	}
}
