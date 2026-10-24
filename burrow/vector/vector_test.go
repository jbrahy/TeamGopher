package vector

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func testContract() contract.Contract {
	return contract.Contract{
		Verb:     "Parse",
		Object:   "Number",
		Inputs:   []contract.Param{{Name: "text", Type: "string"}, {Name: "base", Type: "int64"}},
		Outputs:  []string{"int64"},
		Failures: []string{"invalid", "overflow"},
	}
}

func raws(vals ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(vals))
	for i, v := range vals {
		out[i] = json.RawMessage(v)
	}
	return out
}

func validSuite() Suite {
	return Suite{
		{Name: "happy", Category: "happy", Input: raws(`"42"`, `10`), Expect: Expect{Output: raws(`42`)}},
		{Name: "edge", Category: "edge", Input: raws(`""`, `10`), Expect: Expect{Output: raws(`0`)}},
		{Name: "bad", Category: "failure", Input: raws(`"x"`, `10`), Expect: Expect{Failure: "invalid"}},
	}
}

func TestValidSuitePasses(t *testing.T) {
	if err := validSuite().Validate(testContract()); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name    string
		mutate  func(s Suite) Suite
		contr   func(c contract.Contract) contract.Contract
		wantErr string
	}{
		{"empty suite", func(s Suite) Suite { return Suite{} }, nil, "at least one vector"},
		{"empty name", func(s Suite) Suite { s[1].Name = ""; return s }, nil, "name must not be empty"},
		{"duplicate name", func(s Suite) Suite { s[1].Name = "happy"; return s }, nil, "is duplicated"},
		{"bad category", func(s Suite) Suite { s[0].Category = "sad"; return s }, nil, "category"},
		{"input count", func(s Suite) Suite { s[0].Input = raws(`"42"`); return s }, nil, "input count"},
		{"neither output nor failure", func(s Suite) Suite { s[0].Expect = Expect{}; return s }, nil, "exactly one of output or failure"},
		{"both output and failure", func(s Suite) Suite { s[0].Expect.Failure = "invalid"; return s }, nil, "exactly one of output or failure"},
		{"output count", func(s Suite) Suite { s[0].Expect.Output = raws(`1`, `2`); return s }, nil, "output count"},
		{"unknown failure", func(s Suite) Suite { s[2].Expect.Failure = "nope"; return s }, nil, "not one of the contract failures"},
		{"no failure vector", func(s Suite) Suite { return s[:2] }, nil, "at least one failure vector"},
		{"int beyond 2^53 in input", func(s Suite) Suite { s[0].Input = raws(`"42"`, `9007199254740993`); return s }, nil, "exceeds 2^53"},
		{"negative int beyond 2^53 in output", func(s Suite) Suite { s[0].Expect.Output = raws(`-9007199254740993`); return s }, nil, "exceeds 2^53"},
		{"int beyond 2^53 nested in array", func(s Suite) Suite { s[0].Input = raws(`"42"`, `[1,[2,9007199254740993]]`); return s }, nil, "exceeds 2^53"},
		{"int beyond 2^53 nested in object", func(s Suite) Suite { s[0].Expect.Output = raws(`{"a":{"b":18446744073709551617}}`); return s }, nil, "exceeds 2^53"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.mutate(validSuite()).Validate(testContract())
			if err == nil {
				t.Fatalf("want error containing %q, got nil", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error %q lacks %q", err, tt.wantErr)
			}
		})
	}
}

func TestValidateNoFailuresInContract(t *testing.T) {
	c := testContract()
	c.Failures = nil
	s := validSuite()[:2]
	if err := s.Validate(c); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestValidateAllowsValuesAt2To53AndNonIntegers(t *testing.T) {
	for _, lit := range []string{
		`9007199254740992`, `-9007199254740992`, `9007199254740993.5`,
		`9.007199254740993e15`, `1e300`, `"9007199254740993"`, `"gICAgA=="`,
	} {
		s := validSuite()
		s[0].Input = raws(`"42"`, lit)
		if err := s.Validate(testContract()); err != nil {
			t.Errorf("literal %s: unexpected error %v", lit, err)
		}
	}
}

func TestLoad(t *testing.T) {
	const doc = `[{"name":"a","category":"happy","input":["1",2],"expect":{"output":[3]}}]`
	s, err := Load(strings.NewReader(doc))
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if len(s) != 1 || s[0].Name != "a" || len(s[0].Input) != 2 || string(s[0].Expect.Output[0]) != "3" {
		t.Errorf("unexpected suite: %+v", s)
	}
}

func TestLoadRejects(t *testing.T) {
	const ok = `[{"name":"a","category":"happy","input":[],"expect":{"output":[]}}]`
	tests := []struct{ name, json, wantErr string }{
		{"unknown vector field", `[{"name":"a","extra":1}]`, "unknown field"},
		{"unknown expect field", `[{"name":"a","expect":{"extra":1}}]`, "unknown field"},
		{"trailing garbage", ok + " garbage", "unexpected data after json"},
		{"second array", ok + ok, "unexpected data after json"},
		{"not an array", `{"name":"a"}`, "decode vectors"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Load(strings.NewReader(tt.json))
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
	if _, err := Load(strings.NewReader(ok + "\n")); err != nil {
		t.Errorf("trailing newline: %v", err)
	}
}
