package pycode

import (
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func TestPyTypeMap(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", "str"},
		{"int64", "int"},
		{"float64", "float"},
		{"bool", "bool"},
		{"bytes", "bytes"},
		{"list<string>", "list[str]"},
		{"optional<int64>", "int | None"},
		{"map<string,bool>", "dict[str, bool]"},
		{"map<string,list<bytes>>", "dict[str, list[bytes]]"},
		{"record{b:int64,a:string}", "dict"},
		{"list<map<string,optional<int64>>>", "list[dict[str, int | None]]"},
		{"optional<list<int64>>", "list[int] | None"},
		{"list<optional<record{id:int64}>>", "list[dict | None]"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			typ, err := contract.ParseType(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			got, err := PyType(typ)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestPyTypeDescriptors(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", `"string"`},
		{"list<optional<int64>>", `("list", ("optional", "int64"))`},
		{"map<string,bytes>", `("map", "bytes")`},
		{"record{b:int64,a:string}", `("record", (("a", "string"), ("b", "int64")))`},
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

func TestPyTypeErrors(t *testing.T) {
	for _, in := range []string{"map<int64,string>", "list<map<bool,int64>>"} {
		typ, err := contract.ParseType(in)
		if err != nil {
			t.Skipf("ParseType(%q) rejects it already: %v", in, err)
		}
		if _, err := PyType(typ); err == nil || !strings.Contains(err.Error(), "unsupported map key") {
			t.Errorf("%s: got %v", in, err)
		}
		if _, err := descriptor(typ); err == nil || !strings.Contains(err.Error(), "unsupported map key") {
			t.Errorf("%s descriptor: got %v", in, err)
		}
	}
	nilKey := contract.Type{Kind: contract.KindMap, Elem: &contract.Type{Kind: contract.KindInt64}}
	if _, err := PyType(nilKey); err == nil || !strings.Contains(err.Error(), "unsupported map key") {
		t.Errorf("nil key: %v", err)
	}
}

func TestSnakeNames(t *testing.T) {
	tests := map[string]string{
		"max-attempts":  "max_attempts",
		"class":         "class_",
		"2fa":           "x_2fa",
		"already_snake": "already_snake",
		"camelCase":     "camel_case",
		"HTTPServer":    "http_server",
		"a--b":          "a_b",
		"":              "x",
		"__":            "x",
		"None":          "none",
		"lambda":        "lambda_",
		"key":           "key",
	}
	for in, want := range tests {
		if got := Snake(in); got != want {
			t.Errorf("Snake(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSnakeForbiddenNames(t *testing.T) {
	for _, n := range []string{"open", "input", "vars", "compile", "help", "exit", "quit", "eval", "exec", "globals",
		"locals", "getattr", "setattr", "delattr", "breakpoint", "dir", "type", "memoryview"} {
		if got := Snake(n); got != n+"_" {
			t.Errorf("Snake(%q) = %q, want %q", n, got, n+"_")
		}
	}
}

func TestInputNamedInput(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "input", Type: "string"}, {Name: "type", Type: "int64"}},
		Outputs: []string{"string"}}
	body := "def run(input_: str, type_: int) -> str:\n    return input_ * type_\n"
	if _, err := Generate(c, []byte(body)); err != nil {
		t.Fatal(err)
	}
	if _, err := Generate(c, []byte("def run(input, type):\n    return input\n")); err == nil {
		t.Fatal("body using the forbidden name as parameter accepted")
	}
	conv, err := Lang{}.Conventions(c)
	if err != nil || !strings.Contains(conv, "def run(input_: str, type_: int) -> str:") {
		t.Fatalf("%v\n%s", err, conv)
	}
}

func TestSnakeDuplicates(t *testing.T) {
	c := contract.Contract{Verb: "Echo", Object: "Value.Set",
		Inputs:  []contract.Param{{Name: "max-attempts", Type: "int64"}, {Name: "max_attempts", Type: "int64"}},
		Outputs: []string{"int64"}}
	if _, err := Generate(c, []byte("def run(max_attempts, max_attempts):\n    return 1\n")); err == nil || !strings.Contains(err.Error(), "duplicate input name") {
		t.Fatalf("got %v", err)
	}
}
