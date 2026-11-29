package phpcode

import (
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func TestPhpTypeMap(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", "string"},
		{"int64", "int"},
		{"float64", "float"},
		{"bool", "bool"},
		{"bytes", "string"},
		{"list<string>", "array"},
		{"optional<int64>", "?int"},
		{"map<string,bool>", "array"},
		{"record{b:int64,a:string}", "array"},
		{"optional<list<int64>>", "?array"},
		{"list<optional<record{id:int64}>>", "array"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			typ, err := contract.ParseType(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			got, err := PhpType(typ)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPhpTypeDescriptors(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", `'string'`},
		{"list<optional<int64>>", `['list', ['optional', 'int64']]`},
		{"map<string,bytes>", `['map', 'bytes']`},
		{"record{b:int64,a:string}", `['record', [['a', 'string'], ['b', 'int64']]]`},
	}
	for _, tc := range tests {
		typ, err := contract.ParseType(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		got, err := descriptor(typ)
		if err != nil {
			t.Fatal(err)
		}
		if got != tc.want {
			t.Errorf("%s: got %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestPhpTypeErrors(t *testing.T) {
	for _, typ := range []contract.Type{
		{Kind: contract.KindList},
		{Kind: contract.KindMap, Key: &contract.Type{Kind: contract.KindInt64}, Elem: &contract.Type{Kind: contract.KindString}},
		{Kind: contract.Kind(99)},
	} {
		if _, err := PhpType(typ); err == nil {
			t.Errorf("PhpType(%+v) accepted", typ)
		}
		if _, err := descriptor(typ); err == nil {
			t.Errorf("descriptor(%+v) accepted", typ)
		}
	}
}

func TestVarNames(t *testing.T) {
	tests := map[string]string{
		"max-attempts":  "max_attempts",
		"2fa":           "x_2fa",
		"already_snake": "already_snake",
		"camelCase":     "camel_case",
		"HTTPServer":    "http_server",
		"":              "x",
		"__":            "x",
		"key":           "key",
		"class":         "class",
	}
	for in, want := range tests {
		if got := VarName(in); got != want {
			t.Errorf("VarName(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestVarNameForbidden: every variable the lint rejects, and $this, must be
// escaped so that no contract input becomes an unusable parameter.
func TestVarNameForbidden(t *testing.T) {
	names := append([]string{"this", "GLOBALS", "argv", "argc", "Globals"}, forbiddenVars...)
	for _, n := range names {
		got := VarName(n)
		if !strings.HasPrefix(n, "_") && !strings.HasSuffix(got, "_") {
			t.Errorf("VarName(%q) = %q, want an escaped name", n, got)
		}
		if forbiddenVarSet[got] || got == "this" {
			t.Errorf("VarName(%q) = %q is still forbidden", n, got)
		}
	}
}

func TestInputNamedGlobals(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "this", Type: "string"}, {Name: "argv", Type: "int64"}},
		Outputs: []string{"string"}}
	body := "<?php\nfunction run(string $this_, int $argv_): string\n{\n    return $this_ . $argv_;\n}\n"
	if _, err := Generate(c, []byte(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(c, []byte("<?php\nfunction run(string $this, int $argv): string\n{\n    return 'x';\n}\n")); err == nil {
		t.Fatal("body using the forbidden name as parameter accepted")
	}
	conv, err := Lang{}.Conventions(c)
	if err != nil || !strings.Contains(conv, "function run(string $this_, int $argv_): string") {
		t.Fatalf("%v\n%s", err, conv)
	}
}

func TestVarNameDuplicates(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "max-attempts", Type: "int64"}, {Name: "max_attempts", Type: "int64"}},
		Outputs: []string{"int64"}}
	if _, err := Generate(c, []byte("<?php\nfunction run(int $max_attempts, int $max_attempts): int\n{\n    return 1;\n}\n")); err == nil || !strings.Contains(err.Error(), "duplicate input name") {
		t.Fatalf("got %v", err)
	}
}

func TestEmptyRecordTypeAndNotes(t *testing.T) {
	ty, err := contract.ParseType("record{}")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PhpType(ty); err != nil {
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
