package perlcode

import (
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func TestPerlTypeMap(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", "string"},
		{"int64", "integer"},
		{"float64", "number"},
		{"bool", "boolean"},
		{"bytes", "byte string"},
		{"list<string>", "array ref"},
		{"optional<int64>", "optional integer"},
		{"map<string,bool>", "hash ref"},
		{"record{b:int64,a:string}", "hash ref"},
		{"optional<list<int64>>", "optional array ref"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			typ, err := contract.ParseType(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			got, err := PerlType(typ)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPerlTypeDescriptors(t *testing.T) {
	tests := map[string]string{
		"string":                   `'string'`,
		"list<optional<int64>>":    `['list', ['optional', 'int64']]`,
		"map<string,bytes>":        `['map', 'bytes']`,
		"record{b:int64,a:string}": `['record', [['a', 'string'], ['b', 'int64']]]`,
	}
	for in, want := range tests {
		typ, err := contract.ParseType(in)
		if err != nil {
			t.Fatal(err)
		}
		got, err := descriptor(typ)
		if err != nil || got != want {
			t.Errorf("descriptor(%s) = %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestPerlTypeErrors(t *testing.T) {
	if _, err := PerlType(contract.Type{Kind: contract.KindMap, Key: &contract.Type{Kind: contract.KindInt64}, Elem: &contract.Type{Kind: contract.KindBool}}); err == nil || !strings.Contains(err.Error(), "unsupported map key") {
		t.Errorf("got %v", err)
	}
	if _, err := PerlType(contract.Type{Kind: contract.KindList}); err == nil {
		t.Error("list without element accepted")
	}
}

func TestVarNames(t *testing.T) {
	tests := map[string]string{
		"max-attempts": "max_attempts",
		"2fa":          "x_2fa",
		"camelCase":    "camel_case",
		"HTTPServer":   "http_server",
		"":             "x",
		"key":          "key",
		"a":            "a_",
		"b":            "b_",
	}
	for in, want := range tests {
		if got := VarName(in); got != want {
			t.Errorf("VarName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestVarNameEveryForbiddenWord: whatever name a contract input has, the
// escaped name must be usable as a my variable under the lint.
func TestVarNameEveryForbiddenWord(t *testing.T) {
	var names []string
	for _, l := range [][]string{callNames, blockWords, useWords, methodNames, forbiddenSpecial, {"a", "b", "_", "0", "ENV", "SIG", "ARGV", "STDOUT", "BEGIN", "END", "main", "CORE"}} {
		names = append(names, l...)
	}
	for _, n := range names {
		v := VarName(n)
		body := "sub run {\n    my ($" + v + ") = @_;\n    return $" + v + ";\n}\n"
		if err := lint([]byte(body)); err != nil {
			t.Errorf("input %q becomes $%s which the lint rejects: %v", n, v, err)
		}
	}
}

func TestVarNameDuplicates(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "max-attempts", Type: "int64"}, {Name: "max_attempts", Type: "int64"}},
		Outputs: []string{"int64"}}
	if _, err := Generate(c, []byte("sub run { return 1; }\n")); err == nil || !strings.Contains(err.Error(), "duplicate input name") {
		t.Fatalf("got %v", err)
	}
}

func TestEmptyRecordTypeAndNotes(t *testing.T) {
	ty, err := contract.ParseType("record{}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PerlType(ty); err != nil {
		t.Errorf("type: %v", err)
	}
	d, err := descriptor(ty)
	if err != nil || d == "" {
		t.Errorf("descriptor %q: %v", d, err)
	}
	var notes []string
	recordNotes(&notes, "output 0", ty)
	if len(notes) != 1 || strings.HasSuffix(notes[0], " ") || !strings.Contains(notes[0], "empty") {
		t.Errorf("notes %q", notes)
	}
}
