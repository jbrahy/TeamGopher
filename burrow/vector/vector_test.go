package vector

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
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
		{"failure category without expected failure", func(s Suite) Suite { s[2].Expect = Expect{Output: raws(`1`)}; return s }, nil, "at least one failure vector"},
		{"int beyond 2^53 in input", func(s Suite) Suite { s[0].Input = raws(`"42"`, `9007199254740993`); return s }, nil, "exceeds 2^53"},
		{"negative int beyond 2^53 in output", func(s Suite) Suite { s[0].Expect.Output = raws(`-9007199254740993`); return s }, nil, "exceeds 2^53"},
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

func TestValidateAllowsValuesAt2To53(t *testing.T) {
	for _, lit := range []string{`9007199254740992`, `-9007199254740992`} {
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

func TestVectorValidateSameMessages(t *testing.T) {
	c := testContract()
	tests := []struct {
		name   string
		mutate func(s Suite) Suite
		want   string
	}{
		{"empty suite", func(s Suite) Suite { return Suite{} }, "suite must have at least one vector"},
		{"empty name", func(s Suite) Suite { s[1].Name = " "; return s }, "vectors[1] name must not be empty"},
		{"duplicate name", func(s Suite) Suite { s[1].Name = "happy"; return s }, `vectors[1] name "happy" is duplicated`},
		{"bad category", func(s Suite) Suite { s[0].Category = "sad"; return s }, `vectors[0] category "sad" must be happy, edge or failure`},
		{"input count", func(s Suite) Suite { s[0].Input = raws(`"42"`); return s }, "vectors[0] input count 1 does not match contract inputs 2"},
		{"both", func(s Suite) Suite { s[0].Expect.Failure = "invalid"; return s }, "vectors[0] expect must set exactly one of output or failure"},
		{"output count", func(s Suite) Suite { s[0].Expect.Output = raws(`1`, `2`); return s }, "vectors[0] output count 2 does not match contract outputs 1"},
		{"unknown failure", func(s Suite) Suite { s[2].Expect.Failure = "nope"; return s }, `vectors[2] failure "nope" is not one of the contract failures`},
		{"no failure vector", func(s Suite) Suite { return s[:2] }, "suite needs at least one failure vector because the contract lists failures"},
		{"shape", func(s Suite) Suite { s[0].Input = raws(`"42"`, `"x"`); return s }, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := tt.mutate(validSuite())
			err := s.Validate(c)
			if err == nil {
				t.Fatal("want error")
			}
			if tt.want != "" && err.Error() != tt.want {
				t.Fatalf("got %q want %q", err, tt.want)
			}
			// The per-vector check reports the same text without the index prefix.
			if tt.name == "shape" {
				verr := s[0].Validate(c)
				if verr == nil || !strings.HasPrefix(err.Error(), "vectors[0] ") || err.Error() != "vectors[0] "+verr.Error() {
					t.Fatalf("suite %q vector %v", err, verr)
				}
			}
		})
	}
	good := validSuite()
	for i, v := range good {
		if err := v.Validate(c); err != nil {
			t.Fatalf("vector %d: %v", i, err)
		}
	}
	if err := (Vector{Name: "x", Category: "happy", Input: raws(`"a"`, `1`), Expect: Expect{Failure: "bad"}}).Validate(c); err == nil ||
		err.Error() != `failure "bad" is not one of the contract failures` {
		t.Fatalf("got %v", err)
	}
}

func TestExampleVectorsValidate(t *testing.T) {
	for name, n := range map[string]int{"slugify": 8, "clamp": 9} {
		raw, err := os.ReadFile(filepath.Join("..", "examples", name, "contract.json"))
		if err != nil {
			t.Fatal(err)
		}
		c, err := contract.Load(bytes.NewReader(raw))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		f, err := os.Open(filepath.Join("..", "examples", name, "vectors.json"))
		if err != nil {
			t.Fatal(err)
		}
		s, err := Load(f)
		f.Close()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(s) != n {
			t.Errorf("%s: %d vectors, want %d", name, len(s), n)
		}
		if err := s.Validate(c); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
