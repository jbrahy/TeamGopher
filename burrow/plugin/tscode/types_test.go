package tscode

import (
	"encoding/json"
	"testing"

	"github.com/TeamGopher/burrow/contract"
)

func TestTSTypeMap(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", "string"},
		{"int64", "number"},
		{"float64", "number"},
		{"bool", "boolean"},
		{"bytes", "Uint8Array"},
		{"list<string>", "string[]"},
		{"optional<int64>", "number | null"},
		{"map<string,bool>", "Record<string, boolean>"},
		{"map<string,list<bytes>>", "Record<string, Uint8Array[]>"},
		{"record{b:int64,a:string}", "{ a: string; b: number }"},
		{"record{}", "Record<string, never>"},
		{"list<map<string,optional<int64>>>", "Array<Record<string, number | null>>"},
		{"optional<list<int64>>", "number[] | null"},
		{"list<optional<record{id:int64}>>", "Array<{ id: number } | null>"},
		{"list<list<string>>", "string[][]"},
	}
	for _, tc := range tests {
		t.Run(tc.in, func(t *testing.T) {
			typ, err := contract.ParseType(tc.in)
			if err != nil {
				t.Fatal(err)
			}
			got, err := TSType(typ)
			if err != nil {
				t.Fatal(err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTSTypeDescriptors(t *testing.T) {
	tests := []struct{ in, want string }{
		{"string", `"string"`},
		{"list<optional<int64>>", `["list",["optional","int64"]]`},
		{"map<string,bytes>", `["map","bytes"]`},
		{"record{b:int64,a:string}", `["record",[["a","string"],["b","int64"]]]`},
		{"record{}", `["record",[]]`},
	}
	for _, tc := range tests {
		typ, err := contract.ParseType(tc.in)
		if err != nil {
			t.Fatal(err)
		}
		d, err := descriptor(typ)
		if err != nil {
			t.Fatal(err)
		}
		got, err := json.Marshal(d)
		if err != nil {
			t.Fatal(err)
		}
		if string(got) != tc.want {
			t.Errorf("%s: got %s, want %s", tc.in, got, tc.want)
		}
	}
}

func TestTSTypeRejectsNonStringMapKey(t *testing.T) {
	typ := contract.Type{Kind: contract.KindMap, Key: &contract.Type{Kind: contract.KindInt64}, Elem: &contract.Type{Kind: contract.KindString}}
	if _, err := TSType(typ); err == nil {
		t.Fatal("map<int64,...> accepted")
	}
	if _, err := descriptor(typ); err == nil {
		t.Fatal("map<int64,...> descriptor accepted")
	}
}

func TestCamel(t *testing.T) {
	tests := []struct{ in, want string }{
		{"text", "text"},
		{"max-length", "maxLength"},
		{"max_length", "maxLength"},
		{"HTTPServer", "httpServer"},
		{"userID", "userId"},
		{"2fa", "x2fa"},
		{"", "x"},
		{"--", "x"},
		{"class", "class_"},
		{"delete", "delete_"},
		{"arguments", "arguments_"},
		{"self", "self_"},
		{"date", "date"},
		{"local-storage", "localStorage_"},
		{"async", "async_"},
		{"any", "any_"},
	}
	for _, tc := range tests {
		if got := Camel(tc.in); got != tc.want {
			t.Errorf("Camel(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestTSKey(t *testing.T) {
	for in, want := range map[string]string{"id": "id", "first_name": "first_name", "a-b": `"a-b"`, "$x": "$x", "9a": `"9a"`} {
		if got := tsKey(in); got != want {
			t.Errorf("tsKey(%q) = %s, want %s", in, got, want)
		}
	}
}
