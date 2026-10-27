package gocode

import (
	"strings"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func TestGoType(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"string", "string"},
		{"int64", "int64"},
		{"float64", "float64"},
		{"bool", "bool"},
		{"bytes", "[]byte"},
		{"list<string>", "[]string"},
		{"optional<int64>", "*int64"},
		{"map<string,bool>", "map[string]bool"},
		{"map<string,list<bytes>>", "map[string][][]byte"},
		{"record{b:int64,a:string}", "struct{ A string `json:\"a\"`; B int64 `json:\"b\"` }"},
		{"record{max_attempts:int64}", "struct{ MaxAttempts int64 `json:\"max_attempts\"` }"},
		{"list<optional<record{id:int64,tags:list<string>}>>", "[]*struct{ Id int64 `json:\"id\"`; Tags []string `json:\"tags\"` }"},
		{"record{}", "struct{}"},
		{"record{ }", "struct{}"},
		{"list<record{}>", "[]struct{}"},
		{"optional<record{}>", "*struct{}"},
		{"map<string,record{}>", "map[string]struct{}"},
		{"list<optional<record{}>>", "[]*struct{}"},
		{"record{a:record{},b:int64}", "struct{ A struct{} `json:\"a\"`; B int64 `json:\"b\"` }"},
		{"record{inner:record{x:bool}}", "struct{ Inner struct{ X bool `json:\"x\"` } `json:\"inner\"` }"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			typ, err := contract.ParseType(tc.in)
			if err != nil {
				t.Fatalf("ParseType(%q): %v", tc.in, err)
			}
			got, err := GoType(typ)
			if err != nil {
				t.Fatalf("GoType: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGoTypeUnsorted(t *testing.T) {
	typ := contract.Type{Kind: contract.KindRecord, Fields: []contract.Field{
		{Name: "b", Type: contract.Type{Kind: contract.KindBool}},
		{Name: "a", Type: contract.Type{Kind: contract.KindBool}},
	}}
	got, err := GoType(typ)
	if err != nil {
		t.Fatal(err)
	}
	want := "struct{ A bool `json:\"a\"`; B bool `json:\"b\"` }"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestGoTypeErrors(t *testing.T) {
	str := contract.Type{Kind: contract.KindString}
	int64T := contract.Type{Kind: contract.KindInt64}
	tests := []struct {
		name string
		typ  contract.Type
		want string
	}{
		{"map key not string", contract.Type{Kind: contract.KindMap, Key: &int64T, Elem: &str}, "unsupported map key"},
		{"nested map key not string", contract.Type{Kind: contract.KindList, Elem: &contract.Type{Kind: contract.KindMap, Key: &int64T, Elem: &str}}, "unsupported map key"},
		{"duplicate field", contract.Type{Kind: contract.KindRecord, Fields: []contract.Field{{Name: "a_b", Type: str}, {Name: "a__b", Type: str}}}, "duplicate field"},
		{"unknown kind", contract.Type{Kind: contract.Kind(99)}, "unsupported type"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			_, err := GoType(tc.typ)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestPascal(t *testing.T) {
	tests := []struct{ in, want string }{
		{"lower", "Lower"},
		{"snake_case", "SnakeCase"},
		{"kebab-case", "KebabCase"},
		{"maxAttempts", "MaxAttempts"},
		{"MaxAttempts", "MaxAttempts"},
		{"a__b", "AB"},
		{"_lead_", "Lead"},
		{"a-_-b", "AB"},
		{"1st", "X1st"},
		{"9_lives", "X9Lives"},
		{"id", "Id"},
		{"a b.c", "ABC"},
		{"", "X"},
		{"___", "X"},
		{"é", "X"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			if got := Pascal(tc.in); got != tc.want {
				t.Errorf("Pascal(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestFailConst(t *testing.T) {
	tests := []struct{ in, want string }{
		{"max_attempts_exceeded", "FailMaxAttemptsExceeded"},
		{"timeout", "FailTimeout"},
		{"not-found", "FailNotFound"},
		{"", "FailX"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			if got := FailConst(tc.in); got != tc.want {
				t.Errorf("FailConst(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}
